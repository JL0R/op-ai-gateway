// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"errors"
	"maps"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// extractEnv is a storage server for extract tests; reopen starts a new one
// on the same directories (a restart).
type extractEnv struct {
	t        *testing.T
	s        *Server
	bin, mod string
}

func newExtractEnv(t *testing.T, fault func(string) error) *extractEnv {
	t.Helper()
	e := &extractEnv{t: t, bin: t.TempDir(), mod: t.TempDir()}
	e.open(fault)
	return e
}

func (e *extractEnv) open(fault func(string) error) {
	e.t.Helper()
	s, err := New(Options{
		BinariesDir: e.bin, ModelsDir: e.mod, ListenPort: 8700,
		freeSpace: func(string) (uint64, error) { return 1 << 50, nil }, volumeOf: func(string) string { return "vol" },
		hooks: testHooks{noStartupAdopt: true, extractFault: fault},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(s.Close)
	e.s = s
}

// reopen closes the server and starts a new one on the same directories.
func (e *extractEnv) reopen(fault func(string) error) {
	e.t.Helper()
	e.s.Close()
	e.open(fault)
}

// uploadModel installs a model package spk_<job> named name through the
// upload path.
func (e *extractEnv) uploadModel(job, name string, files map[string][]byte) {
	e.t.Helper()
	order := make([]string, 0, len(files))
	for rel := range files {
		order = append(order, rel)
	}
	u := modelSession(job, files, order, true)
	u.Package.Name = name
	e.upload(u, func(i int) []byte { return files[order[i]] }, len(order))
}

// uploadBinary installs a binary package spk_<job> (llama/<version>) through
// the upload path.
func (e *extractEnv) uploadBinary(job, version string, archive []byte) {
	e.t.Helper()
	u := binarySession(job, archive)
	u.Package.Version, u.Package.Files[0].RelPath = version, version+".zip"
	u.ExpectedSHA256 = map[string]string{version + ".zip": sha(archive)}
	e.upload(u, func(int) []byte { return archive }, 1)
}

func (e *extractEnv) upload(u transfer.UploadSession, data func(int) []byte, n int) {
	e.t.Helper()
	applyUploads(e.s, "up-"+u.JobID, u)
	for i := 0; i < n; i++ {
		if r := put(e.t, e.s, u.JobID, i, 0, data(i), testSecret); r.status != 200 {
			e.t.Fatalf("put %s/%d: %+v", u.JobID, i, r)
		}
	}
	waitPhase(e.t, e.s, u.JobID, transfer.PhaseDone)
}

func (e *extractEnv) extract(x transfer.Extract) transfer.JobReport {
	e.t.Helper()
	e.s.Apply(transfer.Document{ETag: "x-" + x.JobID, Storage: &transfer.StorageSection{Extracts: []transfer.Extract{x}}})
	return waitPhase(e.t, e.s, x.JobID, transfer.PhaseDone, transfer.PhaseFailed)
}

// verifies fails the test unless the package's manifest lists exactly its
// files on disk (size, mtime and SHA-256), and returns the manifest.
func (e *extractEnv) verifies(root *os.Root, dir, id string) catalogEntry {
	e.t.Helper()
	m, ok, err := readCatalogEntry(root, id)
	if err != nil || !ok {
		e.t.Fatalf("manifest %s: %v %v", id, ok, err)
	}
	_, rels, _ := m.fileRels()
	for i, f := range m.Files {
		p := filepath.Join(dir, filepath.FromSlash(rels[i]))
		fi, err := os.Stat(p)
		if err != nil {
			e.t.Fatalf("%s: %v", id, err)
		}
		if fi.Size() != f.Size || fi.ModTime().UnixNano() != f.MTimeNS || sha(readBytes(e.t, p)) != f.SHA256 {
			e.t.Fatalf("%s: %s does not match its manifest", id, rels[i])
		}
	}
	return m
}

// stagingClean fails the test when an extract staging holds anything but a
// kept outcome (outcome.json alone, until the gateway acknowledges it).
func (e *extractEnv) stagingClean(dir string) {
	e.t.Helper()
	e.checkStaging(dir, true)
}

// noExtractStaging fails the test when any extract staging is left.
func (e *extractEnv) noExtractStaging(dir string) {
	e.t.Helper()
	e.checkStaging(dir, false)
}

func (e *extractEnv) checkStaging(dir string, outcomeOK bool) {
	e.t.Helper()
	names, _ := os.ReadDir(filepath.Join(dir, stagingDirName))
	for _, n := range names {
		if len(n.Name()) <= len(extractStagingPrefix) || n.Name()[:len(extractStagingPrefix)] != extractStagingPrefix {
			continue
		}
		inside, _ := os.ReadDir(filepath.Join(dir, stagingDirName, n.Name()))
		if outcomeOK && len(inside) == 1 && inside[0].Name() == extractOutcomeName {
			continue
		}
		e.t.Fatalf("extract staging %s left behind", n.Name())
	}
}

var projBytes = []byte("the multimodal projector")

func modelExtractEnv(t *testing.T, fault func(string) error) *extractEnv {
	t.Helper()
	e := newExtractEnv(t, fault)
	e.uploadModel("m1", "qwen-bf16", map[string][]byte{"model-BF16.gguf": []byte("weights bf16"), "mmproj.gguf": projBytes})
	e.uploadModel("m2", "qwen-q8", map[string][]byte{"model-Q8.gguf": []byte("weights q8"), "mmproj.gguf": projBytes})
	return e
}

func modelExtract(job string) transfer.Extract {
	return transfer.Extract{
		JobID: job,
		Shared: transfer.PackageSpec{
			ID: "spk_proj", Kind: "model", Category: "chat", Name: "qwen-proj", Version: "1",
			Files: []transfer.FileSpec{{RelPath: "mmproj.gguf", Size: int64(len(projBytes)), SHA256: sha(projBytes)}}, Shared: true,
		},
		Packages: []string{"spk_m1", "spk_m2"},
		Files:    []string{sha(projBytes)},
	}
}

func TestExtractModelRelinksWithoutCopy(t *testing.T) {
	e := modelExtractEnv(t, nil)
	if !e.s.modBlobs.linksWork() {
		t.Skip("the test filesystem has no hard links")
	}
	before, err := os.Stat(filepath.Join(e.mod, "chat", "qwen-bf16", "mmproj.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	rep := e.extract(modelExtract("sjb_x1"))
	if rep.Phase != transfer.PhaseDone || rep.Result == nil || len(rep.Result.Packages) != 3 {
		t.Fatalf("report: %+v", rep)
	}
	after, err := os.Stat(filepath.Join(e.mod, "chat", "qwen-proj", "1", "mmproj.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the shared file is not the original's inode: the extract copied instead of linking")
	}
	for _, p := range []string{"qwen-bf16", "qwen-q8"} {
		if exists(filepath.Join(e.mod, "chat", p, "mmproj.gguf")) {
			t.Fatalf("%s still holds the extracted file", p)
		}
	}
	for _, id := range []string{"spk_m1", "spk_m2"} {
		if m := e.verifies(e.s.mod, e.mod, id); len(m.Files) != 1 {
			t.Fatalf("%s files = %+v, want only its weights", id, m.Files)
		}
	}
	e.verifies(e.s.mod, e.mod, "spk_proj")
	e.stagingClean(e.mod)

	// The same extract delivered again after a restart is done, unchanged.
	e.reopen(nil)
	again := e.extract(modelExtract("sjb_x1"))
	if again.Phase != transfer.PhaseDone || len(again.Result.Packages) != 3 {
		t.Fatalf("re-delivered extract: %+v", again)
	}
	if !os.SameFile(before, mustStat(t, filepath.Join(e.mod, "chat", "qwen-proj", "1", "mmproj.gguf"))) {
		t.Fatal("the re-delivered extract changed the shared file")
	}
}

func mustStat(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

func binaryExtractEnv(t *testing.T, fault func(string) error) (*extractEnv, [2][]byte) {
	t.Helper()
	e := newExtractEnv(t, fault)
	a := zipOf(t, map[string]string{"build/bin/llama-server": "build a", "build/bin/libcudart.so": "cuda runtime 12"})
	b := zipOf(t, map[string]string{"build/bin/llama-server": "build b", "build/bin/libcudart.so": "cuda runtime 12"})
	e.uploadBinary("b1", "b1", a)
	e.uploadBinary("b2", "b2", b)
	return e, [2][]byte{a, b}
}

func binaryExtract(job string) transfer.Extract {
	return transfer.Extract{
		JobID: job,
		Shared: transfer.PackageSpec{
			ID: "spk_cudart", Kind: "binary", Name: "cudart", Version: "12", Platform: pkgfmt.PlatformLinuxX8664, ArchiveFormat: "zip",
			Files: []transfer.FileSpec{{RelPath: "12/linux-x86_64/_.zip"}}, Shared: true,
		},
		Packages:    []string{"spk_b1", "spk_b2"},
		Files:       []string{sha([]byte("cuda runtime 12"))},
		LibraryDirs: []string{"build/bin"},
	}
}

func inspectPaths(t *testing.T, p string) map[string]pkgfmt.Entry {
	t.Helper()
	l, err := pkgfmt.Inspect(p, pkgfmt.FormatZip, pkgfmt.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]pkgfmt.Entry{}
	for _, en := range l.Entries {
		out[en.Path] = en
	}
	return out
}

func TestExtractBinaryRepacksArchives(t *testing.T) {
	e, _ := binaryExtractEnv(t, nil)
	rep := e.extract(binaryExtract("sjb_xb"))
	if rep.Phase != transfer.PhaseDone || rep.Result == nil || len(rep.Result.Packages) != 3 {
		t.Fatalf("report: %+v", rep)
	}
	for _, v := range []string{"b1", "b2"} {
		got := inspectPaths(t, filepath.Join(e.bin, "llama", v+".zip"))
		if _, ok := got["build/bin/libcudart.so"]; ok {
			t.Fatalf("%s still holds the extracted entry: %v", v, got)
		}
		if _, ok := got["build/bin/llama-server"]; !ok {
			t.Fatalf("%s lost an entry it keeps: %v", v, got)
		}
		m := e.verifies(e.s.bin, e.bin, "spk_"+v)
		entries, _ := archiveEntries(m)
		if len(entries) != len(got) {
			t.Fatalf("%s manifest entries %v do not describe the archive %v", v, entries, got)
		}
	}
	sharedArchive := filepath.Join(e.bin, "cudart", "12", "linux-x86_64", "_.zip")
	shared := inspectPaths(t, sharedArchive)
	if en, ok := shared["build/bin/libcudart.so"]; !ok || en.SHA256 != sha([]byte("cuda runtime 12")) {
		t.Fatalf("shared archive = %v, want build/bin/libcudart.so", shared)
	}
	// The shared archive carries a descriptor naming the library's
	// directory, so a dependant finds it on its library path; the
	// directories leading to it are all the rest.
	for p := range shared {
		if p != "build/bin/libcudart.so" && p != pkgfmt.DescriptorName && p != "build" && p != "build/bin" {
			t.Fatalf("shared archive holds %s: %v", p, shared)
		}
	}
	l, err := pkgfmt.Inspect(sharedArchive, pkgfmt.FormatZip, pkgfmt.DefaultLimits)
	if err != nil || l.Descriptor == nil || l.Descriptor.Platform != pkgfmt.PlatformLinuxX8664 || len(l.Descriptor.LibraryDirs) != 1 || l.Descriptor.LibraryDirs[0] != "build/bin" {
		t.Fatalf("shared descriptor = %+v, %v", l.Descriptor, err)
	}
	if m := e.verifies(e.s.bin, e.bin, "spk_cudart"); m.Descriptor == nil || m.Descriptor.LibraryDirs[0] != "build/bin" {
		t.Fatalf("shared manifest descriptor = %+v", m.Descriptor)
	}
	if d := rep.Result.Packages[0]; d.ID != "spk_cudart" || !bytes.Contains(d.Descriptor, []byte(`"library_dirs":["build/bin"]`)) {
		t.Fatalf("shared result = %+v, want its descriptor", d)
	}
	for _, pr := range rep.Result.Packages {
		m, _, _ := readCatalogEntry(e.s.bin, pr.ID)
		if len(pr.Files) != 1 || pr.Files[0].SHA256 != m.Files[0].SHA256 || string(pr.Entries) != string(m.Entries) {
			t.Fatalf("result %+v does not match the manifest %+v", pr, m)
		}
	}
	e.stagingClean(e.bin)
}

// TestExtractFailureLeavesPackagesIntact fails or crashes an extract during
// its commit, after the shared package and the first original were changed:
// the originals must still verify byte for byte and the shared package must
// be gone, at once (a failure) or after the restart's recovery (a crash).
// A re-delivered extract then completes.
func TestExtractFailureLeavesPackagesIntact(t *testing.T) {
	boom := errors.New("injected failure")
	for _, tc := range []struct {
		name  string
		err   error
		model bool
	}{
		{"binary failure", boom, false},
		{"binary crash", errExtractSimulatedCrash, false},
		{"model failure", boom, true},
		{"model crash", errExtractSimulatedCrash, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault := func(step string) error {
				if step == "original-0" {
					return tc.err
				}
				return nil
			}
			var e *extractEnv
			var x transfer.Extract
			var root func() *os.Root
			var dir string
			if tc.model {
				e, x = modelExtractEnv(t, fault), modelExtract("sjb_xf")
				root, dir = func() *os.Root { return e.s.mod }, e.mod
			} else {
				e, _ = binaryExtractEnv(t, fault)
				x, root, dir = binaryExtract("sjb_xf"), func() *os.Root { return e.s.bin }, e.bin
			}
			before := map[string]catalogEntry{}
			for _, id := range x.Packages {
				before[id] = e.verifies(root(), dir, id)
			}
			rep := e.extract(x)
			if rep.Phase != transfer.PhaseFailed {
				t.Fatalf("report: %+v", rep)
			}
			if errors.Is(tc.err, errExtractSimulatedCrash) {
				e.reopen(nil) // the restart recovers the interrupted extract
			} else if rep.ErrorCode != errExtractFailed {
				t.Fatalf("code = %q", rep.ErrorCode)
			}
			for _, id := range x.Packages {
				m := e.verifies(root(), dir, id)
				if !sameManifest(m, before[id]) {
					t.Fatalf("%s changed: %+v, was %+v", id, m.Files, before[id].Files)
				}
			}
			if _, ok, _ := readCatalogEntry(root(), x.Shared.ID); ok {
				t.Fatal("the shared package of the failed extract is still catalogued")
			}
			for _, p := range []string{filepath.Join(e.bin, "cudart", "12"), filepath.Join(e.mod, "chat", "qwen-proj")} {
				if exists(p) {
					t.Fatalf("%s left behind", p)
				}
			}
			e.stagingClean(dir)
			if !errors.Is(tc.err, errExtractSimulatedCrash) {
				e.reopen(nil)
			}
			if again := e.extract(x); again.Phase != transfer.PhaseDone {
				t.Fatalf("re-delivered extract: %+v", again)
			}
		})
	}
}

// TestExtractCrashAfterEveryManifestCompletes crashes an extract after its
// last original's manifest: the restart completes it (the extracted model
// files are released) and the re-delivered job reports done.
func TestExtractCrashAfterEveryManifestCompletes(t *testing.T) {
	e := modelExtractEnv(t, func(step string) error {
		if step == "original-1" {
			return errExtractSimulatedCrash
		}
		return nil
	})
	if rep := e.extract(modelExtract("sjb_xc")); rep.Phase != transfer.PhaseFailed {
		t.Fatalf("report: %+v", rep)
	}
	e.reopen(nil)
	for _, p := range []string{"qwen-bf16", "qwen-q8"} {
		if exists(filepath.Join(e.mod, "chat", p, "mmproj.gguf")) {
			t.Fatalf("%s still holds the extracted file after the recovery", p)
		}
	}
	// The completed extract is reported before any document arrives (the
	// job may have left it): the restart kept its outcome.
	if r, ok := reportOf(e.s, "sjb_xc"); !ok || r.Phase != transfer.PhaseDone || r.Result == nil || len(r.Result.Packages) != 3 {
		t.Fatalf("after the recovery: %+v %v, want the done outcome", r, ok)
	}
	if !exists(filepath.Join(e.mod, stagingDirName, extractStagingPrefix+"sjb_xc", extractOutcomeName)) {
		t.Fatal("the recovered extract's outcome is not kept on disk")
	}
	if !bytes.Equal(readBytes(t, filepath.Join(e.mod, "chat", "qwen-proj", "1", "mmproj.gguf")), projBytes) {
		t.Fatal("the shared file is not intact")
	}
	e.stagingClean(e.mod)
	if rep := e.extract(modelExtract("sjb_xc")); rep.Phase != transfer.PhaseDone || len(rep.Result.Packages) != 3 {
		t.Fatalf("re-delivered extract: %+v", rep)
	}
}

func TestExtractRefusesPackagesWithoutTheFiles(t *testing.T) {
	e := modelExtractEnv(t, nil)
	x := modelExtract("sjb_xm")
	x.Files = []string{sha([]byte("not in any package"))}
	x.Shared.Files[0].SHA256 = x.Files[0]
	if rep := e.extract(x); rep.Phase != transfer.PhaseFailed || rep.ErrorCode != errExtractFilesMissing {
		t.Fatalf("report: %+v", rep)
	}
	for _, id := range []string{"spk_m1", "spk_m2"} {
		if m := e.verifies(e.s.mod, e.mod, id); len(m.Files) != 2 {
			t.Fatalf("%s changed", id)
		}
	}
}

// reportOf is the server's current report of job id.
func reportOf(s *Server, id string) (transfer.JobReport, bool) {
	for _, r := range s.Report().Jobs {
		if r.JobID == id {
			return r, true
		}
	}
	return transfer.JobReport{}, false
}

// TestExtractOutcomeKeptUntilAcknowledged: a done extract keeps reporting its
// outcome after its job left the document (the gateway may have failed the
// job in the meantime and needs the result to settle its catalog), also
// across a restart, until the document acknowledges it.
func TestExtractOutcomeKeptUntilAcknowledged(t *testing.T) {
	e := modelExtractEnv(t, nil)
	if rep := e.extract(modelExtract("sjb_xk")); rep.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", rep)
	}
	empty := transfer.Document{ETag: "empty", Storage: &transfer.StorageSection{}}
	e.s.Apply(empty)
	if r, ok := reportOf(e.s, "sjb_xk"); !ok || r.Phase != transfer.PhaseDone || r.Result == nil || len(r.Result.Packages) != 3 {
		t.Fatalf("after the job left the document: %+v %v, want the done outcome", r, ok)
	}
	e.reopen(nil)
	e.s.Apply(empty)
	if r, ok := reportOf(e.s, "sjb_xk"); !ok || r.Phase != transfer.PhaseDone || len(r.Result.Packages) != 3 {
		t.Fatalf("after a restart: %+v %v, want the done outcome", r, ok)
	}
	e.s.Apply(transfer.Document{ETag: "ack", Storage: &transfer.StorageSection{ExtractAcks: []string{"sjb_xk"}}})
	if r, ok := reportOf(e.s, "sjb_xk"); ok {
		t.Fatalf("an acknowledged outcome is still reported: %+v", r)
	}
	e.noExtractStaging(e.mod)
	e.reopen(nil)
	e.s.Apply(empty)
	if _, ok := reportOf(e.s, "sjb_xk"); ok {
		t.Fatal("an acknowledged outcome came back after a restart")
	}
}

// TestExtractUndoFailureNamesTheRecovery: an extract whose undo fails once
// is undone by a second attempt at once; one whose undo keeps failing says
// the undo runs at the next start, and the restart does it.
func TestExtractUndoFailureNamesTheRecovery(t *testing.T) {
	boom := errors.New("injected failure")
	for _, tc := range []struct {
		name     string
		failures int
	}{{"retried", 1}, {"next start", 100}} {
		t.Run(tc.name, func(t *testing.T) {
			e := modelExtractEnv(t, func(step string) error {
				if step == "original-0" {
					return boom
				}
				return nil
			})
			undoFails := tc.failures
			e.s.opts.hooks.extractUndoFault = func() error {
				if undoFails > 0 {
					undoFails--
					return boom
				}
				return nil
			}
			before := map[string]catalogEntry{}
			for _, id := range []string{"spk_m1", "spk_m2"} {
				before[id] = e.verifies(e.s.mod, e.mod, id)
			}
			rep := e.extract(modelExtract("sjb_xu"))
			if rep.Phase != transfer.PhaseFailed || rep.ErrorCode != errExtractFailed {
				t.Fatalf("report: %+v", rep)
			}
			pending := tc.failures > 1
			if mentions := bytes.Contains([]byte(rep.ErrorMessage), []byte("completes or undoes it at its next start")); mentions != pending {
				t.Fatalf("message %q: pending undo %v", rep.ErrorMessage, pending)
			}
			if !pending && !bytes.Contains([]byte(rep.ErrorMessage), []byte("unchanged")) {
				t.Fatalf("message %q, want the packages unchanged", rep.ErrorMessage)
			}
			if pending {
				e.reopen(nil)
			}
			for id, b := range before {
				if m := e.verifies(e.s.mod, e.mod, id); !sameManifest(m, b) {
					t.Fatalf("%s changed", id)
				}
			}
			e.stagingClean(e.mod)
		})
	}
}

// libExtractEnv installs two binaries (spk_b1, spk_b2) whose archives hold a
// build of their own and the given common entries (path to content).
func libExtractEnv(t *testing.T, common map[string]string) *extractEnv {
	t.Helper()
	e := newExtractEnv(t, nil)
	for _, v := range []string{"b1", "b2"} {
		entries := map[string]string{"build/bin/llama-server": "build " + v}
		maps.Copy(entries, common)
		e.uploadBinary(v, v, zipOf(t, entries))
	}
	return e
}

// TestExtractLibraryDirsCoverEveryEntryOfAContent: a content held at two
// paths, and two empty files sharing one digest, put every directory that
// holds one of them into the shared descriptor, as the gateway plans it.
func TestExtractLibraryDirsCoverEveryEntryOfAContent(t *testing.T) {
	e := libExtractEnv(t, map[string]string{
		"build/bin/libcudart.so": "cuda runtime 12", "lib/libcudart.so": "cuda runtime 12", "a/empty": "", "b/empty": "",
	})
	x := binaryExtract("sjb_xd")
	x.Files = []string{sha([]byte("cuda runtime 12")), sha(nil)}
	x.LibraryDirs = []string{"a", "b", "build/bin", "lib"}
	if rep := e.extract(x); rep.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", rep)
	}
	l, err := pkgfmt.Inspect(filepath.Join(e.bin, "cudart", "12", "linux-x86_64", "_.zip"), pkgfmt.FormatZip, pkgfmt.DefaultLimits)
	if err != nil || l.Descriptor == nil || !slices.Equal(l.Descriptor.LibraryDirs, x.LibraryDirs) {
		t.Fatalf("shared descriptor = %+v, %v, want library_dirs %v", l.Descriptor, err, x.LibraryDirs)
	}
}

// TestExtractRefusesLibraryDirsOtherThanPlanned: when the directories of the
// extracted files differ from the gateway's planned library directories, the
// extract fails before its commit and changes nothing (the gateway could
// not accept the descriptor it would write).
func TestExtractRefusesLibraryDirsOtherThanPlanned(t *testing.T) {
	for name, dirs := range map[string][]string{"other": {"lib"}, "none": nil, "more": {"build/bin", "lib"}} {
		t.Run(name, func(t *testing.T) {
			e, _ := binaryExtractEnv(t, nil)
			before := map[string]catalogEntry{}
			for _, id := range []string{"spk_b1", "spk_b2"} {
				before[id] = e.verifies(e.s.bin, e.bin, id)
			}
			x := binaryExtract("sjb_xp")
			x.LibraryDirs = dirs
			rep := e.extract(x)
			if rep.Phase != transfer.PhaseFailed || rep.ErrorCode != errExtractFailed || !bytes.Contains([]byte(rep.ErrorMessage), []byte("planned")) {
				t.Fatalf("report: %+v", rep)
			}
			for id, b := range before {
				if m := e.verifies(e.s.bin, e.bin, id); !sameManifest(m, b) {
					t.Fatalf("%s changed", id)
				}
			}
			if _, ok, _ := readCatalogEntry(e.s.bin, "spk_cudart"); ok {
				t.Fatal("the shared package was created")
			}
			e.noExtractStaging(e.bin)
		})
	}
}

// TestExtractNamesWhyNoDescriptorFits: a directory name a descriptor cannot
// list fails the extract with that reason, not as too many directories.
func TestExtractNamesWhyNoDescriptorFits(t *testing.T) {
	e := libExtractEnv(t, map[string]string{"lib+cuda/libcudart.so": "cuda runtime 12"})
	x := binaryExtract("sjb_xn")
	x.LibraryDirs = []string{"lib+cuda"}
	rep := e.extract(x)
	if rep.Phase != transfer.PhaseFailed || !bytes.Contains([]byte(rep.ErrorMessage), []byte("not a valid relative path")) ||
		bytes.Contains([]byte(rep.ErrorMessage), []byte("more directories")) {
		t.Fatalf("report: %+v, want the real reason", rep)
	}
}

// TestExtractRunningOutsideTheDocumentIsReported: an extract still running
// after its job left the document is reported as installing, so the
// gateway knows a result may still come; its outcome follows.
func TestExtractRunningOutsideTheDocumentIsReported(t *testing.T) {
	release := make(chan struct{})
	reached := make(chan struct{}, 1)
	e, _ := binaryExtractEnv(t, func(step string) error {
		if step == "shared" {
			reached <- struct{}{}
			<-release
		}
		return nil
	})
	x := binaryExtract("sjb_xr")
	e.s.Apply(transfer.Document{ETag: "x", Storage: &transfer.StorageSection{Extracts: []transfer.Extract{x}}})
	<-reached
	e.s.Apply(transfer.Document{ETag: "empty", Storage: &transfer.StorageSection{}})
	r, ok := reportOf(e.s, x.JobID)
	close(release)
	if !ok || r.Phase != transfer.PhaseInstalling {
		t.Fatalf("running outside the document: %+v %v, want installing", r, ok)
	}
	if rep := waitPhase(t, e.s, x.JobID, transfer.PhaseDone, transfer.PhaseFailed); rep.Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", rep)
	}
}

// replaceKeepingStat replaces the file at p with data (same size expected)
// as a new inode, keeping its mode and mtime: damage nothing on the
// storage side notices (drift checks presence and size only).
func replaceKeepingStat(t *testing.T, p string, data []byte) {
	t.Helper()
	fi := mustStat(t, p)
	tmp := p + ".replace"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, fi.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// flipped is data with its middle byte changed.
func flipped(data []byte) []byte {
	out := slices.Clone(data)
	out[len(out)/2] ^= 0xff
	return out
}

// TestExtractIntoExistingSharedVerifiesItsFiles: an extract into a shared
// package that already exists releases the originals' copies only once the
// shared package's own copy of every extracted file hashes to its SHA-256;
// a damaged one (a separate inode of the same size) fails the extract with
// nothing changed, and the originals keep the only good copy.
func TestExtractIntoExistingSharedVerifiesItsFiles(t *testing.T) {
	t.Run("model", func(t *testing.T) {
		e := modelExtractEnv(t, nil)
		if rep := e.extract(modelExtract("sjb_x1")); rep.Phase != transfer.PhaseDone {
			t.Fatalf("first extract: %+v", rep)
		}
		e.uploadModel("m3", "qwen-q4", map[string][]byte{"model-Q4.gguf": []byte("weights q4"), "mmproj.gguf": projBytes})
		shared := filepath.Join(e.mod, "chat", "qwen-proj", "1", "mmproj.gguf")
		replaceKeepingStat(t, shared, flipped(projBytes))
		x := modelExtract("sjb_x2")
		x.Packages, x.Existing = []string{"spk_m3"}, true
		if rep := e.extract(x); rep.Phase != transfer.PhaseFailed || rep.ErrorCode != errExtractFailed {
			t.Fatalf("extract into a damaged shared package: %+v", rep)
		}
		if m := e.verifies(e.s.mod, e.mod, "spk_m3"); len(m.Files) != 2 {
			t.Fatalf("spk_m3 changed: %+v", m.Files)
		}
		e.stagingClean(e.mod)

		replaceKeepingStat(t, shared, projBytes)
		x.JobID = "sjb_x3"
		if rep := e.extract(x); rep.Phase != transfer.PhaseDone {
			t.Fatalf("extract into the intact shared package: %+v", rep)
		}
		if m := e.verifies(e.s.mod, e.mod, "spk_m3"); len(m.Files) != 1 {
			t.Fatalf("spk_m3 files = %+v, want only its weights", m.Files)
		}
	})
	t.Run("binary", func(t *testing.T) {
		e, _ := binaryExtractEnv(t, nil)
		if rep := e.extract(binaryExtract("sjb_xb")); rep.Phase != transfer.PhaseDone {
			t.Fatalf("first extract: %+v", rep)
		}
		c := zipOf(t, map[string]string{"build/bin/llama-server": "build c", "build/bin/libcudart.so": "cuda runtime 12"})
		e.uploadBinary("b3", "b3", c)
		shared := filepath.Join(e.bin, "cudart", "12", "linux-x86_64", "_.zip")
		good := readBytes(t, shared)
		replaceKeepingStat(t, shared, flipped(good))
		x := binaryExtract("sjb_xb2")
		x.Packages, x.Existing = []string{"spk_b3"}, true
		if rep := e.extract(x); rep.Phase != transfer.PhaseFailed || rep.ErrorCode != errExtractFailed {
			t.Fatalf("extract into a damaged shared archive: %+v", rep)
		}
		if got := inspectPaths(t, filepath.Join(e.bin, "llama", "b3.zip")); len(got) == 0 {
			t.Fatal("b3's archive is unreadable")
		} else if _, ok := got["build/bin/libcudart.so"]; !ok {
			t.Fatalf("b3 lost the entry: %v", got)
		}
		e.verifies(e.s.bin, e.bin, "spk_b3")
		e.stagingClean(e.bin)

		replaceKeepingStat(t, shared, good)
		x.JobID = "sjb_xb3"
		if rep := e.extract(x); rep.Phase != transfer.PhaseDone {
			t.Fatalf("extract into the intact shared archive: %+v", rep)
		}
		if _, ok := inspectPaths(t, filepath.Join(e.bin, "llama", "b3.zip"))["build/bin/libcudart.so"]; ok {
			t.Fatal("b3 still holds the extracted entry")
		}
	})
}

// A binary extract whose repacked archive is already stored hashes that blob
// before its commit takes the install lock, and links it.
func TestExtractDedupHashRunsOutsideTheInstallLock(t *testing.T) {
	first, _ := binaryExtractEnv(t, nil)
	if rep := first.extract(binaryExtract("sjb_x1")); rep.Phase != transfer.PhaseDone {
		t.Fatalf("first extract: %+v", rep)
	}
	repacked, err := os.ReadFile(filepath.Join(first.bin, "llama", "b1.zip"))
	if err != nil {
		t.Fatal(err)
	}

	e, _ := binaryExtractEnv(t, nil)
	e.uploadBinary("b3", "b3", repacked)
	var hashes, lockFree atomic.Int32
	e.s.binBlobs.beforeHash = func() {
		hashes.Add(1)
		got := make(chan struct{})
		go e.s.installLocked(func() { close(got) })
		select {
		case <-got:
			lockFree.Add(1)
		case <-time.After(5 * time.Second):
		}
	}
	if rep := e.extract(binaryExtract("sjb_x2")); rep.Phase != transfer.PhaseDone {
		t.Fatalf("extract: %+v", rep)
	}
	if hashes.Load() != 1 || lockFree.Load() != 1 {
		t.Fatalf("hashes %d, with the install lock free %d; want 1 hash without the lock", hashes.Load(), lockFree.Load())
	}
	a := mustStat(t, filepath.Join(e.bin, "llama", "b1.zip"))
	b := mustStat(t, filepath.Join(e.bin, "llama", "b3.zip"))
	if !os.SameFile(a, b) {
		t.Fatal("the repacked archive does not link the stored blob")
	}
}

// Two originals whose repacked archives are byte-identical: the second links
// the blob the first one created in the same commit without hashing it
// under the install lock.
func TestExtractSameBytesTwiceHashesNoBlobUnderTheLock(t *testing.T) {
	e := newExtractEnv(t, nil)
	a := zipOf(t, map[string]string{"build/bin/llama-server": "build a", "build/bin/libcudart.so": "cuda runtime 12"})
	e.uploadBinary("b1", "b1", a)
	e.uploadBinary("b2", "b2", a)
	p := probeBlobHashes(e.s, e.s.binBlobs)
	if rep := e.extract(binaryExtract("sjb_x1")); rep.Phase != transfer.PhaseDone {
		t.Fatalf("extract: %+v", rep)
	}
	if p.underLock() != 0 {
		t.Fatalf("hashes %d, %d under the install lock; want none under the lock", p.hashes.Load(), p.underLock())
	}
	if !e.s.binBlobs.linksWork() {
		return
	}
	if !os.SameFile(mustStat(t, filepath.Join(e.bin, "llama", "b1.zip")), mustStat(t, filepath.Join(e.bin, "llama", "b2.zip"))) {
		t.Fatal("the two repacked archives do not link one blob")
	}
}

// dedupExtractEnv is binaryExtractEnv plus spk_b3, whose archive holds the
// bytes b1's archive gets from the extract, so the extract's commit links
// an existing blob (a dedup hit).
func dedupExtractEnv(t *testing.T) *extractEnv {
	t.Helper()
	first, _ := binaryExtractEnv(t, nil)
	if rep := first.extract(binaryExtract("sjb_x0")); rep.Phase != transfer.PhaseDone {
		t.Fatalf("first extract: %+v", rep)
	}
	repacked := readBytes(t, filepath.Join(first.bin, "llama", "b1.zip"))
	e, _ := binaryExtractEnv(t, nil)
	e.uploadBinary("b3", "b3", repacked)
	return e
}

// An extract stopped by a shutdown, while it prepares or during its commit,
// reports no failure: a stopped preparation removes its staging at once, a
// stopped commit keeps its intent for the restart, which completes or undoes
// it, and the extract runs again.
func TestExtractStoppedByShutdownRunsAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		commit bool
		setup  func(t *testing.T) (*extractEnv, transfer.Extract)
	}{
		{"binary, while it prepares", false, func(t *testing.T) (*extractEnv, transfer.Extract) {
			e := dedupExtractEnv(t)
			e.s.binBlobs.beforeHash = e.s.cancel
			return e, binaryExtract("sjb_x1")
		}},
		{"binary, during the commit", true, func(t *testing.T) (*extractEnv, transfer.Extract) {
			e := dedupExtractEnv(t)
			repacked := readBytes(t, filepath.Join(e.bin, "llama", "b3.zip"))
			blob := filepath.Join(e.bin, filepath.FromSlash(blobRel(sha(repacked))))
			calls := 0
			e.s.binBlobs.beforeHash = func() {
				calls++
				if calls == 1 {
					// Same bytes, another file: the commit hashes it again.
					_ = os.Remove(blob)
					_ = os.WriteFile(blob, repacked, 0o444)
					return
				}
				e.s.cancel()
			}
			return e, binaryExtract("sjb_x1")
		}},
		{"model, while it prepares", false, func(t *testing.T) (*extractEnv, transfer.Extract) {
			e := modelExtractEnv(t, nil)
			e.s.opts.hooks.beforeExtractHash = func(string) { e.s.cancel() }
			return e, modelExtract("sjb_x1")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, x := c.setup(t)
			e.s.Apply(transfer.Document{ETag: "x-" + x.JobID, Storage: &transfer.StorageSection{Extracts: []transfer.Extract{x}}})
			waitFor(t, func() bool { return e.s.ctx.Err() != nil })
			e.s.Close()
			if j, _ := jobReport(e.s, x.JobID); j.Phase == transfer.PhaseFailed {
				t.Fatalf("the shutdown failed the extract: %+v", j)
			}
			dir := e.bin
			if x.Shared.Kind == pkgfmt.KindModel {
				dir = e.mod
			}
			staging := filepath.Join(dir, stagingDirName, extractStagingPrefix+x.JobID)
			if hasIntent := exists(filepath.Join(staging, extractIntentName)); hasIntent != c.commit {
				t.Fatalf("intent after the stop = %v, want %v", hasIntent, c.commit)
			}
			if !c.commit && exists(staging) {
				t.Fatal("a stopped preparation left its staging")
			}
			e.reopen(nil)
			if rep := e.extract(x); rep.Phase != transfer.PhaseDone {
				t.Fatalf("after the restart: %+v", rep)
			}
			root := e.s.bin
			if x.Shared.Kind == pkgfmt.KindModel {
				root = e.s.mod
			}
			for _, id := range append([]string{x.Shared.ID}, x.Packages...) {
				e.verifies(root, dir, id)
			}
			e.stagingClean(dir)
		})
	}
}
