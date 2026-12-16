// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// verifyDoc is a document whose target section carries only verifies.
func verifyDoc(verifies ...transfer.InstalledVerify) transfer.Document {
	return transfer.Document{ETag: "v", Target: &transfer.TargetSection{Verifies: verifies}}
}

// verifyReport applies one installed-package verify and waits for its
// outcome (done or failed).
func verifyReport(t *testing.T, in *Installer, id, installJob string) transfer.JobReport {
	t.Helper()
	return verifyReportKeeping(t, in, nil, id, installJob)
}

// verifyReportKeeping is verifyReport with the copy jobs keep left in the
// document.
func verifyReportKeeping(t *testing.T, in *Installer, keep []transfer.CopyJob, id, installJob string) transfer.JobReport {
	t.Helper()
	in.Apply(transfer.Document{ETag: id, Target: &transfer.TargetSection{
		Copies:   keep,
		Verifies: []transfer.InstalledVerify{{JobID: id, InstallJobID: installJob}},
	}})
	var r transfer.JobReport
	waitFor(t, id+" outcome", func() bool {
		var ok bool
		r, ok = jobReport(in, id)
		return ok && (r.Phase == transfer.PhaseDone || r.Phase == transfer.PhaseFailed)
	})
	return r
}

// installVerifyModel installs the model "job-m" (a top-level file and one in
// a sub-directory) through the real installer and ledger and returns the
// installer and the package directory.
func installVerifyModel(t *testing.T, dedup bool) (*Installer, *Ledger, string) {
	t.Helper()
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, dedup)
	a, b := []byte(strings.Repeat("a", 3000)), []byte(strings.Repeat("b", 5000))
	src.set("job-m", a, b)
	installAll(t, in, modelCopy(t, srv, "job-m", "qwen3", tfile{"a.gguf", a}, tfile{"sub/b.gguf", b}))
	return in, led, filepath.Join(e.models, "chat", "qwen3")
}

// flipByte changes one byte of p in place, keeping its size, mode and
// modification time (a write that bypassed the read-only bit).
func flipByte(t *testing.T, p string) {
	t.Helper()
	fi, err := os.Stat(p)
	must(t, err)
	must(t, os.Chmod(p, 0o644))
	data, err := os.ReadFile(p)
	must(t, err)
	data[len(data)/2] ^= 0xff
	must(t, os.WriteFile(p, data, 0o644))
	must(t, os.Chmod(p, fi.Mode().Perm()))
	must(t, os.Chtimes(p, fi.ModTime(), fi.ModTime()))
}

// requireMismatch requires r to be a failed verify naming exactly rel, with
// no absolute path anywhere in the report.
func requireMismatch(t *testing.T, r transfer.JobReport, rel string, abs ...string) {
	t.Helper()
	if r.Phase != transfer.PhaseFailed || r.ErrorCode != CodeVerifyMismatch || r.ErrorMessage != rel {
		t.Fatalf("verify = %+v, want failed %s naming %q", r, CodeVerifyMismatch, rel)
	}
	for _, a := range abs {
		if strings.Contains(r.ErrorMessage, a) {
			t.Fatalf("the report carries an absolute path: %+v", r)
		}
	}
}

// TestVerifyReportsDone: an untouched model package verifies done, with or
// without hard links, and a second verify of the same package does too.
func TestVerifyReportsDone(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, _, _ := installVerifyModel(t, dedup)
		if r := verifyReport(t, in, "ver-1", "job-m"); r.Phase != transfer.PhaseDone || r.ErrorCode != "" {
			t.Fatalf("dedup=%v: verify = %+v", dedup, r)
		}
		if r := verifyReport(t, in, "ver-2", "job-m"); r.Phase != transfer.PhaseDone {
			t.Fatalf("dedup=%v: second verify = %+v", dedup, r)
		}
	}
}

