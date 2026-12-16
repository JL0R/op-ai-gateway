// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// snapshotDeleteEnv is a scripted install committed through the real
// installer and ledger, ready to be deleted.
type snapshotDeleteEnv struct {
	e     ledgerEnv
	led   *Ledger
	in    *Installer
	job   transfer.CopyJob
	final string
}

// installSnapshotPackage runs the scripted copy "job-s" with script and waits
// for it to finish. The copy stays in every later document (deleteSnapshot),
// as the gateway keeps it while its delete runs.
func installSnapshotPackage(t *testing.T, script string) snapshotDeleteEnv {
	t.Helper()
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	opts := scriptOpts(t, led)
	opts.BinariesDir, opts.ModelsDir = e.bins, e.models
	in, _ := newLifecycle(t, opts)
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	unsealOnCleanup(t, final)
	job := scriptedCopy(t, src, srv, "job-s", opts.Platform, script)
	in.Apply(docOf(job))
	waitPhase(t, in, "job-s", transfer.PhaseDone)
	if _, ok := led.Committed("job-s"); !ok {
		t.Fatal("the scripted install was not committed")
	}
	if _, ok := led.Snapshot("job-s"); !ok {
		t.Fatal("the scripted install holds no snapshot")
	}
	return snapshotDeleteEnv{e: e, led: led, in: in, job: job, final: final}
}

// deleteSnapshot applies a delete of the scripted install and waits for its
// terminal report.
func (s snapshotDeleteEnv) deleteSnapshot(t *testing.T, id, phase string) transfer.JobReport {
	t.Helper()
	s.in.Apply(transfer.Document{ETag: id, Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{s.job},
		Deletes: []transfer.InstalledDelete{{JobID: id, InstallJobID: "job-s"}},
	}})
	return waitPhase(t, s.in, id, phase)
}

// nestedVenv builds nested directories, links inside and outside the tree
// (to a file and to a directory, one dangling) and a restrictive directory.
func nestedVenv(outsideDir string) string {
	return createsVenv + `mkdir -p venv/lib/python3/site/pkg deep/a/b/c
echo mod > venv/lib/python3/site/pkg/mod.py
echo leaf > deep/a/b/c/leaf.txt
ln -s lib venv/lib64
ln -s does-not-exist venv/dangling
ln -s ` + outsideDir + ` venv/outside-dir
ln -s ` + filepath.Join(outsideDir, "victim") + ` venv/outside-file
chmod 0500 deep/a/b
`
}

func TestDeleteSnapshotPackage(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	must(t, os.WriteFile(victim, []byte("victim"), 0o644))
	s := installSnapshotPackage(t, nestedVenv(outside))
	if fi, err := os.Lstat(filepath.Join(s.final, "deep", "a")); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("the tree is not sealed: %v %v", fi, err)
	}

	r := s.deleteSnapshot(t, "del-1", transfer.PhaseDone)
	if r.ErrorCode != "" {
		t.Fatalf("delete = %+v", r)
	}
	if exists(s.final) {
		t.Fatal("the package directory survived the delete")
	}
	if exists(filepath.Join(s.e.bins, "llama.cpp")) || !exists(s.e.bins) {
		t.Fatal("the empty parent must go, the install dir must stay")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "victim" {
		t.Fatalf("a delete followed a link out of the package: %q %v", b, err)
	}
	if _, ok := s.led.Committed("job-s"); ok {
		t.Fatal("record kept after a delete")
	}
	if _, ok := s.led.Snapshot("job-s"); ok {
		t.Fatal("snapshot kept after a delete")
	}

	// A reinstall of the same package is admitted (no install.target_exists).
	src, srv := newFakeSource(t)
	again := scriptedCopy(t, src, srv, "job-t", hostPlatformOrSkip(t), createsVenv)
	s.in.Apply(docOf(again))
	if r := waitPhase(t, s.in, "job-t", transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("reinstall = %+v", r)
	}
	if rec, ok := s.led.Committed("job-t"); !ok || rec.Path != s.final {
		t.Fatalf("reinstall not recorded at the final path: %+v", rec)
	}
}

