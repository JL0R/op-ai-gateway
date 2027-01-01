// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

var (
	// ErrStorageManageForbidden is a viewer attempting a manage action on a
	// storage server they may see.
	ErrStorageManageForbidden = errors.New("storage.manage_forbidden")
	// ErrStoragePackageBusy is a delete of a package that is being ingested or
	// is already being deleted, an upload that would replace a package that
	// is being deleted, or any change to a package an extract works on (and
	// the cancel of an extract, which runs to its end).
	ErrStoragePackageBusy = errors.New("storage.package_busy")
)

// Error codes the gateway records on a package it fails itself.
const (
	// StorageErrJobCancelled marks an ingesting package whose job was cancelled.
	StorageErrJobCancelled = "job.cancelled"
	// storageErrFilesMissing marks a package whose files left the storage disk.
	storageErrFilesMissing = "package.files_missing"
)

// storageErrFilesOnDisk reports whether a failed package with this error may
// still have files on the storage disk: a rejected upload or import (its
// result did not match, or its reported platform collided with another
// package), an ingest the agent finished after its cancel (a late done) or a
// rejected extract result. Such a package is never removed or replaced
// without a delete through the agent. archive.descriptor_invalid is not one:
// the agent also reports it for an archive it refused before installing
// anything, and a gateway-side descriptor rejection whose clean-up delete
// failed is the one case it misses.
func storageErrFilesOnDisk(code string) bool {
	switch code {
	case StorageErrUploadResultMismatch, StorageErrHFResultMismatch, StorageErrGitHubResultMismatch,
		StorageErrPlatformConflict, StorageErrJobCancelledInstalled, StorageErrExtractResultInvalid:
		return true
	}
	return false
}

// storagePackageFilesOnDisk reports whether a failed package may still have
// files on the storage disk: an error of storageErrFilesOnDisk, or a new
// shared package of an extract the gateway failed itself (the sweeper's
// job.agent_silent, a withdrawn storage_content_store) while the agent may
// have completed it; its late result settles it (settleLateExtract).
func storagePackageFilesOnDisk(p routing.StoragePackage) bool {
	if storageErrFilesOnDisk(p.Error) {
		return true
	}
	return p.Source == routing.StorageSourceExtract && (p.Error == StorageErrAgentSilent || p.Error == ErrStorageAgentTooOld.Error())
}

// StoragePackageFileDTO is one file of a catalog package.
type StoragePackageFileDTO struct {
	RelPath   string `json:"rel_path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
}

// StoragePackageDTO is one catalog entry as the portal shows it.
type StoragePackageDTO struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Category      string `json:"category"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Variant       string `json:"variant"`
	ArchiveFormat string `json:"archive_format"`
	Source        string `json:"source"`
	HFRepo        string `json:"hf_repo"`
	HFRevision    string `json:"hf_revision"`
	// GHRepo, GHTag and GHPublishedAt name the GitHub release a github
	// package came from (empty and null otherwise); ExcludeFromCleanup keeps
	// it out of a source's automatic retention.
	GHRepo             string                  `json:"gh_repo"`
	GHTag              string                  `json:"gh_tag"`
	GHPublishedAt      *time.Time              `json:"gh_published_at"`
	ExcludeFromCleanup bool                    `json:"exclude_from_cleanup"`
	State              string                  `json:"state"`
	Error              string                  `json:"error"`
	SizeBytes          int64                   `json:"size_bytes"`
	UnpackedBytes      int64                   `json:"unpacked_bytes"`
	Files              []StoragePackageFileDTO `json:"files"`
	EntryCount         int                     `json:"entry_count"`
	// Platform is the package row's platform (the descriptor's once a binary
	// is ready, else the requested one); empty when unknown or a model.
	Platform      string    `json:"platform"`
	InstallScript bool      `json:"install_script"`
	Entrypoints   []string  `json:"entrypoints"`
	Network       bool      `json:"network"`
	CreatedAt     time.Time `json:"created_at"`
	// Shared marks a shared package. Dependencies are the ids of the shared
	// packages this package depends on, Dependants the ids of the packages
	// depending on this shared package; both sorted, never null.
	Shared       bool     `json:"shared"`
	Dependencies []string `json:"dependencies"`
	Dependants   []string `json:"dependants"`
	// SharedSuggestions are the shared packages that already hold some of
	// this package's contents and that it does not depend on yet; never null,
	// empty for a shared or not ready package.
	SharedSuggestions []StorageSharedSuggestionDTO `json:"shared_suggestions"`
	// Image is a ready image package's metadata; null otherwise.
	Image *StorageImageDTO `json:"image"`
}

