// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"sync"
)

// blobStore is the content store of one storage root: every package file is
// a hard link to .blobs/sha256/<aa>/<sha256>, so byte-identical files of any
// packages in the root exist once on disk. A blob is the agent's own verified
// staged file renamed into the store; it is written once and never opened
// for writing again, and a package path linked to it is never truncated.
//
// Where links do not work (a filesystem without hardlinks, or an inode at its
// link limit) the package path holds a regular file as before the store
// existed; the dedup of that file is lost, nothing else changes.
//
// Place, Unplace, Release and Sweep are serialized by mu, so a sweep never
// removes a blob that a Place has found present and is about to link.
type blobStore struct {
	root *os.Root
	mu   sync.Mutex

	// link makes newname a hard link to oldname (os.Root.Link; tests inject
	// failures).
	link func(root *os.Root, oldname, newname string) error
	// beforeLink runs inside Place right before the link (tests only).
	beforeLink func(finalRel string)
	// crashBeforeLink, when it returns true, makes Place stop after a new
	// blob was renamed into the store and before the link, as if the
	// process had died there (tests only).
	crashBeforeLink func(finalRel string) bool
}

// errBlobSimulatedCrash is returned by Place when crashBeforeLink fired.
var errBlobSimulatedCrash = errors.New("storage: simulated crash before the blob link")

var errInvalidBlobSum = errors.New("storage: invalid blob SHA-256")

func newBlobStore(root *os.Root) *blobStore {
	return &blobStore{root: root, link: (*os.Root).Link}
}

// blobRel is the root-relative path of the blob holding bytes with the given
// SHA-256 (lowercase hex, already validated).
func blobRel(sum string) string {
	return blobsDirName + "/sha256/" + sum[:2] + "/" + sum
}

