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
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// Retention of a GitHub source in mode auto: per track (name, variant,
// platform) of the source's packages, the newest keep_versions stay; older
// ones are deleted through the normal package delete unless installed on an
// AI server, excluded from clean-up or busy (the delete refuses a package
// another one still depends on). Shared packages created from the source go
// once nothing depends on them, they are neither installed nor excluded, and
// retention released them (a retention delete removed a package depending
// on them, or the scheduler imported them).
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
// server reported done that no stored inventory has settled yet (by copy job
// id; an inventory row's install_job_id is its copy job's id).
type installedMark struct {
	reportedAt time.Time
	copies     map[string]installedCopy
}

// installedCopy is a copy no stored inventory settled yet: when it was
// reported done (doneAt), the catalog package it installed and the install
// target it installed into (native or wsl:<distro>). unsure marks a running
// copy the gateway failed or cancelled itself (the sweeper, an operator's
// cancel) while the agent may still finish it: doneAt is then the time the
// gateway gave up, and until an inventory settles it retention treats its
// package as installed instead of distrusting the whole target (an
// agent-reported failure installed nothing and is never noted).
type installedCopy struct {
	doneAt    time.Time
	packageID string
	target    string
	unsure    bool
}

// settledBy reports whether an inventory stored at reportedAt settles c
// without holding it: it was stored more than installedCopyReportGrace
// after the copy, so the package was removed again.
func (c installedCopy) settledBy(reportedAt time.Time) bool {
	return reportedAt.After(c.doneAt.Add(installedCopyReportGrace))
}

// heldBy reports whether an inventory stored at reportedAt with the given
// rows (install job ids, and package id + target pairs, installedRowKey)
// settles c by holding it: a row carries c's job, or the inventory was
// stored after c and a row of the same target carries c's package (an
// explicit copy of a shared package an earlier copy installed reports done
// with the earlier record). A row stored before c, or of another target,
// says nothing about c.
func (c installedCopy) heldBy(id string, reportedAt time.Time, jobs, pkgs map[string]bool) bool {
	return jobs[id] || (c.packageID != "" && reportedAt.After(c.doneAt) && pkgs[installedRowKey(c.packageID, c.target)])
}

// installedRowKey keys an inventory row by package id and install target.
func installedRowKey(packageID, target string) string {
	return packageID + "\x00" + routing.StorageJobInstallTarget(target)
}

// clone returns m with its own copies map (a snapshot taken under mu that
// stays valid after mu is released).
func (m installedMark) clone() installedMark {
	m.copies = maps.Clone(m.copies)
	return m
}

// pruneCopies drops the copies of m that no longer matter: those an
// inventory stored after their grace settles (settledBy), and those older
// than twice installedInventoryMaxAge, which an inventory that old or older
// cannot settle (it is stale and blocks by itself).
func (m installedMark) pruneCopies(now time.Time) {
	for id, c := range m.copies {
		if c.settledBy(m.reportedAt) || now.Sub(c.doneAt) > 2*installedInventoryMaxAge {
			delete(m.copies, id)
		}
	}
}

// ghRetentionMark is a source's newest retention run in this process: when,
// and whether the next pass should run it again regardless of its interval
// (it waited for imports or inventories, or failed).
type ghRetentionMark struct {
	at    time.Time
	again bool
}

// errRetentionSkip is a package retention leaves alone this time (excluded
// or in use since the plan was made); errRetentionInventoryMoved stops a
// run's deletes because a copy was reported done since it read the
// inventories.
var (
	errRetentionSkip           = errors.New("retention: package skipped")
	errRetentionInventoryMoved = errors.New("retention: a copy finished during the run")
)

// NoteInstalledPackagesReported records that the installed-package
// inventory of serverID was stored at at (the telemetry ingest calls it
// after a successful write; a time older than the one noted is kept out)
// and drops the copies it settles by time (pruneCopies; the run settles the
// rest against the stored rows).
// Retention deletes nothing while a copy target's inventory is unknown or
// stale.
func (s *Service) NoteInstalledPackagesReported(serverID string, at time.Time) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.installedMarks == nil {
		s.storage.installedMarks = map[string]installedMark{}
	}
	m := s.storage.installedMarks[serverID]
	// at keeps its monotonic reading (the ingest's receive time), which
	// orders it against the copy notes (markNow).
	if at.After(m.reportedAt) {
		m.reportedAt = at
	}
	m.pruneCopies(m.reportedAt)
	s.storage.installedMarks[serverID] = m
}

