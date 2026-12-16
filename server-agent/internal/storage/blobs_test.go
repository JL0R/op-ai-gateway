// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func newBlobRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

// stage writes data at rel below root and creates the parent of final, as
// the install does before it places a file.
func stage(t *testing.T, root *os.Root, rel, final string, data []byte) {
	t.Helper()
	for _, d := range []string{path.Dir(rel), path.Dir(final)} {
		if err := root.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.WriteFile(rel, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func linkCountOf(t *testing.T, p string) uint64 {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := fsx.LinkCount(f)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(ai, bi)
}

func readBytes(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func blobPath(dir, sum string) string { return filepath.Join(dir, filepath.FromSlash(blobRel(sum))) }

func linkErr(e error) func(*os.Root, string, string) error {
	return func(_ *os.Root, oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: e}
	}
}

func TestBlobStorePlaceDeduplicates(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("identical bytes")
	sum := sha(data)
	stage(t, root, ".staging/j1/files/0", "chat/a/x.gguf", data)
	stage(t, root, ".staging/j2/files/0", "chat/b/x.gguf", data)
	if err := b.Place(".staging/j1/files/0", "chat/a/x.gguf", sum); err != nil {
		t.Fatal(err)
	}
	if err := b.Place(".staging/j2/files/0", "chat/b/x.gguf", sum); err != nil {
		t.Fatal(err)
	}
	a, c, blob := filepath.Join(dir, "chat", "a", "x.gguf"), filepath.Join(dir, "chat", "b", "x.gguf"), blobPath(dir, sum)
	if !sameFile(t, a, c) || !sameFile(t, a, blob) {
		t.Fatal("the two package files and the blob are not one inode")
	}
	if n := linkCountOf(t, a); n != 3 {
		t.Fatalf("link count %d, want 3 (two packages and the blob)", n)
	}
	if !bytes.Equal(readBytes(t, c), data) {
		t.Fatal("bytes changed")
	}
	for _, s := range []string{".staging/j1/files/0", ".staging/j2/files/0"} {
		if exists(filepath.Join(dir, filepath.FromSlash(s))) {
			t.Fatalf("%s left in staging", s)
		}
	}
	if err := b.Place(".staging/j3/files/0", "chat/c/x.gguf", "not-a-sum"); err == nil {
		t.Fatal("an invalid SHA-256 was accepted")
	}
}

func TestBlobStoreReleaseKeepsOtherPackage(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("shared")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	for _, p := range [][2]string{{".staging/j1/0", "m/a/f"}, {".staging/j2/0", "m/b/f"}} {
		if err := b.Place(p[0], p[1], sum); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Release("m/a/f"); err != nil {
		t.Fatal(err)
	}
	if err := b.Release("m/a/f"); err != nil {
		t.Fatalf("releasing an absent file: %v", err)
	}
	if removed, err := b.Sweep(); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d (%v) while a package links the blob", removed, err)
	}
	other := filepath.Join(dir, "m", "b", "f")
	if exists(filepath.Join(dir, "m", "a", "f")) || !bytes.Equal(readBytes(t, other), data) {
		t.Fatal("release touched the other package")
	}
	if n := linkCountOf(t, other); n != 2 {
		t.Fatalf("link count %d, want 2", n)
	}
}

func TestBlobStoreSweepRemovesOrphans(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	orphan, pending := []byte("orphan"), []byte("pending recovery")
	stage(t, root, ".staging/j1/0", "m/a/f", orphan)
	stage(t, root, ".staging/j2/0", "m/b/f", pending)
	if err := b.Place(".staging/j1/0", "m/a/f", sha(orphan)); err != nil {
		t.Fatal(err)
	}
	if err := b.Place(".staging/j2/0", "m/b/f", sha(pending)); err != nil {
		t.Fatal(err)
	}
	// j2 stands for an install interrupted between its blob and its link:
	// its intent names the blob, which must survive until it is recovered.
	raw, _ := json.Marshal(installIntent{PackageID: "spk_b", Files: []intentFile{{RelPath: "f", Size: int64(len(pending)), SHA256: sha(pending)}}})
	if err := root.WriteFile(".staging/j2/"+intentFileName, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"m/a/f", "m/b/f"} {
		if err := b.Release(f); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := b.Sweep()
	if err != nil || removed != 1 {
		t.Fatalf("sweep removed %d (%v), want 1", removed, err)
	}
	if exists(blobPath(dir, sha(orphan))) || exists(filepath.Dir(blobPath(dir, sha(orphan)))) {
		t.Fatal("the orphan blob or its empty directory survived")
	}
	if !exists(blobPath(dir, sha(pending))) {
		t.Fatal("a blob named by a pending install intent was swept")
	}
	if err := root.MkdirAll(".staging/j3", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(".staging/j3/"+intentFileName, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Remove(".staging/j2/" + intentFileName); err != nil {
		t.Fatal(err)
	}
	// An unreadable intent may name any blob: nothing is swept.
	if removed, err := b.Sweep(); err != nil || removed != 0 || !exists(blobPath(dir, sha(pending))) {
		t.Fatalf("sweep with an unreadable intent removed %d (%v)", removed, err)
	}
	if err := root.RemoveAll(".staging/j3"); err != nil {
		t.Fatal(err)
	}
	if removed, err := b.Sweep(); err != nil || removed != 1 {
		t.Fatalf("sweep removed %d (%v), want 1", removed, err)
	}
	if removed, err := newBlobStore(mustRoot(t, t.TempDir())).Sweep(); err != nil || removed != 0 {
		t.Fatalf("sweep without a store: %d, %v", removed, err)
	}
}

func mustRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestBlobStoreFallsBackWithoutLinks(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("no links here")
	sum := sha(data)
	b.link = linkErr(syscall.EXDEV)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatalf("fallback failed: %v", err)
	}
	final := filepath.Join(dir, "m", "a", "f")
	if !bytes.Equal(readBytes(t, final), data) || linkCountOf(t, final) != 1 {
		t.Fatal("the final file is not a regular file with the staged bytes")
	}
	if exists(blobPath(dir, sum)) || exists(filepath.Join(dir, ".staging", "j1", "0")) {
		t.Fatal("a blob or the staged file was left behind")
	}

	// A blob present from a volume with links: the staged file becomes the
	// final file and the blob stays untouched.
	b.link = (*os.Root).Link
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err != nil {
		t.Fatal(err)
	}
	b.link = linkErr(syscall.EPERM)
	stage(t, root, ".staging/j3/0", "m/c/f", data)
	if err := b.Place(".staging/j3/0", "m/c/f", sum); err != nil {
		t.Fatal(err)
	}
	c := filepath.Join(dir, "m", "c", "f")
	if sameFile(t, c, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, c), data) {
		t.Fatal("the fallback did not store a regular file")
	}
	if n := linkCountOf(t, blobPath(dir, sum)); n != 2 {
		t.Fatalf("blob link count %d, want 2", n)
	}
}

func TestBlobStoreFallsBackAtLinkLimit(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("popular bytes")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	b.link = linkErr(syscall.EMLINK)
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err != nil {
		t.Fatalf("link limit: %v", err)
	}
	if f := filepath.Join(dir, "m", "b", "f"); sameFile(t, f, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, f), data) {
		t.Fatal("at the link limit the staged file did not become a regular final file")
	}
	// The recovery case: the staged file is gone, only the blob has the
	// bytes, so they are copied.
	if err := root.MkdirAll("m/c", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := b.Place(".staging/j3/0", "m/c/f", sum); err != nil {
		t.Fatalf("link limit without a staged file: %v", err)
	}
	if f := filepath.Join(dir, "m", "c", "f"); sameFile(t, f, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, f), data) {
		t.Fatal("the blob's bytes were not copied into a regular final file")
	}
	if exists(filepath.Join(dir, ".staging", "j3", "0")) {
		t.Fatal("the copy's staging file was left behind")
	}
	if n := linkCountOf(t, blobPath(dir, sum)); n != 2 {
		t.Fatalf("blob link count %d, want 2", n)
	}
	// Any other link error fails and keeps the staged file.
	b.link = linkErr(syscall.EACCES)
	stage(t, root, ".staging/j4/0", "m/d/f", data)
	if err := b.Place(".staging/j4/0", "m/d/f", sum); err == nil {
		t.Fatal("EACCES was treated as a fallback")
	}
	if !exists(filepath.Join(dir, ".staging", "j4", "0")) || exists(filepath.Join(dir, "m", "d", "f")) {
		t.Fatal("a failed place lost the staged file or left a final file")
	}
	stage(t, root, ".staging/j5/0", "m/e/f", []byte("fresh"))
	if err := b.Place(".staging/j5/0", "m/e/f", sha([]byte("fresh"))); err == nil {
		t.Fatal("EACCES on a fresh blob was treated as a fallback")
	}
	if !exists(filepath.Join(dir, ".staging", "j5", "0")) || exists(blobPath(dir, sha([]byte("fresh")))) {
		t.Fatal("a failed place of a fresh blob did not return the staged file")
	}
}

// A sweep that runs while a Place is between finding the blob present and
// linking it must not remove that blob (an orphan until the link lands).
func TestBlobStoreSweepWaitsForPlace(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("orphan about to be reused")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	if err := b.Release("m/a/f"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var removed int
	var sweepErr error
	b.beforeLink = func(string) {
		go func() {
			removed, sweepErr = b.Sweep()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
		}
	}
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err != nil {
		t.Fatalf("place racing a sweep: %v", err)
	}
	<-done
	if sweepErr != nil || removed != 0 {
		t.Fatalf("sweep removed %d (%v)", removed, sweepErr)
	}
	final := filepath.Join(dir, "m", "b", "f")
	if !sameFile(t, final, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, final), data) {
		t.Fatal("the final file does not link the blob")
	}
}

// Undoing a placement never leaves an inode in staging that a package or the
// blob shares: staging files are reopened for writing.
func TestBlobStoreUnplaceNeverSharesAnInodeWithStaging(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("rolled back")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	for _, p := range [][2]string{{".staging/j1/0", "m/a/f"}, {".staging/j2/0", "m/b/f"}} {
		if err := b.Place(p[0], p[1], sum); err != nil {
			t.Fatal(err)
		}
	}
	// The blob is shared with package a: undoing b only unlinks.
	if err := b.Unplace("m/b/f", ".staging/j2/0", sum); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "m", "b", "f")) || exists(filepath.Join(dir, ".staging", "j2", "0")) {
		t.Fatal("undo of a shared placement left a file")
	}
	// The last link: the blob goes back to staging as the job's file.
	if err := b.Unplace("m/a/f", ".staging/j1/0", sum); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, ".staging", "j1", "0")
	if !bytes.Equal(readBytes(t, staged), data) || linkCountOf(t, staged) != 1 || exists(blobPath(dir, sum)) {
		t.Fatal("undo of the last placement did not return the staged file")
	}
	// A fallback placement is moved back as before.
	b.link = linkErr(syscall.EXDEV)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	if err := b.Unplace("m/a/f", ".staging/j1/0", sum); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readBytes(t, staged), data) || exists(filepath.Join(dir, "m", "a", "f")) {
		t.Fatal("undo of a regular placement did not move it back")
	}
}

