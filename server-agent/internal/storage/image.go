// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"slices"
	"strings"
)

// imageArchiveRel is the rel_path of an image package's one upload file: the
// tar of an OCI image layout (archive format oci).
const imageArchiveRel = "image.tar"

// imageLayoutDirName is the directory inside a job's staging that
// finalizeImage writes the canonical layout into.
const imageLayoutDirName = "layout"

// Layout file names of an image package, relative to its package directory.
const (
	imageLayoutFile = "oci-layout"
	imageIndexFile  = "index.json"
	imageBlobsDir   = "blobs/sha256/"
)

// validImageLayoutRel reports whether rel is a file of a canonical OCI image
// layout: oci-layout, index.json or blobs/sha256/<64 lowercase hex>.
func validImageLayoutRel(rel string) bool {
	if rel == imageLayoutFile || rel == imageIndexFile {
		return true
	}
	h, ok := strings.CutPrefix(rel, imageBlobsDir)
	return ok && pkgfmt.ValidSHA256(h)
}

// stageImage runs finalizeImage for finalize and records the layout files
// and the image on the session. It reports false when finalize is to stop:
// shutdown or the job leaving aborted the read (the staged archive is kept,
// so a restart finalizes again from staging), or the archive was refused or
// unreadable (the session failed).
func (s *Server) stageImage(u *uploadSession) bool {
	files, img, f := finalizeImage(u)
	if s.isClosing() || u.isGone() {
		return false
	}
	if f != nil {
		u.mu.Lock()
		u.failLocked(f.code, f.msg)
		u.mu.Unlock()
		s.space.Release(u.jobID)
		return false
	}
	u.mu.Lock()
	u.layout, u.image = files, img
	u.mu.Unlock()
	return true
}

// finalizeImage reads the staged OCI archive (files/0) with
// ociimage.ReadArchive into .staging/<job>/layout of the binaries root and
// returns the layout's files for the shared install path (rel_path relative
// to the package directory, size and SHA-256) and the image's index and
// platforms. A refused archive is its *ociimage.ImageError's code, a full
// volume upload.no_space, anything else upload.io_failed (imageReadFailure).
// A layout an earlier run left (it stopped before
// the install's intent) is removed first and read again. The staged archive
// stays until the staging goes: a stop before the intent finalizes again
// from it, without asking for the bytes again.
func finalizeImage(u *uploadSession) ([]installFile, *transfer.ImageResult, *jobFailure) {
	ioFail := &jobFailure{errUploadIOFailed, "image could not be read"}
	dir := u.staging + "/" + imageLayoutDirName
	if err := u.root.RemoveAll(dir); err != nil {
		slog.Warn("storage: removing a stale image layout failed", "job", u.jobID, "error", logErr(err))
		return nil, nil, ioFail
	}
	img, err := readStagedImage(u, dir)
	if err != nil {
		f := imageReadFailure(err)
		if f.code == errUploadIOFailed && !u.srv.isClosing() && !u.isGone() {
			slog.Warn("storage: image archive read failed", "job", u.jobID, "error", logErr(err))
		}
		return nil, nil, f
	}
	files, err := layoutFiles(u, dir, img)
	if err != nil {
		slog.Warn("storage: image layout unreadable", "job", u.jobID, "error", logErr(err))
		return nil, nil, ioFail
	}
	return files, imageResult(img), nil
}

// imageReadFailure is the job failure of a failed archive read: a refused
// archive is its *ociimage.ImageError's code, a full volume (the layout
// write's OS error) upload.no_space, anything else upload.io_failed.
func imageReadFailure(err error) *jobFailure {
	var ie *ociimage.ImageError
	switch {
	case errors.As(err, &ie):
		return &jobFailure{ie.Code, "image refused: " + ie.Code}
	case isNoSpace(err):
		return &jobFailure{errUploadNoSpace, "not enough free space for the image layout"}
	}
	return &jobFailure{errUploadIOFailed, "image could not be read"}
}

// readStagedImage opens the staged archive as the session's running
// inspection (so Close or the job leaving aborts the read) and reads it into
// dir.
func readStagedImage(u *uploadSession, dir string) (ociimage.Image, error) {
	f, err := u.root.Open(u.files[0].staged)
	if err != nil {
		return ociimage.Image{}, err
	}
	u.mu.Lock()
	u.inspecting = f
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.inspecting = nil
		u.mu.Unlock()
		_ = f.Close()
	}()
	if u.srv.isClosing() {
		return ociimage.Image{}, errors.New("storage: closing")
	}
	return ociimage.ReadArchive(u.srv.ctx, f, u.root, dir, ociimage.DefaultLimits)
}

