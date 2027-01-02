// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"slices"
	"strings"
)

// Error codes of an extract job.
const (
	errExtractFailed       = "extract.failed"
	errExtractFilesMissing = "extract.files_missing"
	errExtractNoSpace      = "extract.no_space"
)

const (
	// extractStagingPrefix names an extract's staging directory
	// (.staging/extract.<job>). The dot makes it no valid job id, so the
	// staging hygiene of uploads and imports (which acts on job ids only)
	// never removes it; recoverExtracts and the extract itself do.
	extractStagingPrefix = "extract."
	// extractIntentName is the extract's intent inside its staging: written
	// before the first change to the layout, removed with the staging once
	// the extract is complete or undone.
	extractIntentName = "extract.json"
	// extractOutcomeName is a done extract's report inside its staging,
	// kept (with nothing else) until the gateway acknowledges the outcome,
	// so a restart still reports it.
	extractOutcomeName = "outcome.json"
	// extractTempSuffix names the temporary link a repacked archive is
	// placed at before it is renamed over the package's archive.
	extractTempSuffix  = ".op-extract"
	maxExtractPackages = 64
	maxExtractFiles    = 1024
)

// errExtractSimulatedCrash, returned by testHooks.extractFault, makes the
// commit stop where it is, as if the process had died there (tests only).
var errExtractSimulatedCrash = errors.New("storage: simulated crash during an extract")

func extractFail(msg string) *jobFailure { return &jobFailure{errExtractFailed, msg} }

func extractMissing(msg string) *jobFailure { return &jobFailure{errExtractFilesMissing, msg} }

// extractOriginal is one package an extract takes files out of: its manifest
// before and after, and (a model) the root-relative paths of the files it
// loses, which are released only once every manifest is written.
type extractOriginal struct {
	Old      catalogEntry `json:"old"`
	New      catalogEntry `json:"new"`
	Released []string     `json:"released,omitempty"`
}

// extractIntent is what recoverExtracts needs to complete or undo an extract
// interrupted after its first change: the created shared package (nil when
// the shared package existed before) and every original's manifests.
type extractIntent struct {
	JobID     string            `json:"job_id"`
	Shared    *catalogEntry     `json:"shared,omitempty"`
	Originals []extractOriginal `json:"originals"`
}

// extractPlan is one extract job from its validation to its commit.
type extractPlan struct {
	ctx     context.Context // aborts hashing (Close)
	x       transfer.Extract
	root    *os.Root
	blobs   *blobStore
	staging string
	sums    map[string]bool
	// shared is the shared package's manifest: the existing one, or the one
	// to write (its mtimes are filled in once the files are placed).
	shared    catalogEntry
	originals []extractOriginal
	// sources are the link sources (root-relative) of a new model shared
	// package's files, by index; staged are the repacked archives in staging
	// of the binary originals, by index, and sharedStaged the new shared one.
	sources      []string
	staged       []string
	sharedStaged string
	// stagedVerified and sharedVerified are what the hashes of the present
	// blobs the staged archives deduplicate against found, before the commit
	// takes the install lock (blobStore.VerifyBlob; zero: nothing was read).
	stagedVerified []blobCheck
	sharedVerified blobCheck
	// placed remembers the blobs the commit linked (placedBlobs), so a
	// second archive of the same bytes is not hashed under the lock.
	placed placedBlobs
	// done: the extract completed before (a re-delivered document).
	done bool
}

// runExtract performs one extract: it plans it (a completed one reports done
// again, so a re-delivered document is harmless), prepares it outside the
// install lock (hashing the model files to link, repacking the archives into
// staging) and commits it under the install lock. A failure before the
// commit changed nothing; one during the commit is undone (rollbackExtract).
// The staging goes with the job, whatever its outcome, unless an undo
// failed (recoverExtracts retries it at the next start).
//
// A shutdown is no failure: an extract it stopped while it prepared (any
// preparation failure once the server is closing) or during its commit
// returns reported false and reports nothing, like an install. A
// preparation changed nothing; a stopped commit keeps its intent and
// staging, as a crash there would, and the next start completes or undoes
// it (recoverExtracts) before the job, still in the document, runs again.
func (s *Server) runExtract(x transfer.Extract) (rep transfer.JobReport, reported bool) {
	p, f := s.planExtract(x)
	if f == nil && p.done {
		return extractDoneReport(p), true
	}
	if f == nil {
		f = s.prepareExtract(p)
		defer s.space.Release(x.JobID)
		if f != nil && s.ctx.Err() != nil {
			f = errAborted
		}
	}
	if f == nil {
		s.installLocked(func() { f = s.commitExtract(p) })
	}
	if f == errSimulatedCrash {
		return transfer.JobReport{JobID: x.JobID, Phase: transfer.PhaseFailed, ErrorCode: f.code}, true
	}
	if p != nil && f != nil && !p.intentWritten() {
		removeExtractStaging(p.root, p.staging)
	}
	if f == errAborted {
		return transfer.JobReport{}, false
	}
	if f != nil {
		return transfer.JobReport{JobID: x.JobID, Phase: transfer.PhaseFailed, ErrorCode: f.code, ErrorMessage: f.msg}, true
	}
	return extractDoneReport(p), true
}

// intentWritten reports whether the plan's intent is still in staging (an
// undo that failed keeps it for recoverExtracts).
func (p *extractPlan) intentWritten() bool {
	_, err := p.root.Lstat(p.staging + "/" + extractIntentName)
	return err == nil
}

