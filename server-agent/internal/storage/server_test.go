// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"context"
	"errors"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	bin, mod := t.TempDir(), t.TempDir()
	s, err := New(Options{BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2, MaxTransferMbps: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, bin, mod
}

func write(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

func addModel(t *testing.T, s *Server, mod, id, name string, files map[string]int) {
	t.Helper()
	e := catalogEntry{ID: id, Kind: "model", Category: "chat", Name: name}
	for rel, n := range files {
		write(t, filepath.Join(mod, "chat", name, filepath.FromSlash(rel)), n)
		e.Files = append(e.Files, catalogFile{RelPath: rel, Size: int64(n)})
	}
	if err := writeCatalogEntry(s.mod, e); err != nil {
		t.Fatal(err)
	}
}

func TestInventoryReportsMissingAndTruncated(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a.gguf": 10})
	addModel(t, s, mod, "m2", "two", map[string]int{"b.gguf": 10})
	s.rescan()
	p, delivered := s.PendingInventory()
	if p == nil || len(*p) != 2 {
		t.Fatalf("first pending: %v", p)
	}
	delivered()
	if p, _ := s.PendingInventory(); p != nil {
		t.Fatal("pending after delivery without change")
	}
	if err := os.Remove(filepath.Join(mod, "chat", "one", "a.gguf")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(mod, "chat", "two", "b.gguf"), 4)
	s.rescan()
	p, delivered = s.PendingInventory()
	if p == nil {
		t.Fatal("change not reported")
	}
	got := map[string]int64{}
	for _, pk := range *p {
		got[pk.PackageID] = pk.Files[0].Size
	}
	if got["m1"] != -1 || got["m2"] != 4 {
		t.Fatalf("sizes: %v", got)
	}
	delivered()
	s.ResendInventory()
	if p, _ := s.PendingInventory(); p == nil {
		t.Fatal("resend did not re-arm")
	}
}

// applyDelete applies a document holding one delete and waits for its
// outcome (deletes run in the background).
func applyDelete(t *testing.T, s *Server, job, pkg string) {
	t.Helper()
	s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Deletes: []transfer.PackageDelete{{JobID: job, PackageID: pkg}}}})
	waitPhase(t, s, job, transfer.PhaseDone, transfer.PhaseFailed)
}

func TestDeleteRemovesOnlyManifestFiles(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a.gguf": 5, "sub/b.bin": 5})
	foreign := filepath.Join(mod, "chat", "one", "keep.txt")
	write(t, foreign, 1)
	applyDelete(t, s, "job-1", "m1")
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign file removed: %v", err)
	}
	for _, p := range []string{"a.gguf", "sub"} {
		if _, err := os.Lstat(filepath.Join(mod, "chat", "one", p)); err == nil {
			t.Errorf("%s survived", p)
		}
	}
	if _, err := os.Stat(filepath.Join(mod, catalogDirName, "m1.json")); err == nil {
		t.Fatal("manifest survived")
	}
	r := s.Report()
	if len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", r)
	}
}

func TestDeleteRemovesEmptyDirsUpToBoundary(t *testing.T) {
	s, _, mod := newTestServer(t)
	addModel(t, s, mod, "m1", "one", map[string]int{"a/b/c.bin": 5})
	write(t, filepath.Join(mod, "chat", "other", "x"), 1)
	applyDelete(t, s, "job-1", "m1")
	if _, err := os.Lstat(filepath.Join(mod, "chat", "one")); err == nil {
		t.Fatal("package dir survived")
	}
	if _, err := os.Stat(filepath.Join(mod, "chat")); err != nil {
		t.Fatal("category dir above the boundary was removed")
	}
	if _, err := os.Stat(filepath.Join(mod, catalogDirName, "m1.json")); err == nil {
		t.Fatal("manifest survived")
	}
}

func TestDeleteBinaryPackage(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, "llama.cpp", "b1.zip"), 3)
	write(t, filepath.Join(bin, "llama.cpp", "b2.zip"), 3)
	if err := writeCatalogEntry(s.bin, catalogEntry{ID: "b1", Kind: "binary", Name: "llama.cpp", Version: "b1", ArchiveFormat: "zip", Files: []catalogFile{{RelPath: "b1.zip"}}}); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "b1")
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b1.zip")); err == nil {
		t.Fatal("b1 survived")
	}
	if _, err := os.Stat(filepath.Join(bin, "llama.cpp", "b2.zip")); err != nil {
		t.Fatal("sibling version removed")
	}
}

