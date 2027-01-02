// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ociimage/ocitest"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const testImageName = "agent-codex"

func imageSession(job, version string, archive []byte) transfer.UploadSession {
	return transfer.UploadSession{
		JobID:        job,
		SecretSHA256: secretHash(testSecret),
		Package: transfer.PackageSpec{
			ID: "spk_" + job, Kind: pkgfmt.KindImage, Name: testImageName, Version: version, ArchiveFormat: pkgfmt.FormatOCI,
			Files: []transfer.FileSpec{{RelPath: imageArchiveRel, Size: int64(len(archive))}},
		},
		ExpectedSHA256: map[string]string{imageArchiveRel: sha(archive)},
	}
}

// imagePkgDir is the package directory of an image version below bin.
func imagePkgDir(bin, version string) string {
	return filepath.Join(bin, imagesDirName, testImageName, version)
}

// uploadImage uploads archive as job and waits for its outcome.
func uploadImage(t *testing.T, e *uploadEnv, job, version string, archive []byte) transfer.JobReport {
	t.Helper()
	applyUploads(e.s, "e-"+job, imageSession(job, version, archive))
	if r := put(t, e.s, job, 0, 0, archive, testSecret); r.status != 200 {
		t.Fatalf("put: %+v", r)
	}
	return waitPhase(t, e.s, job, transfer.PhaseDone, transfer.PhaseFailed)
}

// wantLayoutFiles is the layout of fixture f with the canonical index res
// describes: every file's rel_path with its content.
func wantLayoutFiles(t *testing.T, f ocitest.Fixture, res *transfer.ImageResult, dir string) map[string][]byte {
	t.Helper()
	want := map[string][]byte{
		"oci-layout": []byte(ociimage.OCILayoutJSON),
		"index.json": ociimage.LayoutIndexJSON(res.IndexDigest, res.IndexSize),
	}
	for h, b := range f.Blobs {
		want["blobs/sha256/"+h] = b
	}
	indexHex := strings.TrimPrefix(res.IndexDigest, "sha256:")
	idx, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", indexHex))
	if err != nil {
		t.Fatal(err)
	}
	if sha(idx) != indexHex || int64(len(idx)) != res.IndexSize {
		t.Fatal("index blob does not match the result")
	}
	want["blobs/sha256/"+indexHex] = idx
	return want
}

func TestUploadImageInstallsCanonicalLayout(t *testing.T) {
	e := newUploadEnv(t)
	f := ocitest.Image(t, "linux/amd64", "linux/arm64")
	j := uploadImage(t, e, "job-img", "v1", f.BuildxTar())
	if j.Phase != transfer.PhaseDone || j.Result == nil || j.Result.Image == nil {
		t.Fatalf("report: %+v", j)
	}
	img := j.Result.Image
	if !strings.HasPrefix(img.IndexDigest, "sha256:") || len(img.Platforms) != 2 ||
		img.Platforms[0].Platform != "linux/amd64" || img.Platforms[1].Platform != "linux/arm64" {
		t.Fatalf("image: %+v", img)
	}
	p0 := img.Platforms[0]
	if p0.ManifestDigest != "sha256:"+f.Platforms[0].ManifestHex || p0.ConfigDigest != "sha256:"+f.Platforms[0].ConfigHex ||
		p0.Layers != 1 || p0.Bytes <= 0 || p0.Created == "" || p0.Labels["org.opencontainers.image.title"] != "fixture" {
		t.Fatalf("platform: %+v", p0)
	}
	dir := imagePkgDir(e.bin, "v1")
	want := wantLayoutFiles(t, f, img, dir)
	if len(j.Result.Files) != len(want) {
		t.Fatalf("result files: %+v, want %d", j.Result.Files, len(want))
	}
	seen := map[string]bool{}
	for _, rf := range j.Result.Files {
		if seen[rf.RelPath] {
			t.Fatalf("result file %s listed twice", rf.RelPath)
		}
		seen[rf.RelPath] = true
		data, ok := want[rf.RelPath]
		if !ok || rf.Size != int64(len(data)) || rf.SHA256 != sha(data) {
			t.Fatalf("result file %+v", rf)
		}
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rf.RelPath)))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s on disk: %v", rf.RelPath, err)
		}
	}
	m, ok, err := readCatalogEntry(e.s.bin, "spk_job-img")
	if err != nil || !ok || m.Kind != pkgfmt.KindImage || m.ArchiveFormat != pkgfmt.FormatOCI || len(m.Files) != len(want) {
		t.Fatalf("manifest: %+v %v", m, err)
	}
	if !reflect.DeepEqual(m.Image, img) {
		t.Fatalf("manifest image: %+v, want %+v", m.Image, img)
	}
	inv, _ := e.s.PendingInventory()
	if inv == nil || len(*inv) != 1 || (*inv)[0].PackageID != "spk_job-img" || len((*inv)[0].Files) != len(want) {
		t.Fatalf("inventory: %+v", inv)
	}
	for _, fi := range (*inv)[0].Files {
		if fi.Size != int64(len(want[fi.RelPath])) {
			t.Fatalf("inventory file %+v", fi)
		}
	}
	waitFor(t, func() bool { return !exists(filepath.Join(e.bin, stagingDirName, "job-img")) })
	// After a restart, the re-applied session finds the manifest and
	// reports the same result.
	e.s.Close()
	e2 := newUploadEnvAt(t, e.bin, e.mod, nil)
	applyUploads(e2.s, "e1", imageSession("job-img", "v1", f.BuildxTar()))
	if r := waitPhase(t, e2.s, "job-img", transfer.PhaseDone, transfer.PhaseFailed); r.Phase != transfer.PhaseDone ||
		!reflect.DeepEqual(r.Result.Image, img) || len(r.Result.Files) != len(want) {
		t.Fatalf("restored: %+v", r)
	}
}

