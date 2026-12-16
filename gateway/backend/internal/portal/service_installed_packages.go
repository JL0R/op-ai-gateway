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

// InstallErrPackageInUse is the code of a delete_installed outcome the agent
// refuses because a runtime instance still runs a binary of the package.
const InstallErrPackageInUse = "install.package_in_use"

// InstallErrVerifyMismatch is the code of an installed_verify outcome whose
// package differs from the agent's install ledger; its message is the first
// mismatching path relative to the package root (empty for a package in a
// WSL distro).
const InstallErrVerifyMismatch = "install.verify_mismatch"

var (
	// ErrInstalledPackagesUnsupported is an installed-package request for an
	// agent that does not declare runtime_installed_binaries (too old, or its
	// declaration is not known yet).
	ErrInstalledPackagesUnsupported = errors.New("storage.installed_packages_unsupported")
	// ErrInstalledPackageNotFound is a delete of an install job id the agent's
	// inventory does not list.
	ErrInstalledPackageNotFound = errors.New("storage.installed_package_not_found")
	// ErrInstalledVerifyUnsupported is a verify for an agent that supports
	// installed packages but does not declare installed_verify.
	ErrInstalledVerifyUnsupported = errors.New("storage.installed_verify_unsupported")
)

// catalogPackageDigest is the digest of a package's file list, identical to the
// agent's pkgfmt.PackageDigest: hex SHA-256 over rel_path + "\x00" + sha256 +
// "\n" for every file, sorted by rel_path (ties by SHA-256). The agent records
// it for an installed package from the manifest of the copy job, which is the
// gateway's file list of the catalog package; for a binary that is the archive
// file, for a model its files.
func catalogPackageDigest(files []routing.StoragePackageFile) string {
	return routing.StoragePackageDigest(files)
}

// installedDeclared reports whether the agent of serverID declares
// runtime_installed_binaries AND storage_target: a delete is accepted only for
// an agent that will also be handed it (the target section is gated on
// storage_target). An unknown declaration counts as not declared.
func (s *Service) installedDeclared(serverID string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureInstalledBinaries) &&
		s.agentFeatures.Has(serverID, AgentFeatureStorageTarget)
}

// installedVerifyDeclared reports whether the agent of serverID also
// declares installed_verify (installedDeclared being the precondition).
func (s *Service) installedVerifyDeclared(serverID string) bool {
	return s.installedDeclared(serverID) && s.agentFeatures.Has(serverID, AgentFeatureInstalledVerify)
}

// installedCopyVerdict compares the installed inventory of dst at target with
// pkg for a target that declares runtime_installed_binaries: a row of that
// target with the same kind, category, name, version and variant and an
// equal digest is CopyReasonAlreadyPresent, with a different digest
// CopyReasonCollision, unless that row was installed from this same catalog
// package and its digest is one the package had earlier (its content
// history): that is CopyReasonInstalledEarlier. Otherwise "". An equal row
// that is a shared package the agent installed only as a dependency is no
// refusal but keep (true): an explicit copy of it is eligible and keeps it
// installed (copyVerdict); a row installed on its own wins over it. A row of
// another target never counts: a package installed natively does not block
// a copy into a WSL distro, nor the other way round. The verdict reads only
// the coordinates, the package digest and the target, never the
// re-verification witness (snapshot digest, verification). A target that
// does not declare the feature is never judged here (its agent refuses with
// install.target_exists).
func (s *Service) installedCopyVerdict(ctx context.Context, dst routing.AIServer, target string, pkg routing.StoragePackage) (reason string, keep bool, err error) {
	if !s.installedDeclared(dst.ID) {
		return "", false, nil
	}
	rows, err := s.routes.InstalledPackages(ctx, dst.ID)
	if err != nil {
		return "", false, err
	}
	digest := catalogPackageDigest(pkg.Files)
	earlier := s.newEarlierContents()
	for _, r := range rows {
		// A shared package installs below .shared and a plain one does
		// not: a row of the other sharedness is another place, never
		// present, a keep or a collision (the agent matches a dependency
		// only against a shared record, too).
		if routing.StorageJobInstallTarget(r.Target) != target || r.Shared != pkg.Shared ||
			r.Kind != pkg.Kind || r.Category != pkg.Category || r.Name != pkg.Name || r.Version != pkg.Version || r.Variant != pkg.Variant {
			continue
		}
		switch {
		case r.Digest == digest && r.Shared && r.AsDependency:
			keep = true
		case r.Digest == digest:
			return CopyReasonAlreadyPresent, false, nil
		case reason != CopyReasonCollision:
			if reason, err = earlier.otherDigestReason(ctx, r, pkg.ID); err != nil {
				return "", false, err
			}
		}
	}
	if keep {
		return "", true, nil
	}
	return reason, false, nil
}