// StorageImageDTO is an image package's metadata: its pinned reference
// (op-images.invalid/<name>@<index digest>), its platform variants, the
// version label of its first platform and where it came from (upload or
// reference_build; BuiltAt and GitRevision are a reference build's).
type StorageImageDTO struct {
	IndexDigest  string                    `json:"index_digest"`
	Reference    string                    `json:"reference"`
	Platforms    []StorageImagePlatformDTO `json:"platforms"`
	VersionLabel string                    `json:"version_label"`
	Origin       string                    `json:"origin"`
	BuiltAt      *time.Time                `json:"built_at"`
	GitRevision  string                    `json:"git_revision"`
}

// StorageImagePlatformDTO is one platform variant of an image package.
type StorageImagePlatformDTO struct {
	Platform       string `json:"platform"`
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
	Layers         int    `json:"layers"`
	Created        string `json:"created"`
}

// storageImageDTO is the image of p, nil when p has no metadata that parses.
func storageImageDTO(p routing.StoragePackage) *StorageImageDTO {
	meta, ok := routing.ParseStorageImageMeta(p.ImageJSON)
	if !ok {
		return nil
	}
	dto := &StorageImageDTO{
		IndexDigest: meta.IndexDigest, Reference: routing.ImageReference(p.Name, meta.IndexDigest),
		Platforms:    make([]StorageImagePlatformDTO, 0, len(meta.Platforms)),
		VersionLabel: meta.VersionLabel, Origin: meta.Origin, BuiltAt: meta.BuiltAt, GitRevision: meta.GitRevision,
	}
	for _, pl := range meta.Platforms {
		dto.Platforms = append(dto.Platforms, StorageImagePlatformDTO{
			Platform: pl.Platform, ManifestDigest: pl.ManifestDigest, ConfigDigest: pl.ConfigDigest,
			Bytes: pl.Bytes, Layers: pl.Layers, Created: pl.Created,
		})
	}
	return dto
}

// StorageCatalogDTO is a storage server's catalog and its live status.
type StorageCatalogDTO struct {
	Packages  []StoragePackageDTO   `json:"packages"`
	CanManage bool                  `json:"can_manage"`
	Status    StorageAgentStatusDTO `json:"status"`
}

// authorizeStorageCatalog admits a caller who may see the storage server: it
// carries the storage role and is in StorageVisibleServerIDs (managed, or
// reached through a storage-access provision). Anything else is
// ErrServerNotFound. canManage is the storage side of the caller's rights.
func (s *Service) authorizeStorageCatalog(ctx context.Context, principal auth.Token, serverID string) (routing.AIServer, bool, error) {
	if srv, err := s.authorizeStorageServer(ctx, principal, serverID); err == nil {
		return srv, true, nil
	} else if !errors.Is(err, ErrServerNotFound) {
		return routing.AIServer{}, false, err
	}
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil || !srv.HasRole(routing.ServerRoleStorage) {
		return routing.AIServer{}, false, ErrServerNotFound
	}
	visible, err := s.StorageVisibleServerIDs(ctx, principal)
	if err != nil {
		return routing.AIServer{}, false, err
	}
	if !visible[serverID] {
		return routing.AIServer{}, false, ErrServerNotFound
	}
	return srv, false, nil
}