func TestDeleteUnknownPackageIsDone(t *testing.T) {
	s, _, _ := newTestServer(t)
	applyDelete(t, s, "job-1", "ghost")
	r := s.Report()
	if len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseDone {
		t.Fatalf("report: %+v", r)
	}
	// An invalid id fails rather than touching a path.
	applyDelete(t, s, "job-2", "../x")
	found := false
	for _, j := range s.Report().Jobs {
		if j.JobID == "job-2" {
			found = true
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != "storage.delete_failed" {
				t.Fatalf("invalid id: %+v", j)
			}
		}
	}
	if !found {
		t.Fatal("job-2 missing from the report")
	}
	// A job leaving the document leaves the report.
	s.Apply(transfer.Document{ETag: "e2", Storage: &transfer.StorageSection{}})
	if len(s.Report().Jobs) != 0 {
		t.Fatal("outcome kept after job left document")
	}
}

func TestDeleteRefusesTamperedManifest(t *testing.T) {
	s, _, mod := newTestServer(t)
	victim := filepath.Join(filepath.Dir(mod), "victim.txt")
	write(t, victim, 1)
	e := catalogEntry{ID: "evil", Kind: "model", Category: "chat", Name: "x", Files: []catalogFile{{RelPath: "../../../victim"}}}
	if err := writeCatalogEntry(s.mod, e); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "evil")
	if r := s.Report(); len(r.Jobs) != 1 || r.Jobs[0].Phase != transfer.PhaseFailed {
		t.Fatalf("tampered manifest not refused: %+v", r)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("file outside the package removed")
	}
}

func TestStorageStartupRemovesOnlyOrphanStaging(t *testing.T) {
	s, _, mod := newTestServer(t)
	write(t, filepath.Join(mod, stagingDirName, "job-keep", "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, "job-orphan", "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, "NotAJobID", "f"), 1)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(mod, stagingDirName, "job-link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	write(t, filepath.Join(outside, "precious"), 1)
	doc := transfer.Document{ETag: "e", Storage: &transfer.StorageSection{Uploads: []transfer.UploadSession{{JobID: "job-keep"}}}}
	s.Apply(doc)
	st := func(n string) bool { _, err := os.Lstat(filepath.Join(mod, stagingDirName, n)); return err == nil }
	if !st("job-keep") || st("job-orphan") || !st("NotAJobID") || !st("job-link") {
		t.Fatalf("keep=%v orphan=%v notjob=%v link=%v", st("job-keep"), st("job-orphan"), st("NotAJobID"), st("job-link"))
	}
	if _, err := os.Stat(filepath.Join(outside, "precious")); err != nil {
		t.Fatal("symlink target touched")
	}
	// A later orphan is not swept by Apply 2 sweeping, but a job leaving is.
	write(t, filepath.Join(mod, stagingDirName, "job-late", "f"), 1)
	s.Apply(doc)
	if !st("job-late") {
		t.Fatal("non-first Apply swept an unrelated directory")
	}
	s.Apply(transfer.Document{ETag: "e2", Storage: &transfer.StorageSection{}})
	if st("job-keep") {
		t.Fatal("staging of a job that left the document survived")
	}
}

func TestDeleteRefusesBinaryManifestNotPinnedToItsArchive(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, "llama", "b1.zip"), 1)
	write(t, filepath.Join(bin, "llama", "b2.zip"), 1)
	// Each manifest is deleted on its own and asserted right away, so the
	// outcome never depends on map iteration order.
	for _, c := range []struct {
		id    string
		files []catalogFile
	}{
		{"spk_extra", []catalogFile{{RelPath: "b1.zip"}, {RelPath: "b2.zip"}}},
		{"spk_other", []catalogFile{{RelPath: "b2.zip"}}},
		{"spk_sub", []catalogFile{{RelPath: "sub/b1.zip"}}},
	} {
		e := catalogEntry{ID: c.id, Kind: "binary", Name: "llama", Version: "b1", ArchiveFormat: "zip", Files: c.files}
		if err := writeCatalogEntry(s.bin, e); err != nil {
			t.Fatal(err)
		}
		applyDelete(t, s, "sjb_"+c.id, c.id)
		r := s.Report()
		if len(r.Jobs) != 1 || r.Jobs[0].JobID != "sjb_"+c.id || r.Jobs[0].Phase != transfer.PhaseFailed {
			t.Errorf("%s: %+v", c.id, r.Jobs)
		}
		for _, f := range []string{"b1.zip", "b2.zip"} {
			if _, err := os.Stat(filepath.Join(bin, "llama", f)); err != nil {
				t.Fatalf("%s: %s removed", c.id, f)
			}
		}
	}
}