func TestDeleteSnapshotRefusesForeignFile(t *testing.T) {
	s := installSnapshotPackage(t, createsVenv)
	bin := filepath.Join(s.final, "venv", "bin")
	must(t, os.Chmod(bin, 0o755))
	foreign := filepath.Join(bin, "notes.txt")
	must(t, os.WriteFile(foreign, []byte("mine"), 0o644))
	must(t, os.Chmod(bin, 0o555))

	r := s.deleteSnapshot(t, "del-1", transfer.PhaseFailed)
	if r.ErrorCode != CodePackageChanged || r.ErrorMessage != MessageFor(CodePackageChanged) ||
		strings.Contains(r.ErrorMessage, s.final) {
		t.Fatalf("delete with a foreign file = %+v", r)
	}
	if b, err := os.ReadFile(foreign); err != nil || string(b) != "mine" {
		t.Fatalf("the foreign file was not kept: %q %v", b, err)
	}
	if _, ok := s.led.Committed("job-s"); !ok {
		t.Fatal("the record was dropped although the package could not be removed")
	}
	if exists(filepath.Join(bin, "vllm")) || exists(filepath.Join(bin, "python")) || exists(filepath.Join(s.final, "log.txt")) {
		t.Fatal("a recorded entry survived beside the foreign file")
	}
	s.led.mu.Lock()
	_, marked := s.led.deleting["job-s"]
	s.led.mu.Unlock()
	if marked {
		t.Fatal("a failed delete left the deleting mark")
	}

	// The operator removes the foreign file; the same delete now goes
	// through, although the recorded entries are already gone.
	must(t, os.Remove(foreign))
	if r := s.deleteSnapshot(t, "del-2", transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("second delete = %+v", r)
	}
	if exists(s.final) {
		t.Fatal("the package directory survived the second delete")
	}
	if _, ok := s.led.Committed("job-s"); ok {
		t.Fatal("record kept after the second delete")
	}
}

// TestDeleteSnapshotRemovesTamperedEntries: a changed file and a retargeted
// link are still the package's own entries; the package stays removable.
func TestDeleteSnapshotRemovesTamperedEntries(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	must(t, os.WriteFile(victim, []byte("victim"), 0o644))
	s := installSnapshotPackage(t, createsVenv)
	must(t, Unseal(s.final))
	must(t, os.Chmod(filepath.Join(s.final, "log.txt"), 0o644))
	must(t, os.WriteFile(filepath.Join(s.final, "log.txt"), []byte("tampered content"), 0o644))
	link := filepath.Join(s.final, "venv", "bin", "python")
	must(t, os.Remove(link))
	must(t, os.Symlink(victim, link))
	// An unlisted empty directory holds nothing of the operator's: pruned.
	must(t, os.MkdirAll(filepath.Join(s.final, "venv", "empty", "deeper"), 0o755))
	must(t, Seal(s.final))

	if r := s.deleteSnapshot(t, "del-1", transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("delete of a tampered package = %+v", r)
	}
	if exists(s.final) {
		t.Fatal("the tampered package survived")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "victim" {
		t.Fatalf("a retargeted link was followed: %q %v", b, err)
	}
}

// TestDeleteSnapshotForeignLink: a link planted where the snapshot records a
// file is not the package's entry: it stays and the delete fails
// install.package_changed.
func TestDeleteSnapshotForeignLink(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	must(t, os.WriteFile(victim, []byte("victim"), 0o644))
	s := installSnapshotPackage(t, createsVenv)
	must(t, Unseal(s.final))
	planted := filepath.Join(s.final, "log.txt") // recorded as a file
	must(t, os.Remove(planted))
	must(t, os.Symlink(victim, planted))
	must(t, Seal(s.final))

	if r := s.deleteSnapshot(t, "del-1", transfer.PhaseFailed); r.ErrorCode != CodePackageChanged {
		t.Fatalf("delete with a planted link = %+v", r)
	}
	if fi, err := os.Lstat(planted); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the planted link was removed: %v %v", fi, err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "victim" {
		t.Fatalf("the planted link was followed: %q %v", b, err)
	}
	if _, ok := s.led.Committed("job-s"); !ok {
		t.Fatal("the record was dropped")
	}
}