// TestVerifyModelDetectsChangedByte: one byte changed in a model file, size
// and mtime kept (so no cache could tell), fails the verify with
// install.verify_mismatch naming the file relative to the package root; a
// linked model file the same way.
func TestVerifyModelDetectsChangedByte(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, _, pkg := installVerifyModel(t, dedup)
		flipByte(t, filepath.Join(pkg, "sub", "b.gguf"))
		requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "sub/b.gguf", pkg, string(filepath.Separator)+"chat")
	}
}

// TestVerifyMissingFileIsMismatch: a recorded file that is gone is a
// mismatch named like a changed one.
func TestVerifyMissingFileIsMismatch(t *testing.T) {
	in, _, pkg := installVerifyModel(t, false)
	must(t, os.Remove(filepath.Join(pkg, "a.gguf")))
	requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "a.gguf", pkg)
}

// TestVerifyMismatchRefreshesStartCheck: a mismatch found on demand also
// fails the next start check of the binary, even where only a cache could
// have hidden it: the verify stores the hash it observed.
func TestVerifyMismatchRefreshesStartCheck(t *testing.T) {
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	led := e.open(t)
	in := dedupInstaller(t, e, led, true)
	installAll(t, in, versionedCopy(t, src, srv, "job-a", "b1", dedupArchive(t, []byte("server-a"))))
	pkg := filepath.Join(e.bins, "llama.cpp", "b1")
	exe := filepath.Join(pkg, "llama-server.exe")
	mustVerify(t, led, exe)
	if r := verifyReport(t, in, "ver-1", "job-a"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	dll := filepath.Join(pkg, "ggml-cuda.dll")
	flipByte(t, dll)
	// A cache that still holds the recorded hash for the file as it is now
	// (what Windows, comparing size and mtime only, would keep): the start
	// check trusts it, the verify does not.
	fi, err := os.Lstat(dll)
	must(t, err)
	led.storeCached(led.key(dll), fi, recordedFile(t, led, "job-a", "ggml-cuda.dll").SHA256)
	mustVerify(t, led, exe)
	requireMismatch(t, verifyReport(t, in, "ver-2", "job-a"), "ggml-cuda.dll", pkg)
	if ok, err := led.VerifyInstalledBinary(exe); !ok || err == nil {
		t.Fatalf("start check after a mismatch = %v, %v", ok, err)
	}
}

// TestVerifyNotInstalled: a verify of a package the ledger does not record
// fails install.package_not_installed; without a ledger it fails
// install.ledger_unavailable.
func TestVerifyNotInstalled(t *testing.T) {
	e := newLedgerEnv(t)
	in := ledgerInstaller(t, e, e.open(t), nil)
	if r := verifyReport(t, in, "ver-1", "job-none"); r.Phase != transfer.PhaseFailed || r.ErrorCode != CodePackageNotInstalled {
		t.Fatalf("verify of nothing = %+v", r)
	}
	bare, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models})
	must(t, err)
	t.Cleanup(bare.Close)
	if r := verifyReport(t, bare, "ver-2", "job-none"); r.Phase != transfer.PhaseFailed || r.ErrorCode != CodeLedgerUnavailable {
		t.Fatalf("verify without a ledger = %+v", r)
	}
}

// TestVerifyLeavesDocumentQuietly: a verify that left the document before
// its outcome reports nothing more.
func TestVerifyLeavesDocumentQuietly(t *testing.T) {
	in, _, _ := installVerifyModel(t, false)
	if r := verifyReport(t, in, "ver-1", "job-m"); r.Phase != transfer.PhaseDone {
		t.Fatalf("verify = %+v", r)
	}
	in.Apply(verifyDoc())
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := jobReport(in, "ver-1"); !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a verify that left the document is still reported")
}

// requireVerdict requires the ledger's verify of jobID to be a mismatch
// at rel with class.
func requireVerdict(t *testing.T, led *Ledger, jobID, rel, class string) {
	t.Helper()
	v, err := led.VerifyContent(context.Background(), jobID, nil)
	if err != nil || !v.Installed || !v.Mismatch || v.RelPath != rel || v.Class != class {
		t.Fatalf("VerifyContent = %+v, %v; want a mismatch at %q of class %q", v, err, rel, class)
	}
}