func TestGatewayIDsAreValid(t *testing.T) {
	for _, id := range []string{"spk_0123456789abcdef0123456789abcdef", "sjb_0123456789abcdef0123456789abcdef", "job-1", "a"} {
		if !ValidID(id) {
			t.Errorf("%q refused", id)
		}
	}
	long := make([]byte, 65)
	for i := range long {
		long[i] = 'a'
	}
	for _, id := range []string{"../x", "A", ".x", "", "_x", "-x", "a/b", "a b", string(long)} {
		if ValidID(id) {
			t.Errorf("%q accepted", id)
		}
	}
}

func TestSjbStagingSweptAndSpkManifestWritten(t *testing.T) {
	s, _, mod := newTestServer(t)
	orphan := "sjb_0123456789abcdef0123456789abcdef"
	write(t, filepath.Join(mod, stagingDirName, orphan, "f"), 1)
	s.Apply(transfer.Document{ETag: "e", Storage: &transfer.StorageSection{}})
	if _, err := os.Lstat(filepath.Join(mod, stagingDirName, orphan)); err == nil {
		t.Fatal("sjb_ staging not swept")
	}
	id := "spk_0123456789abcdef0123456789abcdef"
	if err := writeCatalogEntry(s.mod, catalogEntry{ID: id, Kind: "model", Category: "chat", Name: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := readCatalogEntry(s.mod, id); err != nil || !ok {
		t.Fatalf("spk_ manifest: %v %v", ok, err)
	}
}

func TestStorageServerThroughDriverSweepsFromCache(t *testing.T) {
	s, _, mod := newTestServer(t)
	keep, orphan := "sjb_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sjb_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	write(t, filepath.Join(mod, stagingDirName, keep, "f"), 1)
	write(t, filepath.Join(mod, stagingDirName, orphan, "f"), 1)
	cache := filepath.Join(t.TempDir(), "transfers.json")
	doc := `{"etag":"e1","storage":{"uploads":[{"job_id":"` + keep + `","secret_sha256":"x","package":{}}],"hf_lists":[],"hf_imports":[],"deletes":[]}}`
	if err := os.WriteFile(cache, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	// The gateway is unreachable: only the cached document exists.
	src := transfer.NewGatewaySource("http://127.0.0.1:1", "tok", nil, cache, nil)
	d := transfer.NewDriver(src, func(context.Context) bool { return true }, s)
	d.Sync(context.Background(), nil)
	if !d.Applied() {
		t.Fatal("cached document not applied")
	}
	st := func(n string) bool { _, err := os.Lstat(filepath.Join(mod, stagingDirName, n)); return err == nil }
	if !st(keep) || st(orphan) {
		t.Fatalf("keep=%v orphan=%v", st(keep), st(orphan))
	}
}

func TestCapsReflectConfig(t *testing.T) {
	t.Setenv("TEST_HF_TOKEN_X", "secret")
	loaded := false
	s, err := New(Options{ModelsDir: t.TempDir(), ListenPort: 9000, HFTokenEnv: "TEST_HF_TOKEN_X", MaxConcurrent: 3, MaxTransferMbps: 50, LeafLoaded: func() bool { return loaded }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := s.Caps()
	if c.BinariesDir || !c.ModelsDir || c.ListenPort != 9000 || c.Listening || c.TLS || !c.HFTokenConfigured || c.MaxConcurrentTransfers != 3 || c.MaxTransferMbps != 50 {
		t.Fatalf("caps: %+v", c)
	}
	// TLS reports what the listener serves, not merely that a leaf exists:
	// no listener runs here.
	loaded = true
	if s.Caps().TLS {
		t.Fatal("tls reported without a TLS listener")
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("empty options accepted")
	}
}

// A copied binary whose descriptor overrode the platform records the new
// platform in its key but keeps the path it was uploaded under.
func TestDeleteBinaryWithOverriddenPlatformKeepsRecordedPath(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, "llama.cpp", "b1.zip"), 3)
	if err := writeCatalogEntry(s.bin, catalogEntry{ID: "b1", Kind: "binary", Name: "llama.cpp", Version: "b1", Platform: "linux-x86_64", ArchiveFormat: "zip", Files: []catalogFile{{RelPath: "b1.zip"}}}); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "b1")
	if exists(filepath.Join(bin, "llama.cpp", "b1.zip")) {
		t.Fatal("package not deleted")
	}
}

func TestDeleteBinaryRefusesOtherRelPathShapes(t *testing.T) {
	for _, rel := range []string{"other/b1.zip", "b2.zip", "b1.tar.gz", "b1/linux-x86_64/_/x.zip", "b1/amiga/_.zip", "b1/_/_.zip"} {
		s, bin, _ := newTestServer(t)
		write(t, filepath.Join(bin, "llama.cpp", filepath.FromSlash(rel)), 3)
		if err := writeCatalogEntry(s.bin, catalogEntry{ID: "b1", Kind: "binary", Name: "llama.cpp", Version: "b1", ArchiveFormat: "zip", Files: []catalogFile{{RelPath: rel}}}); err != nil {
			t.Fatal(err)
		}
		applyDelete(t, s, "job-1", "b1")
		if !exists(filepath.Join(bin, "llama.cpp", filepath.FromSlash(rel))) {
			t.Errorf("%s: file deleted despite its shape", rel)
		}
	}
}

// newAdoptServer is newTestServer without the start-up adopt pass, so a test
// runs adoptCatalog itself; it counts the files the pass hashes.
func newAdoptServer(t *testing.T) (s *Server, mod string, hashed *atomic.Int32) {
	t.Helper()
	bin, mod := t.TempDir(), t.TempDir()
	hashed = &atomic.Int32{}
	s, err := New(Options{BinariesDir: bin, ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2, hooks: testHooks{
		noStartupAdopt: true,
		onAdoptHash:    func(string) { hashed.Add(1) },
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, mod, hashed
}

// addPlainModel writes a model package as plain files (as before the content
// store) with a manifest recording each file's size, SHA-256 and mtime; each
// file gets a distinct mtime.
func addPlainModel(t *testing.T, root *os.Root, mod, id, name string, files map[string][]byte) {
	t.Helper()
	e := catalogEntry{ID: id, Kind: "model", Category: "chat", Name: name}
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for i, rel := range rels {
		p := filepath.Join(mod, "chat", name, filepath.FromSlash(rel))
		write(t, p, 0)
		if err := os.WriteFile(p, files[rel], 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-time.Duration(len(id)*100+i+1) * time.Hour)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		data := files[rel]
		e.Files = append(e.Files, catalogFile{RelPath: rel, Size: int64(len(data)), SHA256: sha(data), MTimeNS: fi.ModTime().UnixNano()})
	}
	if err := writeCatalogEntry(root, e); err != nil {
		t.Fatal(err)
	}
}

// manifestVerifies fails the test unless every file of the package's
// manifest is on disk with the recorded size, mtime and SHA-256 (so serving
// keeps trusting the recorded hash).
func manifestVerifies(t *testing.T, s *Server, mod, id string) catalogEntry {
	t.Helper()
	e, ok, err := readCatalogEntry(s.mod, id)
	if err != nil || !ok {
		t.Fatalf("manifest %s: %v %v", id, ok, err)
	}
	_, rels, _ := e.fileRels()
	for i, f := range e.Files {
		p := filepath.Join(mod, filepath.FromSlash(rels[i]))
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() != f.Size || fi.ModTime().UnixNano() != f.MTimeNS || sha(readBytes(t, p)) != f.SHA256 {
			t.Fatalf("%s: size %d/%d mtime %d/%d", rels[i], fi.Size(), f.Size, fi.ModTime().UnixNano(), f.MTimeNS)
		}
	}
	return e
}

func TestAdoptCatalogLinksIdenticalFiles(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	shared, own := []byte("identical weights"), []byte("only in two")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared, "y.gguf": own})
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, c := filepath.Join(mod, "chat", "one", "x.gguf"), filepath.Join(mod, "chat", "two", "x.gguf")
	if !sameFile(t, a, c) || !sameFile(t, a, blobPath(mod, sha(shared))) {
		t.Fatal("the identical files are not one inode with their blob")
	}
	if !sameFile(t, filepath.Join(mod, "chat", "two", "y.gguf"), blobPath(mod, sha(own))) {
		t.Fatal("a file without a twin was not linked into the store")
	}
	for _, id := range []string{"m1", "m2"} {
		manifestVerifies(t, s, mod, id)
	}
	// Serving trusts the refreshed manifests: nothing is hashed afresh.
	var rehashed atomic.Int32
	s.opts.hooks.onRehash = func(string) { rehashed.Add(1) }
	e, _, _ := readCatalogEntry(s.mod, "m2")
	for _, f := range e.Files {
		if ok, err := s.fileMatches(e, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256}); !ok || err != nil {
			t.Fatalf("%s no longer matches: %v", f.RelPath, err)
		}
	}
	if rehashed.Load() != 0 {
		t.Fatalf("serving re-hashed %d adopted files", rehashed.Load())
	}
}

func TestAdoptCatalogIsIdempotent(t *testing.T) {
	s, mod, hashed := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hashed.Load() != 2 {
		t.Fatalf("first pass hashed %d files, want 2", hashed.Load())
	}
	before := map[string][]byte{}
	for _, id := range []string{"m1", "m2"} {
		before[id] = readBytes(t, filepath.Join(mod, catalogDirName, id+".json"))
	}
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hashed.Load() != 2 {
		t.Fatalf("a second pass hashed %d more files", hashed.Load()-2)
	}
	for id, raw := range before {
		if !bytes.Equal(raw, readBytes(t, filepath.Join(mod, catalogDirName, id+".json"))) {
			t.Fatalf("a second pass rewrote manifest %s", id)
		}
		manifestVerifies(t, s, mod, id)
	}
	if n := linkCountOf(t, blobPath(mod, sha(shared))); n != 3 {
		t.Fatalf("blob link count %d, want 3", n)
	}
}

func TestAdoptCatalogCleansLeftoverTempAfterCrash(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	// A pass stopped between the temporary link and the rename: the blob
	// exists, its link waits next to the package file.
	if err := s.modBlobs.Adopt("chat/one/x.gguf", sha(shared)); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(mod, "chat", "two", "x.gguf")
	if err := os.Link(blobPath(mod, sha(shared)), x+adoptTempSuffix); err != nil {
		t.Fatal(err)
	}
	// A leftover of the start-up pass is removed even when the link fails
	// now, so the cleanup does not depend on the adoption.
	s.modBlobs.link = linkErr(syscall.EXDEV)
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(x + adoptTempSuffix) {
		t.Fatal("the leftover temporary link survived")
	}
	if !bytes.Equal(readBytes(t, x), shared) {
		t.Fatal("the package file changed")
	}
	manifestVerifies(t, s, mod, "m2")
	s.modBlobs.link = (*os.Root).Link
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sameFile(t, x, blobPath(mod, sha(shared))) {
		t.Fatal("the next pass did not continue the adoption")
	}
	manifestVerifies(t, s, mod, "m2")
}

func TestAdoptCatalogSkipsHashMismatch(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	good := []byte("recorded bytes")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": good})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": good})
	// Same size, other bytes: a change the manifest does not know.
	bad := filepath.Join(mod, "chat", "two", "x.gguf")
	fi, err := os.Stat(bad)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("RECORDED BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(bad, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	before := readBytes(t, filepath.Join(mod, catalogDirName, "m2.json"))
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sameFile(t, bad, blobPath(mod, sha(good))) || string(readBytes(t, bad)) != "RECORDED BYTES" {
		t.Fatal("a file that does not match its manifest was adopted")
	}
	if !bytes.Equal(before, readBytes(t, filepath.Join(mod, catalogDirName, "m2.json"))) {
		t.Fatal("the mismatching package's manifest was rewritten")
	}
	if !sameFile(t, filepath.Join(mod, "chat", "one", "x.gguf"), blobPath(mod, sha(good))) {
		t.Fatal("the matching package was not adopted")
	}
}

// A rename that fails because the file is in use (another process holds it
// open without delete sharing, Windows) skips that file; the pass goes on
// with the others and does not fail.
func TestAdoptCatalogSkipsAFileItCannotReplace(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m3", "three", map[string][]byte{"x.gguf": shared})
	s.modBlobs.rename = renameExcept("chat/two/x.gguf")
	s.modBlobs.inUse = func(err error) bool { return errors.Is(err, syscall.EBUSY) }
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatalf("a busy file failed the pass: %v", err)
	}
	blob := blobPath(mod, sha(shared))
	if sameFile(t, filepath.Join(mod, "chat", "two", "x.gguf"), blob) {
		t.Fatal("the busy file was replaced")
	}
	if !sameFile(t, filepath.Join(mod, "chat", "three", "x.gguf"), blob) {
		t.Fatal("the pass stopped at the busy file")
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		manifestVerifies(t, s, mod, id)
	}
}

