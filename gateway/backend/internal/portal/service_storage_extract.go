// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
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
	if err := fillExtractJob(&job, pkg, in, false); err != nil {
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
	}
	return nil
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
		return storageExtractInvalid("the package belongs to another storage server")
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
	held := pathsBySHA(storageContents(t))
	for _, f := range in.files {
		if _, ok := held[f]; !ok {
			return routing.StoragePackage{}, storageExtractInvalid("an existing shared package must already hold every extracted file")
		}
	}
	return t, nil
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
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: "the job's package snapshot is unreadable"}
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
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	s.transferDocumentChanged(job.SourceServerID)
	return nil
}

func (s *Service) settleExtractLocked(ctx context.Context, job routing.StorageJob, out *storageOutcome) error {
	cur, err := s.routes.StorageJob(ctx, job.ID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if routing.IsTerminalStorageJobState(cur.State) {
		return nil
	}
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		*out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: "the job's package snapshot is unreadable"}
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
		content := routing.StoragePackageContent{
			Files: files, EntriesJSON: string(r.Entries), Platform: snap.Platform,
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
