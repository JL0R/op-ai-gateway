// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"path"
	"slices"
	"strings"
	"time"
)

// Bounds of one extract request (the agent refuses more than 64 packages
// and 1024 files).
const (
	maxStorageExtractPackages = 16
	maxStorageExtractFiles    = 1024
)

// ErrStorageExtractInvalid is an extract request the rules refuse; the
// wrapped message names the reason.
var ErrStorageExtractInvalid = errors.New("storage.extract_invalid")

// StorageErrExtractResultInvalid fails an extract whose done report does not
// match the job (the agent changed its disk, so the new shared package keeps
// its files on disk until a delete through the agent removes them).
const StorageErrExtractResultInvalid = "extract.result_invalid"

func storageExtractInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageExtractInvalid, fmt.Sprintf(format, args...))
}

// NewSharedPackage names the shared package an extract creates. Its kind is
// the packages' kind; Category is a model's, Platform a binary's (optional).
type NewSharedPackage struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Variant  string `json:"variant"`
	Platform string `json:"platform"`
	Category string `json:"category"`
}

// ExtractRequest asks to move the contents with the SHA-256 in Files, common
// to every package in PackageIDs, into a shared package: the existing ready
// shared package ExistingSharedID, which must already hold every one of
// them (it then only gains the packages as dependants), or a new one named
// by New. Exactly one of the two is set.
type ExtractRequest struct {
	PackageIDs       []string          `json:"package_ids"`
	Files            []string          `json:"files"`
	ExistingSharedID string            `json:"existing_shared_id"`
	New              *NewSharedPackage `json:"new"`
}