// authorizeStorageManage is the manage gate: ErrServerNotFound for what the
// caller cannot see, ErrStorageManageForbidden for a viewer.
func (s *Service) authorizeStorageManage(ctx context.Context, principal auth.Token, serverID string) (routing.AIServer, error) {
	srv, canManage, err := s.authorizeStorageCatalog(ctx, principal, serverID)
	if err != nil {
		return routing.AIServer{}, err
	}
	if !canManage {
		return routing.AIServer{}, ErrStorageManageForbidden
	}
	return srv, nil
}

// StorageCatalog returns the server's packages and status. A viewer gets the
// same catalog; HFTokenConfigured is a manager's knowledge only.
func (s *Service) StorageCatalog(ctx context.Context, principal auth.Token, serverID string) (StorageCatalogDTO, error) {
	srv, canManage, err := s.authorizeStorageCatalog(ctx, principal, serverID)
	if err != nil {
		return StorageCatalogDTO{}, err
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
	if err != nil {
		return StorageCatalogDTO{}, err
	}
	routing.SortStoragePackages(pkgs)
	out := StorageCatalogDTO{Packages: make([]StoragePackageDTO, 0, len(pkgs)), CanManage: canManage, Status: s.storageStatus(ctx, srv)}
	if !canManage {
		out.Status.HFTokenConfigured = false
	}
	dependants := map[string][]string{}
	for _, p := range pkgs {
		for _, dep := range p.Deps {
			dependants[dep] = append(dependants[dep], p.ID)
		}
	}
	suggestions := storageSharedSuggestions(pkgs)
	for _, p := range pkgs {
		dto := storagePackageDTO(p)
		if sugg := suggestions[p.ID]; sugg != nil {
			dto.SharedSuggestions = sugg
		}
		dto.Dependants = routing.CleanStorageDepIDs(dependants[p.ID])
		if dto.Dependants == nil {
			dto.Dependants = []string{}
		}
		out.Packages = append(out.Packages, dto)
	}
	return out, nil
}

func storagePackageDTO(p routing.StoragePackage) StoragePackageDTO {
	dto := StoragePackageDTO{
		ID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version,
		Variant: p.Variant, Platform: p.Platform, ArchiveFormat: p.ArchiveFormat, Source: p.Source, HFRepo: p.HFRepo, HFRevision: p.HFRevision,
		GHRepo: p.GHRepo, GHTag: p.GHTag, GHPublishedAt: p.GHPublishedAt, ExcludeFromCleanup: p.ExcludeFromCleanup,
		State: p.State, Error: p.Error, SizeBytes: p.SizeBytes, UnpackedBytes: p.UnpackedBytes,
		Files: make([]StoragePackageFileDTO, 0, len(p.Files)), CreatedAt: p.CreatedAt,
		Shared: p.Shared, Dependencies: append([]string{}, p.Deps...), Dependants: []string{}, SharedSuggestions: []StorageSharedSuggestionDTO{},
	}
	for _, f := range p.Files {
		dto.Files = append(dto.Files, StoragePackageFileDTO{RelPath: f.RelPath, SizeBytes: f.Size, SHA256: f.SHA256})
	}
	if p.EntriesJSON != "" {
		var entries []json.RawMessage
		if json.Unmarshal([]byte(p.EntriesJSON), &entries) == nil {
			dto.EntryCount = len(entries)
		}
	}
	dto.Entrypoints = []string{}
	if p.DescriptorJSON != "" {
		// The stored document was validated at ingest; a row that no longer
		// parses shows as legacy.
		if d, err := parseStorageDescriptor([]byte(p.DescriptorJSON)); err == nil {
			dto.InstallScript, dto.Network = d.InstallScript != "", d.Network
			dto.Entrypoints = append(dto.Entrypoints, d.Entrypoints...)
		}
	}
	dto.Image = storageImageDTO(p)
	return dto
}

// DeleteStoragePackage removes a package from a storage server. A failed
// package has nothing on disk and is removed at once, except one whose files
// may be on disk (storageErrFilesOnDisk: a rejected ingest, or one
// installed after its cancel); that one, like a ready or missing
// package, becomes deleting and a storage_delete job asks the agent to remove
// it. The job's snapshot is the package as it was, plus the state to return
// to.
func (s *Service) DeleteStoragePackage(ctx context.Context, principal auth.Token, serverID, packageID string) (StorageJobDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	var dto StorageJobDTO
	err = s.runStoragePackageDelete(ctx, func() ([]string, error) {
		d, touched, err := s.deleteStoragePackageLocked(ctx, principal, srv, packageID, "")
		dto = d
		return touched, err
	})
	return dto, err
}

// runStoragePackageDelete runs del under catalogMu, then releases the
// queued jobs of and pushes the documents of the servers it touched (the
// source, and the servers of the copies it cancelled), whatever its error.
func (s *Service) runStoragePackageDelete(ctx context.Context, del func() ([]string, error)) error {
	s.storage.catalogMu.Lock()
	touched, err := del()
	s.storage.catalogMu.Unlock()
	// Cancelled copies free slots and leave the documents of both servers.
	wctx := context.WithoutCancel(ctx)
	for _, id := range touched {
		if rerr := s.releaseQueuedStorageJobs(wctx, id); rerr != nil {
			slog.Warn("storage delete: releasing queued jobs failed", "server_id", id, "err", rerr)
		}
		s.transferDocumentChanged(id)
	}
	return err
}

// deleteStoragePackageLocked is DeleteStoragePackage under catalogMu, with
// reason as the job snapshot's reason (retention for the automatic
// retention, empty for an operator). touched lists the servers of the
// copies it cancelled.
func (s *Service) deleteStoragePackageLocked(ctx context.Context, principal auth.Token, srv routing.AIServer, packageID, reason string) (StorageJobDTO, []string, error) {
	var touched []string
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return StorageJobDTO{}, touched, err
	}
	if pkg.ServerID != srv.ID {
		return StorageJobDTO{}, touched, routing.ErrStoragePackageNotFound
	}
	prev, ok := storageDeletePreviousState(pkg)
	if !ok {
		return StorageJobDTO{}, touched, ErrStoragePackageBusy
	}
	if err := s.checkStoragePackageDeletable(ctx, pkg); err != nil {
		return StorageJobDTO{}, touched, err
	}
	// Queued and running copies of the package are then cancelled (spec
	// §5.10).
	if touched, err = s.cancelPackageCopiesLocked(ctx, pkg.ID); err != nil {
		return StorageJobDTO{}, touched, err
	}
	now := s.clock().UTC()
	snap := storageDeleteSnapshot(pkg)
	snap.PreviousState, snap.Reason = prev, reason
	if reason == githubReasonRetention {
		// The shared packages it depended on may follow it
		// (retentionReleasedShared).
		snap.Dependencies = slices.Clone(pkg.Deps)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return StorageJobDTO{}, touched, err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobStorageDelete, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, SourceServerID: srv.ID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: pkg.SizeBytes, CreatedAt: now, StartedAt: &now,
	}
	if pkg.State == routing.StoragePackageFailed && !storagePackageFilesOnDisk(pkg) {
		dto, err := s.deleteFilelessPackage(ctx, job, pkg, now)
		return dto, touched, err
	}
	// The job comes first: a crash after it leaves a running delete whose
	// outcome removes the row, a crash after the state change alone would leave
	// a package nothing could move.
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return StorageJobDTO{}, touched, err
	}
	if err := s.markPackageDeleting(ctx, job, pkg, prev, now); err != nil {
		return StorageJobDTO{}, touched, err
	}
	// The source's document changed too: the caller pushes it after unlock.
	if !slices.Contains(touched, srv.ID) {
		touched = append(touched, srv.ID)
	}
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], touched, nil
}

