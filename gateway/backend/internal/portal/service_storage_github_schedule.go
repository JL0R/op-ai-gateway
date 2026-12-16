// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// Scheduled checks of GitHub sources in mode notify or auto. The gateway
// asks the storage agent for a listing through the same list requests an
// operator's picker uses (one outstanding per source, within a share of the
// server's pending bound), and applies the answer when the agent reports it:
// notify records the newest release of the tracked assets as available_tag,
// auto imports it like an operator's import, with reason auto_download.
const (
	// githubReasonAutoDownload is the snapshot reason of an import the
	// scheduler created for a source in mode auto.
	githubReasonAutoDownload = "auto_download"
	// Source states the scheduler sets; empty is a successful check (or
	// none yet).
	githubSourceRateLimited = "rate_limited"
	githubSourceError       = "error"
	// githubBuildPlaceholder stands for the build part of a tracked asset's
	// name; githubBuildProbe is the build validateGitHubTrackGuesses puts
	// in its place to parse the pattern.
	githubBuildPlaceholder = "{build}"
	githubBuildProbe       = "b0"
)

// githubSchedulerPrincipal creates the scheduler's imports: no user, so the
// jobs carry an empty initiated_by and say why in their snapshot's reason.
// The scheduler never passes it through a manage gate (it acts for the
// source, which a manager configured).
var githubSchedulerPrincipal = auth.Token{}

// validateGitHubTrackGuesses checks that every tracked asset resolves
// without operator input: its pattern holds the build placeholder exactly
// once, and the asset name with a build in its place parses
// (ParseReleaseAsset) to a complete guess whose version is that build and
// whose name, variant, platform and shared flag are the tracked ones. So a
// later release's asset of the same pattern becomes the same package line
// at the release's build. A runtime asset such as cudart (its name holds no
// build) is not tracked: an automatic download attaches it as a dependency.
func validateGitHubTrackGuesses(repo string, tracked []routing.GitHubTrack) error {
	for _, tr := range tracked {
		if strings.Count(tr.Pattern, githubBuildPlaceholder) != 1 {
			return storageGitHubSourceInvalid("a tracked pattern must hold %s exactly once in place of the build", githubBuildPlaceholder)
		}
		name := strings.Replace(tr.Pattern, githubBuildPlaceholder, githubBuildProbe, 1)
		if !githubGuessIsTrack(ParseReleaseAsset(repo, githubBuildProbe, name), githubBuildProbe, tr) {
			return storageGitHubSourceInvalid("only an asset whose name, version, variant and platform resolve from its name can be tracked, with the guessed coordinates")
		}
	}
	return nil
}

// githubGuessIsTrack reports whether g is a complete guess at version build
// with the coordinates of tr.
func githubGuessIsTrack(g AssetGuess, build string, tr routing.GitHubTrack) bool {
	return g.Complete && g.Version == build && g.Name == tr.Name && g.Variant == tr.Variant &&
		g.Platform == tr.Platform && g.Shared == tr.Shared
}

// githubTrackMatch reports whether asset name of release tag is tr's asset:
// the pattern with a non-empty build in place of the placeholder, parsed to
// tr's coordinates at that build.
func githubTrackMatch(repo, tag string, tr routing.GitHubTrack, name string) (AssetGuess, bool) {
	prefix, suffix, _ := strings.Cut(tr.Pattern, githubBuildPlaceholder)
	if len(name) <= len(prefix)+len(suffix) || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return AssetGuess{}, false
	}
	build := name[len(prefix) : len(name)-len(suffix)]
	g := ParseReleaseAsset(repo, tag, name)
	return g, githubGuessIsTrack(g, build, tr)
}

// --- scheduling -----------------------------------------------------------------