// layoutFiles lists the canonical layout ReadArchive wrote into dir as
// install files: oci-layout and index.json (hashed here), then every blob
// (the index and each platform's manifest, config and layers, once each, in
// hex order) with its verified digest as its SHA-256.
func layoutFiles(u *uploadSession, dir string, img ociimage.Image) ([]installFile, error) {
	hexes := []string{strings.TrimPrefix(img.IndexDigest, "sha256:")}
	for _, p := range img.Platforms {
		for _, d := range append([]ociimage.Descriptor{p.Manifest, p.Config}, p.Layers...) {
			hexes = append(hexes, strings.TrimPrefix(d.Digest, "sha256:"))
		}
	}
	slices.Sort(hexes)
	hexes = slices.Compact(hexes)
	rels := make([]string, 0, 2+len(hexes))
	rels = append(rels, imageLayoutFile, imageIndexFile)
	for _, h := range hexes {
		rels = append(rels, imageBlobsDir+h)
	}
	files := make([]installFile, 0, len(rels))
	for _, rel := range rels {
		f, err := layoutInstallFile(u, dir, rel)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// layoutInstallFile is the install file of the layout file rel below dir: a
// regular file whose SHA-256 is its blob name, or is hashed here for
// oci-layout and index.json.
func layoutInstallFile(u *uploadSession, dir, rel string) (installFile, error) {
	if !validImageLayoutRel(rel) {
		return installFile{}, errors.New("storage: invalid image layout path")
	}
	staged := dir + "/" + rel
	fi, err := u.root.Lstat(staged)
	if err != nil {
		return installFile{}, err
	}
	if !fi.Mode().IsRegular() {
		return installFile{}, errNotRegular
	}
	sum, isBlob := strings.CutPrefix(rel, imageBlobsDir)
	if !isBlob {
		if sum, err = hashFile(u.srv.ctx, u.root, staged, sha256.New()); err != nil {
			return installFile{}, err
		}
	}
	return installFile{rel: rel, staged: staged, size: fi.Size(), sum: sum}, nil
}

// imageResult is the wire form of an image read from an archive.
func imageResult(img ociimage.Image) *transfer.ImageResult {
	r := &transfer.ImageResult{IndexDigest: img.IndexDigest, IndexSize: img.IndexSize, Platforms: make([]transfer.ImagePlatform, 0, len(img.Platforms))}
	for _, p := range img.Platforms {
		r.Platforms = append(r.Platforms, transfer.ImagePlatform{
			Platform: p.Platform.String(), ManifestDigest: p.Manifest.Digest, ConfigDigest: p.Config.Digest,
			Bytes: p.Bytes(), Layers: len(p.Layers), Labels: p.Labels, Created: p.Created,
		})
	}
	return r
}

// intentLayout is the install files of an interrupted image install: the
// intent's layout files, staged below the job's layout directory.
func intentLayout(staging string, in *installIntent) []installFile {
	files := make([]installFile, 0, len(in.Files))
	for _, f := range in.Files {
		files = append(files, installFile{rel: f.RelPath, staged: staging + "/" + imageLayoutDirName + "/" + f.RelPath, size: f.Size, sum: f.SHA256})
	}
	return files
}

// validImageIntent reports whether an image install's intent describes a
// layout: an image, and every file a distinct layout file with a valid
// SHA-256 (a blob's being its name).
func validImageIntent(in *installIntent) bool {
	if in.Image == nil || len(in.Files) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(in.Files))
	for _, f := range in.Files {
		h, isBlob := strings.CutPrefix(f.RelPath, imageBlobsDir)
		if _, dup := seen[f.RelPath]; dup || !validImageLayoutRel(f.RelPath) || !pkgfmt.ValidSHA256(f.SHA256) || f.Size < 0 || (isBlob && h != f.SHA256) {
			return false
		}
		seen[f.RelPath] = struct{}{}
	}
	return true
}

// imageManifestResult is the job result of an installed image package's
// manifest. The job's own files are its upload (image.tar) until finalize
// read the layout, so only the manifest's files can be reported.
func imageManifestResult(e catalogEntry) (*transfer.JobResult, bool) {
	if e.Image == nil {
		return nil, false
	}
	res := &transfer.JobResult{Image: e.Image}
	for _, f := range e.Files {
		if !validImageLayoutRel(f.RelPath) {
			return nil, false
		}
		res.Files = append(res.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	return res, true
}

// ownsPackageDir reports whether a package of kind owns its whole package
// directory (a model, an image layout) rather than sharing it (a binary's
// per-name directory).
func ownsPackageDir(kind string) bool {
	return kind == pkgfmt.KindModel || kind == pkgfmt.KindImage
}

// removeEmptyImageParents removes an image package's .images/<name> and
// .images once its package directory is gone and they are empty (a
// non-empty one stays). Other kinds have nothing above their package
// directory to remove.
func removeEmptyImageParents(root *os.Root, kind, pkgDir string) {
	if kind != pkgfmt.KindImage {
		return
	}
	_ = root.Remove(path.Dir(pkgDir))
	_ = root.Remove(imagesDirName)
}