// checkStoragePackageDeletable refuses a delete before anything is
// cancelled or changed: a shared package other packages depend on stays
// until they are gone; any other active job on the package (another delete,
// an upload) makes it busy, whatever its state; so does a late extract
// result that may still change it (lateExtractHolds).
func (s *Service) checkStoragePackageDeletable(ctx context.Context, pkg routing.StoragePackage) error {
	if pkg.Shared {
		dependants, err := s.routes.StoragePackageDependants(ctx, pkg.ID)
		if err != nil {
			return err
		}
		if len(dependants) > 0 {
			return routing.ErrStoragePackageHasDependants
		}
	}
	busy, err := s.packageHasActiveJobExcludingCopies(ctx, pkg.ID)
	if err == nil && !busy {
		busy, err = s.lateExtractHolds(ctx, pkg)
	}
	if err != nil {
		return err
	}
	if busy {
		return ErrStoragePackageBusy
	}
	return nil
}

// deleteFilelessPackage removes a failed package with nothing on disk: a
// finished job is kept as the audit trail first, then the row is removed (a
// failure in between leaves a failed row to delete again).
func (s *Service) deleteFilelessPackage(ctx context.Context, job routing.StorageJob, pkg routing.StoragePackage, now time.Time) (StorageJobDTO, error) {
	job.State, job.FinishedAt = routing.StorageJobDone, &now
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return StorageJobDTO{}, err
	}
	if err := s.routes.DeleteStoragePackage(ctx, pkg.ID); err != nil {
		return StorageJobDTO{}, err
	}
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