// noteRetentionOutcome feeds a job outcome to retention: a done copy makes
// its target's inventory untrusted until an inventory settles it
// (noteInstalledCopy); a running copy the gateway fails itself
// (out.gatewaySide: the sweeper) keeps its package as installed until an
// inventory settles it, since the agent may still finish it; a failed or
// cancelled copy the agent reported installed nothing (the agent undid it)
// and is not noted, and one the agent finishes anyway after the gateway gave
// up reports done late, or failed or cancelled late, which drops its unsure
// note (ingestFinishedJobReport). Any outcome but a failed
// or cancelled package delete makes the retention of the job's storage
// server due (a failed delete is retried at the next interval, not at once).
func (s *Service) noteRetentionOutcome(job routing.StorageJob, out storageOutcome) {
	switch {
	case job.Kind != routing.StorageJobCopy:
	case out.State == routing.StorageJobDone:
		s.noteInstalledCopy(job, false)
	case out.gatewaySide && job.State == routing.StorageJobRunning:
		s.noteInstalledCopy(job, true)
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

// noteInstalledCopy records copy job onto its target as done now (unsure:
// failed or cancelled by the gateway while the agent may still finish it,
// installedCopy). Until a stored inventory settles it (settledCopies) a done
// copy makes retention trust none of the target's inventory, an unsure one
// keeps its package as installed. Both move installedEpoch on, so a
// retention run that read the inventories before deletes nothing more
// (retentionDeleteLocked). A done copy replaces an unsure note of the same
// job (the agent finished it after all); an unsure note never replaces a
// done one (a cancel that raced the done report).
func (s *Service) noteInstalledCopy(job routing.StorageJob, unsure bool) {
	if job.TargetServerID == "" || job.ID == "" {
		return
	}
	now := s.markNow(s.clock().UTC())
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	m := s.installedMarkLocked(job.TargetServerID)
	m.pruneCopies(now)
	if c, ok := m.copies[job.ID]; ok && unsure && !c.unsure {
		return
	}
	s.storage.installedEpoch++
	m.copies[job.ID] = installedCopy{
		doneAt: now, packageID: job.PackageID, target: routing.StorageJobInstallTarget(job.InstallTarget), unsure: unsure,
	}
	s.storage.installedMarks[job.TargetServerID] = m
}

// installedMarkLocked is serverID's installed mark with a copies map, for
// the caller to change and store back. Call with mu held.
func (s *Service) installedMarkLocked(serverID string) installedMark {
	if s.storage.installedMarks == nil {
		s.storage.installedMarks = map[string]installedMark{}
	}
	m := s.storage.installedMarks[serverID]
	if m.copies == nil {
		m.copies = map[string]installedCopy{}
	}
	return m
}

// noteGivenUpCopyRunning refreshes the unsure note of a copy the gateway
// gave up on (cancelled or failed it) while its target still reports it
// running: the agent may finish it later, so its package stays installed
// for retention until an inventory stored more than
// installedCopyReportGrace after the newest such report settles it. A
// refresh does not move installedEpoch (the agent reports a running job
// often, and retention would stall); a note an inventory had already
// settled is noted again and does.
func (s *Service) noteGivenUpCopyRunning(job routing.StorageJob) {
	if job.TargetServerID == "" || job.ID == "" {
		return
	}
	now := s.markNow(s.clock().UTC())
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	m := s.installedMarkLocked(job.TargetServerID)
	m.pruneCopies(now)
	c, ok := m.copies[job.ID]
	if ok && !c.unsure {
		return // reported done meanwhile
	}
	if !ok {
		s.storage.installedEpoch++
	}
	m.copies[job.ID] = installedCopy{
		doneAt: now, packageID: job.PackageID, target: routing.StorageJobInstallTarget(job.InstallTarget), unsure: true,
	}
	s.storage.installedMarks[job.TargetServerID] = m
}

// dropGivenUpCopyNote drops the unsure note of a copy the gateway gave up on
// once its target reports it failed or cancelled: the agent undid the copy
// and installed nothing, so its package need not stay installed until an
// inventory settles the note. A done note stays (the agent finished the copy
// after all). installedEpoch is not moved: a run that read the marks before
// still keeps the package, which only deletes less.
func (s *Service) dropGivenUpCopyNote(job routing.StorageJob) {
	if job.TargetServerID == "" || job.ID == "" {
		return
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if c, ok := s.storage.installedMarks[job.TargetServerID].copies[job.ID]; ok && c.unsure {
		delete(s.storage.installedMarks[job.TargetServerID].copies, job.ID)
	}
}

// markNow is the time retention's installed marks are taken at: the
// monotonic clock under the default service clock, so a wall-clock step on
// the gateway host never makes an older inventory settle a newer copy or
// keep a future-dated mark trusted; fallback (the injected clock) in tests.
func (s *Service) markNow(fallback time.Time) time.Time {
	if s.monotonicMarks {
		return time.Now()
	}
	return fallback
}

// noteCopyGivenUp notes a running copy the gateway is about to cancel or
// fail outside the outcome path (an operator's cancel) as unsure
// (noteInstalledCopy). Call before the job leaves the active set.
func (s *Service) noteCopyGivenUp(job routing.StorageJob) {
	if job.Kind == routing.StorageJobCopy && job.State == routing.StorageJobRunning {
		s.noteInstalledCopy(job, true)
	}
}

// pruneInstalledMarks drops the installed marks of AI servers that no
// longer exist.
func (s *Service) pruneInstalledMarks(servers []routing.AIServer) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if len(s.storage.installedMarks) == 0 {
		return
	}
	exists := make(map[string]struct{}, len(servers))
	for _, srv := range servers {
		exists[srv.ID] = struct{}{}
	}
	dropMissingSources(s.storage.installedMarks, exists)
}

// --- scheduling -----------------------------------------------------------------

// retainGitHubSources runs the retention of serverID's auto sources that are
// due (githubRetentionDue) and notes each run unless its source changed
// since gens, the generations read before sources (markGitHubRetention).
// The server's dirty mark is taken first, so a job finishing during the run
// makes the next pass run again.
func (s *Service) retainGitHubSources(ctx context.Context, serverID string, sources []routing.GitHubSource, gens map[string]uint64, now time.Time) error {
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
		s.markGitHubRetention(src.ID, gens[src.ID], ghRetentionMark{at: now, again: again || err != nil})
	}
	return errors.Join(errs...)
}

// githubRetentionGens is a snapshot of the sources' retention generations
// (forgetGitHubRetention moves one on; a source without an entry is at 0).
func (s *Service) githubRetentionGens() map[string]uint64 {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return maps.Clone(s.storage.ghRetentionGen)
}

// markGitHubRetention notes a finished run of sourceID's retention unless
// the source changed while it ran (its generation is no longer gen): the run
// worked from the old row, so the next pass must run it again.
func (s *Service) markGitHubRetention(sourceID string, gen uint64, mark ghRetentionMark) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.ghRetentionGen[sourceID] != gen {
		return
	}
	if s.storage.ghRetention == nil {
		s.storage.ghRetention = map[string]ghRetentionMark{}
	}
	s.storage.ghRetention[sourceID] = mark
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
// runs its retention (the source changed), and moves its generation on, so
// a run in flight does not write its mark back (markGitHubRetention). Takes
// mu: call without mu held (ghSourceMu may be held).
func (s *Service) forgetGitHubRetention(sourceID string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	delete(s.storage.ghRetention, sourceID)
	if s.storage.ghRetentionGen == nil {
		s.storage.ghRetentionGen = map[string]uint64{}
	}
	s.storage.ghRetentionGen[sourceID]++
}

// --- one run --------------------------------------------------------------------

// applyRetention runs the retention of an auto source once: nothing while an
// import of the source's repository on its server is queued or running;
// while an AI server may hold a package its stored inventory does not show
// (retentionInstalled) nothing is deleted and the source shows
// retention_blocked; otherwise per track the newest keep_versions stay and
// the rest is deleted with reason retention unless installed, excluded or
// busy, then every shared package from the source that nothing depends on,
// that is neither installed nor excluded, and that retention released
// (retentionReleasedShared: a dependency of a package a retention delete
// removed, or imported by the scheduler). A package the normal delete
// refuses (busy, dependants, gone) is skipped this time, and a copy reported
// done during the run stops its deletes (deleteForRetention). Idempotent:
// deleting packages neither count nor are deleted again.
func (s *Service) applyRetention(ctx context.Context, src routing.GitHubSource) error {
	_, err := s.retainGitHubSource(ctx, src)
	return err
}

// retainGitHubSource is applyRetention; again asks the next pass to run it
// once more (it waited for imports or inventories, or a copy stopped its
// deletes).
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
	installed, epoch, blocked, err := s.retentionInstalled(ctx)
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
	return s.deleteForRetention(ctx, src, append(ids, shared...), epoch)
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
// agent's ledger record carries), the installedEpoch read before any
// inventory (retentionDeleteLocked deletes only while it holds), and whether
// some AI server may hold a package its stored inventory does not show
// (serverInstalled): then nothing may be deleted.
func (s *Service) retentionInstalled(ctx context.Context) (installed map[string]bool, epoch uint64, blocked bool, err error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	s.storage.mu.Lock()
	epoch = s.storage.installedEpoch
	s.storage.mu.Unlock()
	now := s.clock().UTC()
	installed = map[string]bool{}
	for _, srv := range servers {
		pkgIDs, uncertain, err := s.serverInstalled(ctx, srv.ID, now)
		if err != nil || uncertain {
			return nil, 0, uncertain, err
		}
		for _, id := range pkgIDs {
			installed[id] = true
		}
	}
	return installed, epoch, false, nil
}

// serverInstalled is the package ids serverID holds (its stored inventory,
// and the packages of its unsettled unsure copies, installedCopy), and
// whether the server may hold an installed package it does not show. A
// server that never
// reported an install directory was never a copy target (a copy needs one)
// and holds none. Otherwise its agent must declare storage_target and
// runtime_installed_binaries (unknown: not reported since the gateway
// started; unsupported: it cannot say what it holds), this process must
// have stored its inventory within installedInventoryMaxAge, and every copy
// onto it reported done must be settled (settledCopies). The mark is read
// before the rows: rows stored before the mark's report time would settle
// a copy by time while missing it, so the rows are never older than the
// report time the copies are judged by.
func (s *Service) serverInstalled(ctx context.Context, serverID string, now time.Time) ([]string, bool, error) {
	target, err := s.installCopyTarget(ctx, serverID)
	if err != nil {
		return nil, false, err
	}
	var mark installedMark
	if target {
		var ok bool
		if mark, ok = s.trustedInstalledMark(serverID, now); !ok {
			return nil, true, nil
		}
	}
	rows, err := s.routes.InstalledPackages(ctx, serverID)
	if err != nil {
		return nil, false, err
	}
	pkgIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		pkgIDs = append(pkgIDs, r.PackageID)
	}
	if !target {
		return pkgIDs, false, nil
	}
	pending, unsure := s.settleCopies(serverID, mark, rows)
	return append(pkgIDs, unsure...), pending, nil
}