// TestDeleteSnapshotPackageInUse: the in-use rule of a legacy delete holds
// unchanged for a snapshot package: an entry point the script built counts,
// and so does any binary below the package path, recorded or not (a file
// created after the snapshot).
func TestDeleteSnapshotPackageInUse(t *testing.T) {
	requireNonRoot(t)
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	final := filepath.Join(e.bins, "llama.cpp", "b6100")
	var mu sync.Mutex
	inUse := []string{filepath.Join(final, "venv", "bin", "vllm")}
	opts := scriptOpts(t, led)
	opts.BinariesDir, opts.ModelsDir = e.bins, e.models
	opts.BinariesInUse = func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), inUse...)
	}
	in, _ := newLifecycle(t, opts)
	unsealOnCleanup(t, final)
	job := scriptedCopy(t, src, srv, "job-s", opts.Platform, createsVenv)
	in.Apply(docOf(job))
	waitPhase(t, in, "job-s", transfer.PhaseDone)
	s := snapshotDeleteEnv{e: e, led: led, in: in, job: job, final: final}
	if r := s.deleteSnapshot(t, "del-1", transfer.PhaseFailed); r.ErrorCode != CodePackageInUse {
		t.Fatalf("delete in use = %+v", r)
	}
	if !exists(filepath.Join(final, "venv", "bin", "vllm")) || !exists(filepath.Join(final, "log.txt")) {
		t.Fatal("a refused delete removed files")
	}
	if fi, err := os.Lstat(filepath.Join(final, "venv")); err != nil || fi.Mode().Perm()&0o222 != 0 {
		t.Fatal("a refused delete unsealed the tree")
	}

	// A binary created in the tree after the snapshot, running.
	bin := filepath.Join(final, "venv", "bin")
	must(t, os.Chmod(bin, 0o755))
	late := filepath.Join(bin, "late-tool")
	must(t, os.WriteFile(late, []byte("#!/bin/sh\n"), 0o755))
	must(t, os.Chmod(bin, 0o555))
	mu.Lock()
	inUse = []string{late}
	mu.Unlock()
	if r := s.deleteSnapshot(t, "del-2", transfer.PhaseFailed); r.ErrorCode != CodePackageInUse {
		t.Fatalf("delete with an unrecorded binary in use = %+v", r)
	}
	if !exists(late) || !exists(filepath.Join(bin, "vllm")) {
		t.Fatal("a refused delete removed files")
	}
	if _, ok := led.Committed("job-s"); !ok {
		t.Fatal("a refused delete dropped the record")
	}
}

// TestDeleteSnapshotDirReplacedByLink: a recorded directory replaced after
// the snapshot by a link to an outside directory holding files under the
// recorded names is foreign: nothing behind the link is touched, the delete
// fails install.package_changed and the record stays.
func TestDeleteSnapshotDirReplacedByLink(t *testing.T) {
	outside := t.TempDir()
	for _, n := range []string{"vllm", "python"} {
		must(t, os.WriteFile(filepath.Join(outside, n), []byte("outside "+n), 0o755))
	}
	s := installSnapshotPackage(t, createsVenv)
	must(t, Unseal(s.final))
	bin := filepath.Join(s.final, "venv", "bin")
	must(t, os.Chmod(filepath.Join(bin, "vllm"), 0o755))
	must(t, os.RemoveAll(bin))
	must(t, os.Symlink(outside, bin))
	must(t, Seal(s.final))

	if r := s.deleteSnapshot(t, "del-1", transfer.PhaseFailed); r.ErrorCode != CodePackageChanged {
		t.Fatalf("delete with a linked directory = %+v", r)
	}
	for _, n := range []string{"vllm", "python"} {
		if b, err := os.ReadFile(filepath.Join(outside, n)); err != nil || string(b) != "outside "+n {
			t.Fatalf("an outside file behind the link was touched: %q %v", b, err)
		}
	}
	if fi, err := os.Lstat(bin); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the planted link was removed: %v %v", fi, err)
	}
	if _, ok := s.led.Committed("job-s"); !ok {
		t.Fatal("the record was dropped")
	}
}

// TestDeleteSnapshotLinkReplacedByDir: a recorded link replaced by a
// non-empty real directory is foreign: it stays with its content, the delete
// fails install.package_changed and the record stays.
func TestDeleteSnapshotLinkReplacedByDir(t *testing.T) {
	s := installSnapshotPackage(t, createsVenv)
	must(t, Unseal(s.final))
	link := filepath.Join(s.final, "venv", "bin", "python")
	must(t, os.Remove(link))
	must(t, os.MkdirAll(link, 0o755))
	held := filepath.Join(link, "data.txt")
	must(t, os.WriteFile(held, []byte("held"), 0o644))
	must(t, Seal(s.final))

	if r := s.deleteSnapshot(t, "del-1", transfer.PhaseFailed); r.ErrorCode != CodePackageChanged {
		t.Fatalf("delete with a directory at a link's place = %+v", r)
	}
	if b, err := os.ReadFile(held); err != nil || string(b) != "held" {
		t.Fatalf("the directory's content was not kept: %q %v", b, err)
	}
	if _, ok := s.led.Committed("job-s"); !ok {
		t.Fatal("the record was dropped")
	}
}