// RunGitHubSourceChecks asks for a listing for every due source (mode notify
// or auto, at least one tracked asset, check_interval_seconds past its last
// successful check and past a failed check's retry time, no listing of its
// own outstanding) on every storage server whose agent declares
// storage_github with an effective role and a binaries directory; nothing
// while the storage module is off. The answer is applied when the agent
// reports it (applyGitHubCheck). A server whose share of pending requests is
// taken is skipped for the rest of this pass and asked again on the next.
// The same pass runs the retention of the auto sources of those servers
// that is due (retainGitHubSources).
// A store error of one server does not stop the others; the errors are
// returned together.
func (s *Service) RunGitHubSourceChecks(ctx context.Context, now time.Time) error {
	flags, err := s.storageModuleFlagsCached(ctx)
	if err != nil || !flags.Storage {
		return err
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	if err := s.pruneGitHubCheckMarks(ctx, servers); err != nil {
		errs = append(errs, err)
	}
	s.pruneInstalledMarks(servers)
	for _, srv := range servers {
		if err := s.checkServerGitHubSources(ctx, srv, now.UTC()); err != nil {
			errs = append(errs, fmt.Errorf("storage server %s: %w", srv.ID, err))
		}
	}
	return errors.Join(errs...)
}

// checkServerGitHubSources asks for the listings of srv's due sources and
// runs the retention of its auto sources that is due.
func (s *Service) checkServerGitHubSources(ctx context.Context, srv routing.AIServer, now time.Time) error {
	if !srv.HasRole(routing.ServerRoleStorage) || !s.agentHas(srv.ID, AgentFeatureStorageGitHub) {
		return nil
	}
	if st := s.storageStatus(ctx, srv); !st.Effective || !st.BinariesDir {
		return nil
	}
	// The retention generations are read before the rows: a source changed
	// after they were read is not marked by a run that may have read it
	// before the change.
	gens := s.githubRetentionGens()
	sources, err := s.routes.GitHubSources(ctx, srv.ID)
	if err != nil {
		return err
	}
	s.askGitHubSourceChecks(srv.ID, sources, now)
	return s.retainGitHubSources(ctx, srv.ID, sources, gens, now)
}

// askGitHubSourceChecks adds a list request for each of sources that is due
// and pushes the server's document when it asked for one.
func (s *Service) askGitHubSourceChecks(serverID string, sources []routing.GitHubSource, now time.Time) {
	asked := false
	for _, src := range sources {
		if !s.githubSourceDue(src, now) {
			continue
		}
		l := &ghListing{
			id: "ghl_" + compactRandomHex(16), serverID: serverID, repo: src.Repo, sourceID: src.ID,
			state: GitHubListingPending, createdAt: now, expiresAt: now.Add(githubListingTTL),
		}
		if err := s.addGitHubListing(l, now); err != nil {
			// The scheduler's share is taken: the next pass asks again.
			break
		}
		asked = true
	}
	if asked {
		s.transferDocumentChanged(serverID)
	}
}

// ghCheckMark is a source's newest scheduled check this process finished:
// when (checkedAt, whatever its outcome, so a failed check waits an
// interval too) and the earliest retry GitHub asked for (resetAt, a rate
// limit's reset; zero otherwise).
type ghCheckMark struct {
	checkedAt, resetAt time.Time
}

// githubSourceDue reports whether src should be checked at now: in mode
// notify or auto with tracked assets, its interval past both the persisted
// last_checked_at and this process's newest check of it, past a rate
// limit's reset, and neither a listing of its own outstanding nor its
// answer being applied.
func (s *Service) githubSourceDue(src routing.GitHubSource, now time.Time) bool {
	if (src.Mode != routing.GitHubModeNotify && src.Mode != routing.GitHubModeAuto) || len(src.Tracked) == 0 {
		return false
	}
	interval := time.Duration(src.CheckIntervalSeconds) * time.Second
	if !src.LastCheckedAt.IsZero() && now.Before(src.LastCheckedAt.Add(interval)) {
		return false
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if mark, ok := s.storage.ghChecks[src.ID]; ok && (now.Before(mark.checkedAt.Add(interval)) || now.Before(mark.resetAt)) {
		return false
	}
	if _, ok := s.storage.ghApplying[src.ID]; ok {
		return false
	}
	for _, l := range s.storage.ghListings {
		if l.sourceID == src.ID && l.state == GitHubListingPending && now.Before(l.expiresAt) {
			return false
		}
	}
	return true
}

// markGitHubApplyingLocked notes that the answer to sourceID's check is
// about to be applied. Call with storageRuntime.mu held.
func (s *Service) markGitHubApplyingLocked(sourceID string) {
	if s.storage.ghApplying == nil {
		s.storage.ghApplying = map[string]struct{}{}
	}
	s.storage.ghApplying[sourceID] = struct{}{}
}

// doneGitHubApplying drops sourceID's applying mark (its outcome is
// recorded, or there was none to record).
func (s *Service) doneGitHubApplying(sourceID string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	delete(s.storage.ghApplying, sourceID)
}

// forgetGitHubSourceChecks drops a source's marks (the source is gone).
// Call with ghSourceMu held, so a check being recorded cannot add them
// back; a retention run in flight does not either (forgetGitHubRetention
// moves its generation on; pruneGitHubCheckMarks drops that later).
func (s *Service) forgetGitHubSourceChecks(sourceID string) {
	s.storage.mu.Lock()
	delete(s.storage.ghChecks, sourceID)
	delete(s.storage.ghApplying, sourceID)
	s.storage.mu.Unlock()
	s.forgetGitHubRetention(sourceID)
}

// pruneGitHubCheckMarks drops the check and retention marks of sources that
// no longer exist (a source removed with its server, which
// DeleteGitHubSource never sees).
// It reads the sources of every server, and only while there are marks.
func (s *Service) pruneGitHubCheckMarks(ctx context.Context, servers []routing.AIServer) error {
	s.storage.mu.Lock()
	marks := len(s.storage.ghChecks) + len(s.storage.ghApplying) + len(s.storage.ghRetention) + len(s.storage.ghRetentionGen)
	s.storage.mu.Unlock()
	if marks == 0 {
		return nil
	}
	exists := map[string]struct{}{}
	for _, srv := range servers {
		sources, err := s.routes.GitHubSources(ctx, srv.ID)
		if err != nil {
			return fmt.Errorf("pruning GitHub check marks: %w", err)
		}
		for _, src := range sources {
			exists[src.ID] = struct{}{}
		}
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	dropMissingSources(s.storage.ghChecks, exists)
	dropMissingSources(s.storage.ghApplying, exists)
	dropMissingSources(s.storage.ghRetention, exists)
	dropMissingSources(s.storage.ghRetentionGen, exists)
	return nil
}

// dropMissingSources deletes the entries of marks whose source id is not in
// exists.
func dropMissingSources[V any](marks map[string]V, exists map[string]struct{}) {
	for id := range marks {
		if _, ok := exists[id]; !ok {
			delete(marks, id)
		}
	}
}

// --- outcomes -------------------------------------------------------------------

// ghCheckOutcome is what one answered check does to its source. failed sets
// state and code and leaves the rest; otherwise availableTag is written,
// last_checked_at set and state and error cleared (retention_blocked
// excepted, which only a retention run clears), unless downloadFailed
// names the failure code of a release that was downloaded before and
// failed (state error with that code; the download was started again).
// retryAfter is, for a failed check, the earliest retry GitHub asked for (a
// rate limit's reset). unrecorded is a check that could not be judged (a
// store error): the source is left as it is and retried after its
// interval.
type ghCheckOutcome struct {
	failed         bool
	state, code    string
	availableTag   string
	downloadFailed string
	retryAfter     time.Time
	unrecorded     bool
}

// applyGitHubCheck applies the answer to a scheduled check to its source,
// unless the source is gone or was switched to manual meanwhile. A failed
// listing sets the source's state (rate_limited for github.rate_limited,
// error for any other code) and creates nothing; the check is retried after
// the source's interval (or GitHub's reset, if later). A ready listing
// finds, per tracked asset, the newest release that carries it and is newer
// than the newest catalogued package of that track; notify records the
// newest of those releases as available_tag, auto imports them
// (autoDownloadGitHub). The source carries an applying mark from the moment
// its answer was taken (recordGitHubListResult) until the outcome is
// recorded, so no pass asks again meanwhile. An answer that arrives while
// the storage module is off (or its switch cannot be read) is dropped
// without an outcome: the scheduler skips storage servers then, and the
// first pass after the module is back asks again.
func (s *Service) applyGitHubCheck(ctx context.Context, l ghListing) {
	defer s.doneGitHubApplying(l.sourceID)
	if flags, err := s.storageModuleFlagsCached(ctx); err != nil || !flags.Storage {
		return
	}
	src, err := s.githubSourceOf(ctx, l.serverID, l.sourceID)
	if err != nil {
		if !errors.Is(err, ErrStorageGitHubSourceNotFound) {
			slog.Warn("storage github check: reading the source failed", "source_id", l.sourceID, "err", err)
		}
		return
	}
	if src.Mode != routing.GitHubModeNotify && src.Mode != routing.GitHubModeAuto {
		return
	}
	s.recordGitHubCheck(ctx, src, s.githubCheckOutcome(ctx, src, l))
}

// githubCheckOutcome judges a check's listing for src (and, in mode auto,
// imports what is new).
func (s *Service) githubCheckOutcome(ctx context.Context, src routing.GitHubSource, l ghListing) ghCheckOutcome {
	if l.state != GitHubListingReady {
		out := ghCheckOutcome{failed: true, state: githubSourceError, code: l.errorCode}
		if l.errorCode == storageReasonGitHubRateLimited {
			out.state = githubSourceRateLimited
		}
		if l.rateLimitReset != nil {
			out.retryAfter = *l.rateLimitReset
		}
		return out
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, src.ServerID)
	if err != nil {
		slog.Warn("storage github check: reading the catalog failed", "source_id", src.ID, "err", err)
		return ghCheckOutcome{unrecorded: true}
	}
	cands := githubTrackCandidates(src.Repo, src.Tracked, l.releases, pkgs)
	if src.Mode == routing.GitHubModeNotify {
		return ghCheckOutcome{availableTag: newestGitHubCandidateTag(cands)}
	}
	failedBefore := githubCandidateFailure(src.Repo, cands, pkgs)
	if err := s.autoDownloadGitHub(ctx, src, cands, pkgs); err != nil {
		code, ok := githubCheckErrorCode(err)
		if !ok {
			slog.Warn("storage github check: automatic download failed", "source_id", src.ID, "err", err)
			return ghCheckOutcome{unrecorded: true}
		}
		return ghCheckOutcome{failed: true, state: githubSourceError, code: code}
	}
	return ghCheckOutcome{downloadFailed: failedBefore}
}

// githubCandidateFailure is the failure code of a failed package from the
// repository with a candidate's tag and the coordinates of its asset (""
// for none): the candidate is a release whose download failed before and
// is tried again.
func githubCandidateFailure(repo string, cands []ghCandidate, pkgs []routing.StoragePackage) string {
	for _, c := range cands {
		for _, p := range pkgs {
			if p.State == routing.StoragePackageFailed && p.Error != "" && p.Source == routing.StorageSourceGitHub &&
				p.GHRepo == repo && p.GHTag == c.rel.Tag && p.Name == c.guess.Name && p.Variant == c.guess.Variant &&
				p.Platform == c.guess.Platform {
				return p.Error
			}
		}
	}
	return ""
}

// recordGitHubCheck writes out to src (re-read under ghSourceMu, so an
// operator's change made meanwhile stays, and a deleted source gets
// nothing) and notes the check's mark.
func (s *Service) recordGitHubCheck(ctx context.Context, src routing.GitHubSource, out ghCheckOutcome) {
	now := s.clock().UTC()
	s.storage.ghSourceMu.Lock()
	defer s.storage.ghSourceMu.Unlock()
	cur, err := s.githubSourceOf(ctx, src.ServerID, src.ID)
	if err != nil {
		return
	}
	s.noteGitHubCheck(src.ID, out, now)
	switch {
	case out.unrecorded:
		return
	case out.failed:
		cur.State, cur.Error = out.state, out.code
	default:
		cur.AvailableTag, cur.LastCheckedAt = out.availableTag, now
		if cur.State != githubSourceRetentionBlocked {
			// retention_blocked is retention's state, which only a
			// retention run clears.
			cur.State, cur.Error = "", ""
		}
		if out.downloadFailed != "" {
			cur.State, cur.Error = githubSourceError, out.downloadFailed
		}
	}
	if err := s.routes.UpdateGitHubSource(ctx, cur); err != nil && !errors.Is(err, routing.ErrGitHubSourceNotFound) {
		slog.Warn("storage github check: recording the outcome failed", "source_id", src.ID, "err", err)
	}
}

// noteGitHubCheck keeps the mark of a finished check of sourceID: the
// next one waits an interval from now whatever the outcome, and for a
// failed check also GitHub's reset when it gave one.
func (s *Service) noteGitHubCheck(sourceID string, out ghCheckOutcome, now time.Time) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.ghChecks == nil {
		s.storage.ghChecks = map[string]ghCheckMark{}
	}
	mark := ghCheckMark{checkedAt: now}
	if out.failed {
		mark.resetAt = out.retryAfter
	}
	s.storage.ghChecks[sourceID] = mark
}

// githubCheckErrorCode is the code a refused automatic download leaves on
// its source: the import's refusal (storage.package_exists,
// storage.github_import_invalid and the other admission codes). Any other
// error (a store failure) has none.
func githubCheckErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, routing.ErrStoragePackageExists):
		return "storage.package_exists", true
	case errors.Is(err, routing.ErrStoragePackageNotFound):
		return "storage.package_not_found", true
	}
	for _, sentinel := range []error{
		ErrStorageGitHubImportInvalid, ErrStorageInvalidDependency, ErrStorageInvalidPlatform, ErrStoragePackageBusy,
		ErrStorageAgentTooOld, ErrStorageDirNotConfigured, ErrStorageSpaceUnknown, ErrStorageSpaceInsufficient,
	} {
		if errors.Is(err, sentinel) {
			return sentinel.Error(), true
		}
	}
	return "", false
}