// renameExcept is os.Root.Rename, failing with EBUSY for the one target.
func renameExcept(busy string) func(*os.Root, string, string) error {
	return func(r *os.Root, oldname, newname string) error {
		if newname == busy {
			return syscall.EBUSY
		}
		return r.Rename(oldname, newname)
	}
}

// Close (a cancelled context) stops the pass mid-way; every file stays
// intact and the next pass finishes the work.
func TestAdoptCatalogStopsOnCancelAndResumes(t *testing.T) {
	s, mod, hashed := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	ctx, cancel := context.WithCancel(context.Background())
	s.opts.hooks.onAdoptHash = func(string) {
		if hashed.Add(1) == 2 {
			cancel()
		}
	}
	if err := s.adoptCatalog(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("adoptCatalog = %v, want context.Canceled", err)
	}
	two := filepath.Join(mod, "chat", "two", "x.gguf")
	if sameFile(t, two, blobPath(mod, sha(shared))) {
		t.Fatal("the file whose hashing was cancelled was adopted")
	}
	for _, id := range []string{"m1", "m2"} {
		manifestVerifies(t, s, mod, id)
	}
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sameFile(t, two, blobPath(mod, sha(shared))) {
		t.Fatal("the next pass did not finish the adoption")
	}
}

// A volume without hardlinks is detected once per pass: nothing is hashed.
func TestAdoptCatalogSkipsAVolumeWithoutLinks(t *testing.T) {
	s, mod, hashed := newAdoptServer(t)
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": []byte("weights")})
	s.modBlobs.link = linkErr(syscall.EXDEV)
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hashed.Load() != 0 {
		t.Fatalf("hashed %d files on a volume without links", hashed.Load())
	}
	if exists(filepath.Join(mod, blobsDirName, linkProbeName)) || exists(filepath.Join(mod, blobsDirName, linkProbeName+".link")) {
		t.Fatal("the link probe was left behind")
	}
	manifestVerifies(t, s, mod, "m1")
}

