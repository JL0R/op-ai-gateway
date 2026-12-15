// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"strings"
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
// Place, Unplace, Adopt, Release, Sweep and SweepSums are serialized by mu,
// so a sweep never removes a blob that a Place has found present and is about
// to link.
type blobStore struct {
	root *os.Root
	mu   sync.Mutex

	// link makes newname a hard link to oldname (os.Root.Link; tests inject
	// failures).
	link func(root *os.Root, oldname, newname string) error
	// countLinks returns a regular file's link count (linkCountAt; tests
	// inject failures).
	countLinks func(root *os.Root, rel string) (uint64, error)
	// rename replaces a package file with its blob's link in Adopt
	// (os.Root.Rename; tests inject the failure of a file in use).
	rename func(root *os.Root, oldname, newname string) error
	// inUse classifies a failed Adopt rename as a file in use
	// (fsx.IsFileInUse; tests inject one for a Unix error).
	inUse func(error) bool
	// copyData copies a blob's bytes in copyBlob (io.Copy; tests inject a
	// stop part-way).
	copyData func(dst io.Writer, src io.Reader) (int64, error)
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
	return &blobStore{root: root, link: (*os.Root).Link, countLinks: linkCountAt, rename: (*os.Root).Rename, inUse: fsx.IsFileInUse, copyData: io.Copy}
}

// blobRel is the root-relative path of the blob holding bytes with the given
// SHA-256 (lowercase hex, already validated).
func blobRel(sum string) string {
	return blobShardsDir + "/" + sum[:2] + "/" + sum
}

// blobShardsDir holds the store's shard directories (<aa>).
const blobShardsDir = blobsDirName + "/sha256"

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
		if !b.wrongSize(fi, stagedRel) {
			return b.linkExisting(blob, stagedRel, finalRel)
		}
		// Damaged: the verified staged file replaces it. Packages that
		// still link the old inode keep it; the inventory reports their
		// size mismatch.
		slog.Warn("storage: a blob's size differs from the verified file; replacing the blob", "blob", blob)
		if err := b.root.Remove(blob); err != nil {
			return err
		}
	case err == nil:
		return errNotRegular
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	return b.placeNew(blob, stagedRel, finalRel)
}

// placeNew renames the staged file into the store as the blob and links
// finalRel to it.
func (b *blobStore) placeNew(blob, stagedRel, finalRel string) error {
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

// wrongSize reports whether the staged file is present and its size differs
// from the blob's (blob is the blob's Lstat): bytes of one SHA-256 have one
// size, so the blob is damaged. An absent staged file (the recovery, which
// hashed the blob) compares nothing.
func (b *blobStore) wrongSize(blob os.FileInfo, stagedRel string) bool {
	si, err := b.root.Lstat(stagedRel)
	return err == nil && si.Size() != blob.Size()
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

// copyBlob writes the blob's bytes into a fresh file next to stagedRel
// (copyTempRel, inside the job's staging) and renames it to finalRel. A stop
// part-way leaves a partial file only at that temporary path: never in the
// layout, and never at the staged path, so the recovery still finds the
// staged file absent and verifies the intact blob; the next copy replaces the
// leftover.
func (b *blobStore) copyBlob(blob, stagedRel, finalRel string) (err error) {
	tmp := copyTempRel(stagedRel)
	if err := b.root.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := b.root.MkdirAll(path.Dir(tmp), 0o700); err != nil {
		return err
	}
	src, err := b.root.Open(blob)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := b.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = b.root.Remove(tmp)
		}
	}()
	_, err = b.copyData(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return b.root.Rename(tmp, finalRel)
}

// Unplace undoes a Place for a rolled-back install. A package path linked to
// the blob is unlinked; when that leaves the blob without any other link and
// no other job's staging intent names it, the blob goes back to stagedRel as
// the job's file (an intent of another job means an interrupted install
// recovers from that blob, so it stays in the store). A regular package path
// is moved back to stagedRel; one whose link count cannot be read is kept and
// the error returned (it may be the job's only copy). Staging files are
// reopened for writing (a resumed upload truncates to its checkpoint), so
// staging never receives an inode that anything else links: the job's file
// then stays absent instead.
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
		if b.mayReclaim(blob, stagedRel) {
			return b.root.Rename(blob, stagedRel)
		}
		return nil
	}
	n, err := b.countLinks(b.root, finalRel)
	switch {
	case err != nil:
		return err
	case n > 1:
		return b.root.Remove(finalRel)
	}
	return b.root.Rename(finalRel, stagedRel)
}

// mayReclaim reports whether a rollback may take the blob back into its
// job's staging at stagedRel: nothing else links it, the staged path is free
// and no other job's intent names it.
func (b *blobStore) mayReclaim(blob, stagedRel string) bool {
	if n, err := b.countLinks(b.root, blob); err != nil || n != 1 || !b.absent(stagedRel) {
		return false
	}
	others, ok := pendingBlobSums(b.root, stagingJobOf(stagedRel))
	if !ok {
		return false
	}
	_, named := others[path.Base(blob)]
	return !named
}

