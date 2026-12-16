// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"testing"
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

func (e *extractEnv) stagingClean(dir string) {
	e.t.Helper()
	names, _ := os.ReadDir(filepath.Join(dir, stagingDirName))
	for _, n := range names {
		if len(n.Name()) > len(extractStagingPrefix) && n.Name()[:len(extractStagingPrefix)] == extractStagingPrefix {
			e.t.Fatalf("extract staging %s left behind", n.Name())
		}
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
	a := zipOf(t, map[string]string{"bin/llama-server": "build a", "lib/cudart.so": "cuda runtime 12"})
	b := zipOf(t, map[string]string{"bin/llama-server": "build b", "lib/cudart.so": "cuda runtime 12"})
	e.uploadBinary("b1", "b1", a)
	e.uploadBinary("b2", "b2", b)
	return e, [2][]byte{a, b}
}

func binaryExtract(job string) transfer.Extract {
	return transfer.Extract{
		JobID: job,
		Shared: transfer.PackageSpec{
			ID: "spk_cudart", Kind: "binary", Name: "cudart", Version: "12", ArchiveFormat: "zip",
			Files: []transfer.FileSpec{{RelPath: "12.zip"}}, Shared: true,
		},
		Packages: []string{"spk_b1", "spk_b2"},
		Files:    []string{sha([]byte("cuda runtime 12"))},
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
		if _, ok := got["lib/cudart.so"]; ok {
			t.Fatalf("%s still holds the extracted entry: %v", v, got)
		}
		if _, ok := got["bin/llama-server"]; !ok {
			t.Fatalf("%s lost an entry it keeps: %v", v, got)
		}
		m := e.verifies(e.s.bin, e.bin, "spk_"+v)
		entries, _ := archiveEntries(m)
		if len(entries) != len(got) {
			t.Fatalf("%s manifest entries %v do not describe the archive %v", v, entries, got)
		}
	}
	shared := inspectPaths(t, filepath.Join(e.bin, "cudart", "12.zip"))
	if en, ok := shared["lib/cudart.so"]; !ok || en.SHA256 != sha([]byte("cuda runtime 12")) || len(shared) != 1 {
		t.Fatalf("shared archive = %v, want lib/cudart.so alone", shared)
	}
	e.verifies(e.s.bin, e.bin, "spk_cudart")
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
			for _, p := range []string{filepath.Join(e.bin, "cudart", "12.zip"), filepath.Join(e.mod, "chat", "qwen-proj")} {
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