// ExtractToSharedPackage starts an extract job on a storage server (manage
// gate). The files must be common to all listed packages (ready, not shared,
// one kind, of this server, none busy); each package keeps at least one file
// of its own. A ready shared package never changes content (spec C9): an
// existing target must already hold every file, otherwise a new shared
// package is created (ingesting until the job is done). The storage
// server's agent must declare storage_content_store
// (ErrStorageAgentTooOld). While the job runs every package it works on is
// busy (ErrStoragePackageBusy). When it is done, the new shared package is
// ready, the packages carry their new files (recorded in their content
// history) and depend on the shared package.
func (s *Service) ExtractToSharedPackage(ctx context.Context, principal auth.Token, serverID string, req ExtractRequest) (StorageJobDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if s.agentFeatures == nil || !s.agentFeatures.Has(srv.ID, AgentFeatureStorageContentStore) {
		return StorageJobDTO{}, fmt.Errorf("%w: the storage server's agent cannot extract files into a shared package; update the agent", ErrStorageAgentTooOld)
	}
	if err := checkExtractRequest(req); err != nil {
		return StorageJobDTO{}, err
	}
	s.storage.catalogMu.Lock()
	job, err := s.createExtractLocked(ctx, principal, srv, req)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return StorageJobDTO{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

// checkExtractRequest checks the request's shape: one target, a bounded
// list of distinct packages (two or more for a new shared package) and of
// distinct SHA-256.
func checkExtractRequest(req ExtractRequest) error {
	if (req.ExistingSharedID == "") == (req.New == nil) {
		return storageExtractInvalid("name either an existing shared package or a new one")
	}
	minPkgs := 1
	if req.New != nil {
		minPkgs = 2
	}
	if len(req.PackageIDs) < minPkgs || len(req.PackageIDs) > maxStorageExtractPackages {
		return storageExtractInvalid("extract from %d to %d packages", minPkgs, maxStorageExtractPackages)
	}
	if len(routing.CleanStorageDepIDs(req.PackageIDs)) != len(req.PackageIDs) || slices.Contains(req.PackageIDs, req.ExistingSharedID) {
		return storageExtractInvalid("a package is listed twice")
	}
	if len(req.Files) == 0 || len(req.Files) > maxStorageExtractFiles {
		return storageExtractInvalid("extract 1 to %d files", maxStorageExtractFiles)
	}
	for _, f := range req.Files {
		if !validStorageSHA256(f) {
			return storageExtractInvalid("files are SHA-256 values of 64 lowercase hex digits")
		}
	}
	if len(routing.CleanStorageDepIDs(req.Files)) != len(req.Files) {
		return storageExtractInvalid("a file is listed twice")
	}
	return nil
}

// extractInput is a validated extract under catalogMu: the packages, the
// contents they share (by SHA-256) and the requested files.
type extractInput struct {
	pkgs   []routing.StoragePackage
	common map[string]StorageCommonFileDTO
	files  []string
}

// createExtractLocked validates the extract against the catalog and writes
// its job (and a new shared package). Call with catalogMu held.
func (s *Service) createExtractLocked(ctx context.Context, principal auth.Token, srv routing.AIServer, req ExtractRequest) (routing.StorageJob, error) {
	in, err := s.loadExtractInput(ctx, srv.ID, req)
	if err != nil {
		return routing.StorageJob{}, err
	}
	if err := s.checkExtractNotBusy(ctx, in, req.ExistingSharedID); err != nil {
		return routing.StorageJob{}, err
	}
	now := s.clock().UTC()
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobExtract, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, SourceServerID: srv.ID, CreatedAt: now, StartedAt: &now,
	}
	if req.New == nil {
		target, err := s.loadExtractTarget(ctx, srv.ID, req.ExistingSharedID, in)
		if err != nil {
			return routing.StorageJob{}, err
		}
		if err := fillExtractJob(&job, target, in, true); err != nil {
			return routing.StorageJob{}, err
		}
		return job, s.routes.CreateStorageJob(ctx, job)
	}
	pkg, err := newExtractShared(srv.ID, principal.UserID, *req.New, in, now)
	if err != nil {
		return routing.StorageJob{}, err
	}
	if err := s.checkStorageVersions(srv.ID, pkg); err != nil {
		return routing.StorageJob{}, err
	}
	dirs, err := sharedLibraryDirs(pkg, in)
	if err != nil {
		return routing.StorageJob{}, err
	}
	if err := fillExtractJob(&job, pkg, in, false); err != nil {
		return routing.StorageJob{}, err
	}
	if err := setExtractLibraryDirs(&job, dirs); err != nil {
		return routing.StorageJob{}, err
	}
	return job, s.insertStorageIngestLocked(ctx, pkg, job)
}

// loadExtractInput loads the packages (each a ready, not shared package of
// the server, all of one kind) and checks the files: common to all of them,
// never a binary's descriptor, and leaving each package a file of its own.
func (s *Service) loadExtractInput(ctx context.Context, serverID string, req ExtractRequest) (extractInput, error) {
	in := extractInput{files: req.Files, common: map[string]StorageCommonFileDTO{}}
	pkgs, err := s.loadExtractPackages(ctx, serverID, req.PackageIDs)
	if err != nil {
		return in, err
	}
	in.pkgs = pkgs
	for _, c := range commonStorageContents(in.pkgs) {
		in.common[c.SHA256] = c
	}
	return in, checkExtractFiles(in)
}

// loadExtractPackages reads the listed packages, each checked as a source
// of the extract (checkExtractSource).
func (s *Service) loadExtractPackages(ctx context.Context, serverID string, ids []string) ([]routing.StoragePackage, error) {
	var pkgs []routing.StoragePackage
	for _, id := range ids {
		p, err := s.routes.StoragePackage(ctx, id)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			return nil, storageExtractInvalid("the package does not exist")
		}
		if err != nil {
			return nil, err
		}
		if err := checkExtractSource(serverID, pkgs, p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// checkExtractFiles refuses files not common to all packages, a binary
// package's descriptor, and a package left without a file of its own.
func checkExtractFiles(in extractInput) error {
	for _, f := range in.files {
		c, ok := in.common[f]
		if !ok {
			return storageExtractInvalid("the files must be common to all listed packages")
		}
		if in.pkgs[0].Kind == routing.StorageKindBinary && namesDescriptor(c) {
			return storageExtractInvalid("a package's descriptor cannot be extracted")
		}
	}
	for _, p := range in.pkgs {
		if !keepsOwnContent(p, in.files) {
			return storageExtractInvalid("every package must keep at least one file of its own")
		}
		if err := checkDescriptorKept(p, in.files); err != nil {
			return err
		}
	}
	return nil
}

// checkDescriptorKept refuses an extract that would take from a binary
// package what its descriptor names: an entry point or install script that
// is an extracted file, or a library directory left without an entry (the
// repacked archive would fail its own inspection).
func checkDescriptorKept(p routing.StoragePackage, files []string) error {
	if p.Kind != routing.StorageKindBinary || p.DescriptorJSON == "" {
		return nil
	}
	d, err := parseStorageDescriptor([]byte(p.DescriptorJSON))
	if err != nil {
		return nil // validated at ingest; nothing to protect
	}
	kept := keptEntries(p, files)
	byPath := make(map[string]storageArchiveEntry, len(kept))
	for _, e := range kept {
		byPath[e.Path] = e
	}
	for _, ep := range d.Entrypoints {
		if e, ok := byPath[ep]; !ok || e.Dir {
			return storageExtractInvalid("a package's entry point %s would be extracted", ep)
		}
	}
	if d.InstallScript != "" {
		if e, ok := byPath[d.InstallScript]; !ok || e.Dir {
			return storageExtractInvalid("a package's install script would be extracted")
		}
	}
	for _, dir := range d.LibraryDirs {
		if !archiveHoldsDir(kept, byPath, dir) {
			return storageExtractInvalid("a package's library directory %s would hold nothing after the extract", dir)
		}
	}
	return nil
}

// keptEntries are a binary package's archive entries that stay after the
// extract: every directory and every file that is not extracted.
func keptEntries(p routing.StoragePackage, files []string) []storageArchiveEntry {
	var entries []storageArchiveEntry
	if json.Unmarshal([]byte(p.EntriesJSON), &entries) != nil {
		return nil
	}
	kept := entries[:0]
	for _, e := range entries {
		if e.Dir || !slices.Contains(files, e.SHA256) {
			kept = append(kept, e)
		}
	}
	return kept
}

// archiveHoldsDir mirrors pkgfmt's rule for a library directory: an
// explicit directory entry, or the parent of an entry.
func archiveHoldsDir(entries []storageArchiveEntry, byPath map[string]storageArchiveEntry, dir string) bool {
	if e, ok := byPath[dir]; ok {
		return e.Dir
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, dir+"/") {
			return true
		}
	}
	return false
}

// namesDescriptor reports whether a common file is a package's descriptor
// in any of the packages.
func namesDescriptor(c StorageCommonFileDTO) bool {
	for _, p := range c.Paths {
		if p == storageDescriptorName {
			return true
		}
	}
	return false
}

// storageDescriptorName is the root descriptor of a binary archive (the
// agent's pkgfmt.DescriptorName).
const storageDescriptorName = "op-package.json"

// checkExtractSource refuses p as a package to extract from when it is of
// another server, not ready, shared (a shared package depends on nothing)
// or of another kind than the packages taken so far.
func checkExtractSource(serverID string, taken []routing.StoragePackage, p routing.StoragePackage) error {
	switch {
	case p.ServerID != serverID:
		// Answered like an unknown id: the id of another server's package
		// is not this caller's to learn.
		return storageExtractInvalid("the package does not exist")
	case p.State != routing.StoragePackageReady:
		return storageExtractInvalid("the package is not ready")
	case p.Shared:
		return storageExtractInvalid("files cannot be extracted from a shared package")
	case len(taken) > 0 && taken[0].Kind != p.Kind:
		return storageExtractInvalid("the packages are of different kinds")
	}
	return nil
}

// keepsOwnContent reports whether p holds a content that is not extracted.
func keepsOwnContent(p routing.StoragePackage, files []string) bool {
	for _, c := range storageContents(p) {
		if !slices.Contains(files, c.sha256) {
			return true
		}
	}
	return false
}

// checkExtractNotBusy refuses an extract when any package it would work on
// has an active job, or a package would exceed its dependency cap.
func (s *Service) checkExtractNotBusy(ctx context.Context, in extractInput, existingID string) error {
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(in.pkgs)+1)
	for _, p := range in.pkgs {
		ids = append(ids, p.ID)
		if len(p.Deps) >= maxStorageDependencies && !slices.Contains(p.Deps, existingID) {
			return storageInvalidDependency("a package has at most %d dependencies", maxStorageDependencies)
		}
	}
	if existingID != "" {
		ids = append(ids, existingID)
	}
	for _, j := range active {
		for _, id := range storageJobPackageIDs(j) {
			if slices.Contains(ids, id) {
				return ErrStoragePackageBusy
			}
		}
	}
	return nil
}

// loadExtractTarget loads an existing shared package as the extract's
// target: a ready shared package of the server and kind that could be a
// dependency of every package and already holds every file.
func (s *Service) loadExtractTarget(ctx context.Context, serverID, id string, in extractInput) (routing.StoragePackage, error) {
	t, err := s.routes.StoragePackage(ctx, id)
	if errors.Is(err, routing.ErrStoragePackageNotFound) || (err == nil && t.ServerID != serverID) {
		return routing.StoragePackage{}, storageExtractInvalid("the shared package does not exist")
	}
	if err != nil {
		return routing.StoragePackage{}, err
	}
	for _, p := range in.pkgs {
		if err := checkStorageDependency(p, t); err != nil {
			return routing.StoragePackage{}, storageExtractInvalid("the shared package cannot be a dependency of every package")
		}
	}
	if s.inventoryShort(t) {
		// The originals' copies would be released onto files that may not
		// be there.
		return routing.StoragePackage{}, storageExtractInvalid("the shared package's files are not all on the storage disk")
	}
	held := pathsBySHA(storageContents(t))
	for _, f := range in.files {
		if _, ok := held[f]; !ok {
			return routing.StoragePackage{}, storageExtractInvalid("an existing shared package must already hold every extracted file")
		}
	}
	if dir := uncoveredLibraryDir(t, in.files); dir != "" {
		return routing.StoragePackage{}, storageExtractInvalid("the existing shared package holds an extracted file in %s, which is neither its root nor one of its library directories", dir)
	}
	return t, nil
}

// inventoryShort reports whether the newest inventory p's server reported in
// this process lists p but lacks a catalogued file of it or reports one at
// another size. It is false when no inventory was reported yet, and when the
// inventory does not list p at all: normally p then turned ready after the
// inventory was stored, which has not judged it yet, but its files may also
// be gone while the inventory's verdict pass failed on a store error or
// skipped p for an active extract. The guard in every such case is the
// agent: it refuses an existing shared package it does not hold
// (extract.files_missing) and hashes the target's files before it changes
// anything.
func (s *Service) inventoryShort(p routing.StoragePackage) bool {
	s.storage.mu.Lock()
	inv, known := s.storage.lastInventory[p.ServerID]
	s.storage.mu.Unlock()
	if _, listed := inv[p.ID]; !known || !listed {
		return false
	}
	return !inventoryHolds(inv, p)
}

// uncoveredLibraryDir is a directory where a binary shared package holds
// one of files that a dependant's library path does not reach (neither the
// root nor one of its descriptor's library_dirs), or "".
func uncoveredLibraryDir(t routing.StoragePackage, files []string) string {
	if t.Kind != routing.StorageKindBinary {
		return ""
	}
	var libs []string
	if d, err := parseStorageDescriptor([]byte(t.DescriptorJSON)); t.DescriptorJSON != "" && err == nil {
		libs = d.LibraryDirs
	}
	for _, c := range storageContents(t) {
		if dir := path.Dir(c.path); dir != "." && slices.Contains(files, c.sha256) && !slices.Contains(libs, dir) {
			return dir
		}
	}
	return ""
}

// newExtractShared validates the new shared package's coordinates and
// builds its row (ingesting): a model gets one file per extracted content
// at the first package's path, a binary one archive (its size an estimate
// until the agent reports it).
func newExtractShared(serverID, userID string, n NewSharedPackage, in extractInput, now time.Time) (routing.StoragePackage, error) {
	kind := in.pkgs[0].Kind
	if err := checkNewSharedCoordinates(kind, n); err != nil {
		return routing.StoragePackage{}, err
	}
	pkg := routing.StoragePackage{
		ID: "spk_" + compactRandomHex(16), ServerID: serverID, Kind: kind, Category: n.Category, Name: n.Name,
		Version: n.Version, Variant: n.Variant, Platform: n.Platform, Source: routing.StorageSourceExtract,
		State: routing.StoragePackageIngesting, Shared: true, CreatedBy: userID, CreatedAt: now, UpdatedAt: now,
	}
	if kind == routing.StorageKindBinary && pkg.Platform == "" {
		pkg.Platform = commonPlatform(in.pkgs)
	}
	for _, p := range in.pkgs {
		if p.Platform != "" && pkg.Platform != "" && p.Platform != pkg.Platform {
			return routing.StoragePackage{}, storageExtractInvalid("the shared package is for another platform than a package")
		}
	}
	first := in.pkgs[0].ID
	files := make([]StorageCommonFileDTO, 0, len(in.files))
	for _, f := range in.files {
		files = append(files, in.common[f])
		pkg.SizeBytes += in.common[f].Size
	}
	slices.SortFunc(files, func(a, b StorageCommonFileDTO) int { return strings.Compare(a.Paths[first], b.Paths[first]) })
	if kind == routing.StorageKindBinary {
		return withSharedArchive(pkg, in.pkgs[0].ArchiveFormat)
	}
	reqs := make([]UploadFileRequest, 0, len(files))
	for _, c := range files {
		pkg.Files = append(pkg.Files, routing.StoragePackageFile{RelPath: c.Paths[first], Size: c.Size, SHA256: c.SHA256})
		reqs = append(reqs, UploadFileRequest{RelPath: c.Paths[first]})
	}
	if msg := checkStorageRelPaths(reqs); msg != "" {
		return routing.StoragePackage{}, storageExtractInvalid("%s", msg)
	}
	return pkg, nil
}

// commonPlatform is the platform every package states, "" when one states
// none or they differ: a binary shared package inherits it.
func commonPlatform(pkgs []routing.StoragePackage) string {
	plat := pkgs[0].Platform
	for _, p := range pkgs[1:] {
		if p.Platform != plat {
			return ""
		}
	}
	return plat
}

// sharedLibraryDirs are the library_dirs of a new binary shared package's
// descriptor, by the agent's rule (pkgfmt.LibraryDirs over the entries it
// keeps): the distinct directories below the archive root (the root is
// always on a dependant's library path) of every entry of the first package
// whose content is extracted, a content held at two paths counting both,
// sorted. The agent gets them with the job and refuses the extract before
// changing anything when its own differ. More than a descriptor may list, a
// directory name library_dirs cannot hold, or any without a platform to
// write a descriptor for, is refused. A model gets none.
func sharedLibraryDirs(pkg routing.StoragePackage, in extractInput) ([]string, error) {
	if pkg.Kind != routing.StorageKindBinary {
		return nil, nil
	}
	set := map[string]bool{}
	for _, c := range storageContents(in.pkgs[0]) {
		if d := path.Dir(c.path); d != "." && slices.Contains(in.files, c.sha256) {
			set[d] = true
		}
	}
	dirs := slices.Sorted(maps.Keys(set))
	switch {
	case len(dirs) > maxDescriptorLibraryDirs:
		return nil, storageExtractInvalid("the extracted files lie in more than %d directories, more than a descriptor may list as library directories", maxDescriptorLibraryDirs)
	case !validLibraryDirs(dirs):
		return nil, storageExtractInvalid("a directory of the extracted files is no valid library directory name for a descriptor")
	case len(dirs) > 0 && pkg.Platform == "":
		return nil, storageExtractInvalid("the extracted files lie below the archive root: name a platform for the shared package, so its descriptor can list their directories")
	}
	return dirs, nil
}

// setExtractLibraryDirs records the planned library directories in the
// job's snapshot (the done result's descriptor is checked against them).
func setExtractLibraryDirs(job *routing.StorageJob, dirs []string) error {
	if len(dirs) == 0 {
		return nil
	}
	var snap StorageJobSnapshot
	if err := json.Unmarshal([]byte(job.PackageSnapshot), &snap); err != nil {
		return err
	}
	snap.ExtractLibraryDirs = dirs
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	job.PackageSnapshot = string(raw)
	return nil
}

// withSharedArchive gives a new binary shared package its archive file: the
// first package's format, at the layout's archive path.
func withSharedArchive(pkg routing.StoragePackage, format string) (routing.StoragePackage, error) {
	ext := storageArchiveExt(format)
	rel := storageBinaryArchiveRel(pkg.Version, pkg.Variant, pkg.Platform, ext)
	if ext == "" || !routing.ValidStorageRelPath(rel) {
		return routing.StoragePackage{}, storageExtractInvalid("the version or variant is too long for the archive file name")
	}
	pkg.ArchiveFormat = format
	pkg.Files = []routing.StoragePackageFile{{RelPath: rel, Size: pkg.SizeBytes}}
	return pkg, nil
}

// checkNewSharedCoordinates applies the upload rules to a new shared
// package's name, version, variant, category and platform.
func checkNewSharedCoordinates(kind string, n NewSharedPackage) error {
	switch {
	case !routing.ValidStorageSegment(n.Name):
		return storageExtractInvalid("name must be a safe segment")
	case n.Variant != "" && (n.Variant == "_" || !routing.ValidStorageSegment(n.Variant)):
		return storageExtractInvalid("variant must be a safe segment other than _")
	case kind == routing.StorageKindBinary && !routing.ValidStorageSegment(n.Version):
		return storageExtractInvalid("a binary needs a version that is a safe segment")
	case kind == routing.StorageKindBinary && n.Category != "":
		return storageExtractInvalid("a binary has no category")
	case n.Platform != "" && (kind != routing.StorageKindBinary || !routing.ValidStoragePlatform(n.Platform)):
		return ErrStorageInvalidPlatform
	}
	if kind != routing.StorageKindModel {
		return nil
	}
	switch {
	case !routing.ValidStorageCategory(n.Category):
		return storageExtractInvalid("category must be one of %s", strings.Join(routing.StorageModelCategories, ", "))
	case n.Version != "" && !routing.ValidStorageSegment(n.Version):
		return storageExtractInvalid("version must be a safe segment")
	case n.Variant != "" && n.Version == "":
		return ErrStorageVariantRequiresVersion
	}
	return nil
}

// fillExtractJob sets the job's package (the shared package), snapshot and
// byte total.
func fillExtractJob(job *routing.StorageJob, shared routing.StoragePackage, in extractInput, existing bool) error {
	snap := storageDeleteSnapshot(shared)
	snap.PreviousState, snap.HFRepo, snap.HFCommit = "", "", ""
	snap.Shared = true
	snap.ExtractExisting = existing
	snap.ExtractFiles = slices.Clone(in.files)
	for _, p := range in.pkgs {
		snap.ExtractPackages = append(snap.ExtractPackages, p.ID)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	job.PackageID, job.PackageSnapshot = shared.ID, string(raw)
	for _, f := range in.files {
		job.BytesTotal += in.common[f].Size
	}
	return nil
}

// addExtractSectionJob adds a running extract to its server's section. A job
// whose snapshot is unreadable, or whose agent no longer declares
// storage_content_store, is failed instead and deriving continues.
func (s *Service) addExtractSectionJob(ctx context.Context, sec *AgentStorageSectionDTO, job routing.StorageJob) error {
	snap, ok := parseStorageSnapshot(job)
	if !ok || len(snap.ExtractPackages) == 0 {
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: msgSnapshotUnreadable}
		return s.dispatchStorageOutcome(ctx, job, out)
	}
	if s.featureWithdrawn(job.SourceServerID, AgentFeatureStorageContentStore) {
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: ErrStorageAgentTooOld.Error(), ErrorMessage: "the storage server's agent no longer declares a content store"}
		return s.dispatchStorageOutcome(ctx, job, out)
	}
	shared := AgentPackageSpecDTO{
		ID: snap.ID, Kind: snap.Kind, Category: snap.Category, Name: snap.Name, Version: snap.Version,
		Variant: snap.Variant, Platform: snap.Platform, ArchiveFormat: snap.ArchiveFormat, Files: copyFiles(snap), Shared: true,
	}
	sec.Extracts = append(sec.Extracts, AgentExtractDTO{
		JobID: job.ID, Shared: shared, Existing: snap.ExtractExisting,
		Packages: slices.Clone(snap.ExtractPackages), Files: slices.Clone(snap.ExtractFiles),
		LibraryDirs: slices.Clone(snap.ExtractLibraryDirs),
	})
	return nil
}