// The pass runs in the background after New, without blocking it.
func TestAdoptCatalogRunsAtStart(t *testing.T) {
	mod := t.TempDir()
	root := mustRoot(t, mod)
	if err := root.MkdirAll(catalogDirName, 0o700); err != nil {
		t.Fatal(err)
	}
	shared := []byte("identical weights")
	addPlainModel(t, root, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, root, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	done := make(chan error, 1)
	s, err := New(Options{ModelsDir: mod, ListenPort: 8700, MaxConcurrent: 2, hooks: testHooks{adoptDone: func(err error) { done <- err }}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start-up pass did not finish")
	}
	if !sameFile(t, filepath.Join(mod, "chat", "one", "x.gguf"), filepath.Join(mod, "chat", "two", "x.gguf")) {
		t.Fatal("the start-up pass did not link the identical files")
	}
	manifestVerifies(t, s, mod, "m2")
}

// A delete also removes a leftover temporary link next to the package's
// files, so the package directory goes with it.
func TestDeleteRemovesALeftoverAdoptTemp(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": []byte("weights")})
	write(t, filepath.Join(mod, "chat", "one", "x.gguf"+adoptTempSuffix), 7)
	applyDelete(t, s, "job-del", "m1")
	if exists(filepath.Join(mod, "chat", "one")) {
		t.Fatal("the package directory survived its delete")
	}
}

// A blob of the right size with other bytes is never linked over a verified
// package file: the verified file replaces it as the blob, and a package
// still linking the damaged inode keeps it (drift and copy verification
// report that package).
func TestAdoptCatalogReplacesADamagedBlob(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	good := []byte("recorded bytes")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": good})
	if err := s.mod.MkdirAll(path.Dir(blobRel(sha(good))), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.mod.WriteFile(blobRel(sha(good)), []byte("RECORDED BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(mod, "chat", "other", "x.gguf")
	write(t, other, 0)
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(blobPath(mod, sha(good)), other); err != nil {
		t.Fatal(err)
	}
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(mod, "chat", "one", "x.gguf")
	if !bytes.Equal(readBytes(t, x), good) {
		t.Fatal("a verified file was replaced by a damaged blob")
	}
	if !sameFile(t, x, blobPath(mod, sha(good))) || !bytes.Equal(readBytes(t, blobPath(mod, sha(good))), good) {
		t.Fatal("the damaged blob was left in the store")
	}
	if string(readBytes(t, other)) != "RECORDED BYTES" {
		t.Fatal("a package linking the damaged inode lost it")
	}
	manifestVerifies(t, s, mod, "m1")
}

// A package deleted while its file was hashed marks nothing as verified: a
// later identical file still checks the blob and keeps its bytes.
func TestAdoptCatalogDeletedWhileHashingVerifiesNoBlob(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	good := []byte("recorded bytes")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": good})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": good})
	if err := s.mod.MkdirAll(path.Dir(blobRel(sha(good))), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.mod.WriteFile(blobRel(sha(good)), []byte("RECORDED BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another path links the damaged blob, so the delete's sweep keeps it.
	keep := filepath.Join(mod, "chat", "other", "x.gguf")
	write(t, keep, 0)
	if err := os.Remove(keep); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(blobPath(mod, sha(good)), keep); err != nil {
		t.Fatal(err)
	}
	s.opts.hooks.afterAdoptHash = func(rel string) {
		if rel == "chat/one/x.gguf" {
			applyDelete(t, s, "job-del", "m1")
		}
	}
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	two := filepath.Join(mod, "chat", "two", "x.gguf")
	if !bytes.Equal(readBytes(t, two), good) {
		t.Fatal("a verified file was replaced by a damaged blob")
	}
	manifestVerifies(t, s, mod, "m2")
}

// A package deleted between its hash and its adoption is left alone: the
// pass does not fail and creates no blob.
func TestAdoptCatalogLeavesAPackageDeletedAfterItsHash(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	data := []byte("only here")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": data})
	s.opts.hooks.afterAdoptHash = func(string) { applyDelete(t, s, "job-del", "m1") }
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatalf("a deleted package failed the pass: %v", err)
	}
	if exists(blobPath(mod, sha(data))) || exists(filepath.Join(mod, "chat", "one")) {
		t.Fatal("the deleted package left a blob or its directory")
	}
}

// A file rewritten between its hash and its adoption is left alone: no
// blob, no temporary link, the manifest untouched.
func TestAdoptCatalogLeavesAFileChangedAfterItsHash(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	data := []byte("only here")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": data})
	x := filepath.Join(mod, "chat", "one", "x.gguf")
	s.opts.hooks.afterAdoptHash = func(string) {
		if err := os.WriteFile(x, []byte("ONLY HERE"), 0o644); err != nil {
			t.Error(err)
		}
		mt := time.Now().Add(-time.Minute)
		if err := os.Chtimes(x, mt, mt); err != nil {
			t.Error(err)
		}
	}
	before := readBytes(t, filepath.Join(mod, catalogDirName, "m1.json"))
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(blobPath(mod, sha(data))) || exists(x+adoptTempSuffix) || string(readBytes(t, x)) != "ONLY HERE" {
		t.Fatal("a file changed after its hash was adopted")
	}
	if !bytes.Equal(before, readBytes(t, filepath.Join(mod, catalogDirName, "m1.json"))) {
		t.Fatal("the manifest of a changed file was rewritten")
	}
}

// A rename that fails for another reason than a file in use is a failure:
// the pass still goes on with the other files and reports it at the end.
func TestAdoptCatalogCountsAFailedRename(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m3", "three", map[string][]byte{"x.gguf": shared})
	s.modBlobs.rename = renameExcept("chat/two/x.gguf")
	err := s.adoptCatalog(context.Background())
	if err == nil || errors.Is(err, errAdoptBusy) {
		t.Fatalf("adoptCatalog = %v, want the counted failure", err)
	}
	if !sameFile(t, filepath.Join(mod, "chat", "three", "x.gguf"), blobPath(mod, sha(shared))) {
		t.Fatal("the pass stopped at the failed file")
	}
	manifestVerifies(t, s, mod, "m2")
}

// A failed adopt names no package path: neither its log lines nor the
// pass's error (which startAdopt logs) carry the failure's path-bearing text.
func TestAdoptCatalogFailureNamesNoPath(t *testing.T) {
	logs := captureLogs(t)
	s, mod, _ := newAdoptServer(t)
	shared := []byte("identical weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": shared})
	addPlainModel(t, s.mod, mod, "m2", "two", map[string][]byte{"x.gguf": shared})
	s.modBlobs.rename = func(r *os.Root, oldname, newname string) error {
		if newname == "chat/two/x.gguf" {
			return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: syscall.EIO}
		}
		return r.Rename(oldname, newname)
	}
	err := s.adoptCatalog(context.Background())
	if err == nil {
		t.Fatal("adoptCatalog reported no failure")
	}
	if strings.Contains(err.Error(), "x.gguf") || strings.Contains(logs.String(), "x.gguf") {
		t.Fatalf("a package path reached the log: %v\n%s", err, logs.String())
	}
}

// The blob a leftover temporary link alone held is swept after the pass,
// also when the volume turns out to have no links.
func TestAdoptCatalogSweepsTheBlobOfALeftoverTemp(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	data := []byte("weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": data})
	if err := s.mod.MkdirAll(path.Dir(blobRel(sha(data))), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.mod.WriteFile(blobRel(sha(data)), data, 0o600); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(mod, "chat", "one", "x.gguf")
	if err := os.Link(blobPath(mod, sha(data)), x+adoptTempSuffix); err != nil {
		t.Fatal(err)
	}
	s.modBlobs.link = linkErr(syscall.EXDEV)
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(x+adoptTempSuffix) || exists(blobPath(mod, sha(data))) {
		t.Fatal("the leftover link or the blob only it held survived")
	}
}

// The leftover cleanup keeps to the packages of its own root (a manifest
// whose coordinates belong to the other root is skipped) and stops when ctx
// is done.
func TestAdoptCatalogLeftoverCleanupKeepsToItsRootAndStops(t *testing.T) {
	s, mod, _ := newAdoptServer(t)
	data := []byte("weights")
	addPlainModel(t, s.mod, mod, "m1", "one", map[string][]byte{"x.gguf": data})
	stray := catalogEntry{ID: "b1", Kind: "binary", Name: "llama", Version: "b1", ArchiveFormat: "zip", Files: []catalogFile{{RelPath: "b1.zip", Size: 1}}}
	if err := writeCatalogEntry(s.mod, stray); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(mod, "llama", "b1.zip"+adoptTempSuffix)
	write(t, foreign, 1)
	own := filepath.Join(mod, "chat", "one", "x.gguf"+adoptTempSuffix)
	write(t, own, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.adoptCatalog(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("adoptCatalog = %v, want context.Canceled", err)
	}
	if !exists(own) {
		t.Fatal("a cancelled pass still cleaned up")
	}
	if err := s.adoptCatalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(own) || !exists(foreign) {
		t.Fatalf("own leftover removed %v, foreign kept %v", !exists(own), exists(foreign))
	}
}