// earlierContents answers, once per catalog package, whether an installed
// digest is an earlier content of it: the package's current digest and its
// content history are read on first need and memoised, so a list of
// installed rows costs at most two lookups per distinct package.
type earlierContents struct {
	s     *Service
	byPkg map[string]packageContents
}

// packageContents is a package's current digest and every digest it had; both
// empty for a package that no longer exists.
type packageContents struct {
	current string
	history map[string]struct{}
}

func (s *Service) newEarlierContents() *earlierContents {
	return &earlierContents{s: s, byPkg: map[string]packageContents{}}
}

// has reports whether digest is a content packageID had earlier: in its
// history and not its current one. A package id that is empty or unknown never
// matches.
func (e *earlierContents) has(ctx context.Context, packageID, digest string) (bool, error) {
	if packageID == "" {
		return false, nil
	}
	c, ok := e.byPkg[packageID]
	if !ok {
		var err error
		if c, err = e.load(ctx, packageID); err != nil {
			return false, err
		}
		e.byPkg[packageID] = c
	}
	_, inHistory := c.history[digest]
	return inHistory && digest != c.current, nil
}

func (e *earlierContents) load(ctx context.Context, packageID string) (packageContents, error) {
	pkg, err := e.s.routes.StoragePackage(ctx, packageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return packageContents{}, nil
	}
	if err != nil {
		return packageContents{}, err
	}
	digests, err := e.s.routes.StoragePackageContentDigests(ctx, packageID)
	if err != nil {
		return packageContents{}, err
	}
	c := packageContents{current: catalogPackageDigest(pkg.Files), history: make(map[string]struct{}, len(digests))}
	for _, d := range digests {
		c.history[d] = struct{}{}
	}
	return c, nil
}

// otherDigestReason judges an installed row at the package's coordinates with
// another digest: installed earlier when the row came from this very catalog
// package (packageID) and its history holds the digest, else a collision: a
// row from another package's earlier content still blocks the coordinates.
func (e *earlierContents) otherDigestReason(ctx context.Context, r routing.InstalledPackage, packageID string) (string, error) {
	if r.PackageID != packageID {
		return CopyReasonCollision, nil
	}
	ok, err := e.has(ctx, r.PackageID, r.Digest)
	if err != nil {
		return "", err
	}
	if ok {
		return CopyReasonInstalledEarlier, nil
	}
	return CopyReasonCollision, nil
}

// InstalledPackageDTO is one package installed on an AI server, as its agent
// reports it. DeleteJob is the running delete_installed job of the package, or
// else the newest delete of it that failed or was cancelled (so the refusal,
// e.g. install.package_in_use, stays visible until a new delete is started).
// VerifyJob is the running installed_verify job of the package, or else its
// newest verify whatever its outcome (done, or install.verify_mismatch with
// the relative path as its error message).
//
// Target is where it is installed (native or wsl:<distro>; Path is then a
// POSIX path inside the distro). The rest is a display-only second witness of
// a snapshot package, which never permits a start, a copy or a delete (the
// agent decides those from its own ledger): SnapshotDigest is the digest the
// agent recomputed from the tree on disk, InstallSnapshotDigest the one of the
// install job's done result (both empty when unknown), Verification the
// agent's last verification result, and StateChanged flags a package whose
// state differs from its install (installedStateChanged).
type InstalledPackageDTO struct {
	InstallJobID          string         `json:"install_job_id"`
	PackageID             string         `json:"package_id"`
	Kind                  string         `json:"kind"`
	Category              string         `json:"category"`
	Name                  string         `json:"name"`
	Version               string         `json:"version"`
	Variant               string         `json:"variant"`
	Digest                string         `json:"digest"`
	Path                  string         `json:"path"`
	Files                 int            `json:"files"`
	Bytes                 int64          `json:"bytes"`
	InstalledAt           time.Time      `json:"installed_at"`
	DeleteJob             *StorageJobDTO `json:"delete_job,omitempty"`
	VerifyJob             *StorageJobDTO `json:"verify_job,omitempty"`
	Target                string         `json:"target"`
	SnapshotDigest        string         `json:"snapshot_digest"`
	InstallSnapshotDigest string         `json:"install_snapshot_digest"`
	StateChanged          bool           `json:"state_changed"`
	// InstalledEarlier flags a package installed from an earlier content of its
	// catalog package: the record's digest is in the package's content history
	// and is not its current one.
	InstalledEarlier bool             `json:"installed_earlier"`
	Verification     *VerificationDTO `json:"verification,omitempty"`
	// Shared marks a shared package, AsDependency one the agent installed
	// only for a dependant (removed with its last dependant; an explicit
	// copy keeps it); Dependencies are the shared packages the package
	// depends on, by key and digest (always an array).
	Shared       bool                          `json:"shared"`
	AsDependency bool                          `json:"as_dependency"`
	Dependencies []routing.InstalledDependency `json:"dependencies"`
}