// storageDeletePreviousState is the state a package returns to when its delete
// fails, and whether the package can be deleted at all (false: busy). A ready,
// missing or failed package keeps its state; a deleting or ingesting one is
// deletable only as an orphan.
func storageDeletePreviousState(pkg routing.StoragePackage) (string, bool) {
	switch pkg.State {
	case routing.StoragePackageReady, routing.StoragePackageMissing, routing.StoragePackageFailed:
		return pkg.State, true
	case routing.StoragePackageDeleting, routing.StoragePackageIngesting:
		// With no queued or running job behind it the package is an orphan (a
		// crash, or a cancel whose second write failed): nothing else can move
		// it, so it may be deleted like a missing one. The agent's delete is
		// idempotent, so an id it never had still ends as done.
		//
		// This rule needs package creation (Tasks 11 and 12) to be job-first,
		// or to insert package and job together under catalogMu: a package
		// row with no job yet would otherwise look like an orphan.
		//
		// An orphan whose files were never catalogued (storageErrFilesOnDisk)
		// returns to failed with its error when the delete fails, like the
		// delete that orphaned it would have restored it.
		if storagePackageFilesOnDisk(pkg) {
			return routing.StoragePackageFailed, true
		}
		return routing.StoragePackageMissing, true
	default:
		return "", false
	}
}

// markPackageDeleting moves the package to deleting after its delete job was
// created; when that write fails the job is finished failed (best effort) and
// the write's error is returned.
func (s *Service) markPackageDeleting(ctx context.Context, job routing.StorageJob, pkg routing.StoragePackage, prev string, now time.Time) error {
	keepErr := "" // a failed package keeps its error for the restore
	if prev == routing.StoragePackageFailed {
		keepErr = pkg.Error
	}
	err := s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageDeleting, keepErr)
	if err == nil {
		return nil
	}
	if ferr := s.routes.FinishStorageJob(ctx, job.ID, routing.StorageJobFailed, now, storageErrJobFailed, "the package could not be marked deleting", ""); ferr != nil {
		slog.Error("storage delete: finishing the job of an unmarked package failed", "job_id", job.ID, "err", ferr)
	}
	return err
}