// TestVerifyArchiveUnlistedFile: a file the ledger does not list, planted
// in an archive package whose listed files are all intact, fails the
// verify like it fails a start (unexpected file), naming no path.
func TestVerifyArchiveUnlistedFile(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, led, pkg := installVerifyModel(t, dedup)
		must(t, os.WriteFile(filepath.Join(pkg, "sub", "evil.dll"), []byte("x"), 0o644))
		requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "", pkg)
		requireVerdict(t, led, "job-m", "", "unexpected file")
	}
}

// TestVerifyExtraLink: a hard link the agent did not make to a package
// file (a plain one, or one the store linked) fails the verify with the
// extra-link class, naming the file.
func TestVerifyExtraLink(t *testing.T) {
	for _, dedup := range []bool{false, true} {
		in, led, pkg := installVerifyModel(t, dedup)
		outside := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(pkg))), "foreign-link")
		must(t, os.Link(filepath.Join(pkg, "a.gguf"), outside))
		requireMismatch(t, verifyReport(t, in, "ver-1", "job-m"), "a.gguf", pkg)
		requireVerdict(t, led, "job-m", "a.gguf", "extra link")
		must(t, os.Remove(outside))
		if r := verifyReport(t, in, "ver-2", "job-m"); r.Phase != transfer.PhaseDone {
			t.Fatalf("dedup=%v: verify without the foreign link = %+v", dedup, r)
		}
	}
}

// gatedLedger is a PackageLedger whose VerifyContent waits for gate
// (closed) before checking, ignoring ctx like a verify in the middle of
// hashing one file, and counts the verifies inside it.
type gatedLedger struct {
	PackageLedger
	gate chan struct{}
	once sync.Once

	mu           sync.Mutex
	active, peak int
}

func (g *gatedLedger) VerifyContent(ctx context.Context, jobID string, progress func(int64)) (ContentVerdict, error) {
	g.mu.Lock()
	g.active++
	g.peak = max(g.peak, g.active)
	g.mu.Unlock()
	<-g.gate
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
	return g.PackageLedger.VerifyContent(ctx, jobID, progress)
}

// open opens the gate (once).
func (g *gatedLedger) open() { g.once.Do(func() { close(g.gate) }) }

func (g *gatedLedger) counts() (active, peak int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.peak
}

// installGatedModel installs the model "job-m" through an installer whose
// ledger verifies only once its gate opens.
func installGatedModel(t *testing.T) (*Installer, *gatedLedger, string) {
	t.Helper()
	src, srv := newFakeSource(t)
	e := newLedgerEnv(t)
	g := &gatedLedger{PackageLedger: e.open(t), gate: make(chan struct{})}
	in, err := New(Options{BinariesDir: e.bins, ModelsDir: e.models, Ledger: g})
	must(t, err)
	t.Cleanup(in.Close)
	t.Cleanup(g.open) // runs first: a failed test must not leave Close waiting
	a := []byte(strings.Repeat("a", 3000))
	src.set("job-m", a)
	installAll(t, in, modelCopy(t, srv, "job-m", "qwen3", tfile{"a.gguf", a}))
	return in, g, filepath.Join(e.models, "chat", "qwen3")
}

// phaseCount counts the reported jobs among ids in phase.
func phaseCount(in *Installer, phase string, ids ...string) int {
	n := 0
	for _, id := range ids {
		if r, ok := jobReport(in, id); ok && r.Phase == phase {
			n++
		}
	}
	return n
}