// recordExtractOutcome settles an extract job under catalogMu: done applies
// the agent's result to the catalog (a result that does not match the job
// fails it with extract.result_invalid), anything else fails a new shared
// package. The job is finished last, so a store error leaves it running
// and the agent's repeated report settles it again (every write is
// idempotent).
func (s *Service) recordExtractOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	s.storage.catalogMu.Lock()
	err := s.settleExtractLocked(ctx, job, &out)
	if err == nil {
		err = s.finishStorageJobStore(ctx, job, out)
	}
	if failed := job; err == nil {
		failed.State, failed.ErrorCode = out.State, out.ErrorCode
		if lateExtractRepairable(failed) {
			s.noteLateExtract(job.SourceServerID, job.ID)
		}
	}
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	s.transferDocumentChanged(job.SourceServerID)
	return nil
}

// settleExtractLocked settles a running extract's outcome. A job finished
// meanwhile (the sweeper may have failed it after the report read it
// running) takes a done outcome the late way (repairLateExtractLocked), as a
// report arriving after the failure would.
func (s *Service) settleExtractLocked(ctx context.Context, job routing.StorageJob, out *storageOutcome) error {
	cur, err := s.routes.StorageJob(ctx, job.ID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if routing.IsTerminalStorageJobState(cur.State) {
		if out.State == routing.StorageJobDone {
			return s.repairLateExtractLocked(ctx, job.ID, out.Result)
		}
		return nil
	}
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		*out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: msgSnapshotUnreadable}
		return nil
	}
	if out.State == routing.StorageJobDone {
		pkgs, err := s.extractPackagesByID(ctx, snap.ExtractPackages)
		if err != nil {
			return err
		}
		msg := extractResultMismatch(snap, pkgs, out.Result)
		if msg == "" {
			return s.applyExtractResult(ctx, snap, pkgs, out.Result)
		}
		slog.Warn("storage extract: rejecting a result that does not match the job", "job_id", job.ID, "reason", msg)
		*out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrExtractResultInvalid, ErrorMessage: msg}
	}
	return s.failExtractShared(ctx, snap, out.ErrorCode)
}