// stagingJobOf returns the job directory name of a staging path
// (.staging/<job>/...), or "" for any other path.
func stagingJobOf(stagedRel string) string {
	rest, ok := strings.CutPrefix(stagedRel, stagingDirName+"/")
	if !ok {
		return ""
	}
	job, _, _ := strings.Cut(rest, "/")
	return job
}

// adoptTempSuffix names the temporary link Adopt places next to a package
// file before renaming it over the file. A leftover (a stop between the link
// and the rename) is removed by the next adopt pass and by the package's
// delete.
const adoptTempSuffix = ".op-adopt"

// adoptTempRel is where Adopt links the blob before the rename.
func adoptTempRel(finalRel string) string { return finalRel + adoptTempSuffix }

// errAdoptBusy is returned by Adopt when the rename over the package file
// failed because the file is in use (fsx.IsFileInUse: on Windows, another
// process holds it open without sharing delete access; os.Root.Rename uses
// POSIX semantics and the agent's own handles share delete, so serving does
// not block it). The file is left as it was, and a later pass tries again.
var errAdoptBusy = errors.New("storage: the package file could not be replaced now")

// Adopt makes a package file that predates the store (a plain file at
// finalRel, whose bytes the caller verified to have SHA-256 sum) a link to
// the blob of sum. When the blob is absent the file itself becomes the blob
// (a link, the file's inode is unchanged); when it is present as another
// inode a link to the blob is placed at adoptTempRel(finalRel) and renamed
// over finalRel, so finalRel always names a complete file. A blob whose size
// differs from the file is damaged and is replaced by the file. Where links
// do not work the file stays as it is and Adopt returns nil; a failed rename
// leaves the file unchanged and returns errAdoptBusy when the file is in use,
// the rename's error otherwise. A file that already is the
// blob is left alone. A present blob of the right size is trusted: the
// caller checks its bytes before (adoptPass.blobMatches).
func (b *blobStore) Adopt(finalRel, sum string) error {
	if !pkgfmt.ValidSHA256(sum) {
		return errInvalidBlobSum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fi, err := b.root.Lstat(finalRel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errNotRegular
	}
	blob := blobRel(sum)
	bi, err := b.root.Lstat(blob)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return b.adoptAsBlob(blob, finalRel)
	case err != nil:
		return err
	case !bi.Mode().IsRegular():
		return errNotRegular
	case b.sameFile(finalRel, blob):
		return nil
	case bi.Size() != fi.Size():
		slog.Warn("storage: a blob's size differs from a verified package file; replacing the blob", "blob", blob)
		if err := b.root.Remove(blob); err != nil {
			return err
		}
		return b.adoptAsBlob(blob, finalRel)
	}
	return b.adoptReplace(blob, finalRel)
}

// adoptAsBlob links the package file at finalRel into the store as the blob.
func (b *blobStore) adoptAsBlob(blob, finalRel string) error {
	if err := b.root.MkdirAll(path.Dir(blob), 0o700); err != nil {
		return err
	}
	err := b.link(b.root, finalRel, blob)
	if err != nil && canStoreRegular(err) {
		logLinkFallback(finalRel, err)
		return nil
	}
	return err
}

// adoptReplace replaces the package file at finalRel with a link to the
// blob: link next to it, then rename over it.
func (b *blobStore) adoptReplace(blob, finalRel string) error {
	tmp := adoptTempRel(finalRel)
	if err := b.root.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := b.link(b.root, blob, tmp); err != nil {
		if canStoreRegular(err) {
			logLinkFallback(finalRel, err)
			return nil
		}
		return err
	}
	if err := b.rename(b.root, tmp, finalRel); err != nil {
		if rerr := b.root.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			slog.Debug("storage: removing an adopt link failed", "file", finalRel, "error", rerr)
		}
		if b.inUse(err) {
			return fmt.Errorf("%w: %w", errAdoptBusy, err)
		}
		return err
	}
	return nil
}