func TestUploadImageRefusedArchiveCleansStaging(t *testing.T) {
	e := newUploadEnv(t)
	archive := ocitest.Tar(t,
		ocitest.Entry{Name: "oci-layout", Body: []byte(ociimage.OCILayoutJSON)},
		ocitest.Entry{Name: "blobs/sha256/link", Type: tar.TypeSymlink, Linkname: "/etc/passwd"},
	)
	j := uploadImage(t, e, "job-bad", "v1", archive)
	if j.Phase != transfer.PhaseFailed || j.ErrorCode != ociimage.CodeUnexpectedEntry || j.ErrorMessage != "image refused: "+ociimage.CodeUnexpectedEntry {
		t.Fatalf("report: %+v", j)
	}
	waitFor(t, func() bool { return !exists(filepath.Join(e.bin, stagingDirName, "job-bad")) })
	if exists(filepath.Join(e.bin, imagesDirName)) {
		t.Fatal("an images directory was created for a refused archive")
	}
	if exists(filepath.Join(e.bin, catalogDirName, "spk_job-bad.json")) {
		t.Fatal("manifest written for a refused archive")
	}
}

func TestUploadImageSessionValidation(t *testing.T) {
	cases := map[string]func(*transfer.UploadSession){
		"two files": func(u *transfer.UploadSession) {
			u.Package.Files = append(u.Package.Files, transfer.FileSpec{RelPath: "other.tar", Size: 1})
		},
		"other rel_path": func(u *transfer.UploadSession) {
			u.Package.Files[0].RelPath = "layout.tar"
			u.ExpectedSHA256 = nil
		},
		"zip format":        func(u *transfer.UploadSession) { u.Package.ArchiveFormat = pkgfmt.FormatZip },
		"no format":         func(u *transfer.UploadSession) { u.Package.ArchiveFormat = "" },
		"category":          func(u *transfer.UploadSession) { u.Package.Category = "chat" },
		"variant":           func(u *transfer.UploadSession) { u.Package.Variant = "cuda" },
		"platform":          func(u *transfer.UploadSession) { u.Package.Platform = pkgfmt.PlatformLinuxX8664 },
		"no version":        func(u *transfer.UploadSession) { u.Package.Version = "" },
		"unsafe name":       func(u *transfer.UploadSession) { u.Package.Name = ".images" },
		"oci for a binary":  func(u *transfer.UploadSession) { u.Package.Kind = pkgfmt.KindBinary },
		"zero size archive": func(u *transfer.UploadSession) { u.Package.Files[0].Size = 0 },
		"archive over the image limit": func(u *transfer.UploadSession) {
			u.Package.Files[0].Size = ociimage.DefaultLimits.MaxTotalBytes + 1
			u.ExpectedSHA256 = nil
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t)
			sess := imageSession("job-v", "v1", []byte("tar"))
			mutate(&sess)
			applyUploads(e.s, "e1", sess)
			j, _ := jobReport(e.s, "job-v")
			if j.Phase != transfer.PhaseFailed || j.ErrorCode != errUploadInvalidSession {
				t.Fatalf("report: %+v", j)
			}
			if exists(filepath.Join(e.bin, stagingDirName, "job-v")) {
				t.Fatal("staging created for an invalid session")
			}
		})
	}
}

