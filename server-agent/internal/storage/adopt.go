// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"slices"
)

// startAdopt runs adoptCatalog once in the background after New: hashing a
// storage directory of large models takes long, and neither the start nor
// serving waits for it. Close cancels it through s.ctx and waits for it.
func (s *Server) startAdopt() {
	if s.opts.hooks.noStartupAdopt {
		return
	}
	s.wg.Add(1) // New: Close cannot have started yet
	go func() {
		defer s.wg.Done()
		err := s.adoptCatalog(s.ctx)
		switch {
		case errors.Is(err, context.Canceled):
			slog.Debug("storage: adopting packages into the content store stopped; the next start continues")
		case err != nil:
			slog.Warn("storage: adopting packages into the content store left files as they were", "error", logErr(err))
		}
		if h := s.opts.hooks.adoptDone; h != nil {
			h(err)
		}
	}()
}

// adoptCatalog moves the package files that predate the content store into
// it: every catalogued file whose bytes match its manifest (size and
// SHA-256, hashed afresh) becomes a link to its blob (blobStore.Adopt), so
// identical files of different packages end up as one inode. A file whose
// inode changed gets its manifest mtime refreshed, so serving keeps trusting
// the recorded hash. Leftover temporary links of an interrupted pass
// (adoptTempSuffix) are removed first.
//
// Each file is hashed without any lock and adopted under the install lock
// (the lock of installs, deletes and undos), after re-reading its manifest
// and checking that the file is still the one hashed; so a package deleted
// or changed meanwhile is left alone, and installs and deletes wait for one
// file's link and rename at most, never for a hash. A file that is missing,
// has another size or other bytes is left as it is (drift reports it). The
// pass is idempotent: a file that already is its blob with the recorded mtime
// is not hashed again. It stops when ctx is done, leaving every file intact,
// and the next pass continues. Per-file failures do not stop it; they are
// counted and returned together at the end.
func (s *Server) adoptCatalog(ctx context.Context) error {
	p := &adoptPass{s: s, ctx: ctx}
	for _, name := range []string{rootBinaries, rootModels} {
		root := s.rootByName(name)
		if root == nil {
			continue
		}
		if err := p.root(name, root); err != nil {
			return err
		}
	}
	if p.linked > 0 {
		slog.Info("storage: linked package files into the content store", "count", p.linked)
	}
	if p.failed > 0 {
		return &adoptIncompleteError{failed: p.failed, first: logErr(p.first)}
	}
	return nil
}

// adoptIncompleteError is the summary of an adopt pass whose files did not
// all adopt: the count and the first failure's class (logErr), never a
// path, so startAdopt's log line may carry its text (fsx.Classed).
type adoptIncompleteError struct {
	failed int
	first  string
}

func (e *adoptIncompleteError) Error() string {
	return fmt.Sprintf("storage: %d package files could not be adopted (first: %s)", e.failed, e.first)
}

// PathFreeClass is the error's text: built from a count and a class only.
func (e *adoptIncompleteError) PathFreeClass() string { return e.Error() }

// adoptPass is the state of one adoptCatalog run.
type adoptPass struct {
	s   *Server
	ctx context.Context
	// verified holds the blobs (by root name and SHA-256) whose bytes this
	// pass checked or created, so a pre-existing blob is hashed at most once
	// before files are replaced by links to it.
	verified map[[2]string]struct{}
	linked   int
	failed   int
	first    error
}