// VerificationDTO is the agent's last verification result of an installed
// snapshot package: State ok or failed, the allowlisted failure Class (only
// with failed; never a path) and At, since when this result holds. At is not
// the time of the last check: a later check with the same result keeps it.
type VerificationDTO struct {
	State string    `json:"state"`
	Class string    `json:"class,omitempty"`
	At    time.Time `json:"at"`
}

// installedStateChanged reports whether an installed package's witness says
// its state differs from its install: the reported snapshot digest differs
// from the install job's while both are non-empty, or the verification
// failed. A legacy package (no digests), and one whose reported digest is
// empty while its verification is ok, has not changed.
func installedStateChanged(reported, install, verificationState string) bool {
	if verificationState == routing.InstalledVerificationFailed {
		return true
	}
	return reported != "" && install != "" && reported != install
}

// InstalledPackagesDTO is the installed inventory of one AI server. Supported
// is whether its agent declares runtime_installed_binaries; VerifySupported
// whether it also declares installed_verify (the portal offers the verify
// action only then); AllowInstalledBinaries mirrors the agent-local opt-in
// that lets an installed binary run (informational: the gateway cannot change
// it, ADR-024).
type InstalledPackagesDTO struct {
	Supported              bool                  `json:"supported"`
	VerifySupported        bool                  `json:"verify_supported"`
	AllowInstalledBinaries bool                  `json:"allow_installed_binaries"`
	Packages               []InstalledPackageDTO `json:"packages"`
}

// InstalledPackages lists the packages the agent of serverID reports as
// installed (authorizeServer). The list is driven by the agent's inventory,
// never by jobs: a package whose copy job ended cancelled (the agent finished
// it anyway, a late done) is listed and can be deleted like any other.
func (s *Service) InstalledPackages(ctx context.Context, principal auth.Token, serverID string) (InstalledPackagesDTO, error) {
	srv, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	rows, err := s.routes.InstalledPackages(ctx, srv.ID)
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	out := InstalledPackagesDTO{Supported: s.installedDeclared(srv.ID), VerifySupported: s.installedVerifyDeclared(srv.ID), Packages: make([]InstalledPackageDTO, 0, len(rows))}
	out.AllowInstalledBinaries = s.copyTargetView(ctx, srv).caps.AllowInstalledBinaries
	jobs, err := s.installedJobsOf(ctx, srv.ID, len(rows))
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	earlier := s.newEarlierContents()
	for _, r := range rows {
		dto := InstalledPackageDTO{
			InstallJobID: r.InstallJobID, PackageID: r.PackageID, Kind: r.Kind, Category: r.Category, Name: r.Name,
			Version: r.Version, Variant: r.Variant, Digest: r.Digest, Path: r.Path, Files: r.Files, Bytes: r.Bytes, InstalledAt: r.InstalledAt,
			Target: routing.StorageJobInstallTarget(r.Target), SnapshotDigest: r.SnapshotDigest,
			Shared: r.Shared, AsDependency: r.AsDependency, Dependencies: append([]routing.InstalledDependency{}, r.Dependencies...),
		}
		if r.VerificationState != "" && r.VerifiedAt != nil {
			dto.Verification = &VerificationDTO{State: r.VerificationState, Class: r.VerificationClass, At: *r.VerifiedAt}
		}
		if dto.InstallSnapshotDigest, err = s.installSnapshotDigest(ctx, r); err != nil {
			return InstalledPackagesDTO{}, err
		}
		if dto.InstalledEarlier, err = earlier.has(ctx, r.PackageID, r.Digest); err != nil {
			return InstalledPackagesDTO{}, err
		}
		dto.StateChanged = installedStateChanged(r.SnapshotDigest, dto.InstallSnapshotDigest, r.VerificationState)
		dto.DeleteJob, dto.VerifyJob = jobs.dtosOf(ctx, s, r.InstallJobID)
		out.Packages = append(out.Packages, dto)
	}
	return out, nil
}