// TestDeleteWSLPackage: a WSL delete reconciles the distro first, then has
// the helper remove the package in its record's mode, then removes the
// record. Snapshot mode removes the recorded entries of the sealed tree; a
// foreign entry there is kept and fails the delete with
// install.package_changed, the record kept and the mark cleared, and once it
// is gone the same delete completes. Archive mode (a script-less package)
// removes the listed files and leaves a foreign file, as a native archive
// delete does.
func TestDeleteWSLPackage(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		p := installWSLScripted(t, w, "job-s")
		foreign := addForeign(t, filepath.Join(p.final, "venv", "bin"), "notes.txt")
		n := len(w.stub.commands())
		r := w.deleteWSL(t, p, "del-1", transfer.PhaseFailed)
		if r.ErrorCode != CodePackageChanged || strings.Contains(r.ErrorMessage, p.final) {
			t.Fatalf("delete with a foreign file = %+v", r)
		}
		if got := w.commandsSince(n); !slices.Equal(got, []string{"staging-list", "remove"}) {
			t.Fatalf("helper commands = %v, want the reconcile's listing, then remove", got)
		}
		hdrs := w.stub.headersOf("remove")
		if modeOf(t, hdrs[len(hdrs)-1]) != "snapshot" {
			t.Fatalf("remove header = %s", hdrs[len(hdrs)-1])
		}
		if b, err := os.ReadFile(foreign); err != nil || string(b) != "mine" {
			t.Fatalf("the foreign file was not kept: %v", err)
		}
		if _, ok := w.led.Committed("job-s"); !ok {
			t.Fatal("the record was dropped although the package could not be removed")
		}
		w.led.mu.Lock()
		_, marked := w.led.deleting["job-s"]
		w.led.mu.Unlock()
		if marked {
			t.Fatal("the deleting mark outlived a failed delete")
		}
		must(t, os.Remove(foreign))
		if r := w.deleteWSL(t, p, "del-2", transfer.PhaseDone); r.ErrorCode != "" {
			t.Fatalf("second delete = %+v", r)
		}
		if exists(p.final) {
			t.Fatal("the package survived its delete")
		}
		if _, ok := w.led.Committed("job-s"); ok {
			t.Fatal("the record survived its delete")
		}
		if inst, _, _ := w.led.CheckInstalledWSLWarm(testDistro, p.ep); inst {
			t.Fatal("a deleted package reads as installed")
		}
	})
	t.Run("script-less", func(t *testing.T) {
		w := newWSLEnv(t, nil)
		p := installWSLScriptless(t, w, "job-a")
		if r := w.deleteWSL(t, p, "del-1", transfer.PhaseDone); r.ErrorCode != "" {
			t.Fatalf("delete = %+v", r)
		}
		hdrs := w.stub.headersOf("remove")
		if modeOf(t, hdrs[len(hdrs)-1]) != "archive" {
			t.Fatalf("remove header = %s", hdrs[len(hdrs)-1])
		}
		if exists(p.final) {
			t.Fatal("the package survived its delete")
		}
		if _, ok := w.led.Committed("job-a"); ok {
			t.Fatal("the record survived its delete")
		}
	})
}