// extractPackagesByID loads the extract's packages; one that is gone is
// left out (the result check then refuses the result).
func (s *Service) extractPackagesByID(ctx context.Context, ids []string) (map[string]routing.StoragePackage, error) {
	out := make(map[string]routing.StoragePackage, len(ids))
	for _, id := range ids {
		p, err := s.routes.StoragePackage(ctx, id)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, nil
}

// failExtractShared fails the new shared package of an extract that did not
// finish (an existing one is untouched).
func (s *Service) failExtractShared(ctx context.Context, snap StorageJobSnapshot, code string) error {
	if snap.ExtractExisting {
		return nil
	}
	pkg, err := s.routes.StoragePackage(ctx, snap.ID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return nil
	}
	if err != nil || pkg.State != routing.StoragePackageIngesting {
		return err
	}
	if code == "" {
		code = storageErrJobFailed
	}
	return s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageFailed, code)
}

// applyExtractResult writes a matching result: the new shared package
// becomes ready with its reported files, every package gets its reported
// files (SetStoragePackageReady records each new content digest in the
// package's history) and depends on the shared package.
func (s *Service) applyExtractResult(ctx context.Context, snap StorageJobSnapshot, pkgs map[string]routing.StoragePackage, res *AgentTransferJobResult) error {
	byID := map[string]AgentPackageResultDTO{}
	for _, r := range res.Packages {
		byID[r.ID] = r
	}
	if !snap.ExtractExisting {
		r := byID[snap.ID]
		files := extractCarryFiles(nil, r.Files, false)
		descriptorJSON, _ := checkedDescriptor(snap.ID, r.Descriptor)
		content := routing.StoragePackageContent{
			Files: files, EntriesJSON: string(r.Entries), DescriptorJSON: descriptorJSON, Platform: snap.Platform,
			SizeBytes: storageFilesSize(files), UnpackedBytes: r.UnpackedBytes,
		}
		if err := s.routes.SetStoragePackageReady(ctx, snap.ID, content); err != nil {
			return err
		}
	}
	for _, id := range snap.ExtractPackages {
		p := pkgs[id]
		if err := s.routes.SetStoragePackageReady(ctx, id, extractedContent(p, byID[id])); err != nil {
			return err
		}
		if err := s.routes.SetStoragePackageDeps(ctx, id, routing.CleanStorageDepIDs(append(slices.Clone(p.Deps), snap.ID))); err != nil {
			return err
		}
	}
	return nil
}