// root adopts the packages of one storage root. The blobs that removed
// leftover links alone held are swept when it returns.
func (p *adoptPass) root(name string, root *os.Root) error {
	blobs := p.s.blobsFor(root)
	entries := ownEntries(listCatalog(root), name)
	if len(entries) == 0 {
		return nil
	}
	var released []string
	defer func() { sweepReleasedSums(blobs, released) }()
	for _, e := range entries {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		released = append(released, p.s.removeAdoptLeftovers(root, e.ID)...)
	}
	if !blobs.linksWork() {
		slog.Debug("storage: the storage directory has no hard links; its packages stay plain files", "root", name)
		return nil
	}
	for _, e := range entries {
		_, rels, _ := e.fileRels()
		for i, f := range e.Files {
			if err := p.file(name, root, blobs, e.ID, f, rels[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownEntries keeps the manifests whose coordinates belong to the root name
// and whose file paths are valid.
func ownEntries(entries []catalogEntry, name string) []catalogEntry {
	return slices.DeleteFunc(entries, func(e catalogEntry) bool {
		pn, _, err := packageDir(e.Kind, e.Category, e.Name, e.Version, e.Variant)
		_, _, ok := e.fileRels()
		return err != nil || pn != name || !ok
	})
}

// sweepReleasedSums sweeps the blobs of sums (the files whose leftover adopt
// link was removed): a blob that only such a link held is no longer linked.
func sweepReleasedSums(blobs *blobStore, sums []string) {
	if len(sums) == 0 {
		return
	}
	removed, err := blobs.SweepSums(sums)
	if err != nil {
		slog.Debug("storage: sweeping the blobs of leftover adopt links failed", "error", logErr(err))
	}
	if removed > 0 {
		slog.Debug("storage: removed blobs only leftover adopt links held", "count", removed)
	}
}

// file adopts one package file. It returns only ctx's error; any other
// failure is counted (a busy file only logged) and the pass goes on.
func (p *adoptPass) file(rootName string, root *os.Root, blobs *blobStore, id string, cf catalogFile, rel string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	linked, err := p.adoptFile(rootName, root, blobs, id, cf, rel)
	switch {
	case p.ctx.Err() != nil:
		return p.ctx.Err()
	case errors.Is(err, errAdoptBusy):
		slog.Debug("storage: a package file is in use; adopting it later", "package", id)
	case err != nil:
		slog.Debug("storage: adopting a package file failed", "package", id, "error", logErr(err))
		p.failed++
		if p.first == nil {
			p.first = err
		}
	case linked:
		p.linked++
	}
	return nil
}

// adoptFile hashes the file at rel and, when it matches its manifest record
// cf, adopts it under the install lock. linked reports that it is a link to
// its blob now.
func (p *adoptPass) adoptFile(rootName string, root *os.Root, blobs *blobStore, id string, cf catalogFile, rel string) (linked bool, err error) {
	if !pkgfmt.ValidSHA256(cf.SHA256) {
		return false, nil
	}
	hashed, sum, err := p.hashCandidate(root, blobs, cf, rel)
	if err != nil || hashed == nil {
		return false, err
	}
	if h := p.s.opts.hooks.afterAdoptHash; h != nil {
		h(rel)
	}
	if sum != cf.SHA256 {
		slog.Warn("storage: a package file does not match its manifest's SHA-256; leaving it as it is", "package", id)
		return false, nil
	}
	verdict, damaged, err := p.checkBlob(rootName, root, blobs, rel, sum)
	if err != nil {
		return false, err
	}
	p.s.installLocked(func() { linked, err = p.s.adoptVerified(root, blobs, id, cf, rel, hashed, damaged) })
	// Linked, the blob is the verified file (or the blob checked before).
	if linked || verdict == blobTrusted {
		p.markVerified(rootName, sum)
	}
	return linked, err
}

// hashCandidate returns the file's SHA-256 and the identity it was hashed
// at, or a nil FileInfo when there is nothing to adopt: the file is missing
// or not a regular file, has another size than recorded, or already is its
// blob with the recorded mtime. The file is closed again before the caller
// renames anything over it.
func (p *adoptPass) hashCandidate(root *os.Root, blobs *blobStore, cf catalogFile, rel string) (os.FileInfo, string, error) {
	f, fi, err := openRegular(root, rel)
	if err != nil {
		return nil, "", nil
	}
	defer f.Close()
	if fi.Size() != cf.Size {
		return nil, "", nil
	}
	if fi.ModTime().UnixNano() == cf.MTimeNS && blobs.sameFile(rel, blobRel(cf.SHA256)) {
		return nil, "", nil
	}
	if h := p.s.opts.hooks.onAdoptHash; h != nil {
		h(rel)
	}
	sum, err := hashReader(p.ctx, io.NewSectionReader(f, 0, fi.Size()))
	if err != nil {
		return nil, "", err
	}
	return fi, sum, nil
}

// blobVerdict is what checkBlob found out about the blob of a verified file.
type blobVerdict int

const (
	// blobUnchecked: the blob was not hashed (absent, not a regular file,
	// already the file, of another size, or the file changed meanwhile);
	// Adopt decides, and nothing is learned about the blob's bytes.
	blobUnchecked blobVerdict = iota
	// blobTrusted: the blob holds bytes of its SHA-256 (hashed by this
	// pass, now or before).
	blobTrusted
	// blobDamaged: the blob has the file's size but other bytes.
	blobDamaged
)

// checkBlob decides whether replacing the verified file at rel with a link
// to the blob of sum keeps its bytes. A blob of the file's size that this
// pass has not verified is hashed (once per pass); one whose bytes do not
// match is blobDamaged, returned with its FileInfo, and is replaced by the
// file rather than linked over it.
func (p *adoptPass) checkBlob(rootName string, root *os.Root, blobs *blobStore, rel, sum string) (blobVerdict, os.FileInfo, error) {
	blob := blobRel(sum)
	if _, done := p.verified[[2]string{rootName, sum}]; done {
		return blobTrusted, nil, nil
	}
	f, bi, err := openRegular(root, blob)
	if err != nil {
		return blobUnchecked, nil, nil
	}
	defer f.Close()
	if fi, err := root.Lstat(rel); err != nil || fi.Size() != bi.Size() || blobs.sameFile(rel, blob) {
		return blobUnchecked, nil, nil
	}
	if h := p.s.opts.hooks.onAdoptHash; h != nil {
		h(blob)
	}
	got, err := hashReader(p.ctx, io.NewSectionReader(f, 0, bi.Size()))
	switch {
	case err != nil:
		return blobUnchecked, nil, err
	case got != sum:
		return blobDamaged, bi, nil
	}
	return blobTrusted, nil, nil
}

// markVerified records the blob of sum as holding verified bytes: its bytes
// were hashed, or the verified file at hand is it now.
func (p *adoptPass) markVerified(rootName, sum string) {
	if p.verified == nil {
		p.verified = map[[2]string]struct{}{}
	}
	p.verified[[2]string{rootName, sum}] = struct{}{}
}

// adoptVerified adopts the file at rel after its hash matched cf, unless the
// package was deleted or its record changed, or the file is no longer the one
// hashed (identity, size or mtime differ; the next pass looks again): through
// Adopt, or, when damaged is the FileInfo of a damaged blob, by replacing that
// blob with the file. Then it refreshes the manifest's mtime of the file.
// Runs under installLocked.
func (s *Server) adoptVerified(root *os.Root, blobs *blobStore, id string, cf catalogFile, rel string, hashed, damaged os.FileInfo) (bool, error) {
	e, i, ok := stillHashed(root, id, cf, rel, hashed)
	if !ok {
		return false, nil
	}
	var err error
	if damaged != nil {
		err = blobs.ReplaceDamagedBlob(rel, cf.SHA256, damaged)
	} else {
		err = blobs.Adopt(rel, cf.SHA256)
	}
	if err != nil {
		return false, err
	}
	if err := refreshManifestMTime(root, e, i, rel); err != nil {
		return false, err
	}
	return blobs.sameFile(rel, blobRel(cf.SHA256)), nil
}

// stillHashed re-reads package id's manifest and reports whether it still
// records file cf (same rel_path, SHA-256 and size; i is its index in e) and
// the file at rel is still the one hashed (identity, size and mtime).
func stillHashed(root *os.Root, id string, cf catalogFile, rel string, hashed os.FileInfo) (e catalogEntry, i int, ok bool) {
	e, found, err := readCatalogEntry(root, id)
	if err != nil || !found {
		return catalogEntry{}, 0, false
	}
	i = slices.IndexFunc(e.Files, func(f catalogFile) bool { return f.RelPath == cf.RelPath })
	if i < 0 || e.Files[i].SHA256 != cf.SHA256 || e.Files[i].Size != cf.Size {
		return catalogEntry{}, 0, false
	}
	li, err := root.Lstat(rel)
	if err != nil || !os.SameFile(li, hashed) || li.Size() != hashed.Size() || !li.ModTime().Equal(hashed.ModTime()) {
		return catalogEntry{}, 0, false
	}
	return e, i, true
}

// refreshManifestMTime records the current mtime of the file at rel (file i
// of e) in e's manifest when it differs: a file replaced by a link to its
// blob carries the blob's mtime.
func refreshManifestMTime(root *os.Root, e catalogEntry, i int, rel string) error {
	fi, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	mt := fi.ModTime().UnixNano()
	if e.Files[i].MTimeNS == mt {
		return nil
	}
	e.Files[i].MTimeNS = mt
	return writeCatalogEntry(root, e)
}

// removeAdoptLeftovers removes the temporary links an interrupted adopt pass
// left next to the files of package id (a path the package itself lists is
// never touched) and returns the SHA-256 of each file whose link it removed
// (the link was to that file's blob). Runs the check and removal under the
// install lock, after re-reading the manifest.
func (s *Server) removeAdoptLeftovers(root *os.Root, id string) (sums []string) {
	s.installLocked(func() {
		e, ok, err := readCatalogEntry(root, id)
		if err != nil || !ok {
			return
		}
		_, rels, valid := e.fileRels()
		if !valid {
			return
		}
		for _, i := range adoptLeftoverIndexes(rels) {
			if removeLeftover(root, id, adoptTempRel(rels[i])) {
				sums = append(sums, e.Files[i].SHA256)
			}
		}
	})
	return sums
}

// removeLeftover removes one leftover adopt link of package id and reports
// whether one was there.
func removeLeftover(root *os.Root, id, tmp string) bool {
	err := root.Remove(tmp)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("storage: removing a leftover adopt link failed", "package", id)
	}
	return err == nil
}

// adoptLeftovers returns the temporary adopt paths of a package's files,
// less any path the package lists itself.
func adoptLeftovers(rels []string) []string {
	idx := adoptLeftoverIndexes(rels)
	out := make([]string, 0, len(idx))
	for _, i := range idx {
		out = append(out, adoptTempRel(rels[i]))
	}
	return out
}

// adoptLeftoverIndexes returns the indexes of the files in rels whose
// temporary adopt path the package does not list itself.
func adoptLeftoverIndexes(rels []string) []int {
	own := make(map[string]struct{}, len(rels))
	for _, rel := range rels {
		own[rel] = struct{}{}
	}
	out := make([]int, 0, len(rels))
	for i, rel := range rels {
		if _, listed := own[adoptTempRel(rel)]; !listed {
			out = append(out, i)
		}
	}
	return out
}