// packageHasActiveJob reports whether a queued or running job references the
// package.
func (s *Service) packageHasActiveJob(ctx context.Context, packageID string) (bool, error) {
	return s.packageHasActiveJobKinds(ctx, packageID, true)
}

// packageHasActiveJobExcludingCopies is packageHasActiveJob without copy
// jobs, which a package delete cancels instead of refusing on.
func (s *Service) packageHasActiveJobExcludingCopies(ctx context.Context, packageID string) (bool, error) {
	return s.packageHasActiveJobKinds(ctx, packageID, false)
}

func (s *Service) packageHasActiveJobKinds(ctx context.Context, packageID string, copies bool) (bool, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return false, err
	}
	for _, j := range jobs {
		if j.Kind == routing.StorageJobCopy && !copies {
			continue
		}
		if slices.Contains(storageJobPackageIDs(j), packageID) {
			return true, nil
		}
	}
	return false, nil
}

// storageJobPackageIDs lists the packages a job works on: its package and,
// for an extract, every package it takes files out of.
func storageJobPackageIDs(j routing.StorageJob) []string {
	ids := []string{j.PackageID}
	if j.Kind == routing.StorageJobExtract {
		if snap, ok := parseStorageSnapshot(j); ok {
			ids = append(ids, snap.ExtractPackages...)
		}
	}
	return ids
}

// extractingPackage reports whether an active extract among jobs works on
// packageID (as one of its packages or as its shared package): its content
// is changing, so it is busy.
func extractingPackage(jobs []routing.StorageJob, packageID string) bool {
	for _, j := range jobs {
		if j.Kind == routing.StorageJobExtract && !routing.IsTerminalStorageJobState(j.State) &&
			slices.Contains(storageJobPackageIDs(j), packageID) {
			return true
		}
	}
	return false
}