// extractedContent is a package's content after the extract: its reported
// files (keeping each file's Hugging Face path and, for a repacked archive,
// its upstream digest), a binary's reported archive manifest, and its
// descriptor and platform unchanged.
func extractedContent(p routing.StoragePackage, r AgentPackageResultDTO) routing.StoragePackageContent {
	binary := p.Kind == routing.StorageKindBinary
	files := extractCarryFiles(p.Files, r.Files, binary)
	c := routing.StoragePackageContent{
		Files: files, EntriesJSON: p.EntriesJSON, DescriptorJSON: p.DescriptorJSON,
		Platform: p.Platform, SizeBytes: storageFilesSize(files), UnpackedBytes: p.UnpackedBytes,
	}
	if binary {
		c.EntriesJSON, c.UnpackedBytes = string(r.Entries), r.UnpackedBytes
	}
	return c
}

// extractCarryFiles builds the catalog files from the reported ones,
// carrying over the old file of the same rel_path's Hugging Face path. A
// repacked archive (repacked: a binary) whose SHA-256 changed records the
// upstream digest: the old file's upstream digest when it has one (an
// earlier repack), else its SHA-256.
func extractCarryFiles(old []routing.StoragePackageFile, reported []AgentFileSpecDTO, repacked bool) []routing.StoragePackageFile {
	out := make([]routing.StoragePackageFile, 0, len(reported))
	for _, f := range reported {
		nf := routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256}
		if i := slices.IndexFunc(old, func(o routing.StoragePackageFile) bool { return o.RelPath == f.RelPath }); i >= 0 {
			o := old[i]
			nf.HFPath, nf.UpstreamSHA256 = o.HFPath, o.UpstreamSHA256
			if repacked && o.SHA256 != f.SHA256 && nf.UpstreamSHA256 == "" {
				nf.UpstreamSHA256 = o.SHA256
			}
		}
		out = append(out, nf)
	}
	return out
}