// --- what is new ----------------------------------------------------------------

// ghCandidate is the newest release of one tracked asset that is not yet in
// the catalog, with the asset and its guess.
type ghCandidate struct {
	rel   AgentGitHubReleaseDTO
	asset AgentGitHubAssetDTO
	guess AssetGuess
}

// githubTrackCandidates returns, per tracked asset, the newest release that
// carries it (by published_at, ties by the larger tag) when that release is
// newer than the track's newest catalogued package; older releases are never
// considered, so a first check (or one after a pause) takes only the newest.
func githubTrackCandidates(repo string, tracked []routing.GitHubTrack, releases []AgentGitHubReleaseDTO, pkgs []routing.StoragePackage) []ghCandidate {
	var out []ghCandidate
	for _, tr := range tracked {
		c, ok := newestGitHubTrackRelease(repo, tr, releases)
		if ok && !githubTrackCatalogued(repo, tr, c.rel, pkgs) {
			out = append(out, c)
		}
	}
	return out
}

// newestGitHubTrackRelease is the newest release with tr's asset.
func newestGitHubTrackRelease(repo string, tr routing.GitHubTrack, releases []AgentGitHubReleaseDTO) (ghCandidate, bool) {
	var best ghCandidate
	found := false
	for _, r := range releases {
		if found && !githubReleaseAfter(r.PublishedAt, r.Tag, best.rel.PublishedAt, best.rel.Tag) {
			continue
		}
		for _, a := range r.Assets {
			if g, ok := githubTrackMatch(repo, r.Tag, tr, a.Name); ok {
				best, found = ghCandidate{rel: r, asset: a, guess: g}, true
				break
			}
		}
	}
	return best, found
}