// installCopyTarget reports whether serverID reported an install directory
// (binaries or models), so a copy may have installed onto it.
func (s *Service) installCopyTarget(ctx context.Context, serverID string) (bool, error) {
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil || !ok || caps.InstallJSON == "" {
		return false, err
	}
	var ic InstallCaps
	if json.Unmarshal([]byte(caps.InstallJSON), &ic) != nil {
		return false, nil
	}
	return ic.BinariesDir || ic.ModelsDir, nil
}

// trustedInstalledMark is a snapshot of serverID's installed mark, and
// whether its agent declares its inventory and this process stored one
// within installedInventoryMaxAge.
func (s *Service) trustedInstalledMark(serverID string, now time.Time) (installedMark, bool) {
	if !s.installedDeclared(serverID) {
		return installedMark{}, false
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	now = s.markNow(now)
	m, known := s.storage.installedMarks[serverID]
	if !known || m.reportedAt.IsZero() || now.Sub(m.reportedAt) > installedInventoryMaxAge {
		return installedMark{}, false
	}
	return m.clone(), true
}

// settleCopies judges the copies of the snapshot mark against rows
// (settledCopies), drops the settled ones from serverID's live mark unless
// a copy was noted again since, and reports whether a done copy is left and
// the packages of the unsure copies left.
func (s *Service) settleCopies(serverID string, mark installedMark, rows []routing.InstalledPackage) (pending bool, unsure []string) {
	settled, pending, unsure := settledCopies(mark, rows)
	if len(settled) == 0 {
		return pending, unsure
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	live := s.storage.installedMarks[serverID]
	for _, id := range settled {
		if c, ok := live.copies[id]; ok && c == mark.copies[id] {
			delete(live.copies, id)
		}
	}
	return pending, unsure
}

// settledCopies splits the copies of m into those the stored inventory
// rows settle, whether a done copy is left (the target may hold a package
// its rows do not show) and the packages of the unsure copies left (kept as
// installed). A copy is settled when the rows hold it (installedCopy.heldBy)
// or when m's inventory was stored more than installedCopyReportGrace after
// it and does not (removed again, or the agent never finished it).
func settledCopies(m installedMark, rows []routing.InstalledPackage) (settled []string, pending bool, unsure []string) {
	if len(m.copies) == 0 {
		return nil, false, nil
	}
	jobs := make(map[string]bool, len(rows))
	pkgs := make(map[string]bool, len(rows))
	for _, r := range rows {
		jobs[r.InstallJobID] = true
		pkgs[installedRowKey(r.PackageID, r.Target)] = true
	}
	for id, c := range m.copies {
		switch {
		case c.heldBy(id, m.reportedAt, jobs, pkgs) || c.settledBy(m.reportedAt):
			settled = append(settled, id)
		case c.unsure:
			unsure = append(unsure, c.packageID)
		default:
			pending = true
		}
	}
	return settled, pending, unsure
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
// are counted (retentionCounted), the packages past what the track keeps
// (trackSurplus), by id.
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
		for _, p := range trackSurplus(list, src.KeepVersions) {
			surplus[p.ID] = p
		}
	}
	return surplus
}

// trackSurplus is the surplus of one track's packages, ranked newest first
// (by gh_published_at, a missing one the oldest, ties by the larger tag):
// only ready packages fill the keep slots, so a missing one never leaves the
// track without a usable package. Every ready package past the newest keep
// goes, and a missing one only once it is older than the oldest ready
// package kept (with fewer ready packages than keep, none goes).
func trackSurplus(list []routing.StoragePackage, keep int) []routing.StoragePackage {
	slices.SortFunc(list, newestGitHubPackageFirst)
	var out []routing.StoragePackage
	kept := 0
	for _, p := range list {
		switch {
		case p.State == routing.StoragePackageReady && kept < keep:
			kept++
		case p.State == routing.StoragePackageReady || kept >= keep:
			out = append(out, p)
		}
	}
	return out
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
// rest was tried. Once a copy was reported done since the run read the
// inventories at epoch, the rest is left and again asks the next pass to
// run once more: the copied package may be one of them.
func (s *Service) deleteForRetention(ctx context.Context, src routing.GitHubSource, ids []string, epoch uint64) (again bool, err error) {
	if len(ids) == 0 {
		return false, nil
	}
	srv, err := s.routes.AIServerByID(ctx, src.ServerID)
	if err != nil {
		return true, err
	}
	var errs []error
	for _, id := range ids {
		err := s.runStoragePackageDelete(ctx, func() ([]string, error) {
			return s.retentionDeleteLocked(ctx, srv, id, epoch)
		})
		switch {
		case err == nil:
			slog.Info("storage github retention: package deleted", "source_id", src.ID, "package_id", id)
		case errors.Is(err, errRetentionInventoryMoved):
			slog.Info("storage github retention: a copy finished during the run, the rest waits for the next pass", "source_id", src.ID)
			return true, errors.Join(errs...)
		case retentionRefusal(err):
			slog.Info("storage github retention: package skipped", "source_id", src.ID, "package_id", id, "reason", err.Error())
		default:
			errs = append(errs, fmt.Errorf("package %s: %w", id, err))
		}
	}
	return false, errors.Join(errs...)
}

// retentionDeleteLocked re-checks a planned package under catalogMu (no
// copy was reported done since the run read the inventories at epoch, it is
// not excluded and no job works on it, copies included, which the normal
// delete would cancel) and deletes it with reason retention. A copy is
// noted before its job is finished in the store, so a copy of the package
// is either still busy here or has moved the epoch on.
func (s *Service) retentionDeleteLocked(ctx context.Context, srv routing.AIServer, packageID string, epoch uint64) ([]string, error) {
	s.storage.mu.Lock()
	moved := s.storage.installedEpoch != epoch
	s.storage.mu.Unlock()
	if moved {
		return nil, errRetentionInventoryMoved
	}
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