// TestDeleteWSLPackageInUse: a running wsl:// path of the record's distro
// below the package path refuses the delete (install.package_in_use) with
// nothing removed, whether the record lists it or not; another distro's
// path, or a path beside the package, does not.
func TestDeleteWSLPackageInUse(t *testing.T) {
	w := newWSLEnv(t, nil)
	p := installWSLScripted(t, w, "job-s")
	var mu sync.Mutex
	inUse := []string{}
	w.in.opts.BinariesInUse = func() []string {
		mu.Lock()
		defer mu.Unlock()
		// The query is made while the package is marked.
		if inst, _, _ := w.led.CheckInstalledWSLWarm(testDistro, p.ep); inst {
			t.Error("BinariesInUse asked before the deleting mark")
		}
		return append([]string(nil), inUse...)
	}
	set := func(paths ...string) {
		mu.Lock()
		inUse = paths
		mu.Unlock()
	}
	for i, paths := range [][]string{
		{WSLEntrypointKey(testDistro, p.ep)},
		{WSLEntrypointKey(testDistro, p.final+"/venv/bin/late-tool")},
		{WSLEntrypointKey(strings.ToLower(testDistro), p.ep)},
		{WSLEntrypointKey(testDistro, p.final+"/venv/../venv/bin/vllm")},
	} {
		set(paths...)
		id := "del-" + string(rune('a'+i))
		n := len(w.stub.commands())
		r := w.deleteWSL(t, p, id, transfer.PhaseFailed)
		if r.ErrorCode != CodePackageInUse {
			t.Fatalf("%v: delete = %+v, want %s", paths, r, CodePackageInUse)
		}
		if slices.Contains(w.commandsSince(n), "remove") {
			t.Fatalf("%v: the helper removed something", paths)
		}
		if !exists(p.ep) {
			t.Fatalf("%v: the entry point is gone", paths)
		}
		if _, ok := w.led.Committed("job-s"); !ok {
			t.Fatalf("%v: the record is gone", paths)
		}
	}
	set(WSLEntrypointKey("Debian", p.ep), WSLEntrypointKey(testDistro, path.Dir(p.final)+"/b6100-other/x"), p.ep)
	if r := w.deleteWSL(t, p, "del-z", transfer.PhaseDone); r.ErrorCode != "" {
		t.Fatalf("delete with only foreign in-use paths = %+v", r)
	}
	if exists(p.final) {
		t.Fatal("the package survived its delete")
	}
}

// deleteReport applies one installed-package delete and waits for its
// outcome (done or failed).
func deleteReport(t *testing.T, in *Installer, id, installJob string) transfer.JobReport {
	t.Helper()
	in.Apply(deleteDoc(transfer.InstalledDelete{JobID: id, InstallJobID: installJob}))
	var r transfer.JobReport
	waitFor(t, id+" outcome", func() bool {
		var ok bool
		r, ok = jobReport(in, id)
		return ok && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed)
	})
	return r
}