// installSnapshotDigest is the snapshot digest of the done result of r's
// install job, "" when the job is gone, is not a copy of r's server, or
// recorded none. Only a row that carries a witness (a reported snapshot digest
// or a verification) reads it: without one there is nothing to compare, so
// the inventory of plain packages costs no job lookups.
func (s *Service) installSnapshotDigest(ctx context.Context, r routing.InstalledPackage) (string, error) {
	if r.SnapshotDigest == "" && r.VerificationState == "" {
		return "", nil
	}
	job, err := s.routes.StorageJob(ctx, r.InstallJobID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if job.Kind != routing.StorageJobCopy || job.TargetServerID != r.ServerID {
		return "", nil
	}
	return job.SnapshotDigest, nil
}

// installedJobs are the delete and verify jobs to show beside an AI server's
// installed packages, by install job id (installedDeleteJobs,
// installedVerifyJobs).
type installedJobs struct {
	deletes, verifies map[string]routing.StorageJob
}

func (s *Service) installedJobsOf(ctx context.Context, serverID string, packages int) (installedJobs, error) {
	deletes, err := s.installedDeleteJobs(ctx, serverID, packages)
	if err != nil {
		return installedJobs{}, err
	}
	verifies, err := s.installedVerifyJobs(ctx, serverID, packages)
	if err != nil {
		return installedJobs{}, err
	}
	return installedJobs{deletes: deletes, verifies: verifies}, nil
}

// dtosOf returns the delete and the verify job of installJobID as DTOs (nil
// when there is none).
func (j installedJobs) dtosOf(ctx context.Context, s *Service, installJobID string) (del, verify *StorageJobDTO) {
	if job, ok := j.deletes[installJobID]; ok {
		d := s.storageJobDTOs(ctx, []routing.StorageJob{job})[0]
		del = &d
	}
	if job, ok := j.verifies[installJobID]; ok {
		v := s.storageJobDTOs(ctx, []routing.StorageJob{job})[0]
		verify = &v
	}
	return del, verify
}

// installedVerifyJobs maps an install job id to the verify job to show for
// it: the active one, else the newest one, whatever its outcome. The jobs
// are read by target and kind, newest first.
func (s *Service) installedVerifyJobs(ctx context.Context, serverID string, packages int) (map[string]routing.StorageJob, error) {
	jobs, err := s.recentInstalledJobs(ctx, serverID, routing.StorageJobInstalledVerify, packages)
	if err != nil {
		return nil, err
	}
	out := map[string]routing.StorageJob{}
	for _, j := range jobs {
		id := installedJobIDOf(j)
		if id == "" {
			continue
		}
		if cur, seen := out[id]; !seen || (!routing.IsTerminalStorageJobState(j.State) && routing.IsTerminalStorageJobState(cur.State)) {
			out[id] = j
		}
	}
	return out, nil
}

// installedJobWindow is how many of a server's newest finished jobs of one
// installed-job kind the list reads per installed package it shows, plus
// installedJobWindowMin: storage_jobs is never pruned, and a list poll must
// not read the whole history. A package whose newest finished job is older
// than the window shows none (its verification state still shows).
const (
	installedJobWindowPerPackage = 4
	installedJobWindowMin        = 64
)

// recentInstalledJobs is serverID's active jobs of kind followed by its
// newest jobs of kind within the window for packages installed packages,
// each newest first (an active job may appear twice).
func (s *Service) recentInstalledJobs(ctx context.Context, serverID, kind string, packages int) ([]routing.StorageJob, error) {
	active, err := s.routes.StorageJobsByTargetKind(ctx, serverID, kind, true, 0)
	if err != nil {
		return nil, err
	}
	recent, err := s.routes.StorageJobsByTargetKind(ctx, serverID, kind, false, installedJobWindowMin+installedJobWindowPerPackage*packages)
	if err != nil {
		return nil, err
	}
	return append(active, recent...), nil
}

// isInstalledJobKind reports whether kind is a job on an installed package
// (delete_installed, installed_verify): no source, the AI server as target,
// the install job id in its snapshot.
func isInstalledJobKind(kind string) bool {
	return kind == routing.StorageJobInstalledDelete || kind == routing.StorageJobInstalledVerify
}

// installedJobIDOf is the install job id a delete_installed or
// installed_verify job targets.
func installedJobIDOf(job routing.StorageJob) string {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		return ""
	}
	return snap.InstallJobID
}