// listBlobSums returns the SHA-256 of every blob in the content store below
// bin.
func listBlobSums(t *testing.T, bin string) []string {
	t.Helper()
	var sums []string
	shards, _ := os.ReadDir(filepath.Join(bin, filepath.FromSlash(blobShardsDir)))
	for _, sh := range shards {
		names, err := os.ReadDir(filepath.Join(bin, filepath.FromSlash(blobShardsDir), sh.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			sums = append(sums, n.Name())
		}
	}
	slices.Sort(sums)
	return sums
}

func TestUploadImageInterruptedInstallCompletesFromIntent(t *testing.T) {
	for name, crashAt := range map[string]int{"after the first rename": 0, "after the third rename": 2} {
		t.Run(name, func(t *testing.T) {
			bin, mod := t.TempDir(), t.TempDir()
			f := ocitest.Image(t, "linux/amd64", "linux/arm64")
			archive := f.BuildxTar()
			sess := imageSession("job-i", "v1", archive)
			e1 := newUploadEnvAt(t, bin, mod, nil)
			e1.s.opts.hooks.crashAfterRename = func(_ string, i int) bool { return i == crashAt }
			applyUploads(e1.s, "e1", sess)
			put(t, e1.s, "job-i", 0, 0, archive, testSecret)
			waitPhase(t, e1.s, "job-i", transfer.PhaseInstalling)
			waitFor(t, func() bool { return exists(filepath.Join(bin, stagingDirName, "job-i", intentFileName)) })
			e1.s.Close()
			if exists(filepath.Join(bin, catalogDirName, "spk_job-i.json")) {
				t.Fatal("manifest written despite the simulated crash")
			}

			// The restart finalizes from the intent: no bytes, no space.
			e2 := newUploadEnvAt(t, bin, mod, func(string) (uint64, error) { return 0, nil })
			applyUploads(e2.s, "e1", sess)
			j := waitPhase(t, e2.s, "job-i", transfer.PhaseDone, transfer.PhaseFailed)
			if j.Phase != transfer.PhaseDone || j.Result.Image == nil || len(j.Result.Image.Platforms) != 2 {
				t.Fatalf("recovery: %+v", j)
			}
			m, ok, _ := readCatalogEntry(e2.s.bin, "spk_job-i")
			if !ok || m.Image == nil || m.Image.IndexDigest != j.Result.Image.IndexDigest {
				t.Fatalf("manifest: %+v", m)
			}
			want := wantLayoutFiles(t, f, j.Result.Image, imagePkgDir(bin, "v1"))
			var placed []string
			for _, cf := range m.Files {
				got, err := os.ReadFile(filepath.Join(imagePkgDir(bin, "v1"), filepath.FromSlash(cf.RelPath)))
				if err != nil || !bytes.Equal(got, want[cf.RelPath]) || cf.SHA256 != sha(got) {
					t.Fatalf("%s: %v", cf.RelPath, err)
				}
				placed = append(placed, cf.SHA256)
			}
			if len(m.Files) != len(want) {
				t.Fatalf("manifest files: %d, want %d", len(m.Files), len(want))
			}
			waitFor(t, func() bool { return !exists(filepath.Join(bin, stagingDirName, "job-i")) })
			// No blob is orphaned: a sweep removes nothing and the store holds
			// exactly the placed files' blobs.
			if removed, err := e2.s.blobsFor(e2.s.bin).Sweep(); err != nil || removed != 0 {
				t.Fatalf("sweep removed %d (%v)", removed, err)
			}
			slices.Sort(placed)
			if got := listBlobSums(t, bin); !slices.Equal(got, placed) {
				t.Fatalf("blobs %v, want %v", got, placed)
			}
		})
	}
}

func TestUploadImageSharedBlobsDeduplicated(t *testing.T) {
	e := newUploadEnv(t)
	f1 := ocitest.Image(t, "linux/amd64")
	// Version 2 differs in its manifest only: config and layer are shared.
	f2 := f1.WithManifest(0, func(m map[string]any) {
		m["annotations"] = map[string]string{"org.opencontainers.image.revision": "2"}
	})
	if j := uploadImage(t, e, "job-1", "v1", f1.BuildxTar()); j.Phase != transfer.PhaseDone {
		t.Fatalf("v1: %+v", j)
	}
	if j := uploadImage(t, e, "job-2", "v2", f2.BuildxTar()); j.Phase != transfer.PhaseDone {
		t.Fatalf("v2: %+v", j)
	}
	layer := f1.Platforms[0].LayerHex
	blob := filepath.Join(e.bin, filepath.FromSlash(blobRel(layer)))
	a := filepath.Join(imagePkgDir(e.bin, "v1"), "blobs", "sha256", layer)
	b := filepath.Join(imagePkgDir(e.bin, "v2"), "blobs", "sha256", layer)
	if !sameFile(t, a, blob) || !sameFile(t, b, blob) {
		t.Fatal("the shared layer is not one blob")
	}
	if n := linkCountOf(t, blob); n != 3 {
		t.Fatalf("layer blob link count %d, want 3 (the blob and two packages)", n)
	}
	if n := strings.Count(strings.Join(listBlobSums(t, e.bin), ","), layer); n != 1 {
		t.Fatalf("layer blob present %d times", n)
	}
}

func TestDeleteImagePackage(t *testing.T) {
	e := newUploadEnv(t)
	f1 := ocitest.Image(t, "linux/amd64")
	f2 := f1.WithManifest(0, func(m map[string]any) {
		m["annotations"] = map[string]string{"org.opencontainers.image.revision": "2"}
	})
	if j := uploadImage(t, e, "job-1", "v1", f1.BuildxTar()); j.Phase != transfer.PhaseDone {
		t.Fatalf("v1: %+v", j)
	}
	j2 := uploadImage(t, e, "job-2", "v2", f2.BuildxTar())
	if j2.Phase != transfer.PhaseDone {
		t.Fatalf("v2: %+v", j2)
	}
	applyDelete(t, e.s, "job-del", "spk_job-1")
	if r, _ := jobReport(e.s, "job-del"); r.Phase != transfer.PhaseDone {
		t.Fatalf("delete: %+v", r)
	}
	if exists(imagePkgDir(e.bin, "v1")) {
		t.Fatal("the deleted version's layout survived")
	}
	if exists(filepath.Join(e.bin, catalogDirName, "spk_job-1.json")) {
		t.Fatal("the deleted version's manifest survived")
	}
	// The blobs only v1 used are released; v2's (the shared layer and
	// config included) stay.
	var keep []string
	for _, rf := range j2.Result.Files {
		keep = append(keep, rf.SHA256)
		if !exists(filepath.Join(imagePkgDir(e.bin, "v2"), filepath.FromSlash(rf.RelPath))) {
			t.Fatalf("v2 lost %s", rf.RelPath)
		}
	}
	slices.Sort(keep)
	keep = slices.Compact(keep)
	if got := listBlobSums(t, e.bin); !slices.Equal(got, keep) {
		t.Fatalf("blobs %v, want %v", got, keep)
	}
	// Deleting the last version leaves no images directory behind.
	applyDelete(t, e.s, "job-del2", "spk_job-2")
	if exists(filepath.Join(e.bin, imagesDirName)) {
		t.Fatal("an empty images directory survived")
	}
	if got := listBlobSums(t, e.bin); len(got) != 0 {
		t.Fatalf("blobs left: %v", got)
	}
}

// TestDeleteRefusesImageManifestOutsideItsLayout: an image manifest whose
// files are not layout files is not deleted.
func TestDeleteRefusesImageManifestOutsideItsLayout(t *testing.T) {
	s, bin, _ := newTestServer(t)
	write(t, filepath.Join(bin, imagesDirName, "img", "v1", "other"), 3)
	if err := writeCatalogEntry(s.bin, catalogEntry{ID: "spk_i", Kind: pkgfmt.KindImage, Name: "img", Version: "v1", ArchiveFormat: pkgfmt.FormatOCI, Files: []catalogFile{{RelPath: "other", Size: 3}}}); err != nil {
		t.Fatal(err)
	}
	applyDelete(t, s, "job-1", "spk_i")
	if r, _ := jobReport(s, "job-1"); r.Phase != transfer.PhaseFailed {
		t.Fatalf("delete: %+v", r)
	}
	if !exists(filepath.Join(bin, imagesDirName, "img", "v1", "other")) {
		t.Fatal("a file outside the image layout was removed")
	}
}

func TestPackageDirImage(t *testing.T) {
	root, rel, err := packageDir(pkgfmt.KindImage, "", "agent-codex", "v1", "")
	if err != nil || root != rootBinaries || rel != ".images/agent-codex/v1" {
		t.Fatalf("image: %q %q %v", root, rel, err)
	}
	for _, c := range []struct{ cat, name, ver, variant string }{
		{"", "agent-codex", "", ""},
		{"chat", "agent-codex", "v1", ""},
		{"", "agent-codex", "v1", "cuda"},
		{"", "..", "v1", ""},
		{"", "agent-codex", "../x", ""},
	} {
		if _, _, err := packageDir(pkgfmt.KindImage, c.cat, c.name, c.ver, c.variant); err == nil {
			t.Errorf("packageDir(image, %q, %q, %q, %q) accepted", c.cat, c.name, c.ver, c.variant)
		}
	}
}

func TestValidImageLayoutRel(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for rel, want := range map[string]bool{
		"oci-layout": true, "index.json": true, "blobs/sha256/" + h: true,
		"image.tar": false, "blobs/sha256/" + h[:63]: false, "blobs/sha256/" + strings.ToUpper(h): false,
		"blobs/sha512/" + h: false, "blobs/sha256": false, "x/index.json": false,
	} {
		if got := validImageLayoutRel(rel); got != want {
			t.Errorf("validImageLayoutRel(%q) = %v", rel, got)
		}
	}
}

// TestImagePackagesStayOutOfBinaryWalks: with an image installed, the
// rescan lists it once, from its manifest, and the adopt pass leaves its
// files as they are (links into the content store already).
func TestImagePackagesStayOutOfBinaryWalks(t *testing.T) {
	e := newUploadEnv(t)
	if j := uploadImage(t, e, "job-img", "v1", ocitest.Image(t, "linux/amd64").BuildxTar()); j.Phase != transfer.PhaseDone {
		t.Fatalf("upload: %+v", j)
	}
	if err := e.s.adoptCatalog(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.s.rescan()
	inv, _ := e.s.PendingInventory()
	if inv == nil || len(*inv) != 1 || (*inv)[0].PackageID != "spk_job-img" {
		t.Fatalf("inventory: %+v", inv)
	}
	if entries := listCatalog(e.s.bin); len(entries) != 1 || entries[0].Kind != pkgfmt.KindImage {
		t.Fatalf("catalog: %+v", entries)
	}
}

// TestExtractRefusesImagePackages: an image's blobs are deduplicated by the
// content store already; an extract never takes an image package.
func TestExtractRefusesImagePackages(t *testing.T) {
	x := transfer.Extract{
		JobID: "sjb_x", Packages: []string{"spk_a", "spk_b"}, Files: []string{strings.Repeat("a", 64)},
		Shared: transfer.PackageSpec{
			ID: "spk_s", Kind: pkgfmt.KindImage, Name: "img", Version: "v1", ArchiveFormat: pkgfmt.FormatOCI,
			Files: []transfer.FileSpec{{RelPath: "oci-layout", Size: 1, SHA256: strings.Repeat("a", 64)}},
		},
	}
	if _, f := validateExtract(x); f == nil {
		t.Fatal("an image extract was accepted")
	}
}

// TestUploadImageReservesSpaceForItsLayout: an image needs twice its
// archive's size (the archive and its layout in staging), plus the margin.
func TestUploadImageReservesSpaceForItsLayout(t *testing.T) {
	archive := ocitest.Image(t, "linux/amd64").BuildxTar()
	need := 2*int64(len(archive)) + diskspace.SafetyMargin(2*int64(len(archive)))
	for name, c := range map[string]struct {
		free int64
		ok   bool
	}{"one byte short": {need - 1, false}, "exactly": {need, true}} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnvAt(t, t.TempDir(), t.TempDir(), func(string) (uint64, error) { return uint64(c.free), nil })
			applyUploads(e.s, "e1", imageSession("job-s", "v1", archive))
			j, _ := jobReport(e.s, "job-s")
			if failed := j.Phase == transfer.PhaseFailed && j.ErrorCode == errUploadNoSpace; failed == c.ok {
				t.Fatalf("report: %+v", j)
			}
		})
	}
}