// ReplaceDamagedBlob makes the package file at finalRel, whose bytes the
// caller verified to have SHA-256 sum, the blob of sum in place of a blob of
// the same size whose bytes do not match (damaged is that blob's FileInfo
// from when it was hashed). Packages still linking the damaged inode keep it;
// drift and the copy target's verification report them. When the blob is no
// longer the damaged inode (a sweep or an install changed it meanwhile)
// nothing happens and a later pass looks again. Where links do not work the
// damaged blob is still removed and the file stays a plain file.
func (b *blobStore) ReplaceDamagedBlob(finalRel, sum string, damaged os.FileInfo) error {
	if !pkgfmt.ValidSHA256(sum) {
		return errInvalidBlobSum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fi, err := b.root.Lstat(finalRel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errNotRegular
	}
	blob := blobRel(sum)
	bi, err := b.root.Lstat(blob)
	if err != nil || !os.SameFile(bi, damaged) {
		return nil
	}
	slog.Warn("storage: a blob does not match its SHA-256; replacing it with a verified package file", "blob", blob)
	if err := b.root.Remove(blob); err != nil {
		return err
	}
	return b.adoptAsBlob(blob, finalRel)
}

// linkProbeName is the file linksWork links to test the volume; it lives in
// .blobs beside the shard directory, where no sweep looks.
const linkProbeName = ".link-probe"

// linksWork reports whether the store's volume supports hard links at all,
// by linking a fresh probe file inside .blobs. It is false only for a link
// failure that means no hardlinks (fsx.IsLinkUnsupported); any other failure
// leaves the answer to the per-file attempts.
func (b *blobStore) linksWork() bool {
	probe := blobsDirName + "/" + linkProbeName
	link := probe + ".link"
	_ = b.root.Remove(link)
	_ = b.root.Remove(probe)
	defer func() {
		_ = b.root.Remove(link)
		_ = b.root.Remove(probe)
	}()
	if err := b.root.MkdirAll(blobsDirName, 0o700); err != nil {
		return true
	}
	if err := b.root.WriteFile(probe, nil, 0o600); err != nil {
		return true
	}
	err := b.link(b.root, probe, link)
	return err == nil || !fsx.IsLinkUnsupported(err)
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
	keep, ok := b.sweepKeep()
	if !ok {
		return 0, nil
	}
	shards, err := readDirNames(b.root, blobShardsDir)
	if err != nil {
		return 0, err
	}
	for _, shard := range shards {
		n, serr := b.sweepShard(blobShardsDir+"/"+shard, shard, keep)
		removed += n
		if serr != nil && err == nil {
			err = serr
		}
		_ = b.root.Remove(blobShardsDir + "/" + shard) // only when empty
	}
	return removed, err
}

// SweepSums is Sweep for the blobs of the given SHA-256 only (the files a
// delete released), so a delete costs its own files, not the whole store.
// Other orphans wait for the sweep at start.
func (b *blobStore) SweepSums(sums []string) (removed int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keep, ok := b.sweepKeep()
	if !ok {
		return 0, nil
	}
	for _, sum := range sums {
		if !pkgfmt.ValidSHA256(sum) {
			continue
		}
		gone, rerr := b.sweepBlob(blobRel(sum), sum, keep)
		if gone {
			removed++
			_ = b.root.Remove(path.Dir(blobRel(sum))) // only when empty
		}
		if rerr != nil && err == nil {
			err = rerr
		}
	}
	return removed, err
}

// sweepKeep returns the blobs the staging intents name; ok is false (logged)
// when an intent is unreadable and nothing may be swept.
func (b *blobStore) sweepKeep() (map[string]struct{}, bool) {
	keep, ok := pendingBlobSums(b.root, "")
	if !ok {
		slog.Debug("storage: an install intent is unreadable; skipping the blob sweep")
	}
	return keep, ok
}

// sweepShard removes the unlinked blobs of one shard directory.
func (b *blobStore) sweepShard(dir, shard string, keep map[string]struct{}) (removed int, err error) {
	names, err := readDirNames(b.root, dir)
	if err != nil {
		return 0, err
	}
	for _, n := range names {
		if !pkgfmt.ValidSHA256(n) || n[:2] != shard {
			continue
		}
		gone, rerr := b.sweepBlob(dir+"/"+n, n, keep)
		if gone {
			removed++
		}
		if rerr != nil && err == nil {
			err = rerr
		}
	}
	return removed, err
}

// sweepBlob removes the blob at rel when no package path links it (link
// count 1) and no intent in keep names its SHA-256. An absent or unreadable
// blob is left alone.
func (b *blobStore) sweepBlob(rel, sum string, keep map[string]struct{}) (bool, error) {
	if _, pending := keep[sum]; pending {
		return false, nil
	}
	count, err := b.countLinks(b.root, rel)
	if err != nil || count != 1 {
		return false, nil
	}
	if err := b.root.Remove(rel); err != nil {
		return false, err
	}
	return true, nil
}

// pendingBlobSums returns the SHA-256 of every file named by an install
// intent in the root's staging, except the intent of the job directory
// exceptJob ("" = none). ok is false when an intent exists but cannot be
// read.
func pendingBlobSums(root *os.Root, exceptJob string) (map[string]struct{}, bool) {
	jobs, err := readDirNames(root, stagingDirName)
	if err != nil {
		return nil, false
	}
	keep := map[string]struct{}{}
	for _, job := range jobs {
		if job == exceptJob {
			continue
		}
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

// copyTempRel is where copyBlob writes, next to the staged path: a stop
// part-way leaves a partial file there, never at the staged path itself.
func copyTempRel(stagedRel string) string { return stagedRel + ".blobcopy" }