// TestVerifyConcurrencyCapped: at most two verifies read at once; the
// others report queued, a queued one that leaves the document is dropped
// at once, and the rest run when a slot frees and report their outcome.
func TestVerifyConcurrencyCapped(t *testing.T) {
	in, g, _ := installGatedModel(t)
	ids := []string{"ver-1", "ver-2", "ver-3", "ver-4"}
	all := make([]transfer.InstalledVerify, 0, len(ids))
	for _, id := range ids {
		all = append(all, transfer.InstalledVerify{JobID: id, InstallJobID: "job-m"})
	}
	in.Apply(verifyDoc(all...))
	waitFor(t, "two verifies reading, two queued", func() bool {
		active, _ := g.counts()
		return active == maxConcurrentVerifies && phaseCount(in, transfer.PhaseQueued, ids...) == 2 &&
			phaseCount(in, transfer.PhaseVerifying, ids...) == 2
	})
	var dropped string
	keep := make([]transfer.InstalledVerify, 0, len(all))
	for _, v := range all {
		if r, _ := jobReport(in, v.JobID); r.Phase == transfer.PhaseQueued && dropped == "" {
			dropped = v.JobID
			continue
		}
		keep = append(keep, v)
	}
	in.Apply(verifyDoc(keep...))
	if _, ok := jobReport(in, dropped); ok {
		t.Fatalf("the queued verify %s that left the document is still reported", dropped)
	}
	g.open()
	for _, v := range keep {
		waitPhase(t, in, v.JobID, transfer.PhaseDone)
	}
	if _, peak := g.counts(); peak != maxConcurrentVerifies {
		t.Fatalf("peak concurrent verifies = %d, want %d", peak, maxConcurrentVerifies)
	}
}

// TestDeleteWaitsForVerify: a delete of a package a verify still reads
// (the verify left the document, as the gateway cancels it when it creates
// the delete) starts only once that verify ended, then removes the
// package.
func TestDeleteWaitsForVerify(t *testing.T) {
	in, g, pkg := installGatedModel(t)
	in.Apply(verifyDoc(transfer.InstalledVerify{JobID: "ver-1", InstallJobID: "job-m"}))
	waitFor(t, "the verify reading", func() bool { active, _ := g.counts(); return active == 1 })
	in.Apply(transfer.Document{ETag: "d", Target: &transfer.TargetSection{
		Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "job-m"}},
	}})
	// The verify ignores its cancel while it hashes: the delete must not
	// run meanwhile.
	time.Sleep(150 * time.Millisecond)
	if r, _ := jobReport(in, "del-1"); r.Phase != transfer.PhaseQueued {
		t.Fatalf("delete while a verify reads = %+v, want queued", r)
	}
	if _, err := os.Stat(filepath.Join(pkg, "a.gguf")); err != nil {
		t.Fatalf("the delete removed the package while a verify read it: %v", err)
	}
	g.open()
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	if _, ok := g.PackageLedger.Committed("job-m"); ok {
		t.Fatal("the package is still recorded after the delete")
	}
}

// TestCancelledVerifyBlocksLaterDelete: a verify cancelled by one document
// (it left the document) still holds its file until its worker stopped; a
// delete of the same package adopted by a later document waits for that
// worker too, not only one the same document cancels.
func TestCancelledVerifyBlocksLaterDelete(t *testing.T) {
	in, g, pkg := installGatedModel(t)
	in.Apply(verifyDoc(transfer.InstalledVerify{JobID: "ver-1", InstallJobID: "job-m"}))
	waitFor(t, "the verify reading", func() bool { active, _ := g.counts(); return active == 1 })
	in.Apply(verifyDoc()) // cancelled: the worker still hashes
	in.Apply(transfer.Document{ETag: "d", Target: &transfer.TargetSection{
		Deletes: []transfer.InstalledDelete{{JobID: "del-1", InstallJobID: "job-m"}},
	}})
	time.Sleep(150 * time.Millisecond)
	if r, _ := jobReport(in, "del-1"); r.Phase != transfer.PhaseQueued {
		t.Fatalf("delete while a cancelled verify still reads = %+v, want queued", r)
	}
	if _, err := os.Stat(filepath.Join(pkg, "a.gguf")); err != nil {
		t.Fatalf("the delete removed the package while a cancelled verify read it: %v", err)
	}
	g.open()
	waitPhase(t, in, "del-1", transfer.PhaseDone)
	if _, ok := jobReport(in, "ver-1"); ok {
		t.Fatal("the cancelled verify is reported")
	}
}