func storageFilesSize(files []routing.StoragePackageFile) int64 {
	var n int64
	for _, f := range files {
		n += f.Size
	}
	return n
}

// extractResultMismatch checks an extract's done result against the job and
// the packages as the catalog holds them: exactly the job's packages (and a
// new shared package) are reported; a model keeps exactly its files without
// the extracted ones and a new model shared package holds exactly the
// planned files; a binary keeps its archive path and exactly its file
// entries without the extracted ones, and a new binary shared package holds
// every extracted file. It returns "" or the reason. Checking against the
// current rows keeps it true for a result applied before (a settle retried
// after a store error).
func extractResultMismatch(snap StorageJobSnapshot, pkgs map[string]routing.StoragePackage, res *AgentTransferJobResult) string {
	if res == nil {
		return "the agent reported no result"
	}
	byID, msg := extractResultByID(snap, res)
	if msg != "" {
		return msg
	}
	extracted := map[string]bool{}
	for _, f := range snap.ExtractFiles {
		extracted[f] = true
	}
	if !snap.ExtractExisting {
		if msg := extractSharedMismatch(snap, byID[snap.ID], extracted); msg != "" {
			return msg
		}
	}
	for _, id := range snap.ExtractPackages {
		if msg := extractOriginalReportMismatch(pkgs, byID, id, extracted); msg != "" {
			return msg
		}
	}
	return ""
}

// extractResultByID indexes the reported packages by ID; it refuses a
// report with more, fewer or repeated packages than the job's.
func extractResultByID(snap StorageJobSnapshot, res *AgentTransferJobResult) (map[string]AgentPackageResultDTO, string) {
	want := len(snap.ExtractPackages)
	if !snap.ExtractExisting {
		want++
	}
	byID := map[string]AgentPackageResultDTO{}
	for _, r := range res.Packages {
		byID[r.ID] = r
	}
	if len(res.Packages) != want || len(byID) != want {
		return nil, "the agent reported other packages than the job's"
	}
	return byID, ""
}

// extractOriginalReportMismatch checks the report of the job's package id.
func extractOriginalReportMismatch(pkgs map[string]routing.StoragePackage, byID map[string]AgentPackageResultDTO, id string, extracted map[string]bool) string {
	p, ok := pkgs[id]
	if !ok {
		return "a package of the job no longer exists"
	}
	r, ok := byID[id]
	if !ok {
		return "the agent did not report a package of the job"
	}
	return extractOriginalMismatch(p, r, extracted)
}

// extractSharedMismatch checks the reported new shared package.
func extractSharedMismatch(snap StorageJobSnapshot, r AgentPackageResultDTO, extracted map[string]bool) string {
	if snap.Kind != routing.StorageKindBinary {
		if !sameAgentFiles(r.Files, copyFiles(snap)) {
			return "the shared package's files differ from the planned ones"
		}
		return ""
	}
	if len(r.Files) != 1 || len(snap.Files) != 1 || r.Files[0].RelPath != snap.Files[0].RelPath || !validStorageSHA256(r.Files[0].SHA256) {
		return "the shared package's archive differs from the planned one"
	}
	held := entrySHAs(r.Entries)
	for sum := range extracted {
		if _, ok := held[sum]; !ok {
			return "the shared archive does not hold every extracted file"
		}
	}
	return sharedDescriptorMismatch(snap, r.Descriptor)
}

// sharedDescriptorMismatch checks a new binary shared package's reported
// descriptor: none when the snapshot names no platform, else exactly the
// platform and the planned library directories.
func sharedDescriptorMismatch(snap StorageJobSnapshot, raw json.RawMessage) string {
	if snap.Platform == "" {
		if !noDescriptor(raw) {
			return "the shared package has a descriptor, none was planned"
		}
		return ""
	}
	d, err := parseStorageDescriptor(raw)
	if err != nil || d.Platform != snap.Platform || d.InstallScript != "" || len(d.Entrypoints) != 0 || d.Network ||
		!slices.Equal(d.LibraryDirs, snap.ExtractLibraryDirs) {
		return "the shared package's descriptor differs from the planned one"
	}
	return ""
}