// TestUploadImageRereadsAfterStopBeforeIntent: a stop after the layout was
// (partly) written and before the install's intent keeps the staged archive;
// the restart reads it again into a fresh layout and installs it.
func TestUploadImageRereadsAfterStopBeforeIntent(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	archive := ocitest.Image(t, "linux/amd64").BuildxTar()
	root, err := os.OpenRoot(bin)
	if err != nil {
		t.Fatal(err)
	}
	staged := stagingDirName + "/job-r/files/0"
	if err := root.MkdirAll(stagingDirName+"/job-r/files", 0o700); err != nil {
		t.Fatal(err)
	}
	rf, err := resumable.OpenIn(root, staged)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write(archive); err != nil {
		t.Fatal(err)
	}
	if err := rf.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	_ = rf.Close()
	// What a stopped read left: a partial layout.
	if err := root.MkdirAll(stagingDirName+"/job-r/layout/blobs/sha256", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(stagingDirName+"/job-r/layout/blobs/sha256/stray.tmp", []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = root.Close()
	e := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e.s, "e1", imageSession("job-r", "v1", archive))
	j := waitPhase(t, e.s, "job-r", transfer.PhaseDone, transfer.PhaseFailed)
	if j.Phase != transfer.PhaseDone || j.Result.Image == nil {
		t.Fatalf("report: %+v", j)
	}
	if exists(filepath.Join(imagePkgDir(bin, "v1"), "blobs", "sha256", "stray.tmp")) {
		t.Fatal("the stale layout's file was installed")
	}
}

// TestUploadImageLeftAfterInterruptedInstallIsUndone: an image job that
// leaves the document after its install stopped part-way has its partial
// layout removed and its blobs swept.
func TestUploadImageLeftAfterInterruptedInstallIsUndone(t *testing.T) {
	bin, mod := t.TempDir(), t.TempDir()
	archive := ocitest.Image(t, "linux/amd64").BuildxTar()
	e1 := newUploadEnvAt(t, bin, mod, nil)
	e1.s.opts.hooks.crashAfterRename = func(_ string, i int) bool { return i == 2 }
	applyUploads(e1.s, "e1", imageSession("job-u", "v1", archive))
	put(t, e1.s, "job-u", 0, 0, archive, testSecret)
	waitPhase(t, e1.s, "job-u", transfer.PhaseInstalling)
	waitFor(t, func() bool { return exists(filepath.Join(bin, stagingDirName, "job-u", intentFileName)) })
	e1.s.Close()
	if !exists(filepath.Join(imagePkgDir(bin, "v1"), imageIndexFile)) {
		t.Fatal("the interrupted install placed nothing")
	}

	e2 := newUploadEnvAt(t, bin, mod, nil)
	applyUploads(e2.s, "e2")
	waitFor(t, func() bool { return !exists(filepath.Join(bin, stagingDirName, "job-u")) })
	if exists(imagePkgDir(bin, "v1")) {
		t.Fatal("the partial layout survived")
	}
	waitFor(t, func() bool { return len(listBlobSums(t, bin)) == 0 })
	if exists(filepath.Join(bin, imagesDirName)) {
		t.Fatal("an empty images directory survived the undo")
	}
}

// TestImageReadFailureClassifies: a refused archive keeps its code, a full
// volume during the layout write is upload.no_space, anything else
// upload.io_failed; no message quotes the error.
func TestImageReadFailureClassifies(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		code string
	}{
		"refused":   {&ociimage.ImageError{Code: ociimage.CodeDigestMismatch}, ociimage.CodeDigestMismatch},
		"full":      {fmt.Errorf("ociimage: layout write failed: %w", syscall.ENOSPC), errUploadNoSpace},
		"path full": {&os.PathError{Op: "write", Path: "/secret/x", Err: syscall.ENOSPC}, errUploadNoSpace},
		"other":     {errors.New("boom /secret/x"), errUploadIOFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := imageReadFailure(c.err)
			if f.code != c.code || strings.Contains(f.msg, "secret") || strings.Contains(f.msg, "boom") {
				t.Fatalf("failure %+v, want code %s", f, c.code)
			}
		})
	}
}

func TestValidImageIntentRefusesDuplicates(t *testing.T) {
	h := strings.Repeat("ab", 32)
	in := installIntent{Image: &transfer.ImageResult{IndexDigest: "sha256:" + h}, Files: []intentFile{
		{RelPath: "oci-layout", Size: 1, SHA256: h},
		{RelPath: "blobs/sha256/" + h, Size: 1, SHA256: h},
	}}
	if !validImageIntent(&in) {
		t.Fatal("a valid intent was refused")
	}
	in.Files = append(in.Files, intentFile{RelPath: "blobs/sha256/" + h, Size: 1, SHA256: h})
	if validImageIntent(&in) {
		t.Fatal("an intent listing a file twice was accepted")
	}
	in.Files = in.Files[:2]
	in.Files[1].SHA256 = strings.Repeat("cd", 32)
	if validImageIntent(&in) {
		t.Fatal("a blob whose SHA-256 is not its name was accepted")
	}
}