// installedDeleteJobs maps an install job id to the delete job to show for it:
// the active one, else the newest one that did not succeed. The jobs are read
// by target and kind (not from the mixed per-server list), newest first.
func (s *Service) installedDeleteJobs(ctx context.Context, serverID string, packages int) (map[string]routing.StorageJob, error) {
	jobs, err := s.recentInstalledJobs(ctx, serverID, routing.StorageJobInstalledDelete, packages)
	if err != nil {
		return nil, err
	}
	out := map[string]routing.StorageJob{}
	seen := map[string]bool{}
	for _, j := range jobs {
		id := installedJobIDOf(j)
		if id == "" {
			continue
		}
		if !routing.IsTerminalStorageJobState(j.State) {
			out[id] = j
			seen[id] = true
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true // the newest finished job decides
		if j.State != routing.StorageJobDone {
			out[id] = j
		}
	}
	return out, nil
}

// DeleteInstalledPackage asks the agent of serverID to remove the package it
// installed through the copy job installJobID. Authorization is authorizeServer
// (whoever manages the server), the agent must declare
// runtime_installed_binaries (else ErrInstalledPackagesUnsupported) and list the
// package (else ErrInstalledPackageNotFound). It creates a running
// delete_installed job with no source and the server as target, delivered as a
// delete entry of the target's document; its outcome is accepted only from that
// target. A delete already running for the package returns that job. A new
// delete cancels a running verify of the package (cancelInstalledVerifiesLocked):
// the operator chose to remove it, and the agent starts the delete only once
// that verify stopped reading.
func (s *Service) DeleteInstalledPackage(ctx context.Context, principal auth.Token, serverID, installJobID string) (StorageJobDTO, error) {
	srv, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if !s.installedDeclared(srv.ID) {
		return StorageJobDTO{}, ErrInstalledPackagesUnsupported
	}
	return s.createInstalledJob(ctx, principal, srv, installJobID, routing.StorageJobInstalledDelete)
}

// VerifyInstalledPackage asks the agent of serverID to re-hash every file of
// the package it installed through the copy job installJobID against its
// install ledger. The rights and checks are DeleteInstalledPackage's
// (authorizeServer, runtime_installed_binaries and storage_target, the
// package listed), and the agent must also declare installed_verify (else
// ErrInstalledVerifyUnsupported). It creates a running installed_verify job
// with no source and the server as target, delivered as a verify entry of
// the target's document; its outcome (done, or failed
// install.verify_mismatch naming the first mismatching relative path) is
// accepted only from that target. A verify already running for the package
// returns that job.
func (s *Service) VerifyInstalledPackage(ctx context.Context, principal auth.Token, serverID, installJobID string) (StorageJobDTO, error) {
	srv, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if !s.installedDeclared(srv.ID) {
		return StorageJobDTO{}, ErrInstalledPackagesUnsupported
	}
	if !s.installedVerifyDeclared(srv.ID) {
		return StorageJobDTO{}, ErrInstalledVerifyUnsupported
	}
	return s.createInstalledJob(ctx, principal, srv, installJobID, routing.StorageJobInstalledVerify)
}

// createInstalledJob creates (under catalogMu) a running job of kind on the
// installed package installJobID of srv, or returns the one already running,
// and pushes the target's document when it created one.
func (s *Service) createInstalledJob(ctx context.Context, principal auth.Token, srv routing.AIServer, installJobID, kind string) (StorageJobDTO, error) {
	s.storage.catalogMu.Lock()
	job, created, err := s.createInstalledJobLocked(ctx, principal, srv, installJobID, kind)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return StorageJobDTO{}, err
	}
	if created {
		s.transferDocumentChanged(srv.ID)
	}
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

func (s *Service) createInstalledJobLocked(ctx context.Context, principal auth.Token, srv routing.AIServer, installJobID, kind string) (routing.StorageJob, bool, error) {
	rows, err := s.routes.InstalledPackages(ctx, srv.ID)
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	i := slices.IndexFunc(rows, func(r routing.InstalledPackage) bool { return r.InstallJobID == installJobID })
	if i < 0 {
		return routing.StorageJob{}, false, ErrInstalledPackageNotFound
	}
	row := rows[i]
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	for _, j := range active {
		if j.Kind == kind && j.TargetServerID == srv.ID && installedJobIDOf(j) == installJobID {
			return j, false, nil
		}
	}
	raw, err := json.Marshal(StorageJobSnapshot{
		Kind: row.Kind, Category: row.Category, Name: row.Name, Version: row.Version, Variant: row.Variant,
		Files: []StorageSnapshotFile{}, InstallJobID: row.InstallJobID,
	})
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	now := s.clock().UTC()
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: kind, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, TargetServerID: srv.ID, PackageSnapshot: string(raw), BytesTotal: row.Bytes,
		CreatedAt: now, StartedAt: &now,
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return routing.StorageJob{}, false, err
	}
	// The delete exists before a verify is cancelled: a failed insert must
	// not leave the verify cancelled with no delete. A failed cancel leaves
	// the verify running; the agent starts the delete once it ends.
	if kind == routing.StorageJobInstalledDelete {
		if err := s.cancelInstalledVerifiesLocked(ctx, active, srv.ID, installJobID); err != nil {
			slog.Warn("installed package delete: cancelling its verify failed", "server_id", srv.ID, "job_id", job.ID, "err", err)
		}
	}
	return job, true, nil
}