// githubReleaseAfter reports whether release (aAt, aTag) is newer than
// (bAt, bTag): published later, or at the same time with the larger tag in
// byte order (the agent's listing order).
func githubReleaseAfter(aAt time.Time, aTag string, bAt time.Time, bTag string) bool {
	if !aAt.Equal(bAt) {
		return aAt.After(bAt)
	}
	return aTag > bTag
}

// githubTrackCatalogued reports whether rel is not newer than tr's newest
// catalogued package: a package from the repository with the track's name,
// variant and platform in any state but failed (a failed download is tried
// again), whose release is rel itself or at least as new. A package without
// a publication time counts as published at the zero time.
func githubTrackCatalogued(repo string, tr routing.GitHubTrack, rel AgentGitHubReleaseDTO, pkgs []routing.StoragePackage) bool {
	for _, p := range pkgs {
		if p.Source != routing.StorageSourceGitHub || p.GHRepo != repo || p.Name != tr.Name || p.Variant != tr.Variant ||
			p.Platform != tr.Platform || p.State == routing.StoragePackageFailed {
			continue
		}
		var at time.Time
		if p.GHPublishedAt != nil {
			at = *p.GHPublishedAt
		}
		if p.GHTag == rel.Tag || !githubReleaseAfter(rel.PublishedAt, rel.Tag, at, p.GHTag) {
			return true
		}
	}
	return false
}