func storageDeleteSnapshot(pkg routing.StoragePackage) StorageJobSnapshot {
	snap := StorageJobSnapshot{
		ID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name, Version: pkg.Version,
		Variant: pkg.Variant, Platform: pkg.Platform, ArchiveFormat: pkg.ArchiveFormat, Files: make([]StorageSnapshotFile, 0, len(pkg.Files)),
		HFRepo: pkg.HFRepo, HFCommit: pkg.HFRevision, PreviousState: pkg.State,
	}
	for _, f := range pkg.Files {
		snap.Files = append(snap.Files, StorageSnapshotFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	return snap
}

// recordStorageDeleteOutcome settles a delete job. The package is changed
// first (both changes are idempotent, so a retry after a failure is safe),
// then the job is finished: done removes the row (an unknown package is
// already gone), anything else re-judges the package against the last
// inventory. A job that is already terminal (a cancel won the race) leaves the
// package alone.
func (s *Service) recordStorageDeleteOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	// The job is finished under the same lock as the package change, so a
	// cancel cannot slip in between and see a running job whose package is
	// already gone. The push runs after the lock is released.
	s.storage.catalogMu.Lock()
	err := s.settleDeleteOutcomeLocked(ctx, job, out)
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

func (s *Service) settleDeleteOutcomeLocked(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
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
	return s.settleDeletePackage(ctx, job, out.State == routing.StorageJobDone)
}

// settleDeletePackage removes the row of a deleted package, or takes a package
// out of deleting by judging it against the server's last inventory (no
// inventory yet: missing, until the next one confirms the files). The delete
// may have removed some files before it failed or was cancelled, and the agent
// reports an inventory only when it changes, so the state before the delete
// cannot be trusted. A package that was failed before the delete (a rejected
// upload) returns to failed with its error: its files were never
// catalogued. Call with catalogMu held.
func (s *Service) settleDeletePackage(ctx context.Context, job routing.StorageJob, deleted bool) error {
	if deleted {
		if err := s.routes.DeleteStoragePackage(ctx, job.PackageID); err != nil && !errors.Is(err, routing.ErrStoragePackageNotFound) {
			return err
		}
		return nil
	}
	pkg, err := s.routes.StoragePackage(ctx, job.PackageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pkg.State != routing.StoragePackageDeleting {
		return nil
	}
	if snap, ok := parseStorageSnapshot(job); ok && snap.PreviousState == routing.StoragePackageFailed {
		code := pkg.Error
		if code == "" {
			code = storageErrJobFailed
		}
		return s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageFailed, code)
	}
	state, errMsg := s.judgeAgainstLastInventory(pkg)
	return s.routes.SetStoragePackageState(ctx, pkg.ID, state, errMsg)
}

// judgeAgainstLastInventory is the state a package has by the last inventory
// its server reported: ready when it holds every catalogued file, else missing.
func (s *Service) judgeAgainstLastInventory(p routing.StoragePackage) (state, errMsg string) {
	s.storage.mu.Lock()
	inv, known := s.storage.lastInventory[p.ServerID]
	s.storage.mu.Unlock()
	if known && inventoryHolds(inv, p) {
		return routing.StoragePackageReady, ""
	}
	return routing.StoragePackageMissing, storageErrFilesMissing
}

// RecordStorageInventory judges the ready and missing packages of serverID
// against the agent's on-disk inventory: every catalogued file present with
// the catalogued size is ready, anything else missing. Packages in another
// state are left alone (they are changing), and inventory ids the catalog does
// not know are ignored (a job cancelled mid-install can leave one). The last
// inventory of each server is kept so a package leaving deleting can be judged
// against it at once.
func (s *Service) RecordStorageInventory(ctx context.Context, serverID string, inv []StorageInventoryEntry) error {
	reported := make(map[string]map[string]int64, len(inv))
	for _, e := range inv {
		files := make(map[string]int64, len(e.Files))
		for _, f := range e.Files {
			files[f.RelPath] = f.Size
		}
		reported[e.PackageID] = files
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	// Kept first: a package that leaves deleting while this runs must see it.
	s.storage.mu.Lock()
	if s.storage.lastInventory == nil {
		s.storage.lastInventory = map[string]map[string]map[string]int64{}
	}
	s.storage.lastInventory[serverID] = reported
	s.storage.mu.Unlock()
	// The active jobs first: an extract that finishes between the two reads
	// has already settled the package rows read after it, so no verdict is
	// drawn from a row older than the job list.
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return err
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, serverID)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		want, errMsg, change := inventoryVerdict(p, active, reported)
		if !change {
			continue
		}
		if err := s.routes.SetStoragePackageState(ctx, p.ID, want, errMsg); err != nil {
			return err
		}
	}
	return nil
}

// inventoryVerdict is the state an inventory gives a ready or missing
// package (ready when it holds every catalogued file, else missing) and
// whether that changes it. A package an active extract works on is left
// alone: the extract changes its files on disk before its outcome reaches
// the catalog, and settles the package itself.
func inventoryVerdict(p routing.StoragePackage, active []routing.StorageJob, reported map[string]map[string]int64) (want, errMsg string, change bool) {
	if p.State != routing.StoragePackageReady && p.State != routing.StoragePackageMissing {
		return "", "", false
	}
	if extractingPackage(active, p.ID) {
		return "", "", false
	}
	want = routing.StoragePackageReady
	if !inventoryHolds(reported, p) {
		want, errMsg = routing.StoragePackageMissing, storageErrFilesMissing
	}
	return want, errMsg, want != p.State
}

// inventoryHolds reports whether the reported inventory has the package with
// every catalogued file at its catalogued size.
func inventoryHolds(reported map[string]map[string]int64, p routing.StoragePackage) bool {
	files, ok := reported[p.ID]
	if !ok {
		return false
	}
	for _, f := range p.Files {
		if size, ok := files[f.RelPath]; !ok || size != f.Size {
			return false
		}
	}
	return true
}