// TestDeleteSharedWithDependantRefused: a shared package with an installed
// dependant is not deleted (install.package_in_use, nothing touched, the
// mark cleared); once the dependant is gone it is.
func TestDeleteSharedWithDependantRefused(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	must(t, led.Add(sh))
	must(t, led.Add(dep))
	in := ledgerInstaller(t, e, led, nil)

	if r := deleteReport(t, in, "del-1", "j-sh"); r.Phase != transfer.PhaseFailed || r.ErrorCode != CodePackageInUse {
		t.Fatalf("delete of a needed shared package = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); !ok || !exists(filepath.Join(sh.Path, "lib.so")) {
		t.Fatal("the refused delete touched the shared package")
	}
	if !led.DependenciesInstalled([]DependencyRef{refOf(sh)}) {
		t.Fatal("the refused delete left the deleting mark")
	}
	if r := deleteReport(t, in, "del-2", "j-dep"); r.Phase != transfer.PhaseDone {
		t.Fatalf("dependant delete = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); !ok {
		t.Fatal("an explicitly installed shared package was removed with its dependant")
	}
	if r := deleteReport(t, in, "del-3", "j-sh"); r.Phase != transfer.PhaseDone {
		t.Fatalf("delete of the unneeded shared package = %+v", r)
	}
	if exists(filepath.Join(e.bins, ".shared")) || !exists(e.bins) {
		t.Fatal("the shared package's parents were not pruned up to the install dir")
	}
}

// TestLastDependantRemovesAutoInstalledShared: a shared package installed
// only as a dependency goes with its last dependant (files, parents and
// record); one still needed, or not referenced at all, stays.
func TestLastDependantRemovesAutoInstalledShared(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	sh.AsDependency = true
	unrelated := binaryRecordAt(t, e, "j-un", ".shared", "cudart", "b2")
	unrelated.AsDependency = true
	a := binaryRecordAt(t, e, "j-a", "llama", "b1")
	b := binaryRecordAt(t, e, "j-b", "llama", "b2")
	a.Dependencies = []DependencyRef{refOf(sh)}
	b.Dependencies = []DependencyRef{refOf(sh)}
	for _, r := range []Record{sh, unrelated, a, b} {
		must(t, led.Add(r))
	}
	in := ledgerInstaller(t, e, led, nil)

	if r := deleteReport(t, in, "del-a", "j-a"); r.Phase != transfer.PhaseDone {
		t.Fatalf("first dependant delete = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); !ok || !exists(filepath.Join(sh.Path, "lib.so")) {
		t.Fatal("the shared package went while a dependant remains")
	}
	if r := deleteReport(t, in, "del-b", "j-b"); r.Phase != transfer.PhaseDone {
		t.Fatalf("last dependant delete = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); ok || exists(filepath.Join(e.bins, ".shared", "cudart", "b1")) {
		t.Fatal("the auto-installed shared package survived its last dependant")
	}
	if _, ok := led.Committed("j-un"); !ok || !exists(filepath.Join(unrelated.Path, "lib.so")) {
		t.Fatal("an unreferenced shared package was removed")
	}
}

// TestExplicitlyInstalledSharedSurvivesDependantDelete: a shared package
// installed on its own stays after its last dependant is deleted; an
// explicit copy of a package installed as a dependency adopts that install
// (done, at its path) and clears the mark, so it stays too.
func TestExplicitlyInstalledSharedSurvivesDependantDelete(t *testing.T) {
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	must(t, led.Add(sh))
	must(t, led.Add(dep))
	in := ledgerInstaller(t, e, led, nil)
	if r := deleteReport(t, in, "del-1", "j-dep"); r.Phase != transfer.PhaseDone {
		t.Fatalf("dependant delete = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); !ok || !exists(filepath.Join(sh.Path, "lib.so")) {
		t.Fatal("the explicitly installed shared package was removed")
	}

	t.Run("an explicit copy clears the mark", func(t *testing.T) {
		src, srv := newFakeSource(t)
		archive := tarGz(t)
		src.set("job-s1", archive)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := ledgerInstaller(t, e, led, nil)
		first := sharedCopy(t, srv, "job-s1", archive)
		first.AsDependency = true
		in.Apply(docOf(first))
		r1 := waitPhase(t, in, "job-s1", transfer.PhaseDone)
		explicit := sharedCopy(t, srv, "job-s2", archive)
		in.Apply(docOf(first, explicit))
		r2 := waitPhase(t, in, "job-s2", transfer.PhaseDone)
		if r2.Result == nil || r2.Result.Path != r1.Result.Path || len(r2.Result.Files) != len(r1.Result.Files) {
			t.Fatalf("explicit copy = %+v", r2.Result)
		}
		if rec, ok := led.Committed("job-s1"); !ok || rec.AsDependency {
			t.Fatalf("the adopted install = %+v (%v)", rec, ok)
		}
		if _, ok := led.Committed("job-s2"); ok {
			t.Fatal("the explicit copy recorded a second install")
		}
		rec, _ := led.Committed("job-s1")
		dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
		dep.Dependencies = []DependencyRef{refOf(rec)}
		must(t, led.Add(dep))
		if r := deleteReport(t, in, "del-2", "j-dep"); r.Phase != transfer.PhaseDone {
			t.Fatalf("dependant delete = %+v", r)
		}
		if _, ok := led.Committed("job-s1"); !ok {
			t.Fatal("the explicitly wanted shared package was removed with its dependant")
		}
	})
}

// TestLiveDependantKeepsShared: a dependant copy that is admitted but not yet
// recorded (here pulling) needs its shared package as much as an installed
// one: deleting the last installed dependant does not auto-remove the
// package, an explicit delete of it is refused install.package_in_use, and
// the dependant then installs and records it as its dependency.
func TestLiveDependantKeepsShared(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-d2", archive)
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	sh.AsDependency = true
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	must(t, led.Add(sh))
	must(t, led.Add(dep))
	in := ledgerInstaller(t, e, led, nil)

	release := src.hold("job-d2")
	d2 := binaryCopy(t, srv, "job-d2", archive)
	r := refOf(sh)
	d2.Dependencies = []transfer.DependencyRef{{Kind: r.Kind, Category: r.Category, Name: r.Name, Version: r.Version, Variant: r.Variant, Digest: r.Digest}}
	in.Apply(docOf(d2))
	waitPhase(t, in, "job-d2", transfer.PhaseTransferring)

	withDelete := func(id, installJob string) transfer.JobReport {
		t.Helper()
		in.Apply(transfer.Document{ETag: "e", Target: &transfer.TargetSection{
			Copies:  []transfer.CopyJob{d2},
			Deletes: []transfer.InstalledDelete{{JobID: id, InstallJobID: installJob}},
		}})
		var rep transfer.JobReport
		waitFor(t, id+" outcome", func() bool {
			var ok bool
			rep, ok = jobReport(in, id)
			return ok && (rep.Phase == transfer.PhaseDone || rep.Phase == transfer.PhaseFailed)
		})
		return rep
	}
	if rep := withDelete("del-dep", "j-dep"); rep.Phase != transfer.PhaseDone {
		t.Fatalf("dependant delete = %+v", rep)
	}
	if _, ok := led.Committed("j-sh"); !ok || !exists(filepath.Join(sh.Path, "lib.so")) {
		t.Fatal("the shared package was auto-removed while a dependant copy was pulling")
	}
	if rep := withDelete("del-sh", "j-sh"); rep.Phase != transfer.PhaseFailed || rep.ErrorCode != CodePackageInUse {
		t.Fatalf("explicit delete of a package a live copy needs = %+v", rep)
	}
	release()
	waitPhase(t, in, "job-d2", transfer.PhaseDone)
	if rec, ok := led.Committed("job-d2"); !ok || len(rec.Dependencies) != 1 {
		t.Fatalf("dependant record = %+v (%v)", rec, ok)
	}
}

// TestDependantOfRemovedSharedFailsFast: a dependant whose shared package
// is not installed (here auto-removed with its last dependant before the
// gateway saw it go) and that no copy of the document installs fails at
// once with install.dependency_missing, pulling nothing, instead of
// waiting for a package nothing will install.
func TestDependantOfRemovedSharedFailsFast(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-d2", archive)
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	sh.AsDependency = true
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	must(t, led.Add(sh))
	must(t, led.Add(dep))
	in := ledgerInstaller(t, e, led, nil)
	if r := deleteReport(t, in, "del-1", "j-dep"); r.Phase != transfer.PhaseDone {
		t.Fatalf("last dependant delete = %+v", r)
	}
	if _, ok := led.Committed("j-sh"); ok {
		t.Fatal("the auto-installed shared package survived its last dependant")
	}
	d2 := binaryCopy(t, srv, "job-d2", archive)
	r := refOf(sh)
	d2.Dependencies = []transfer.DependencyRef{{Kind: r.Kind, Category: r.Category, Name: r.Name, Version: r.Version, Variant: r.Variant, Digest: r.Digest}}
	in.Apply(docOf(d2))
	if rep := waitPhase(t, in, "job-d2", transfer.PhaseFailed); rep.ErrorCode != CodeDependencyMissing {
		t.Fatalf("dependant of a removed shared package = %+v", rep)
	}
	if len(src.seenRanges()) != 0 {
		t.Fatalf("the dependant pulled: %v", src.seenRanges())
	}
}

// slowAdmitLedger is a Ledger whose Nested, asked for job, first runs
// hold: it stretches that job's admission.
type slowAdmitLedger struct {
	*Ledger
	job  string
	hold func()
}

func (l *slowAdmitLedger) Nested(jobID, target, abs string) bool {
	if jobID == l.job {
		l.hold()
	}
	return l.Ledger.Nested(jobID, target, abs)
}

// TestSameDocumentDependantKeepsShared: a document that deletes the last
// installed dependant of an auto-installed shared package and brings a new
// dependant of it keeps the package, however long the new copy's admission
// takes: the document's copies protect their dependencies from the moment
// it is applied, before any delete runs. The new dependant then installs.
func TestSameDocumentDependantKeepsShared(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-d2", archive)
	e := newLedgerEnv(t)
	base := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	sh.AsDependency = true
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(sh)}
	must(t, base.Add(sh))
	must(t, base.Add(dep))
	led := &slowAdmitLedger{Ledger: base, job: "job-d2"}
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: led})
	must(t, err)
	t.Cleanup(in.Close)
	// The admission of job-d2 waits until the delete of the last installed
	// dependant has run to its end (record gone, install lock free).
	led.hold = func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := base.Committed("j-dep"); !ok {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		in.installMu.Lock()
		in.installMu.Unlock() //nolint:staticcheck // waits for the delete's critical section
	}
	d2 := binaryCopy(t, srv, "job-d2", archive)
	r := refOf(sh)
	d2.Dependencies = []transfer.DependencyRef{{Kind: r.Kind, Category: r.Category, Name: r.Name, Version: r.Version, Variant: r.Variant, Digest: r.Digest}}
	in.Apply(transfer.Document{ETag: "e", Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{d2},
		Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "j-dep"}},
	}})
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	waitPhase(t, in, "job-d2", transfer.PhaseDone)
	if _, ok := base.Committed("j-sh"); !ok || !exists(filepath.Join(sh.Path, "lib.so")) {
		t.Fatal("the shared package was removed although a copy of the same document depends on it")
	}
	if rec, ok := base.Committed("job-d2"); !ok || len(rec.Dependencies) != 1 {
		t.Fatalf("dependant record = %+v (%v)", rec, ok)
	}
}