// newestGitHubCandidateTag is the tag of the newest candidate release ("" for
// none).
func newestGitHubCandidateTag(cands []ghCandidate) string {
	var best *ghCandidate
	for i := range cands {
		if best == nil || githubReleaseAfter(cands[i].rel.PublishedAt, cands[i].rel.Tag, best.rel.PublishedAt, best.rel.Tag) {
			best = &cands[i]
		}
	}
	if best == nil {
		return ""
	}
	return best.rel.Tag
}

// --- automatic downloads --------------------------------------------------------

// autoDownloadGitHub imports the candidates of an auto source: one import
// per release, through the gates, planning and admission of an operator's
// import (githubImportGate, importGitHubRelease), each asset at its guess
// with the dependencies the picker would tick in advance, every job with
// reason auto_download. A refused import creates nothing and stops; imports
// of other releases made before it stay.
func (s *Service) autoDownloadGitHub(ctx context.Context, src routing.GitHubSource, cands []ghCandidate, pkgs []routing.StoragePackage) error {
	if len(cands) == 0 {
		return nil
	}
	srv, err := s.routes.AIServerByID(ctx, src.ServerID)
	if err != nil {
		return err
	}
	if err := s.githubImportGate(ctx, srv); err != nil {
		return err
	}
	shared := githubSharedPackages(pkgs)
	for _, group := range groupGitHubCandidates(cands) {
		rel := group[0].rel
		choices := githubAutoChoices(src.Repo, rel, group, shared)
		if _, err := s.importGitHubRelease(ctx, githubSchedulerPrincipal, srv.ID, src.Repo, rel, choices, githubReasonAutoDownload); err != nil {
			return err
		}
	}
	return nil
}