// An install interrupted after its staged file became the blob and before
// the package path was linked is completed by the job's recovery path (the
// intent written before any move): the blob holds the verified bytes, so the
// restarted job links the final file from it.
func TestBlobStoreCrashBetweenBlobAndLink(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	data := []byte("model bytes that must survive")
	files := map[string][]byte{"a.gguf": data}
	sess := modelSession("job-c", files, []string{"a.gguf"}, true)
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.modBlobs.crashBeforeLink = func(string) bool { return true }
	applyUploads(e1.s, "e1", sess)
	put(t, e1.s, "job-c", 0, 0, data, testSecret)
	waitPhase(t, e1.s, "job-c", transfer.PhaseInstalling)
	e1.s.Close()
	final := filepath.Join(mod, "chat", "qwen", "a.gguf")
	if exists(final) || exists(filepath.Join(mod, stagingDirName, "job-c", "files", "0")) || !exists(blobPath(mod, sha(data))) {
		t.Fatal("the simulated crash did not leave the blob as the only copy")
	}

	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1", sess)
	if j := waitPhase(t, e2.s, "job-c", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseDone {
		t.Fatalf("recovery: %+v", j)
	}
	if !bytes.Equal(readBytes(t, final), data) || !sameFile(t, final, blobPath(mod, sha(data))) {
		t.Fatal("the recovered file does not link the blob")
	}
	if m, ok, _ := readCatalogEntry(e2.s.mod, "spk_job-c"); !ok || len(m.Files) != 1 {
		t.Fatalf("manifest: %+v", m)
	}
}

// A damaged blob is never adopted by the recovery: the job fails instead.
func TestBlobStoreCrashRecoveryRefusesADamagedBlob(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	data := []byte("original")
	sess := modelSession("job-d", map[string][]byte{"a": data}, []string{"a"}, true)
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.modBlobs.crashBeforeLink = func(string) bool { return true }
	applyUploads(e1.s, "e1", sess)
	put(t, e1.s, "job-d", 0, 0, data, testSecret)
	waitPhase(t, e1.s, "job-d", transfer.PhaseInstalling)
	e1.s.Close()
	if err := os.WriteFile(blobPath(mod, sha(data)), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e1", sess)
	if j := waitPhase(t, e2.s, "job-d", transfer.PhaseDone, transfer.PhaseFailed); j.Phase != transfer.PhaseFailed {
		t.Fatalf("recovery adopted a damaged blob: %+v", j)
	}
	if exists(filepath.Join(mod, "chat", "qwen", "a")) {
		t.Fatal("a damaged blob was linked")
	}
}

func TestIdenticalCudartArchivesStoredOnce(t *testing.T) {
	e := newUploadEnv(t)
	archive := zipOf(t, map[string]string{"cudart64_12.dll": "runtime"})
	b1 := binarySession("job-1", archive)
	b2 := binarySession("job-2", archive)
	b2.Package.Version, b2.Package.Files[0].RelPath = "b2", "b2.zip"
	b2.ExpectedSHA256 = map[string]string{"b2.zip": sha(archive)}
	applyUploads(e.s, "e1", b1, b2)
	for _, job := range []string{"job-1", "job-2"} {
		if r := put(t, e.s, job, 0, 0, archive, testSecret); r.status != 200 {
			t.Fatalf("put %s: %+v", job, r)
		}
		waitPhase(t, e.s, job, transfer.PhaseDone)
	}
	p1, p2 := filepath.Join(e.bin, "llama", "b1.zip"), filepath.Join(e.bin, "llama", "b2.zip")
	if !sameFile(t, p1, p2) || !sameFile(t, p1, blobPath(e.bin, sha(archive))) {
		t.Fatal("identical archives are not stored once")
	}
	// Each manifest's mtime still matches its file, so serving keeps
	// trusting the recorded hash.
	for id, p := range map[string]string{"spk_job-1": p1, "spk_job-2": p2} {
		m, ok, _ := readCatalogEntry(e.s.bin, id)
		fi, err := os.Stat(p)
		if !ok || err != nil || m.Files[0].MTimeNS != fi.ModTime().UnixNano() {
			t.Fatalf("%s: manifest mtime does not match the file", id)
		}
	}
	applyDelete(t, e.s, "job-del1", "spk_job-1")
	if exists(p1) || !bytes.Equal(readBytes(t, p2), archive) || !exists(blobPath(e.bin, sha(archive))) {
		t.Fatal("deleting one package touched the other or its blob")
	}
	e.s.Apply(transfer.Document{ETag: "e3", Storage: &transfer.StorageSection{Deletes: []transfer.PackageDelete{{JobID: "job-del2", PackageID: "spk_job-2"}}}})
	waitPhase(t, e.s, "job-del2", transfer.PhaseDone)
	if exists(p2) || exists(blobPath(e.bin, sha(archive))) {
		t.Fatal("the last delete did not sweep the blob")
	}
}

func TestBlobDirIsNoPackagePath(t *testing.T) {
	if _, _, err := packageDir("binary", "", blobsDirName, "b1", ""); !errors.Is(err, errUnsafePackage) {
		t.Fatal(".blobs accepted as a binary name")
	}
}

// A rollback never takes a blob that another job's pending intent names: an
// identical job that fails and rolls back before the interrupted job's
// recovery leaves the blob in the store, and the recovery still links it.
func TestBlobStoreUnplaceKeepsABlobAnotherIntentNeeds(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("needed by an interrupted install")
	sum := sha(data)
	stage(t, root, ".staging/jx/files/0", "m/x/f", data)
	raw, _ := json.Marshal(installIntent{PackageID: "spk_x", Files: []intentFile{{RelPath: "f", Size: int64(len(data)), SHA256: sum}}})
	if err := root.WriteFile(".staging/jx/"+intentFileName, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b.crashBeforeLink = func(string) bool { return true }
	if err := b.Place(".staging/jx/files/0", "m/x/f", sum); !errors.Is(err, errBlobSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	b.crashBeforeLink = nil
	// Job y, with the same bytes, places and rolls back before x recovers.
	stage(t, root, ".staging/jy/files/0", "m/y/f", data)
	if err := root.WriteFile(".staging/jy/"+intentFileName, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Place(".staging/jy/files/0", "m/y/f", sum); err != nil {
		t.Fatal(err)
	}
	if err := b.Unplace("m/y/f", ".staging/jy/files/0", sum); err != nil {
		t.Fatal(err)
	}
	if !exists(blobPath(dir, sum)) || exists(filepath.Join(dir, ".staging", "jy", "files", "0")) {
		t.Fatal("the rollback took a blob another job's intent names")
	}
	// x's recovery: staged file gone, the blob holds the bytes.
	if err := b.Place(".staging/jx/files/0", "m/x/f", sum); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if f := filepath.Join(dir, "m", "x", "f"); !bytes.Equal(readBytes(t, f), data) || !sameFile(t, f, blobPath(dir, sum)) {
		t.Fatal("the interrupted install did not recover from the blob")
	}
}

// A regular final file whose link count cannot be read is kept: it may be
// the job's only copy.
func TestBlobStoreUnplaceKeepsAFileWithAnUnreadableLinkCount(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("only copy")
	sum := sha(data)
	b.link = linkErr(syscall.EXDEV)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	b.countLinks = func(*os.Root, string) (uint64, error) { return 0, syscall.EIO }
	if err := b.Unplace("m/a/f", ".staging/j1/0", sum); err == nil {
		t.Fatal("an unreadable link count was not reported")
	}
	if !bytes.Equal(readBytes(t, filepath.Join(dir, "m", "a", "f")), data) {
		t.Fatal("the only copy was removed")
	}
}

// A stop part-way through copying a blob never leaves a partial file at the
// staged path (which the recovery would hash and refuse) or in the layout; a
// leftover from such a stop does not block the next copy.
func TestBlobStoreCopyNeverLeavesAPartialStagedFile(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("bytes copied out of the blob")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll("m/b", 0o755); err != nil {
		t.Fatal(err)
	}
	b.link = linkErr(syscall.EMLINK)
	staged := filepath.Join(dir, ".staging", "j2", "0")
	var partialAtStaged bool
	b.copyData = func(dst io.Writer, src io.Reader) (int64, error) {
		n, _ := io.CopyN(dst, src, 5)
		partialAtStaged = exists(staged)
		return n, errBlobSimulatedCrash
	}
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err == nil {
		t.Fatal("the interrupted copy reported success")
	}
	if partialAtStaged || exists(staged) || exists(filepath.Join(dir, "m", "b", "f")) {
		t.Fatal("a partial copy was visible at the staged path or in the layout")
	}
	// A leftover from a stop that skipped every cleanup.
	if err := root.MkdirAll(".staging/j2", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(copyTempRel(".staging/j2/0"), []byte("part"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.copyData = io.Copy
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err != nil {
		t.Fatalf("copy after a leftover: %v", err)
	}
	if f := filepath.Join(dir, "m", "b", "f"); !bytes.Equal(readBytes(t, f), data) || sameFile(t, f, blobPath(dir, sum)) {
		t.Fatal("the copy did not produce a regular file with the blob's bytes")
	}
	if exists(filepath.Join(dir, filepath.FromSlash(copyTempRel(".staging/j2/0")))) {
		t.Fatal("the copy's temporary file was left behind")
	}
}

// A present blob whose size differs from the verified staged file is damaged:
// the staged file replaces it and the package links the replacement.
func TestBlobStoreReplacesABlobOfTheWrongSize(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("the verified bytes")
	sum := sha(data)
	if err := root.MkdirAll(path.Dir(blobRel(sum)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(blobRel(sum), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "m", "a", "f")
	if !bytes.Equal(readBytes(t, f), data) || !sameFile(t, f, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, blobPath(dir, sum)), data) {
		t.Fatal("a blob of the wrong size was linked instead of replaced")
	}
}

// A delete sweeps only the blobs of the files it released; other orphans
// wait for the sweep at start.
func TestDeleteSweepsOnlyTheDeletedPackagesBlobs(t *testing.T) {
	e := newUploadEnv(t)
	other := []byte("an unrelated orphan")
	b := e.s.binBlobs
	stage(t, e.s.bin, ".staging/jo/0", "o/f", other)
	if err := b.Place(".staging/jo/0", "o/f", sha(other)); err != nil {
		t.Fatal(err)
	}
	if err := b.Release("o/f"); err != nil {
		t.Fatal(err)
	}
	archive := zipOf(t, map[string]string{"f": "x"})
	applyUploads(e.s, "e1", binarySession("job-1", archive))
	if r := put(t, e.s, "job-1", 0, 0, archive, testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	waitPhase(t, e.s, "job-1", transfer.PhaseDone)
	applyDelete(t, e.s, "job-del", "spk_job-1")
	if exists(blobPath(e.bin, sha(archive))) {
		t.Fatal("the deleted package's blob survived its delete")
	}
	if !exists(blobPath(e.bin, sha(other))) {
		t.Fatal("a delete swept a blob it did not release")
	}
}

// putFile writes data at rel below root as a plain file (a package file from
// before the content store existed).
func putFile(t *testing.T, root *os.Root, rel string, data []byte) {
	t.Helper()
	if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(rel, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Adopt links a plain package file into the store: the first file of a
// SHA-256 becomes its blob, an identical one is replaced by a link to that
// blob, and adopting again changes nothing.
func TestBlobStoreAdoptLinksPlainFiles(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("bytes from before the store")
	sum := sha(data)
	putFile(t, root, "m/a/f", data)
	putFile(t, root, "m/b/f", data)
	if err := b.Adopt("m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	a, c, blob := filepath.Join(dir, "m", "a", "f"), filepath.Join(dir, "m", "b", "f"), blobPath(dir, sum)
	if !sameFile(t, a, blob) {
		t.Fatal("the first file did not become the blob")
	}
	if err := b.Adopt("m/b/f", sum); err != nil {
		t.Fatal(err)
	}
	if !sameFile(t, c, blob) || linkCountOf(t, blob) != 3 {
		t.Fatalf("the identical file is not linked to the blob (links %d)", linkCountOf(t, blob))
	}
	if !bytes.Equal(readBytes(t, c), data) || exists(c+adoptTempSuffix) {
		t.Fatal("bytes changed or the temporary link was left behind")
	}
	if err := b.Adopt("m/b/f", sum); err != nil || linkCountOf(t, blob) != 3 {
		t.Fatalf("adopting again: %v, links %d", err, linkCountOf(t, blob))
	}
	if err := b.Adopt("m/b/f", "not-a-sum"); !errors.Is(err, errInvalidBlobSum) {
		t.Fatalf("an invalid SHA-256: %v", err)
	}
}

// Where links do not work Adopt keeps the plain file and leaves nothing
// behind.
func TestBlobStoreAdoptKeepsThePlainFileWithoutLinks(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("no links")
	sum := sha(data)
	putFile(t, root, "m/a/f", data)
	putFile(t, root, "m/b/f", data)
	if err := b.Adopt("m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	b.link = linkErr(syscall.EXDEV)
	if err := b.Adopt("m/b/f", sum); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	c := filepath.Join(dir, "m", "b", "f")
	if sameFile(t, c, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, c), data) || exists(c+adoptTempSuffix) {
		t.Fatal("the plain file was not kept as it was")
	}
	putFile(t, root, "m/c/f", []byte("another file"))
	if err := b.Adopt("m/c/f", sha([]byte("another file"))); err != nil {
		t.Fatalf("fallback without a blob: %v", err)
	}
	if exists(blobPath(dir, sha([]byte("another file")))) {
		t.Fatal("a blob appeared although links fail")
	}
}

// A rename over the package file that fails leaves the file as it was and
// removes the temporary link. Only a file in use (another process holds it
// open without delete sharing, Windows) is errAdoptBusy; any other failure is
// returned as it is.
func TestBlobStoreAdoptLeavesTheFileWhenTheRenameFails(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("in use")
	sum := sha(data)
	putFile(t, root, "m/a/f", data)
	putFile(t, root, "m/b/f", data)
	if err := b.Adopt("m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	b.rename = func(*os.Root, string, string) error { return syscall.EBUSY }
	c := filepath.Join(dir, "m", "b", "f")
	check := func() {
		t.Helper()
		if sameFile(t, c, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, c), data) || exists(c+adoptTempSuffix) {
			t.Fatal("a failed rename changed the file or left the temporary link")
		}
	}
	if err := b.Adopt("m/b/f", sum); err == nil || errors.Is(err, errAdoptBusy) {
		t.Fatalf("Adopt = %v, want a failure that is not errAdoptBusy", err)
	}
	check()
	b.inUse = func(err error) bool { return errors.Is(err, syscall.EBUSY) }
	if err := b.Adopt("m/b/f", sum); !errors.Is(err, errAdoptBusy) {
		t.Fatalf("Adopt = %v, want errAdoptBusy", err)
	}
	check()
}

// A blob whose size differs from the verified package file is damaged: the
// package file replaces it.
func TestBlobStoreAdoptReplacesABlobOfTheWrongSize(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	data := []byte("the verified bytes")
	sum := sha(data)
	putFile(t, root, blobRel(sum), []byte("short"))
	putFile(t, root, "m/a/f", data)
	if err := b.Adopt("m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "m", "a", "f")
	if !sameFile(t, f, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, f), data) {
		t.Fatal("the damaged blob was linked instead of replaced")
	}
}

// A present blob of the right size whose bytes rotted is damaged too: Place
// hashes it on a dedup hit, and the verified staged file replaces it, so
// the new package path holds the bytes its manifest records. A package
// still linking the damaged inode keeps it.
func TestBlobStoreReplacesADamagedBlobOfTheRightSize(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	if !b.linksWork() {
		t.Skip("the test filesystem has no hard links")
	}
	data := []byte("the verified bytes")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	if err := b.Place(".staging/j1/0", "m/a/f", sum); err != nil {
		t.Fatal(err)
	}
	rotten := bytes.Clone(data)
	rotten[3] ^= 0xff
	if err := os.WriteFile(blobPath(dir, sum), rotten, 0o600); err != nil { // in place: m/a/f rots with it
		t.Fatal(err)
	}
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	if err := b.Place(".staging/j2/0", "m/b/f", sum); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "m", "b", "f")
	if !bytes.Equal(readBytes(t, f), data) || !sameFile(t, f, blobPath(dir, sum)) || !bytes.Equal(readBytes(t, blobPath(dir, sum)), data) {
		t.Fatal("a damaged blob of the right size was linked instead of replaced")
	}
	if exists(filepath.Join(dir, ".staging", "j2", "0")) {
		t.Fatal("the staged file was left behind")
	}
}

// A volume that accepts links but reports one link for every file (some
// FUSE and network mounts) gets no links at all: the store trusts a link
// count of 1 to mean that nothing else links a file (a rollback reclaims
// such a blob into staging, where a resumed upload truncates it), so it
// keeps plain files there and never links a package file to a blob.
func TestBlobStoreKeepsPlainFilesWhereLinkCountsLie(t *testing.T) {
	root, dir := newBlobRoot(t)
	b := newBlobStore(root)
	b.countLinks = func(*os.Root, string) (uint64, error) { return 1, nil }
	if b.linksWork() {
		t.Fatal("linksWork trusted a volume whose link counts lie")
	}
	data := []byte("shared bytes")
	sum := sha(data)
	stage(t, root, ".staging/j1/0", "m/a/f", data)
	stage(t, root, ".staging/j2/0", "m/b/f", data)
	for _, p := range [][2]string{{".staging/j1/0", "m/a/f"}, {".staging/j2/0", "m/b/f"}} {
		if err := b.Place(p[0], p[1], sum); err != nil {
			t.Fatal(err)
		}
	}
	a, c := filepath.Join(dir, "m", "a", "f"), filepath.Join(dir, "m", "b", "f")
	if sameFile(t, a, c) || exists(blobPath(dir, sum)) || !bytes.Equal(readBytes(t, a), data) || !bytes.Equal(readBytes(t, c), data) {
		t.Fatal("the store linked package files on a volume whose link counts lie")
	}
	if err := b.Adopt("m/a/f", sum); err != nil || exists(blobPath(dir, sum)) {
		t.Fatalf("Adopt on a volume whose link counts lie: %v, blob present %v", err, exists(blobPath(dir, sum)))
	}
	if err := b.Unplace("m/b/f", ".staging/j2/0", sum); err != nil || !bytes.Equal(readBytes(t, a), data) {
		t.Fatalf("rollback: %v", err)
	}
}

// The link probe decides once: a volume without links, and one whose probe
// link count cannot be read (untrusted counts: plain files, like counts that
// lie), keep their verdict, and every answer agrees with it.
func TestBlobStoreLinkProbeDecidesOnce(t *testing.T) {
	for _, c := range []struct {
		name       string
		link       func(*os.Root, string, string) error
		count      func(*os.Root, string) (uint64, error)
		linksWork  bool
		countsWork bool
	}{
		{"no links", linkErr(syscall.EXDEV), nil, false, true},
		{"unreadable count", nil, func(*os.Root, string) (uint64, error) { return 0, syscall.EIO }, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, _ := newBlobRoot(t)
			b := newBlobStore(root)
			probes := 0
			inner := b.link
			if c.link != nil {
				inner = c.link
			}
			b.link = func(r *os.Root, oldname, newname string) error {
				if strings.HasSuffix(newname, linkProbeName+".link") {
					probes++
				}
				return inner(r, oldname, newname)
			}
			if c.count != nil {
				b.countLinks = c.count
			}
			for range 3 {
				if got := b.linksWork(); got != c.linksWork {
					t.Fatalf("linksWork %v, want %v", got, c.linksWork)
				}
				b.mu.Lock()
				got := b.countsLinksLocked()
				b.mu.Unlock()
				if got != c.countsWork {
					t.Fatalf("countsLinksLocked %v, want %v", got, c.countsWork)
				}
			}
			if probes != 1 {
				t.Fatalf("%d probes, want 1", probes)
			}
		})
	}
}