// TestRunningDependantReportsNoDependencyReason: a delete that marks a
// shared package while a dependant of it is already pulling (the delete is
// then refused: the copy needs the package) neither fails the dependant nor
// gives its running report the queued-only install.dependency_pending
// reason: only a dependant that has not started is refreshed.
func TestRunningDependantReportsNoDependencyReason(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-d2", archive)
	e := newLedgerEnv(t)
	led := e.open(t)
	sh := binaryRecordAt(t, e, "j-sh", ".shared", "cudart", "b1", "cuda-12.4")
	must(t, led.Add(sh))
	in := ledgerInstaller(t, e, led, nil)
	release := src.hold("job-d2")
	d2 := binaryCopy(t, srv, "job-d2", archive)
	r := refOf(sh)
	d2.Dependencies = []transfer.DependencyRef{{Kind: r.Kind, Category: r.Category, Name: r.Name, Version: r.Version, Variant: r.Variant, Digest: r.Digest}}
	in.Apply(docOf(d2))
	waitPhase(t, in, "job-d2", transfer.PhaseTransferring)
	led.MarkDeleting("j-sh")
	in.refreshDeps()
	if rep, _ := jobReport(in, "job-d2"); rep.Phase != transfer.PhaseTransferring || rep.ErrorCode != "" {
		t.Fatalf("running dependant while its shared package is marked = %+v", rep)
	}
	led.ClearDeleting("j-sh")
	release()
	waitPhase(t, in, "job-d2", transfer.PhaseDone)
}

