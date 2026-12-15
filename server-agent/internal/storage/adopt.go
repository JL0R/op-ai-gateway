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
			slog.Warn("storage: adopting packages into the content store left files as they were", "error", err)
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
		return fmt.Errorf("storage: %d package files could not be adopted: %w", p.failed, p.first)
	}
	return nil
}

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

// root adopts the packages of one storage root.
func (p *adoptPass) root(name string, root *os.Root) error {
	blobs := p.s.blobsFor(root)
	entries := listCatalog(root)
	if len(entries) == 0 {
		return nil
	}
	for _, e := range entries {
		p.s.removeAdoptLeftovers(root, e.ID)
	}
	if !blobs.linksWork() {
		slog.Debug("storage: the storage directory has no hard links; its packages stay plain files", "root", name)
		return nil
	}
	for _, e := range entries {
		if pn, _, err := packageDir(e.Kind, e.Category, e.Name, e.Version, e.Variant); err != nil || pn != name {
			continue
		}
		_, rels, ok := e.fileRels()
		if !ok {
			continue
		}
		for i, f := range e.Files {
			if err := p.file(name, root, blobs, e.ID, f, rels[i]); err != nil {
				return err
			}
		}
	}
	return nil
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
		slog.Debug("storage: a package file is in use; adopting it later", "file", rel, "reason", err)
	case err != nil:
		slog.Debug("storage: adopting a package file failed", "file", rel, "error", err)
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
	if sum != cf.SHA256 {
		slog.Debug("storage: a package file does not match its manifest; leaving it as it is", "file", rel)
		return false, nil
	}
	if ok, err := p.blobMatches(rootName, root, blobs, rel, sum); !ok || err != nil {
		return false, err
	}
	p.markVerified(rootName, sum)
	p.s.installLocked(func() { linked, err = p.s.adoptVerified(root, blobs, id, cf, rel, hashed) })
	return linked, err
}

// hashCandidate returns the file's SHA-256 and the identity it was hashed
// at, or a nil FileInfo when there is nothing to adopt: the file is missing
// or not a regular file, has another size than recorded, or already is its
// blob with the recorded mtime. The file is closed again before the caller
// renames anything over it (Windows refuses a rename over an open file).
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

// blobMatches reports whether replacing the verified file at rel with a link
// to the blob of sum keeps its bytes: true when the blob is absent (the file
// becomes the blob), already is the file, has another size (damaged, Adopt
// replaces it with the file), or holds bytes of sum (hashed once per pass).
// A blob of the right size with other bytes is never linked: that would
// replace a verified file with damaged bytes.
func (p *adoptPass) blobMatches(rootName string, root *os.Root, blobs *blobStore, rel, sum string) (bool, error) {
	blob := blobRel(sum)
	if _, done := p.verified[[2]string{rootName, sum}]; done {
		return true, nil
	}
	f, bi, err := openRegular(root, blob)
	if err != nil {
		return true, nil // absent, or not a regular file: Adopt decides
	}
	defer f.Close()
	if fi, err := root.Lstat(rel); err != nil || fi.Size() != bi.Size() || blobs.sameFile(rel, blob) {
		return true, nil
	}
	if h := p.s.opts.hooks.onAdoptHash; h != nil {
		h(blob)
	}
	got, err := hashReader(p.ctx, io.NewSectionReader(f, 0, bi.Size()))
	if err != nil {
		return false, err
	}
	if got != sum {
		slog.Warn("storage: a blob does not match its SHA-256; keeping the package file instead of linking it", "blob", blob)
		return false, nil
	}
	return true, nil
}

// markVerified records the blob of sum as checked once blobMatches allowed
// the adoption: the verified file at hand is it or becomes it, or the blob's
// bytes were hashed.
func (p *adoptPass) markVerified(rootName, sum string) {
	if p.verified == nil {
		p.verified = map[[2]string]struct{}{}
	}
	p.verified[[2]string{rootName, sum}] = struct{}{}
}

// adoptVerified adopts the file at rel after its hash matched cf, unless the
// package was deleted or its record changed, or the file is no longer the one
// hashed (identity, size or mtime differ; the next pass looks again). Then
// it refreshes the manifest's mtime of the file. Runs under installLocked.
func (s *Server) adoptVerified(root *os.Root, blobs *blobStore, id string, cf catalogFile, rel string, hashed os.FileInfo) (bool, error) {
	e, ok, err := readCatalogEntry(root, id)
	if err != nil || !ok {
		return false, nil
	}
	i := slices.IndexFunc(e.Files, func(f catalogFile) bool { return f.RelPath == cf.RelPath })
	if i < 0 || e.Files[i].SHA256 != cf.SHA256 || e.Files[i].Size != cf.Size {
		return false, nil
	}
	li, err := root.Lstat(rel)
	if err != nil || !os.SameFile(li, hashed) || li.Size() != hashed.Size() || !li.ModTime().Equal(hashed.ModTime()) {
		return false, nil
	}
	if err := blobs.Adopt(rel, cf.SHA256); err != nil {
		return false, err
	}
	if err := refreshManifestMTime(root, e, i, rel); err != nil {
		return false, err
	}
	return blobs.sameFile(rel, blobRel(cf.SHA256)), nil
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
// never touched). Runs the check and removal under the install lock, after
// re-reading the manifest.
func (s *Server) removeAdoptLeftovers(root *os.Root, id string) {
	s.installLocked(func() {
		e, ok, err := readCatalogEntry(root, id)
		if err != nil || !ok {
			return
		}
		_, rels, valid := e.fileRels()
		if !valid {
			return
		}
		for _, tmp := range adoptLeftovers(rels) {
			if err := root.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Debug("storage: removing a leftover adopt link failed", "file", tmp, "error", err)
			}
		}
	})
}

// adoptLeftovers returns the temporary adopt paths of a package's files,
// less any path the package lists itself.
func adoptLeftovers(rels []string) []string {
	own := make(map[string]struct{}, len(rels))
	for _, rel := range rels {
		own[rel] = struct{}{}
	}
	out := make([]string, 0, len(rels))
	for _, rel := range rels {
		if _, listed := own[adoptTempRel(rel)]; !listed {
			out = append(out, adoptTempRel(rel))
		}
	}
	return out
}