// groupGitHubCandidates groups candidates by release, in the order of their
// first appearance.
func groupGitHubCandidates(cands []ghCandidate) [][]ghCandidate {
	var groups [][]ghCandidate
	index := map[string]int{}
	for _, c := range cands {
		i, ok := index[c.rel.Tag]
		if !ok {
			i = len(groups)
			index[c.rel.Tag] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], c)
	}
	return groups
}

// githubAutoChoices builds the import choices of one release's candidates:
// each asset at its guess, depending on its suggested dependencies
// (githubSuggestedDependencies, as the picker pre-ticks them): an existing
// shared package by id, a shared asset of the release (imported at its
// guess as well, once) when its guess is complete.
func githubAutoChoices(repo string, rel AgentGitHubReleaseDTO, group []ghCandidate, shared []routing.StoragePackage) []GitHubAssetChoice {
	b := ghAutoChoices{byID: map[int64]GitHubAssetDTO{}, added: map[int64]bool{}}
	for _, a := range githubReleaseDTO(repo, rel, shared).Assets {
		b.byID[a.ID] = a
	}
	for _, c := range group {
		if b.added[c.asset.ID] {
			continue
		}
		choice := githubGuessChoice(c.asset.ID, c.guess)
		for _, d := range b.byID[c.asset.ID].SuggestedDependencies {
			b.depend(&choice, d)
		}
		b.add(choice)
	}
	return b.choices
}

// ghAutoChoices collects the choices of githubAutoChoices: the release's
// assets by id and the assets already chosen.
type ghAutoChoices struct {
	byID    map[int64]GitHubAssetDTO
	added   map[int64]bool
	choices []GitHubAssetChoice
}

func (b *ghAutoChoices) add(c GitHubAssetChoice) {
	b.added[c.AssetID] = true
	b.choices = append(b.choices, c)
}

// depend makes choice depend on suggestion d: an existing shared package,
// or a shared asset of the release with a complete guess, which is chosen
// too (once).
func (b *ghAutoChoices) depend(choice *GitHubAssetChoice, d GitHubDependencyDTO) {
	if d.SharedID != "" {
		choice.DependsOnSharedIDs = append(choice.DependsOnSharedIDs, d.SharedID)
		return
	}
	dep := b.byID[d.AssetID]
	if !dep.Guess.Complete {
		return
	}
	choice.DependsOnAssetIDs = append(choice.DependsOnAssetIDs, dep.ID)
	if !b.added[dep.ID] {
		b.add(githubGuessChoice(dep.ID, dep.Guess))
	}
}

// githubGuessChoice is asset id imported at guess g.
func githubGuessChoice(id int64, g AssetGuess) GitHubAssetChoice {
	return GitHubAssetChoice{AssetID: id, Name: g.Name, Version: g.Version, Variant: g.Variant, Platform: g.Platform, Shared: g.Shared}
}