// validateExtract checks the extract's ids, files and shared package and
// returns the root name the packages live in.
func validateExtract(x transfer.Extract) (string, *jobFailure) {
	bad := extractFail("the extract request is invalid")
	sh := x.Shared
	rootName, _, err := packageDir(sh.Kind, sh.Category, sh.Name, sh.Version, sh.Variant)
	if err != nil || !validID(x.JobID) || !validID(sh.ID) || (sh.Platform != "" && !pkgfmt.ValidPlatform(sh.Platform)) {
		return "", bad
	}
	if sh.Kind == pkgfmt.KindImage {
		// The content store deduplicates an image's blobs already; an
		// image package is never shared or extracted from.
		return "", bad
	}
	if !validExtractIDs(x.Packages, sh.ID) || !validExtractSums(x.Files) {
		return "", bad
	}
	if x.Existing {
		return rootName, nil
	}
	if sh.Kind == pkgfmt.KindBinary {
		if len(sh.Files) != 1 || !validBinaryArchiveRel(sh.Version, sh.ArchiveFormat, sh.Files[0].RelPath) {
			return "", bad
		}
		want, err := archiveRel(sh.Name, sh.Version, sh.Variant, sh.Platform, pkgfmt.ArchiveExt(sh.ArchiveFormat))
		if err != nil || want != path.Join(rootBinaries, sh.Name, sh.Files[0].RelPath) {
			return "", bad
		}
		return rootName, nil
	}
	if !validSharedModelFiles(sh.Files, x.Files) {
		return "", bad
	}
	return rootName, nil
}

