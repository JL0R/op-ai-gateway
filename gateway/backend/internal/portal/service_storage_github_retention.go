// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// Retention of a GitHub source in mode auto: per track (name, variant,
// platform) of the source's packages, the newest keep_versions stay; older
// ones are deleted through the normal package delete unless installed on an
// AI server, excluded from clean-up, still needed as a dependency or busy.
// Shared packages created from the source go once nothing depends on them
// and they are neither installed nor excluded.
const (
	// githubReasonRetention is the snapshot reason of a delete the
	// retention of an auto source created.
	githubReasonRetention = "retention"
	// githubSourceRetentionBlocked is the source state while retention
	// waits for the installed-package inventories of the AI servers;
	// storageReasonRetentionBlocked is its error code.
	githubSourceRetentionBlocked  = "retention_blocked"
	storageReasonRetentionBlocked = "storage.retention_blocked"
	// agentSystemReportInterval is the agent's default
	// system_report_interval, the cadence at which it sends its
	// installed-package inventory again even when it did not change (it
	// sends a change at once). The gateway does not learn an agent's
	// configured value, so it assumes the default.
	agentSystemReportInterval = 30 * time.Minute
	// installedInventoryMaxAge is how old an AI server's newest inventory
	// may be before retention stops trusting it.
	installedInventoryMaxAge = 2 * agentSystemReportInterval
	// installedCopyReportGrace is how much later than a done copy an
	// inventory must be stored to settle it without holding the copy (the
	// package was removed again): an inventory sampled just before the
	// install may reach the gateway just after the done report.
	installedCopyReportGrace = 5 * time.Second
)

// installedMark is what this process knows about an AI server's installed
// inventory: when it last stored one (reportedAt) and the copies onto the
// server reported done that no stored inventory has settled yet (copy job id
// -> done time; an inventory row's install_job_id is its copy job's id).
type installedMark struct {
	reportedAt time.Time
	copies     map[string]time.Time
}

// ghRetentionMark is a source's newest retention run in this process: when,
// and whether the next pass should run it again regardless of its interval
// (it waited for imports or inventories, or failed).
type ghRetentionMark struct {
	at    time.Time
	again bool
}

// errRetentionSkip is a package retention leaves alone this time (excluded
// or in use since the plan was made).
var errRetentionSkip = errors.New("retention: package skipped")

// NoteInstalledPackagesReported records that the installed-package
// inventory of serverID was stored at at (the telemetry ingest calls it
// after a successful write). Retention deletes nothing while a copy target's
// inventory is unknown or stale.
func (s *Service) NoteInstalledPackagesReported(serverID string, at time.Time) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.installedMarks == nil {
		s.storage.installedMarks = map[string]installedMark{}
	}
	m := s.storage.installedMarks[serverID]
	m.reportedAt = at.UTC()
	s.storage.installedMarks[serverID] = m
}