// extractOriginalMismatch checks one reported package against its row.
func extractOriginalMismatch(p routing.StoragePackage, r AgentPackageResultDTO, extracted map[string]bool) string {
	if p.Kind != routing.StorageKindBinary {
		var want []AgentFileSpecDTO
		for _, f := range p.Files {
			if !extracted[f.SHA256] {
				want = append(want, AgentFileSpecDTO{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
			}
		}
		if !sameAgentFiles(r.Files, want) {
			return "a package's reported files differ from its files without the extracted ones"
		}
		return ""
	}
	if len(r.Files) != 1 || len(p.Files) != 1 || r.Files[0].RelPath != p.Files[0].RelPath || !validStorageSHA256(r.Files[0].SHA256) {
		return "a package's reported archive differs from its archive"
	}
	got := entrySHAs(r.Entries)
	if got == nil {
		return "a package's reported archive manifest is unreadable"
	}
	wantPaths := map[string]bool{}
	for _, c := range storageContents(p) {
		if !extracted[c.sha256] {
			wantPaths[c.path] = true
		}
	}
	return repackedEntriesMismatch(got, wantPaths, extracted)
}

// repackedEntriesMismatch compares a repacked archive's entries (paths by
// SHA-256) with the paths the package keeps.
func repackedEntriesMismatch(got map[string][]string, wantPaths, extracted map[string]bool) string {
	for sum, paths := range got {
		if extracted[sum] {
			return "a repacked archive still holds an extracted file"
		}
		for _, path := range paths {
			if !wantPaths[path] {
				return "a repacked archive holds an entry the package did not keep"
			}
			delete(wantPaths, path)
		}
	}
	if len(wantPaths) != 0 {
		return "a repacked archive lost an entry the package keeps"
	}
	return ""
}

// entrySHAs maps the SHA-256 of every hashed file entry of an archive
// manifest to its paths; nil when the manifest cannot be read.
func entrySHAs(raw json.RawMessage) map[string][]string {
	var entries []storageArchiveEntry
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	out := map[string][]string{}
	for _, e := range entries {
		if !e.Dir && e.SHA256 != "" {
			out[e.SHA256] = append(out[e.SHA256], e.Path)
		}
	}
	return out
}

// sameAgentFiles compares two file lists by rel_path, size and SHA-256,
// ignoring order.
func sameAgentFiles(a, b []AgentFileSpecDTO) bool {
	if len(a) != len(b) {
		return false
	}
	byPath := make(map[string]AgentFileSpecDTO, len(b))
	for _, f := range b {
		byPath[f.RelPath] = f
	}
	for _, f := range a {
		if w, ok := byPath[f.RelPath]; !ok || w != f {
			return false
		}
		delete(byPath, f.RelPath)
	}
	return len(byPath) == 0
}

// settleLateExtract handles the outcome an agent reports for an extract the
// gateway already finished. A done result for a job the gateway failed
// itself (lateExtractRepairable) may describe a layout the agent did change,
// so it is applied when it matches the job, exactly as a timely one would
// have been: the packages get their new files and the dependency, a new
// shared package becomes ready. The job keeps its failed state (a finished
// job is never rewritten). Any terminal outcome is then acknowledged, so
// the agent stops reporting it; a store error is returned instead, and the
// agent's repeated report retries.
func (s *Service) settleLateExtract(ctx context.Context, serverID string, job routing.StorageJob, jr AgentTransferJobReport) error {
	if _, terminal := reportedJobState(jr.Phase); !terminal {
		return nil
	}
	if jr.Phase == transferPhaseDone && lateExtractRepairable(job) {
		s.storage.catalogMu.Lock()
		err := s.repairLateExtractLocked(ctx, job.ID, jr.Result)
		s.storage.catalogMu.Unlock()
		if err != nil {
			return err
		}
	}
	s.ackExtract(serverID, job.ID)
	return nil
}

// lateExtractRepairable reports whether job is an extract the gateway failed
// itself while its agent may have completed it: the sweeper's
// job.agent_silent or a withdrawn storage_content_store.
func lateExtractRepairable(job routing.StorageJob) bool {
	return job.Kind == routing.StorageJobExtract && job.State == routing.StorageJobFailed &&
		(job.ErrorCode == StorageErrAgentSilent || job.ErrorCode == ErrStorageAgentTooOld.Error())
}

// repairLateExtractLocked applies a late done result (settleLateExtract)
// when the catalog still matches the job: the new shared package failed or
// already repaired, an existing one still a ready shared package, every
// package ready or missing (none being deleted), and the result consistent
// with the packages (extractResultMismatch). Anything else is logged and
// left alone. Call with catalogMu held.
func (s *Service) repairLateExtractLocked(ctx context.Context, jobID string, res *AgentTransferJobResult) error {
	cur, err := s.routes.StorageJob(ctx, jobID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return nil
	}
	if err != nil || !lateExtractRepairable(cur) {
		return err
	}
	snap, ok := parseStorageSnapshot(cur)
	if !ok {
		return nil
	}
	fits, err := s.lateExtractTargetFits(ctx, snap)
	if err != nil {
		return err
	}
	if !fits {
		slog.Warn("storage extract: the shared package of a late result can no longer take it; left alone", "job_id", jobID)
		return nil
	}
	pkgs, err := s.extractPackagesByID(ctx, snap.ExtractPackages)
	if err != nil {
		return err
	}
	if id := unsettledExtractPackage(pkgs); id != "" {
		slog.Warn("storage extract: a package of a late result is neither ready nor missing; left alone", "job_id", jobID, "package_id", id)
		return nil
	}
	if msg := extractResultMismatch(snap, pkgs, res); msg != "" {
		slog.Warn("storage extract: a late result does not match the job; left alone", "job_id", jobID, "reason", msg)
		return nil
	}
	if err := s.applyExtractResult(ctx, snap, pkgs, res); err != nil {
		return err
	}
	slog.Info("storage extract: settled the late result of a failed extract", "job_id", jobID)
	return nil
}

// unsettledExtractPackage is the id of a package a late result may not
// change (one that is neither ready nor missing, e.g. being deleted), or "".
func unsettledExtractPackage(pkgs map[string]routing.StoragePackage) string {
	for _, id := range slices.Sorted(maps.Keys(pkgs)) {
		if st := pkgs[id].State; st != routing.StoragePackageReady && st != routing.StoragePackageMissing {
			return id
		}
	}
	return ""
}

// lateExtractTargetFits reports whether a late extract's shared package can
// still take its result: a new one failed by the gateway (or already
// repaired, ready), an existing one still a ready shared package.
func (s *Service) lateExtractTargetFits(ctx context.Context, snap StorageJobSnapshot) (bool, error) {
	sh, err := s.routes.StoragePackage(ctx, snap.ID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if snap.ExtractExisting {
		return sh.State == routing.StoragePackageReady && sh.Shared, nil
	}
	return sh.State == routing.StoragePackageReady || (sh.State == routing.StoragePackageFailed && storagePackageFilesOnDisk(sh)), nil
}

// noteLateExtract records that the gateway failed an extract itself
// (lateExtractRepairable) while its agent may still report a done outcome:
// until the server reports after it, a delete of the extract's packages is
// refused (lateExtractHolds).
func (s *Service) noteLateExtract(serverID, jobID string) {
	at := s.clock().UTC()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.lateExtracts == nil {
		s.storage.lateExtracts = map[string]map[string]time.Time{}
	}
	if s.storage.lateExtracts[serverID] == nil {
		s.storage.lateExtracts[serverID] = map[string]time.Time{}
	}
	s.storage.lateExtracts[serverID][jobID] = at
}

// markTransferReport records a transfer report of serverID ingested without
// error whose ingest began at at, with the jobs it reported in a phase that
// is not terminal. A late extract noted before at and not among them is
// settled (its outcome, had the agent kept one, was in the report and
// settled first) and forgotten. A report that began before the newest
// recorded one changes nothing.
func (s *Service) markTransferReport(serverID string, at time.Time, running map[string]struct{}) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if cur, ok := s.storage.transferReports[serverID]; ok && !at.After(cur.at) {
		return
	}
	if s.storage.transferReports == nil {
		s.storage.transferReports = map[string]transferReportMark{}
	}
	s.storage.transferReports[serverID] = transferReportMark{at: at, running: running}
	for id, noted := range s.storage.lateExtracts[serverID] {
		if _, still := running[id]; !still && noted.Before(at) {
			delete(s.storage.lateExtracts[serverID], id)
		}
	}
	if len(s.storage.lateExtracts[serverID]) == 0 {
		delete(s.storage.lateExtracts, serverID)
	}
}

// lateExtractHolds reports whether a late extract result may still change
// pkg: an extract the gateway failed itself (lateExtractRepairable) that
// works on pkg (as its shared package or one of its packages) and that no
// report of the server has settled yet (unsettledLateExtracts). Deleting
// pkg then could destroy the only copy of the extracted files, or leave the
// result nothing to apply to.
func (s *Service) lateExtractHolds(ctx context.Context, pkg routing.StoragePackage) (bool, error) {
	ids, known := s.unsettledLateExtracts(pkg.ServerID)
	if !known {
		hist, err := s.lateExtractHistoryIDs(ctx, pkg.ServerID)
		if err != nil {
			return false, err
		}
		ids = append(ids, hist...)
	}
	for _, id := range ids {
		j, err := s.routes.StorageJob(ctx, id)
		if errors.Is(err, routing.ErrStorageJobNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if lateExtractRepairable(j) && slices.Contains(storageJobPackageIDs(j), pkg.ID) {
			return true, nil
		}
	}
	return false, nil
}

// lateExtractHistoryIDs is the ids of serverID's extracts in its job
// history a late result could still repair (lateExtractRepairable), read
// once per process and remembered: the deletes before the server's first
// report each judge them, re-read by id, instead of reading the whole
// history again under catalogMu. An extract this process fails later is
// noted in lateExtracts.
func (s *Service) lateExtractHistoryIDs(ctx context.Context, serverID string) ([]string, error) {
	s.storage.mu.Lock()
	ids, read := s.storage.lateExtractHistory[serverID]
	s.storage.mu.Unlock()
	if read {
		return ids, nil
	}
	all, err := s.routes.StorageJobsBySource(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	ids = []string{}
	for _, j := range all {
		if lateExtractRepairable(j) {
			ids = append(ids, j.ID)
		}
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.lateExtractHistory == nil {
		s.storage.lateExtractHistory = map[string][]string{}
	}
	s.storage.lateExtractHistory[serverID] = ids
	return ids, nil
}

// unsettledLateExtracts lists the late extracts of serverID no report has
// settled: noted at or after the newest report's ingest began, or reported
// running by it (any job it reported in a phase that is not terminal).
// known is false when no report arrived since this process started: every
// late extract of the server then counts, the memory of earlier ones being
// gone.
func (s *Service) unsettledLateExtracts(serverID string) ([]string, bool) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	mark, known := s.storage.transferReports[serverID]
	set := map[string]struct{}{}
	for id, noted := range s.storage.lateExtracts[serverID] {
		if !known || !noted.Before(mark.at) {
			set[id] = struct{}{}
		}
	}
	for id := range mark.running {
		set[id] = struct{}{}
	}
	return slices.Sorted(maps.Keys(set)), known
}

// ackExtract adds a settled extract to its server's acknowledgements and
// pushes the document when the set changed.
func (s *Service) ackExtract(serverID, jobID string) {
	s.storage.mu.Lock()
	if s.storage.extractAcks == nil {
		s.storage.extractAcks = map[string]map[string]struct{}{}
	}
	acks := s.storage.extractAcks[serverID]
	if acks == nil {
		acks = map[string]struct{}{}
		s.storage.extractAcks[serverID] = acks
	}
	_, had := acks[jobID]
	acks[jobID] = struct{}{}
	s.storage.mu.Unlock()
	if !had {
		s.transferDocumentChanged(serverID)
	}
}

// pruneExtractAcks drops the acknowledgements of a server whose jobs its
// report no longer carries (the agent forgot their outcomes) and pushes the
// document when the set changed.
func (s *Service) pruneExtractAcks(serverID string, reported map[string]struct{}) {
	s.storage.mu.Lock()
	changed := false
	for id := range s.storage.extractAcks[serverID] {
		if _, ok := reported[id]; !ok {
			delete(s.storage.extractAcks[serverID], id)
			changed = true
		}
	}
	if len(s.storage.extractAcks[serverID]) == 0 {
		delete(s.storage.extractAcks, serverID)
	}
	s.storage.mu.Unlock()
	if changed {
		s.transferDocumentChanged(serverID)
	}
}

// extractAcksOf is the sorted acknowledgement list of a server's document.
func (s *Service) extractAcksOf(serverID string) []string {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return slices.Sorted(maps.Keys(s.storage.extractAcks[serverID]))
}