// TestDocumentSharedCopyKeepsShared: a document that deletes the last
// dependant of an as-dependency shared package and also carries a copy of
// that package (the gateway's dependency job for a dependant it releases
// next) keeps the package installed, whichever of the delete and the copy's
// admission runs first: the copy is answered with the installed package,
// which the dependant then finds.
func TestDocumentSharedCopyKeepsShared(t *testing.T) {
	src, srv := newFakeSource(t)
	archive := tarGz(t)
	src.set("job-s1", archive)
	src.set("job-s2", archive)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := ledgerInstaller(t, e, led, nil)
	first := sharedCopy(t, srv, "job-s1", archive)
	first.AsDependency = true
	in.Apply(docOf(first))
	waitPhase(t, in, "job-s1", transfer.PhaseDone)
	rec, _ := led.Committed("job-s1")
	dep := binaryRecordAt(t, e, "j-dep", "llama", "b1")
	dep.Dependencies = []DependencyRef{refOf(rec)}
	must(t, led.Add(dep))

	again := sharedCopy(t, srv, "job-s2", archive)
	again.AsDependency = true
	in.Apply(transfer.Document{ETag: "e2", Target: &transfer.TargetSection{
		Copies:  []transfer.CopyJob{again},
		Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "j-dep"}},
	}})
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	waitFor(t, "job-s2 outcome", func() bool {
		rep, ok := jobReport(in, "job-s2")
		return ok && (rep.Phase == transfer.PhaseDone || rep.Phase == transfer.PhaseFailed)
	})
	if rep, _ := jobReport(in, "job-s2"); rep.Phase != transfer.PhaseDone {
		t.Fatalf("shared copy = %+v", rep)
	}
	if _, ok := led.Committed("job-s1"); !ok || !exists(filepath.Join(rec.Path, filepath.FromSlash(rec.Files[0].RelPath))) {
		t.Fatal("the shared package was removed although the document carries a copy of it")
	}
}