// noteRetentionOutcome feeds a job outcome to retention: a done copy makes
// its target's inventory untrusted until an inventory settles it
// (noteInstalledCopy; a failed or cancelled copy installed nothing, the agent
// undid it, and one the agent finishes anyway reports done late,
// ingestFinishedJobReport), and any outcome but a failed or cancelled package
// delete makes the retention of the job's storage server due (a failed
// delete is retried at the next interval, not at once).
func (s *Service) noteRetentionOutcome(job routing.StorageJob, out storageOutcome) {
	if job.Kind == routing.StorageJobCopy && out.State == routing.StorageJobDone {
		s.noteInstalledCopy(job.TargetServerID, job.ID)
	}
	if job.SourceServerID == "" || (job.Kind == routing.StorageJobStorageDelete && out.State != routing.StorageJobDone) {
		return
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.ghRetentionDirty == nil {
		s.storage.ghRetentionDirty = map[string]struct{}{}
	}
	s.storage.ghRetentionDirty[job.SourceServerID] = struct{}{}
}

// noteInstalledCopy records that copy job jobID onto targetID was reported
// done now: until a stored inventory holds it, or one stored more than
// installedCopyReportGrace later does not (it was removed again), retention
// trusts none of the target's inventory (pendingCopiesLocked).
func (s *Service) noteInstalledCopy(targetID, jobID string) {
	if targetID == "" || jobID == "" {
		return
	}
	now := s.clock().UTC()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.installedMarks == nil {
		s.storage.installedMarks = map[string]installedMark{}
	}
	m := s.storage.installedMarks[targetID]
	if m.copies == nil {
		m.copies = map[string]time.Time{}
	}
	m.copies[jobID] = now
	s.storage.installedMarks[targetID] = m
}

// --- scheduling -----------------------------------------------------------------

// retainGitHubSources runs the retention of serverID's auto sources that are
// due (githubRetentionDue) and notes each run. The server's dirty mark is
// taken first, so a job finishing during the run makes the next pass run
// again.
func (s *Service) retainGitHubSources(ctx context.Context, serverID string, sources []routing.GitHubSource, now time.Time) error {
	s.storage.mu.Lock()
	_, dirty := s.storage.ghRetentionDirty[serverID]
	delete(s.storage.ghRetentionDirty, serverID)
	s.storage.mu.Unlock()
	var errs []error
	for _, src := range sources {
		if src.Mode != routing.GitHubModeAuto || !s.githubRetentionDue(src, dirty, now) {
			continue
		}
		again, err := s.retainGitHubSource(ctx, src)
		if err != nil {
			errs = append(errs, fmt.Errorf("retention of source %s: %w", src.ID, err))
		}
		s.storage.mu.Lock()
		if s.storage.ghRetention == nil {
			s.storage.ghRetention = map[string]ghRetentionMark{}
		}
		s.storage.ghRetention[src.ID] = ghRetentionMark{at: now, again: again || err != nil}
		s.storage.mu.Unlock()
	}
	return errors.Join(errs...)
}

// githubRetentionDue reports whether src's retention runs in this pass: it
// never ran in this process (a restart), its last run asked to run again,
// a job of its server finished since (dirty), or its check interval passed
// since its last run.
func (s *Service) githubRetentionDue(src routing.GitHubSource, dirty bool, now time.Time) bool {
	if dirty {
		return true
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	mark, ok := s.storage.ghRetention[src.ID]
	interval := time.Duration(src.CheckIntervalSeconds) * time.Second
	return !ok || mark.again || !now.Before(mark.at.Add(interval))
}

// forgetGitHubRetention drops sourceID's retention mark, so the next pass
// runs its retention (the source changed). Takes mu: call without mu held
// (ghSourceMu may be held).
func (s *Service) forgetGitHubRetention(sourceID string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	delete(s.storage.ghRetention, sourceID)
}

// --- one run --------------------------------------------------------------------

// applyRetention runs the retention of an auto source once: nothing while an
// import of the source's repository on its server is queued or running;
// while an AI server's installed inventory is unknown, stale or unsupported
// (retentionInstalled) nothing is deleted and the source shows
// retention_blocked; otherwise per track the newest keep_versions stay and
// the rest is deleted with reason retention unless installed, excluded,
// needed or busy, then every shared package from the source that nothing
// depends on, that is neither installed nor excluded. A package the normal
// delete refuses (busy, dependants, gone) is skipped this time. Idempotent:
// deleting packages neither count nor are deleted again.
func (s *Service) applyRetention(ctx context.Context, src routing.GitHubSource) error {
	_, err := s.retainGitHubSource(ctx, src)
	return err
}

// retainGitHubSource is applyRetention; again asks the next pass to run it
// once more (it waited for imports or inventories).
func (s *Service) retainGitHubSource(ctx context.Context, src routing.GitHubSource) (again bool, err error) {
	if src.Mode != routing.GitHubModeAuto || src.KeepVersions < 1 {
		return false, nil
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return true, err
	}
	if githubImportsPending(active, src) {
		return true, nil
	}
	installed, blocked, err := s.retentionInstalled(ctx)
	if err != nil {
		return true, err
	}
	s.recordRetentionState(ctx, src, blocked)
	if blocked {
		return true, nil
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, src.ServerID)
	if err != nil {
		return true, err
	}
	busy := activeJobPackages(active)
	ids := githubRetentionBuilds(src, pkgs, installed, busy)
	shared, err := s.retentionReleasedShared(ctx, src.ServerID, githubRetentionShared(src, pkgs, installed, busy))
	if err != nil {
		return true, err
	}
	return false, s.deleteForRetention(ctx, src, append(ids, shared...))
}

// retentionReleasedShared keeps of the orphaned shared candidates those
// retention may remove: a dependency of a package a retention delete removed
// (the done delete job's snapshot lists the package's dependencies), or a
// package the scheduler imported (its import job's snapshot carries reason
// auto_download). A shared package an operator imported and that never lost
// a dependant to retention stays. Both come from the server's job history,
// so they hold across a gateway restart; it is read only when there is a
// candidate.
func (s *Service) retentionReleasedShared(ctx context.Context, serverID string, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	jobs, err := s.routes.StorageJobsBySource(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	released := map[string]bool{}
	for _, j := range jobs {
		for _, id := range retentionReleasedBy(j) {
			released[id] = true
		}
	}
	out := candidates[:0]
	for _, id := range candidates {
		if released[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// retentionReleasedBy lists the shared packages job j releases to retention:
// a done retention delete its package's dependencies, a scheduler's GitHub
// import its own package.
func retentionReleasedBy(j routing.StorageJob) []string {
	isDelete := j.Kind == routing.StorageJobStorageDelete && j.State == routing.StorageJobDone
	if !isDelete && j.Kind != routing.StorageJobGitHubImport {
		return nil
	}
	snap, ok := parseStorageSnapshot(j)
	switch {
	case !ok:
		return nil
	case isDelete && snap.Reason == githubReasonRetention:
		return snap.Dependencies
	case !isDelete && snap.Reason == githubReasonAutoDownload:
		return []string{j.PackageID}
	}
	return nil
}

// githubImportsPending reports whether a GitHub import of src's repository
// on its server is queued or running: the order of the track is not final
// until it ends.
func githubImportsPending(active []routing.StorageJob, src routing.GitHubSource) bool {
	for _, j := range active {
		if j.Kind != routing.StorageJobGitHubImport || j.SourceServerID != src.ServerID {
			continue
		}
		if snap, ok := parseStorageSnapshot(j); !ok || snap.GHRepo == src.Repo {
			return true
		}
	}
	return false
}

// activeJobPackages is the set of packages a queued or running job works
// on (copies included: a package being copied is about to be installed).
func activeJobPackages(active []routing.StorageJob) map[string]bool {
	out := map[string]bool{}
	for _, j := range active {
		for _, id := range storageJobPackageIDs(j) {
			out[id] = true
		}
	}
	return out
}

// --- inventories ----------------------------------------------------------------

// retentionInstalled is the set of catalog package ids installed on any AI
// server (the inventory rows' package_id: the copy job's package, which the
// agent's ledger record carries), and whether some AI server may hold a
// package its stored inventory does not show (installedInventoryUncertain):
// then nothing may be deleted.
func (s *Service) retentionInstalled(ctx context.Context) (installed map[string]bool, blocked bool, err error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, false, err
	}
	now := s.clock().UTC()
	installed = map[string]bool{}
	for _, srv := range servers {
		rows, err := s.routes.InstalledPackages(ctx, srv.ID)
		if err != nil {
			return nil, false, err
		}
		uncertain, err := s.installedInventoryUncertain(ctx, srv.ID, rows, now)
		if err != nil || uncertain {
			return nil, uncertain, err
		}
		for _, r := range rows {
			installed[r.PackageID] = true
		}
	}
	return installed, false, nil
}

// installedInventoryUncertain reports whether serverID may hold an installed
// package its stored inventory does not show. A server that never reported
// an install directory was never a copy target (a copy needs one) and holds
// none. Otherwise its agent must declare storage_target and
// runtime_installed_binaries (unknown: not reported since the gateway
// started; unsupported: it cannot say what it holds), and this process must
// have stored its inventory (rows) within installedInventoryMaxAge, and
// every copy onto it reported done must be settled (pendingCopiesLocked).
func (s *Service) installedInventoryUncertain(ctx context.Context, serverID string, rows []routing.InstalledPackage, now time.Time) (bool, error) {
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil {
		return false, err
	}
	var ic InstallCaps
	if !ok || caps.InstallJSON == "" || json.Unmarshal([]byte(caps.InstallJSON), &ic) != nil || (!ic.BinariesDir && !ic.ModelsDir) {
		return false, nil
	}
	if !s.installedDeclared(serverID) {
		return true, nil
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	m, known := s.storage.installedMarks[serverID]
	if !known || m.reportedAt.IsZero() || now.Sub(m.reportedAt) > installedInventoryMaxAge {
		return true, nil
	}
	return pendingCopiesLocked(m, rows), nil
}

// pendingCopiesLocked drops the done copies of m that the stored inventory
// settles (rows hold the copy's install job, or the inventory was stored
// more than installedCopyReportGrace after the copy and does not, so it was
// removed again) and reports whether any is left. Call with mu held.
func pendingCopiesLocked(m installedMark, rows []routing.InstalledPackage) bool {
	if len(m.copies) == 0 {
		return false
	}
	held := make(map[string]bool, len(rows))
	for _, r := range rows {
		held[r.InstallJobID] = true
	}
	pending := false
	for id, doneAt := range m.copies {
		if held[id] || m.reportedAt.After(doneAt.Add(installedCopyReportGrace)) {
			delete(m.copies, id)
			continue
		}
		pending = true
	}
	return pending
}

// recordRetentionState writes the retention outcome to src (re-read under
// ghSourceMu): blocked sets retention_blocked on a source without another
// state (a check's rate_limited or error stays visible), an unblocked run
// clears retention_blocked and nothing else.
func (s *Service) recordRetentionState(ctx context.Context, src routing.GitHubSource, blocked bool) {
	s.storage.ghSourceMu.Lock()
	defer s.storage.ghSourceMu.Unlock()
	cur, err := s.githubSourceOf(ctx, src.ServerID, src.ID)
	if err != nil {
		return
	}
	switch {
	case blocked && cur.State == "" && cur.Mode == routing.GitHubModeAuto:
		cur.State, cur.Error = githubSourceRetentionBlocked, storageReasonRetentionBlocked
	case !blocked && cur.State == githubSourceRetentionBlocked:
		cur.State, cur.Error = "", ""
	default:
		return
	}
	if err := s.routes.UpdateGitHubSource(ctx, cur); err != nil && !errors.Is(err, routing.ErrGitHubSourceNotFound) {
		slog.Warn("storage github retention: recording the state failed", "source_id", src.ID, "err", err)
	}
}

// --- what goes ------------------------------------------------------------------

// githubSourcePackage reports whether p was created from src's repository
// (a scheduled or a manual import alike).
func githubSourcePackage(src routing.GitHubSource, p routing.StoragePackage) bool {
	return p.Source == routing.StorageSourceGitHub && p.GHRepo == src.Repo
}

// retentionCounted reports whether p is a catalogued version retention
// ranks and may delete: ready or missing. A failed package is the
// scheduler's retry and is never touched; a deleting or ingesting one is
// changing.
func retentionCounted(p routing.StoragePackage) bool {
	return p.State == routing.StoragePackageReady || p.State == routing.StoragePackageMissing
}

// retentionFree reports whether p may go: not installed anywhere, not
// excluded and not busy.
func retentionFree(p routing.StoragePackage, installed, busy map[string]bool) bool {
	return !p.ExcludeFromCleanup && !installed[p.ID] && !busy[p.ID]
}

// retentionTrack is a source's package line: name, variant and platform.
type retentionTrack struct{ name, variant, platform string }

// githubRetentionBuilds lists the packages of src's tracks past the newest
// keep_versions (githubTrackSurplus) that may go: free (retentionFree).
// Sorted by id. A track holds no shared package and only shared packages
// can be depended on, so no build is a dependency; the dependency
// protection is githubRetentionShared's (a shared package with any
// dependant stays).
func githubRetentionBuilds(src routing.GitHubSource, pkgs []routing.StoragePackage, installed, busy map[string]bool) []string {
	var out []string
	for id, p := range githubTrackSurplus(src, pkgs) {
		if retentionFree(p, installed, busy) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// githubTrackSurplus is, per track of src's packages that are not shared and
// are counted (retentionCounted), every package past the newest
// keep_versions (by gh_published_at, a missing one the oldest, ties by the
// larger tag), by id.
func githubTrackSurplus(src routing.GitHubSource, pkgs []routing.StoragePackage) map[string]routing.StoragePackage {
	tracks := map[retentionTrack][]routing.StoragePackage{}
	for _, p := range pkgs {
		if githubSourcePackage(src, p) && !p.Shared && retentionCounted(p) {
			k := retentionTrack{p.Name, p.Variant, p.Platform}
			tracks[k] = append(tracks[k], p)
		}
	}
	surplus := map[string]routing.StoragePackage{}
	for _, list := range tracks {
		slices.SortFunc(list, newestGitHubPackageFirst)
		for _, p := range list[min(src.KeepVersions, len(list)):] {
			surplus[p.ID] = p
		}
	}
	return surplus
}

// newestGitHubPackageFirst orders packages newest release first.
func newestGitHubPackageFirst(a, b routing.StoragePackage) int {
	var at, bt time.Time
	if a.GHPublishedAt != nil {
		at = *a.GHPublishedAt
	}
	if b.GHPublishedAt != nil {
		bt = *b.GHPublishedAt
	}
	switch {
	case githubReleaseAfter(at, a.GHTag, bt, b.GHTag):
		return -1
	case githubReleaseAfter(bt, b.GHTag, at, a.GHTag):
		return 1
	}
	return cmp.Compare(a.ID, b.ID)
}

// githubRetentionShared lists the shared packages created from src's
// repository that nothing depends on (a dependant being deleted still
// counts, so its shared package goes on a later run) and that are free
// (retentionFree): the candidates retentionReleasedShared narrows down.
// Sorted by id.
func githubRetentionShared(src routing.GitHubSource, pkgs []routing.StoragePackage, installed, busy map[string]bool) []string {
	depended := map[string]bool{}
	for _, p := range pkgs {
		for _, d := range p.Deps {
			depended[d] = true
		}
	}
	var out []string
	for _, p := range pkgs {
		if githubSourcePackage(src, p) && p.Shared && retentionCounted(p) && !depended[p.ID] && retentionFree(p, installed, busy) {
			out = append(out, p.ID)
		}
	}
	slices.Sort(out)
	return out
}

// --- deleting -------------------------------------------------------------------

// deleteForRetention deletes ids through the normal package delete, with
// reason retention and no initiating user. A package that is skipped or
// refused (excluded or in use meanwhile, busy, with dependants, gone) is
// logged and left for a later run; any other error is returned after the
// rest was tried.
func (s *Service) deleteForRetention(ctx context.Context, src routing.GitHubSource, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	srv, err := s.routes.AIServerByID(ctx, src.ServerID)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		err := s.runStoragePackageDelete(ctx, func() ([]string, error) {
			return s.retentionDeleteLocked(ctx, srv, id)
		})
		switch {
		case err == nil:
			slog.Info("storage github retention: package deleted", "source_id", src.ID, "package_id", id)
		case retentionRefusal(err):
			slog.Info("storage github retention: package skipped", "source_id", src.ID, "package_id", id, "reason", err.Error())
		default:
			errs = append(errs, fmt.Errorf("package %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// retentionDeleteLocked re-checks a planned package under catalogMu (it is
// not excluded and no job works on it, copies included, which the normal
// delete would cancel) and deletes it with reason retention.
func (s *Service) retentionDeleteLocked(ctx context.Context, srv routing.AIServer, packageID string) ([]string, error) {
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return nil, err
	}
	if pkg.ExcludeFromCleanup {
		return nil, errRetentionSkip
	}
	busy, err := s.packageHasActiveJob(ctx, pkg.ID)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, ErrStoragePackageBusy
	}
	_, touched, err := s.deleteStoragePackageLocked(ctx, githubSchedulerPrincipal, srv, packageID, githubReasonRetention)
	return touched, err
}

// retentionRefusal reports whether err is a delete retention skips this
// time rather than an error.
func retentionRefusal(err error) bool {
	return errors.Is(err, errRetentionSkip) || errors.Is(err, ErrStoragePackageBusy) ||
		errors.Is(err, routing.ErrStoragePackageHasDependants) || errors.Is(err, routing.ErrStoragePackageNotFound)
}

// --- exclusion ------------------------------------------------------------------

// SetStoragePackageExcluded marks a package of serverID as excluded from
// the automatic retention of GitHub sources, or lifts the mark (manage
// gate, like DeleteStoragePackage), and returns the package. Any package
// may carry the mark; only retention reads it.
func (s *Service) SetStoragePackageExcluded(ctx context.Context, principal auth.Token, serverID, packageID string, excluded bool) (StoragePackageDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StoragePackageDTO{}, err
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return StoragePackageDTO{}, err
	}
	if pkg.ServerID != srv.ID {
		return StoragePackageDTO{}, routing.ErrStoragePackageNotFound
	}
	if err := s.routes.SetStoragePackageExcluded(ctx, pkg.ID, excluded); err != nil {
		return StoragePackageDTO{}, err
	}
	pkg.ExcludeFromCleanup = excluded
	dto := storagePackageDTO(pkg)
	if dto.Dependants, err = s.routes.StoragePackageDependants(ctx, pkg.ID); err != nil {
		return StoragePackageDTO{}, err
	}
	if dto.Dependants == nil {
		dto.Dependants = []string{}
	}
	return dto, nil
}