func validExtractIDs(ids []string, sharedID string) bool {
	if len(ids) == 0 || len(ids) > maxExtractPackages {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !validID(id) || id == sharedID || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func validExtractSums(sums []string) bool {
	if len(sums) == 0 || len(sums) > maxExtractFiles {
		return false
	}
	seen := map[string]bool{}
	for _, sum := range sums {
		if !pkgfmt.ValidSHA256(sum) || seen[sum] {
			return false
		}
		seen[sum] = true
	}
	return true
}

// validSharedModelFiles reports whether a new model shared package names
// every extracted content exactly once, at a valid and distinct rel_path.
func validSharedModelFiles(files []transfer.FileSpec, sums []string) bool {
	rels := make([]string, 0, len(files))
	for _, f := range files {
		rels = append(rels, f.RelPath)
	}
	if len(files) != len(sums) || checkRelPaths(rels) != "" {
		return false
	}
	seen := map[string]bool{}
	for _, f := range files {
		if !slices.Contains(sums, f.SHA256) || seen[f.SHA256] || f.Size < 0 {
			return false
		}
		seen[f.SHA256] = true
	}
	return true
}

// heldSums maps every content hash of a package to its first path: a model
// file's rel_path, or a binary archive entry's path. ok is false when a
// binary's archive manifest cannot be read.
func heldSums(e catalogEntry) (map[string]string, bool) {
	out := map[string]string{}
	keep := func(sum, p string) {
		if cur, ok := out[sum]; sum != "" && (!ok || p < cur) {
			out[sum] = p
		}
	}
	if e.Kind != pkgfmt.KindBinary {
		for _, f := range e.Files {
			keep(f.SHA256, f.RelPath)
		}
		return out, true
	}
	entries, ok := archiveEntries(e)
	if !ok {
		return nil, false
	}
	for _, en := range entries {
		if !en.Dir {
			keep(en.SHA256, en.Path)
		}
	}
	return out, true
}

func archiveEntries(e catalogEntry) ([]pkgfmt.Entry, bool) {
	var entries []pkgfmt.Entry
	if len(e.Entries) == 0 || json.Unmarshal(e.Entries, &entries) != nil {
		return nil, false
	}
	return entries, true
}

// planExtract validates the extract and reads the manifests it acts on. Every
// original holding all the files is a fresh extract; every original holding
// none of them, with the shared package in place, is a completed one (done).
// Anything in between is refused (extract.files_missing).
func (s *Server) planExtract(x transfer.Extract) (*extractPlan, *jobFailure) {
	rootName, f := validateExtract(x)
	if f != nil {
		return nil, f
	}
	root := s.rootByName(rootName)
	if root == nil {
		return nil, extractFail("the storage directory for this package kind is not configured")
	}
	p := &extractPlan{
		ctx: s.ctx, x: x, root: root, blobs: s.blobsFor(root), sums: map[string]bool{},
		staging: stagingDirName + "/" + extractStagingPrefix + x.JobID,
	}
	for _, sum := range x.Files {
		p.sums[sum] = true
	}
	all, none, f := p.readOriginals(rootName)
	if f != nil {
		return nil, f
	}
	present, f := p.readShared()
	switch {
	case f != nil:
		return nil, f
	case none && present:
		p.done = true
		return p, nil
	case !all || (present && !x.Existing):
		return nil, extractMissing("the packages do not all hold the files to extract")
	}
	if !x.Existing {
		if f := s.sharedDestinationFree(p); f != nil {
			return nil, f
		}
	}
	return p, nil
}

// readOriginals reads every original's manifest and reports whether all of
// them hold every file to extract, or none of them holds any.
func (p *extractPlan) readOriginals(rootName string) (all, none bool, _ *jobFailure) {
	all, none = true, true
	for _, id := range p.x.Packages {
		e, ok, err := readCatalogEntry(p.root, id)
		switch {
		case err != nil:
			return false, false, extractFail("a package manifest is unreadable")
		case !ok:
			return false, false, extractMissing("a package is not on this storage server")
		case e.Kind != p.x.Shared.Kind:
			return false, false, extractFail("the packages are of another kind than the shared package")
		}
		if _, _, err := deletableFiles(rootName, e); err != nil {
			return false, false, extractFail("a package manifest is unusable")
		}
		held, ok := heldSums(e)
		if !ok {
			return false, false, extractFail("a package's archive manifest is unreadable")
		}
		n := p.countHeld(held)
		all = all && n == len(p.sums)
		none = none && n == 0
		p.originals = append(p.originals, extractOriginal{Old: e})
	}
	return all, none, nil
}

func (p *extractPlan) countHeld(held map[string]string) int {
	n := 0
	for sum := range p.sums {
		if _, ok := held[sum]; ok {
			n++
		}
	}
	return n
}

// readShared reads the shared package's manifest: an existing one must hold
// every file; one to create reports present when a manifest of this job's
// shared package is already in place (an extract completed before).
func (p *extractPlan) readShared() (present bool, _ *jobFailure) {
	sh := p.x.Shared
	e, ok, err := readCatalogEntry(p.root, sh.ID)
	if err != nil {
		return false, extractFail("the shared package's manifest is unreadable")
	}
	if p.x.Existing {
		if !ok {
			return false, extractMissing("the shared package is not on this storage server")
		}
		if held, hok := heldSums(e); !hok || p.countHeld(held) != len(p.sums) {
			return false, extractMissing("the shared package does not hold every file to extract")
		}
		p.shared = e
		return true, nil
	}
	p.shared = catalogEntry{
		ID: sh.ID, Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version,
		Variant: sh.Variant, Platform: sh.Platform, ArchiveFormat: sh.ArchiveFormat,
	}
	if !ok {
		return false, nil
	}
	if !p.isPlannedShared(e) {
		return false, extractFail("a different package with the shared package's id exists")
	}
	p.shared = e
	return true, nil
}

// isPlannedShared reports whether e is the shared package this extract
// creates: same coordinates, holding every file (a model: exactly the
// planned files).
func (p *extractPlan) isPlannedShared(e catalogEntry) bool {
	sh := p.x.Shared
	if e.Kind != sh.Kind || e.Category != sh.Category || e.Name != sh.Name || e.Version != sh.Version ||
		e.Variant != sh.Variant || len(e.Files) != len(sh.Files) {
		return false
	}
	held, ok := heldSums(e)
	if !ok || p.countHeld(held) != len(p.sums) {
		return false
	}
	for i, f := range sh.Files {
		if e.Files[i].RelPath != f.RelPath {
			return false
		}
	}
	return true
}

// sharedDestinationFree checks that the new shared package's place in the
// layout is free, with the install's own rules (destinationFree).
func (s *Server) sharedDestinationFree(p *extractPlan) *jobFailure {
	sh := p.x.Shared
	_, pkgDir, _ := packageDir(sh.Kind, sh.Category, sh.Name, sh.Version, sh.Variant)
	j := &installJob{spec: sh, root: p.root, pkgDir: pkgDir}
	for _, f := range sh.Files {
		j.files = append(j.files, installFile{rel: f.RelPath})
	}
	if f := s.destinationFree(j); f != nil {
		return extractFail("the shared package's place in the storage layout is taken")
	}
	return nil
}

// sharedDir is the new shared package's directory below the root.
func (p *extractPlan) sharedDir() string {
	_, dir, _ := packageDir(p.shared.Kind, p.shared.Category, p.shared.Name, p.shared.Version, p.shared.Variant)
	return dir
}

// prepareExtract does the slow part of the extract without the install lock:
// models get every new shared file's link source verified (its SHA-256
// hashed afresh) and the originals' new manifests; binaries get every
// original repacked without the extracted entries, and the new shared
// archive built from the first original, all into staging. An existing
// shared package first has what the originals will rely on hashed
// (verifyExistingShared). Nothing in the layout changes.
func (s *Server) prepareExtract(p *extractPlan) *jobFailure {
	if p.x.Existing {
		if f := s.verifyExistingShared(p); f != nil {
			return f
		}
	}
	if p.x.Shared.Kind == pkgfmt.KindBinary {
		return s.prepareBinaryExtract(p)
	}
	return s.prepareModelExtract(p)
}

func (s *Server) prepareModelExtract(p *extractPlan) *jobFailure {
	for i := range p.originals {
		o := &p.originals[i]
		_, rels, _ := o.Old.fileRels()
		o.New = o.Old
		o.New.Files = nil
		for k, f := range o.Old.Files {
			if p.sums[f.SHA256] {
				o.Released = append(o.Released, rels[k])
				continue
			}
			o.New.Files = append(o.New.Files, f)
		}
		if len(o.New.Files) == 0 {
			return extractFail("a package would lose every file")
		}
	}
	if p.x.Existing {
		return nil
	}
	first := p.originals[0].Old
	_, rels, _ := first.fileRels()
	for _, f := range p.x.Shared.Files {
		src := rels[slices.IndexFunc(first.Files, func(cf catalogFile) bool { return cf.SHA256 == f.SHA256 })]
		if fl := s.verifyLinkSource(p, src, f.SHA256); fl != nil {
			return fl
		}
		p.sources = append(p.sources, src)
		p.shared.Files = append(p.shared.Files, catalogFile{RelPath: f.RelPath, Size: fileSize(first, f.SHA256), SHA256: f.SHA256})
	}
	return nil
}

func fileSize(e catalogEntry, sum string) int64 {
	for _, f := range e.Files {
		if f.SHA256 == sum {
			return f.Size
		}
	}
	return 0
}

// verifyLinkSource hashes what a new shared file will be linked to (the
// blob of sum when it exists, else the original's file at src): it must
// hold sum.
func (s *Server) verifyLinkSource(p *extractPlan, src, sum string) *jobFailure {
	target := src
	if fi, err := p.root.Lstat(blobRel(sum)); err == nil && fi.Mode().IsRegular() {
		target = blobRel(sum)
	}
	return s.hashMatches(p, target, sum, "a file to extract does not match its recorded SHA-256")
}

// verifyExistingShared hashes, before anything changes, what the originals
// will rely on once their copies are released: an existing shared model
// package's own file of every extracted SHA-256, an existing shared binary
// package's archive against its manifest. The manifest alone proves
// nothing: the shared package's copy may be a separate inode that was
// damaged at the same size, or removed, since it was last inventoried, and
// the originals' copies (and the blobs only they hold) would be gone.
func (s *Server) verifyExistingShared(p *extractPlan) *jobFailure {
	const msg = "the shared package does not hold the files it lists"
	_, rels, ok := p.shared.fileRels()
	if !ok {
		return extractFail("the shared package's manifest is unusable")
	}
	for k, f := range p.shared.Files {
		if p.shared.Kind != pkgfmt.KindBinary && !p.sums[f.SHA256] {
			continue
		}
		if fl := s.hashMatches(p, rels[k], f.SHA256, msg); fl != nil {
			return fl
		}
	}
	return nil
}

// hashMatches hashes the root-relative file rel afresh: it must hold sum,
// else the extract fails with msg (errAborted when the server closes).
func (s *Server) hashMatches(p *extractPlan, rel, sum, msg string) *jobFailure {
	if h := s.opts.hooks.beforeExtractHash; h != nil {
		h(rel)
	}
	got, err := hashFile(s.ctx, p.root, rel, sha256.New())
	if s.ctx.Err() != nil {
		return errAborted
	}
	if err != nil || got != sum {
		return extractFail(msg)
	}
	return nil
}

func (s *Server) prepareBinaryExtract(p *extractPlan) *jobFailure {
	var need int64
	for _, o := range p.originals {
		need += o.Old.Files[0].Size
	}
	if f := reserveFailure(s.space.Reserve(p.x.JobID, s.opts.BinariesDir, need), errExtractNoSpace, "extract"); f != nil {
		return f
	}
	if err := p.root.MkdirAll(p.staging, 0o700); err != nil {
		return extractFail("the extract's staging could not be created")
	}
	for i := range p.originals {
		if f := p.repackOriginal(i); f != nil {
			return f
		}
		if s.ctx.Err() != nil {
			return errAborted
		}
	}
	if !p.x.Existing {
		if f := p.buildSharedArchive(); f != nil {
			return f
		}
	}
	return s.verifyExtractBlobs(p)
}

// verifyExtractBlobs hashes the present blob of every staged archive's
// SHA-256 (blobStore.VerifyBlob) for the commit, which places them under the
// install lock (see finalizePackage).
func (s *Server) verifyExtractBlobs(p *extractPlan) *jobFailure {
	p.stagedVerified = make([]blobCheck, len(p.staged))
	for i, staged := range p.staged {
		v, err := p.blobs.VerifyBlob(staged, p.originals[i].New.Files[0].SHA256)
		if err != nil {
			return errAborted
		}
		p.stagedVerified[i] = v
	}
	if p.sharedStaged == "" {
		return nil
	}
	v, err := p.blobs.VerifyBlob(p.sharedStaged, p.shared.Files[0].SHA256)
	if err != nil {
		return errAborted
	}
	p.sharedVerified = v
	return nil
}

// repackOriginal writes original i's archive without the extracted entries
// into staging and sets its new manifest.
func (p *extractPlan) repackOriginal(i int) *jobFailure {
	o := &p.originals[i]
	entries, _ := archiveEntries(o.Old)
	drop := map[string]bool{}
	for _, e := range entries {
		if !e.Dir && p.sums[e.SHA256] {
			drop[e.Path] = true
		}
	}
	if drop[pkgfmt.DescriptorName] {
		return extractFail("a package's descriptor cannot be extracted")
	}
	staged := fmt.Sprintf("%s/new-%s%s", p.staging, o.Old.ID, pkgfmt.ArchiveExt(o.Old.ArchiveFormat))
	listing, file, f := p.repack(o.Old, staged, drop, nil)
	if f != nil {
		return f
	}
	for _, e := range listing.Entries {
		if !e.Dir && p.sums[e.SHA256] {
			return extractFail("a repacked archive still holds an extracted file")
		}
	}
	raw, err := json.Marshal(listing.Entries)
	if err != nil {
		return extractFail("the repacked archive's manifest could not be encoded")
	}
	o.New = o.Old
	o.New.Files = []catalogFile{{RelPath: o.Old.Files[0].RelPath, Size: file.Size, SHA256: file.SHA256}}
	o.New.Entries, o.New.UnpackedBytes, o.New.Descriptor = raw, listing.UnpackedBytes, listing.Descriptor
	p.staged = append(p.staged, staged)
	return nil
}

// buildSharedArchive writes the new shared package's archive into staging:
// the first original's archive with only the extracted file entries and the
// directories leading to them, plus (when the shared package names a
// platform) a descriptor whose library_dirs are the directories holding the
// extracted files (pkgfmt.SharedDescriptor), so a dependant finds them.
// Those directories must be the ones the gateway planned
// (Extract.LibraryDirs): it accepts no other descriptor, so a difference
// fails the extract here, before anything changed.
func (p *extractPlan) buildSharedArchive() *jobFailure {
	first := p.originals[0].Old
	if first.ArchiveFormat != p.shared.ArchiveFormat {
		return extractFail("the shared package's archive format differs from the packages'")
	}
	entries, _ := archiveEntries(first)
	keep := map[string]bool{}
	var files []string
	for _, e := range entries {
		if e.Dir || !p.sums[e.SHA256] {
			continue
		}
		files = append(files, e.Path)
		for d := e.Path; d != "."; d = path.Dir(d) {
			keep[d] = true
		}
	}
	if !slices.Equal(pkgfmt.LibraryDirs(files), p.x.LibraryDirs) {
		return extractFail("the directories holding the extracted files differ from the planned library directories")
	}
	desc, f := sharedDescriptor(p.x.Shared.Platform, files)
	if f != nil {
		return f
	}
	drop := map[string]bool{}
	for _, e := range entries {
		if !keep[e.Path] {
			drop[e.Path] = true
		}
	}
	p.sharedStaged = p.staging + "/shared" + pkgfmt.ArchiveExt(first.ArchiveFormat)
	listing, file, f := p.repack(first, p.sharedStaged, drop, desc)
	if f != nil {
		return f
	}
	if held, _ := heldSums(catalogEntry{Kind: pkgfmt.KindBinary, Entries: mustJSON(listing.Entries)}); p.countHeld(held) != len(p.sums) {
		return extractFail("the shared archive does not hold every extracted file")
	}
	file.RelPath = p.x.Shared.Files[0].RelPath
	p.shared.Files = []catalogFile{file}
	p.shared.Entries, p.shared.UnpackedBytes, p.shared.Descriptor = mustJSON(listing.Entries), listing.UnpackedBytes, listing.Descriptor
	return nil
}

// sharedDescriptor is the descriptor of a new binary shared package (none
// without a platform); a failure names the rule the descriptor breaks.
func sharedDescriptor(platform string, files []string) ([]byte, *jobFailure) {
	if platform == "" {
		return nil, nil
	}
	desc, err := pkgfmt.SharedDescriptor(platform, files)
	if err == nil {
		return desc, nil
	}
	detail := "it is invalid"
	var ae *pkgfmt.ArchiveError
	if errors.As(err, &ae) && ae.Detail != "" {
		detail = ae.Detail
	}
	return nil, extractFail("no descriptor can list the directories of the extracted files: " + detail)
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// repack writes e's archive without the entries in drop (and with desc as
// its descriptor, when not nil) to staged and returns the written archive's
// listing and its size and SHA-256.
func (p *extractPlan) repack(e catalogEntry, staged string, drop map[string]bool, desc []byte) (pkgfmt.Listing, catalogFile, *jobFailure) {
	_, rels, _ := e.fileRels()
	src, _, err := openRegular(p.root, rels[0])
	if err != nil {
		return pkgfmt.Listing{}, catalogFile{}, extractFail("a package's archive could not be opened")
	}
	defer src.Close()
	_ = p.root.Remove(staged)
	dst, err := p.root.OpenFile(staged, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return pkgfmt.Listing{}, catalogFile{}, extractFail("the extract's staging could not be written")
	}
	listing, err := pkgfmt.RepackWithDescriptor(src, dst, e.ArchiveFormat, drop, desc)
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		slog.Warn("storage: repacking an archive failed", "package", e.ID, "error", logErr(err))
		return pkgfmt.Listing{}, catalogFile{}, extractFail("a package's archive could not be repacked")
	}
	fi, err := p.root.Lstat(staged)
	sum, herr := hashFile(p.ctx, p.root, staged, sha256.New())
	if err != nil || herr != nil {
		return pkgfmt.Listing{}, catalogFile{}, extractFail("a repacked archive could not be read back")
	}
	return listing, catalogFile{Size: fi.Size(), SHA256: sum}, nil
}

// commitExtract changes the layout: after checking that no manifest changed
// since the plan, it writes the intent, places the new shared package and
// writes its manifest, swaps every original's archive or rewrites its
// manifest, then releases the model files the originals lost and removes
// the staging. A failure before the last manifest is undone
// (rollbackExtract), unless the server is closing: then it returns
// errAborted and leaves the intent and staging to recoverExtracts, as a
// crash there would. Runs under installLocked.
func (s *Server) commitExtract(p *extractPlan) *jobFailure {
	if f := p.unchanged(); f != nil {
		return f
	}
	in := extractIntent{JobID: p.x.JobID, Originals: p.originals}
	if !p.x.Existing {
		in.Shared = &p.shared
	}
	raw, err := json.Marshal(in)
	if err == nil {
		err = p.root.MkdirAll(p.staging, 0o700)
	}
	if err == nil {
		err = writeFileAtomic(p.root, p.staging, extractIntentName, raw)
	}
	if err != nil {
		return extractFail("the extract's intent could not be written")
	}
	if err := s.applyExtract(p); err != nil {
		if errors.Is(err, errExtractSimulatedCrash) {
			return errSimulatedCrash
		}
		if s.ctx.Err() != nil {
			return errAborted
		}
		slog.Warn("storage: an extract failed; undoing it", "job", p.x.JobID, "error", logErr(err))
		if !s.undoExtract(p.root, p.staging, in) {
			return extractFail("the extract could not be completed and its undo failed; the storage agent completes or undoes it at its next start")
		}
		return extractFail("the extract could not be completed; the packages are unchanged")
	}
	s.finishExtract(p.root, p.staging, in)
	return nil
}

// unchanged checks, under the install lock, that every manifest the plan
// read is still the same and a new shared package's place is still free.
func (p *extractPlan) unchanged() *jobFailure {
	changed := extractFail("a package changed during the extract")
	for _, o := range p.originals {
		cur, ok, err := readCatalogEntry(p.root, o.Old.ID)
		if err != nil || !ok || !sameManifest(cur, o.Old) {
			return changed
		}
	}
	_, ok, err := readCatalogEntry(p.root, p.shared.ID)
	if err != nil || ok != p.x.Existing {
		return changed
	}
	return nil
}

// sameManifest compares two manifests by their files (rel_path, size,
// SHA-256) and archive manifest.
func sameManifest(a, b catalogEntry) bool {
	if len(a.Files) != len(b.Files) || string(a.Entries) != string(b.Entries) {
		return false
	}
	for i := range a.Files {
		fa, fb := a.Files[i], b.Files[i]
		if fa.RelPath != fb.RelPath || fa.Size != fb.Size || fa.SHA256 != fb.SHA256 {
			return false
		}
	}
	return true
}

// applyExtract places the new shared package and changes every original.
func (s *Server) applyExtract(p *extractPlan) error {
	p.placed = placedBlobs{}
	fault := s.opts.hooks.extractFault
	if fault == nil {
		fault = func(string) error { return nil }
	}
	if !p.x.Existing {
		if err := p.placeShared(); err != nil {
			return err
		}
		if err := fault("shared"); err != nil {
			return err
		}
	}
	for i := range p.originals {
		if err := p.commitOriginal(i); err != nil {
			return err
		}
		if err := fault(fmt.Sprintf("original-%d", i)); err != nil {
			return err
		}
	}
	return nil
}

// placeShared links the new shared package's files into place (models: to
// the blobs of the originals' files; a binary: its staged archive through
// the content store) and writes its manifest.
func (p *extractPlan) placeShared() error {
	dir := p.sharedDir()
	finals := make([]string, len(p.shared.Files))
	for i, f := range p.shared.Files {
		finals[i] = path.Join(dir, f.RelPath)
		if err := p.root.MkdirAll(path.Dir(finals[i]), 0o755); err != nil {
			return err
		}
		if err := p.placeSharedFile(i, finals[i], f.SHA256); err != nil {
			return err
		}
		fi, err := p.root.Lstat(finals[i])
		if err != nil {
			return err
		}
		p.shared.Files[i].MTimeNS = fi.ModTime().UnixNano()
	}
	syncParents(p.root, finals)
	return writeCatalogEntry(p.root, p.shared)
}

// placeSharedFile places shared file i at final. A model file is linked to
// its blob: one missing (a file that predates the store) is first made from
// the original's file (blobStore.Adopt), and only where links do not work at
// all are the bytes copied through staging.
func (p *extractPlan) placeSharedFile(i int, final, sum string) error {
	if p.shared.Kind == pkgfmt.KindBinary {
		if err := p.blobs.PlaceVerified(p.sharedStaged, final, sum, p.placed.check(sum, p.sharedVerified)); err != nil {
			return err
		}
		p.placed.note(p.blobs, final, sum)
		return nil
	}
	staged := fmt.Sprintf("%s/shared-%d", p.staging, i)
	if !p.blobPresent(sum) {
		if err := p.blobs.Adopt(p.sources[i], sum); err != nil && !errors.Is(err, errAdoptBusy) {
			return err
		}
	}
	if !p.blobPresent(sum) {
		if err := copyRootFile(p.root, p.sources[i], staged); err != nil {
			return err
		}
	}
	return p.blobs.Place(staged, final, sum)
}

func (p *extractPlan) blobPresent(sum string) bool {
	fi, err := p.root.Lstat(blobRel(sum))
	return err == nil && fi.Mode().IsRegular()
}

// copyRootFile copies the regular file src to dst (created; its parent must
// exist), synced.
func copyRootFile(root *os.Root, src, dst string) (err error) {
	in, _, err := openRegular(root, src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = root.Remove(dst)
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// commitOriginal changes original i: a binary's repacked archive is placed
// at a temporary link through the content store, the old archive moves into
// staging (where an undo finds it) and the new one is renamed into place,
// then the manifest is written; a model only gets its new manifest (its lost
// files are released at the end).
func (p *extractPlan) commitOriginal(i int) error {
	o := &p.originals[i]
	if o.Old.Kind != pkgfmt.KindBinary {
		return writeCatalogEntry(p.root, o.New)
	}
	_, rels, _ := o.Old.fileRels()
	final := rels[0]
	tmp := final + extractTempSuffix
	if err := p.blobs.Release(tmp); err != nil {
		return err
	}
	sum := o.New.Files[0].SHA256
	if err := p.blobs.PlaceVerified(p.staged[i], tmp, sum, p.placed.check(sum, p.stagedVerified[i])); err != nil {
		return err
	}
	p.placed.note(p.blobs, tmp, sum)
	if err := p.root.Rename(final, oldArchiveRel(p.staging, o.Old)); err != nil {
		return err
	}
	if err := p.root.Rename(tmp, final); err != nil {
		return err
	}
	fi, err := p.root.Lstat(final)
	if err != nil {
		return err
	}
	o.New.Files[0].MTimeNS = fi.ModTime().UnixNano()
	syncParents(p.root, []string{final})
	return writeCatalogEntry(p.root, o.New)
}

// oldArchiveRel is where an extract keeps an original's old archive in its
// staging until the extract is complete.
func oldArchiveRel(staging string, old catalogEntry) string {
	return staging + "/old-" + old.ID + pkgfmt.ArchiveExt(old.ArchiveFormat)
}

// finishExtract completes a committed extract and returns its report: the
// done outcome is kept in the staging first (while the intent is still
// there, so a restart at any later step completes the extract again or
// reports the kept outcome), then the model files the originals lost are
// released, the rest of the staging goes (the intent last) and the blobs
// nothing links any more are swept.
func (s *Server) finishExtract(root *os.Root, staging string, in extractIntent) transfer.JobReport {
	rep := extractReport(root, in.JobID, intentPackageIDs(in))
	if rep.Phase == transfer.PhaseDone {
		if err := writeExtractOutcome(root, staging, rep); err != nil {
			slog.Warn("storage: an extract's outcome could not be kept on disk", "job", in.JobID, "error", logErr(err))
		}
	}
	blobs := s.blobsFor(root)
	var sums []string
	for _, o := range in.Originals {
		releaseExtracted(root, blobs, o)
		for _, f := range o.Old.Files {
			sums = append(sums, f.SHA256)
		}
	}
	clearExtractStaging(root, staging)
	if _, err := blobs.SweepSums(sums); err != nil {
		slog.Debug("storage: sweeping after an extract failed", "error", logErr(err))
	}
	return rep
}

// releaseExtracted releases the model files an original lost (only ever a
// file its old manifest listed) and removes the directories they leave
// empty.
func releaseExtracted(root *os.Root, blobs *blobStore, o extractOriginal) {
	if len(o.Released) == 0 {
		return
	}
	_, rels, _ := o.Old.fileRels()
	_, dir, _ := packageDir(o.Old.Kind, o.Old.Category, o.Old.Name, o.Old.Version, o.Old.Variant)
	for _, rel := range o.Released {
		if !slices.Contains(rels, rel) {
			continue
		}
		if err := blobs.Release(rel); err != nil {
			slog.Warn("storage: releasing an extracted file failed", "package", o.Old.ID, "error", logErr(err))
		}
	}
	removeEmptyDirs(root, dir, o.Released)
}

// intentPackageIDs are the packages an interrupted extract reports: its
// created shared package first, then every original.
func intentPackageIDs(in extractIntent) []string {
	var ids []string
	if in.Shared != nil {
		ids = append(ids, in.Shared.ID)
	}
	for _, o := range in.Originals {
		ids = append(ids, o.Old.ID)
	}
	return ids
}

// clearExtractStaging removes a completed extract's staging but its kept
// outcome: the old archives first, the intent last. A staging without an
// outcome goes entirely.
func clearExtractStaging(root *os.Root, staging string) {
	names, err := readDirNames(root, staging)
	if err != nil || !slices.Contains(names, extractOutcomeName) {
		removeExtractStaging(root, staging)
		return
	}
	for _, n := range names {
		if n == extractOutcomeName || n == extractIntentName {
			continue
		}
		if err := root.RemoveAll(staging + "/" + n); err != nil {
			slog.Warn("storage: removing an extract's staging failed", "error", logErr(err))
		}
	}
	if err := root.Remove(staging + "/" + extractIntentName); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("storage: removing an extract's intent failed", "error", logErr(err))
	}
}

// undoExtractAttempts is how often a failed commit is undone in-process
// before the undo is left to recoverExtracts at the next start.
const undoExtractAttempts = 2

// undoExtract undoes a failed commit (rollbackExtract), trying again once
// when an attempt fails, and reports whether the packages are back as they
// were.
func (s *Server) undoExtract(root *os.Root, staging string, in extractIntent) bool {
	for range undoExtractAttempts {
		if s.rollbackExtract(root, staging, in) {
			return true
		}
	}
	return false
}

// rollbackExtract undoes a partly committed extract: every original gets its
// old archive (from staging) and its old manifest back, and a created shared
// package is removed. The staging goes only when every step worked (it
// reports whether they did); else it stays with its intent for another
// attempt or recoverExtracts. Every step is safe to repeat.
func (s *Server) rollbackExtract(root *os.Root, staging string, in extractIntent) bool {
	if h := s.opts.hooks.extractUndoFault; h != nil && h() != nil {
		return false
	}
	blobs := s.blobsFor(root)
	ok := true
	for _, o := range in.Originals {
		if err := restoreOriginal(root, blobs, staging, o); err != nil {
			slog.Warn("storage: restoring a package after a failed extract failed", "package", o.Old.ID, "error", logErr(err))
			ok = false
		}
	}
	if in.Shared != nil {
		if err := removeCreatedShared(root, blobs, *in.Shared); err != nil {
			slog.Warn("storage: removing the shared package of a failed extract failed", "package", in.Shared.ID, "error", logErr(err))
			ok = false
		}
	}
	if ok {
		removeExtractStaging(root, staging)
		s.sweepBlobs(root)
	}
	return ok
}

// restoreOriginal puts an original back as it was: a binary's old archive
// returns from staging when it was moved there (whatever stands at its
// place goes), a leftover temporary link goes, and the old manifest is
// written.
func restoreOriginal(root *os.Root, blobs *blobStore, staging string, o extractOriginal) error {
	if o.Old.Kind == pkgfmt.KindBinary {
		_, rels, ok := o.Old.fileRels()
		if !ok {
			return errUnsafePackage
		}
		final, old := rels[0], oldArchiveRel(staging, o.Old)
		if _, err := root.Lstat(old); err == nil {
			if err := blobs.Release(final); err != nil {
				return err
			}
			if err := root.Rename(old, final); err != nil {
				return err
			}
		}
		if err := blobs.Release(final + extractTempSuffix); err != nil {
			return err
		}
	}
	return writeCatalogEntry(root, o.Old)
}

// removeCreatedShared removes a shared package an undone extract created:
// its files, the directories they leave empty and its manifest.
func removeCreatedShared(root *os.Root, blobs *blobStore, e catalogEntry) error {
	dir, rels, ok := e.fileRels()
	if !ok {
		return errUnsafePackage
	}
	for _, rel := range rels {
		if err := blobs.Release(rel); err != nil {
			return err
		}
	}
	removeEmptyDirs(root, dir, rels)
	// The model directories above it that the shared package created
	// (name, version) go too when empty; the category stays.
	for d := path.Dir(dir); d != "." && path.Dir(d) != "."; d = path.Dir(d) {
		if root.Remove(d) != nil {
			break
		}
	}
	p, err := catalogPath(e.ID)
	if err != nil {
		return err
	}
	if err := root.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func removeExtractStaging(root *os.Root, staging string) {
	fi, err := root.Lstat(staging)
	if err != nil || !fi.IsDir() {
		return
	}
	if err := root.RemoveAll(staging); err != nil {
		slog.Warn("storage: removing an extract's staging failed", "error", logErr(err))
	}
}

// recoverExtracts runs at start, before the blob sweep: every extract
// staging is a done extract's kept outcome (no intent, an outcome file),
// which is reported again until the gateway acknowledges it, a preparation
// (no intent: nothing in the layout changed), which is removed, or an
// extract interrupted during its commit.
// One whose originals all carry their new manifests (and whose created
// shared package has its manifest) is completed, and its done outcome is
// kept and reported like any other; any other is undone. A job still in the
// document then runs again and finds the extract done or not started.
func (s *Server) recoverExtracts() {
	for _, root := range s.roots() {
		names, err := readDirNames(root, stagingDirName)
		if err != nil {
			continue
		}
		for _, n := range names {
			if strings.HasPrefix(n, extractStagingPrefix) {
				s.installLocked(func() { s.recoverExtract(root, stagingDirName+"/"+n) })
			}
		}
	}
}

func (s *Server) recoverExtract(root *os.Root, staging string) {
	raw, err := root.ReadFile(staging + "/" + extractIntentName)
	if errors.Is(err, os.ErrNotExist) {
		if rep, ok := readExtractOutcome(root, staging); ok {
			s.extracts[rep.JobID] = rep // reported until acknowledged
			return
		}
		removeExtractStaging(root, staging)
		return
	}
	var in extractIntent
	if err != nil || json.Unmarshal(raw, &in) != nil {
		slog.Warn("storage: an interrupted extract's intent is unreadable; keeping its staging", "job", strings.TrimPrefix(path.Base(staging), extractStagingPrefix))
		return
	}
	if extractCommitted(root, in) {
		if rep := s.finishExtract(root, staging, in); rep.Phase == transfer.PhaseDone {
			s.extracts[rep.JobID] = rep // reported until acknowledged
		}
		return
	}
	s.rollbackExtract(root, staging, in)
}

// extractCommitted reports whether every original of an interrupted extract
// carries its new manifest and a created shared package has its manifest.
func extractCommitted(root *os.Root, in extractIntent) bool {
	if in.Shared != nil {
		if _, ok, err := readCatalogEntry(root, in.Shared.ID); err != nil || !ok {
			return false
		}
	}
	for _, o := range in.Originals {
		cur, ok, err := readCatalogEntry(root, o.Old.ID)
		if err != nil || !ok || !sameManifest(cur, o.New) {
			return false
		}
	}
	return true
}

// extractDoneReport is the done report with every package of the extract as
// its manifest is now.
func extractDoneReport(p *extractPlan) transfer.JobReport {
	ids := p.x.Packages
	if !p.x.Existing {
		ids = append([]string{p.x.Shared.ID}, ids...)
	}
	return extractReport(p.root, p.x.JobID, ids)
}

// extractReport is job's done report with the packages ids as their
// manifests are now (failed when one is unreadable).
func extractReport(root *os.Root, job string, ids []string) transfer.JobReport {
	res := &transfer.JobResult{}
	for _, id := range ids {
		e, ok, err := readCatalogEntry(root, id)
		if err != nil || !ok {
			return transfer.JobReport{JobID: job, Phase: transfer.PhaseFailed, ErrorCode: errExtractFailed, ErrorMessage: "a package manifest is unreadable after the extract"}
		}
		res.Packages = append(res.Packages, packageResult(e))
	}
	return transfer.JobReport{JobID: job, Phase: transfer.PhaseDone, Result: res}
}

func packageResult(e catalogEntry) transfer.PackageResult {
	r := transfer.PackageResult{ID: e.ID, Files: []transfer.FileSpec{}, UnpackedBytes: e.UnpackedBytes}
	if e.Kind == pkgfmt.KindBinary {
		r.Entries = e.Entries
		if e.Descriptor != nil {
			r.Descriptor = mustJSON(e.Descriptor)
		}
	}
	for _, f := range e.Files {
		r.Files = append(r.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	return r
}

// applyExtractsLocked forgets the outcomes the document acknowledges (of
// extracts no longer in it) and returns their job ids, so the caller removes
// their kept outcome files, and starts, in the background under the install
// lock, every document extract that is neither answered nor running (the
// first of each job id). An outcome stays reported after its job left the
// document until it is acknowledged: the gateway may have failed the job
// meanwhile and settles its catalog from the result. Called with s.mu held;
// after Close started nothing is spawned (the next start runs it).
func (s *Server) applyExtractsLocked(extracts []transfer.Extract, acks []string) []string {
	inDoc := map[string]struct{}{}
	for _, x := range extracts {
		inDoc[x.JobID] = struct{}{}
	}
	var forget []string
	for _, id := range acks {
		_, held := s.extracts[id]
		if _, stays := inDoc[id]; held && !stays {
			delete(s.extracts, id)
			forget = append(forget, id)
		}
	}
	for _, x := range extracts {
		_, done := s.extracts[x.JobID]
		_, running := s.extracting[x.JobID]
		if done || running || s.closing.Load() {
			continue
		}
		s.spawnExtractLocked(x)
	}
	return forget
}

// forgetExtractOutcomes removes the kept outcome files of acknowledged
// extracts (a staging that holds an intent is left to recoverExtracts).
func (s *Server) forgetExtractOutcomes(ids []string) {
	for _, id := range ids {
		if !validID(id) {
			continue
		}
		staging := stagingDirName + "/" + extractStagingPrefix + id
		for _, root := range s.roots() {
			if _, err := root.Lstat(staging + "/" + extractIntentName); err == nil {
				continue
			}
			removeExtractStaging(root, staging)
		}
	}
}

// keepExtractOutcome writes a done extract's report into its staging, so a
// restart reports it again until the gateway acknowledges it. A failure is
// logged: the outcome is still reported while the agent runs.
func (s *Server) keepExtractOutcome(x transfer.Extract, rep transfer.JobReport) {
	rootName, f := validateExtract(x)
	root := s.roots()[rootName]
	if f != nil || root == nil {
		return
	}
	staging := stagingDirName + "/" + extractStagingPrefix + x.JobID
	if err := writeExtractOutcome(root, staging, rep); err != nil {
		slog.Warn("storage: an extract's outcome could not be kept on disk", "job", x.JobID, "error", logErr(err))
	}
}

// writeExtractOutcome writes a done report as the kept outcome of the
// extract staging.
func writeExtractOutcome(root *os.Root, staging string, rep transfer.JobReport) error {
	raw, err := json.Marshal(rep)
	if err == nil {
		err = root.MkdirAll(staging, 0o700)
	}
	if err == nil {
		err = writeFileAtomic(root, staging, extractOutcomeName, raw)
	}
	return err
}

// readExtractOutcome reads a kept outcome from an extract staging.
func readExtractOutcome(root *os.Root, staging string) (transfer.JobReport, bool) {
	raw, err := root.ReadFile(staging + "/" + extractOutcomeName)
	if err != nil {
		return transfer.JobReport{}, false
	}
	var rep transfer.JobReport
	if json.Unmarshal(raw, &rep) != nil || rep.Phase != transfer.PhaseDone || staging != stagingDirName+"/"+extractStagingPrefix+rep.JobID {
		return transfer.JobReport{}, false
	}
	return rep, true
}

func (s *Server) spawnExtractLocked(x transfer.Extract) {
	s.extracting[x.JobID] = struct{}{}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		rep, reported := s.runExtract(x)
		if !reported {
			// Stopped by a shutdown: it stays reported installing until
			// the agent exits, and runs again after the next start.
			return
		}
		if rep.Phase == transfer.PhaseDone {
			s.keepExtractOutcome(x, rep)
		}
		s.mu.Lock()
		delete(s.extracting, x.JobID)
		s.extracts[x.JobID] = rep // reported until acknowledged
		s.mu.Unlock()
		s.rescan()
	}()
}

// extractReportsLocked reports every held extract outcome (also of a job
// that left the document, until it is acknowledged) and installing for an
// extract that runs, also one whose job left the document: the gateway then
// knows its outcome may still come. Called with s.mu held.
func (s *Server) extractReportsLocked() []transfer.JobReport {
	out := make([]transfer.JobReport, 0, len(s.extracts)+len(s.extracting))
	for _, rep := range s.extracts {
		out = append(out, rep)
	}
	for id := range s.extracting {
		if _, held := s.extracts[id]; !held {
			out = append(out, transfer.JobReport{JobID: id, Phase: transfer.PhaseInstalling})
		}
	}
	return out
}