// bigFile is a file larger than several verify reads.
var bigFile = []byte(strings.Repeat("0123456789abcdef", 3*verifyReadChunk/16))

// cancelOnFirstProgress returns a context and a progress func that counts
// the bytes reported and cancels the context on the first report of any.
func cancelOnFirstProgress() (context.Context, func(int64), *int64) {
	ctx, cancel := context.WithCancel(context.Background())
	var n int64
	return ctx, func(d int64) {
		n += d
		if d > 0 {
			cancel()
		}
	}, &n
}

// TestVerifyContentStopsInsideAFileOfTheTreeCheck: the second pass of a
// snapshot package's verify (the tree check) hashes a file that changed
// after the content walk read it; a cancel during that hash stops it within
// one read, so the file is not read to its end.
func TestVerifyContentStopsInsideAFileOfTheTreeCheck(t *testing.T) {
	e := newLedgerEnv(t)
	l := e.open(t)
	rec := writeScriptedPackage(t, e.bins, "j1")
	big := filepath.Join(rec.Path, "a-big.bin")
	must(t, os.WriteFile(big, bigFile, 0o644))
	installScripted(t, l, rec)
	ctx, cancel := context.WithCancel(context.Background())
	var read int64
	touched := false
	progress := func(n int64) {
		read += n
		if !touched && read >= int64(len(bigFile)) {
			// The content walk read the whole file; a new mtime makes the
			// tree check miss the hash it cached.
			touched = true
			at := time.Now().Add(time.Hour)
			must(t, os.Chtimes(big, at, at))
		}
	}
	var hashed []string
	l.beforeTreeHash = func(p string) {
		hashed = append(hashed, p)
		cancel()
	}
	if _, err := l.VerifyContent(ctx, "j1", progress); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyContent = %v, want cancelled", err)
	}
	if len(hashed) != 1 || hashed[0] != big {
		t.Fatalf("the tree check hashed %v, want only the changed file", hashed)
	}
	fi, err := os.Lstat(big)
	must(t, err)
	if _, ok := l.snapCache.lookup(big, fi); ok {
		t.Fatal("the cancelled tree check read the changed file to its end")
	}
}

// TestVerifyContentStopsInsideAFile: a cancel stops the hash of a large
// file within one read, for an archive package's file and a snapshot
// package's file alike, and progress counts the bytes as they are read
// rather than once per file.
func TestVerifyContentStopsInsideAFile(t *testing.T) {
	t.Run("archive", func(t *testing.T) {
		src, srv := newFakeSource(t)
		e := newLedgerEnv(t)
		led := e.open(t)
		in := dedupInstaller(t, e, led, false)
		src.set("job-m", bigFile)
		installAll(t, in, modelCopy(t, srv, "job-m", "qwen3", tfile{"a.gguf", bigFile}))
		ctx, progress, done := cancelOnFirstProgress()
		if _, err := led.VerifyContent(ctx, "job-m", progress); !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyContent = %v, want cancelled", err)
		}
		if *done == 0 || *done >= int64(len(bigFile)) {
			t.Fatalf("progress before the cancel took = %d bytes, want a part of %d", *done, len(bigFile))
		}
	})
	t.Run("snapshot", func(t *testing.T) {
		e := newLedgerEnv(t)
		l := e.open(t)
		rec := writeScriptedPackage(t, e.bins, "j1")
		// First in path order, so it is the first file hashed.
		must(t, os.WriteFile(filepath.Join(rec.Path, "a-big.bin"), bigFile, 0o644))
		installScripted(t, l, rec)
		ctx, progress, done := cancelOnFirstProgress()
		if _, err := l.VerifyContent(ctx, "j1", progress); !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyContent = %v, want cancelled", err)
		}
		if *done == 0 || *done >= int64(len(bigFile)) {
			t.Fatalf("progress before the cancel took = %d bytes, want a part of %d", *done, len(bigFile))
		}
	})
}