// Place puts the staged file at finalRel as a link to the blob of sum, which
// must be the SHA-256 the agent itself computed for the staged bytes. When
// the blob is absent the staged file becomes the blob; when it is present the
// staged file is dropped once the link exists. The parent of finalRel must
// exist.
//
// Crash safety: the install writes its intent (with every file's SHA-256)
// before the first Place. A stop after a new blob was renamed into the store
// and before the link leaves the staged file gone and the blob holding its
// bytes; the job's recovery (recoverFile) finds the blob of the intended
// SHA-256, hashes it, and calls Place again with the staged file absent,
// which links the final path from the blob. Sweep keeps every blob a staging
// intent names, so that blob survives until the recovery ran or the staging
// was discarded.
func (b *blobStore) Place(stagedRel, finalRel, sum string) error {
	if !pkgfmt.ValidSHA256(sum) {
		return errInvalidBlobSum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	blob := blobRel(sum)
	fi, err := b.root.Lstat(blob)
	switch {
	case err == nil && fi.Mode().IsRegular():
		return b.linkExisting(blob, stagedRel, finalRel)
	case err == nil:
		return errNotRegular
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := b.root.MkdirAll(path.Dir(blob), 0o700); err != nil {
		return err
	}
	if err := b.root.Rename(stagedRel, blob); err != nil {
		return err
	}
	if b.crashBeforeLink != nil && b.crashBeforeLink(finalRel) {
		return errBlobSimulatedCrash
	}
	return b.linkNew(blob, stagedRel, finalRel)
}

// linkNew links finalRel to a blob that was the staged file a moment ago.
// Where links do not work the blob is renamed to finalRel instead (it is the
// staged file); on any other failure it goes back to staging.
func (b *blobStore) linkNew(blob, stagedRel, finalRel string) error {
	err := b.linkBlob(blob, finalRel)
	if err == nil {
		return nil
	}
	if canStoreRegular(err) {
		logLinkFallback(finalRel, err)
		if err = b.root.Rename(blob, finalRel); err == nil {
			return nil
		}
	}
	if rerr := b.root.Rename(blob, stagedRel); rerr != nil {
		slog.Warn("storage: returning a blob to staging failed", "error", rerr)
	}
	return err
}

// linkExisting links finalRel to a blob that was present already and drops
// the staged file once the link exists. Where links do not work the staged
// file becomes finalRel as a regular file; when the staged file is absent
// (the recovery of an interrupted Place) the blob's bytes are copied. On any
// other failure the staged file stays where it is.
func (b *blobStore) linkExisting(blob, stagedRel, finalRel string) error {
	_, serr := b.root.Lstat(stagedRel)
	staged := serr == nil
	err := b.linkBlob(blob, finalRel)
	switch {
	case err == nil:
		if staged {
			if rerr := b.root.Remove(stagedRel); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				slog.Warn("storage: dropping a staged file after linking its blob failed", "error", rerr)
			}
		}
		return nil
	case !canStoreRegular(err):
		return err
	}
	logLinkFallback(finalRel, err)
	if staged {
		return b.root.Rename(stagedRel, finalRel)
	}
	return b.copyBlob(blob, stagedRel, finalRel)
}

func (b *blobStore) linkBlob(blob, finalRel string) error {
	if b.beforeLink != nil {
		b.beforeLink(finalRel)
	}
	return b.link(b.root, blob, finalRel)
}

// canStoreRegular reports whether a link failure is one where the package
// path may hold a regular file instead: links unsupported between the two
// paths, or the blob at its link limit.
func canStoreRegular(err error) bool {
	return fsx.IsLinkUnsupported(err) || fsx.IsLinkLimit(err)
}

// logLinkFallback records that a file is stored without dedup, so a lost
// dedup can be diagnosed.
func logLinkFallback(finalRel string, err error) {
	slog.Debug("storage: hardlinking a package file to its blob failed; storing a regular file", "file", finalRel, "reason", err)
}

// copyBlob writes the blob's bytes into a fresh file at stagedRel (inside the
// job's staging, so an interrupted copy never leaves a partial file in the
// layout) and renames it to finalRel.
func (b *blobStore) copyBlob(blob, stagedRel, finalRel string) (err error) {
	if err := b.root.Remove(stagedRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := b.root.MkdirAll(path.Dir(stagedRel), 0o700); err != nil {
		return err
	}
	src, err := b.root.Open(blob)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := b.root.OpenFile(stagedRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = b.root.Remove(stagedRel)
		}
	}()
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return b.root.Rename(stagedRel, finalRel)
}

// Unplace undoes a Place for a rolled-back install. A package path linked to
// the blob is unlinked; when that leaves the blob without any other link, the
// blob goes back to stagedRel as the job's file. A regular package path is
// moved back to stagedRel. Staging files are reopened for writing (a resumed
// upload truncates to its checkpoint), so staging never receives an inode
// that anything else links: the job's file then stays absent instead.
func (b *blobStore) Unplace(finalRel, stagedRel, sum string) error {
	if !pkgfmt.ValidSHA256(sum) {
		return errInvalidBlobSum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	blob := blobRel(sum)
	if b.sameFile(finalRel, blob) {
		if err := b.root.Remove(finalRel); err != nil {
			return err
		}
		if n, err := linkCountAt(b.root, blob); err == nil && n == 1 && b.absent(stagedRel) {
			return b.root.Rename(blob, stagedRel)
		}
		return nil
	}
	if n, err := linkCountAt(b.root, finalRel); err != nil || n != 1 {
		return b.root.Remove(finalRel)
	}
	return b.root.Rename(finalRel, stagedRel)
}

// Release removes one package path (unlink only; the blob and every other
// link keep the bytes). An absent path is not an error.
func (b *blobStore) Release(finalRel string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.root.Remove(finalRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Sweep removes every blob that no package path links any more (link count
// 1) and the shard directories it empties. A blob that a staging intent
// names is kept (an interrupted install recovers from it); when any intent is
// unreadable nothing is removed, since it may name any blob.
func (b *blobStore) Sweep() (removed int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keep, ok := pendingBlobSums(b.root)
	if !ok {
		slog.Debug("storage: an install intent is unreadable; skipping the blob sweep")
		return 0, nil
	}
	top := blobsDirName + "/sha256"
	shards, err := readDirNames(b.root, top)
	if err != nil {
		return 0, err
	}
	for _, shard := range shards {
		n, serr := b.sweepShard(top+"/"+shard, shard, keep)
		removed += n
		if serr != nil && err == nil {
			err = serr
		}
		_ = b.root.Remove(top + "/" + shard) // only when empty
	}
	return removed, err
}

// sweepShard removes the unlinked blobs of one shard directory.
func (b *blobStore) sweepShard(dir, shard string, keep map[string]struct{}) (removed int, err error) {
	names, err := readDirNames(b.root, dir)
	if err != nil {
		return 0, err
	}
	for _, n := range names {
		if _, pending := keep[n]; pending || !pkgfmt.ValidSHA256(n) || n[:2] != shard {
			continue
		}
		count, cerr := linkCountAt(b.root, dir+"/"+n)
		if cerr != nil || count != 1 {
			continue
		}
		if rerr := b.root.Remove(dir + "/" + n); rerr != nil {
			if err == nil {
				err = rerr
			}
			continue
		}
		removed++
	}
	return removed, err
}

// pendingBlobSums returns the SHA-256 of every file named by an install
// intent in the root's staging. ok is false when an intent exists but cannot
// be read.
func pendingBlobSums(root *os.Root) (map[string]struct{}, bool) {
	jobs, err := readDirNames(root, stagingDirName)
	if err != nil {
		return nil, false
	}
	keep := map[string]struct{}{}
	for _, job := range jobs {
		raw, err := root.ReadFile(stagingDirName + "/" + job + "/" + intentFileName)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var in installIntent
		if err != nil || json.Unmarshal(raw, &in) != nil {
			return nil, false
		}
		for _, f := range in.Files {
			keep[f.SHA256] = struct{}{}
		}
	}
	return keep, true
}

// readDirNames lists dir below root; an absent dir lists nothing.
func readDirNames(root *os.Root, dir string) ([]string, error) {
	d, err := root.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Readdirnames(-1)
}

// linkCountAt returns the link count of the regular file rel (an error for
// anything else).
func linkCountAt(root *os.Root, rel string) (uint64, error) {
	f, _, err := openRegular(root, rel)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return fsx.LinkCount(f)
}

// sameFile reports whether two paths below the root are the same regular
// file. It compares opened handles, which carry the file identity on every
// platform.
func (b *blobStore) sameFile(a, c string) bool {
	fa, ai, err := openRegular(b.root, a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fc, ci, err := openRegular(b.root, c)
	if err != nil {
		return false
	}
	defer fc.Close()
	return os.SameFile(ai, ci)
}

func (b *blobStore) absent(rel string) bool {
	_, err := b.root.Lstat(rel)
	return errors.Is(err, os.ErrNotExist)
}