// cancelInstalledVerifiesLocked finishes the active installed_verify jobs of
// the package installJobID on serverID as cancelled (no code, like
// CancelStorageJob): a delete supersedes a verify of the package it removes.
// The document the caller pushes then carries the delete without the
// verify; the agent starts the delete once that verify stopped reading.
// Call with catalogMu held.
func (s *Service) cancelInstalledVerifiesLocked(ctx context.Context, active []routing.StorageJob, serverID, installJobID string) error {
	for _, j := range active {
		if j.Kind != routing.StorageJobInstalledVerify || j.TargetServerID != serverID || installedJobIDOf(j) != installJobID {
			continue
		}
		err := s.routes.FinishStorageJob(ctx, j.ID, routing.StorageJobCancelled, s.clock().UTC(), "", "", "")
		if err != nil && !errors.Is(err, routing.ErrStorageJobFinished) {
			return err
		}
	}
	return nil
}

// recordInstalledJobOutcome settles a delete_installed or installed_verify
// job from the outcome the target reported (RecordTransferReport passes only the target through,
// StorageJobReportedBy) or the sweeper produced. The installed inventory is not
// touched: it follows the agent's next sample, which drops the package once its
// ledger entry is gone. The job finishes under catalogMu (a cancel or sweep that
// already finished it is not an error) and the target's document is pushed
// after the lock is released.
func (s *Service) recordInstalledJobOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	out.Result = nil
	s.storage.catalogMu.Lock()
	err := s.finishStorageJobStore(ctx, job, out)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	for _, id := range jobServerIDs(job) {
		s.transferDocumentChanged(id)
	}
	return nil
}

// installedDeletes lists the running delete_installed jobs of serverID as
// document entries; a job whose snapshot is unreadable is omitted (the sweeper
// fails it).
func installedDeletes(jobs []routing.StorageJob, serverID string) []AgentInstalledDeleteDTO {
	out := []AgentInstalledDeleteDTO{}
	for _, j := range jobs {
		if j.Kind != routing.StorageJobInstalledDelete || j.State != routing.StorageJobRunning || j.TargetServerID != serverID {
			continue
		}
		if id := installedJobIDOf(j); id != "" {
			out = append(out, AgentInstalledDeleteDTO{JobID: j.ID, InstallJobID: id})
		}
	}
	return out
}

// installedVerifies lists the running installed_verify jobs of serverID as
// document entries; a job whose snapshot is unreadable is omitted (the
// sweeper fails it).
func installedVerifies(jobs []routing.StorageJob, serverID string) []AgentInstalledVerifyDTO {
	out := []AgentInstalledVerifyDTO{}
	for _, j := range jobs {
		if j.Kind != routing.StorageJobInstalledVerify || j.State != routing.StorageJobRunning || j.TargetServerID != serverID {
			continue
		}
		if id := installedJobIDOf(j); id != "" {
			out = append(out, AgentInstalledVerifyDTO{JobID: j.ID, InstallJobID: id})
		}
	}
	return out
}
