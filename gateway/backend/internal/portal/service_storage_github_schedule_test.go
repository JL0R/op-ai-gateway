// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"testing"
	"time"
)

// Tracked assets of the scheduler tests: the CUDA build (whose release
// carries its runtime) and the Vulkan build of llama.cpp.
var (
	trackCUDA   = routing.GitHubTrack{Pattern: "llama-{build}-bin-win-cuda-12.4-x64.zip", Name: "llama", Variant: "cuda-12.4", Platform: "windows-x86_64"}
	trackVulkan = routing.GitHubTrack{Pattern: "llama-{build}-bin-ubuntu-vulkan-x64.tar.gz", Name: "llama", Variant: "vulkan", Platform: "linux-x86_64"}
)

// ghBuild is llama.cpp release build published at the given time, with a
// CUDA build, its runtime and a Vulkan build; asset ids start at base.
func ghBuild(build string, published time.Time, base int64) AgentGitHubReleaseDTO {
	return AgentGitHubReleaseDTO{
		Tag: build, PublishedAt: published, Prerelease: true,
		Assets: []AgentGitHubAssetDTO{
			{ID: base + 1, Name: "llama-" + build + "-bin-win-cuda-12.4-x64.zip", Size: 100, SHA256: hexOf("1")},
			{ID: base + 2, Name: "cudart-llama-bin-win-cuda-12.4-x64.zip", Size: 50, SHA256: hexOf("2")},
			{ID: base + 3, Name: "llama-" + build + "-bin-ubuntu-vulkan-x64.tar.gz", Size: 70, SHA256: hexOf("3")},
		},
	}
}

// ghDay is hour h of 2026-12-15 (UTC).
func ghDay(h int) time.Time { return time.Date(2026, 12, 15, h, 0, 0, 0, time.UTC) }

// ghSource creates a source of mode with the tracked assets.
func (f uploadFixture) ghSource(t *testing.T, mode string, tracked ...routing.GitHubTrack) GitHubSourceDTO {
	t.Helper()
	src, err := f.e.svc.CreateGitHubSource(f.e.ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: ghRepo, Mode: mode, Tracked: tracked})
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// runChecks runs one scheduler pass at now.
func (f uploadFixture) runChecks(t *testing.T, now time.Time) {
	t.Helper()
	if err := f.e.svc.RunGitHubSourceChecks(f.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

// scheduledListing runs one pass at now and returns the single list request
// the document carries afterwards.
func (f uploadFixture) scheduledListing(t *testing.T, now time.Time) string {
	t.Helper()
	f.runChecks(t, now)
	lists := f.doc(t).GitHubLists
	if len(lists) != 1 || lists[0].Repo != ghRepo {
		t.Fatalf("document lists after a pass = %+v, want one for %s", lists, ghRepo)
	}
	return lists[0].ID
}

// sourceNow returns the stored source id.
func (f uploadFixture) sourceNow(t *testing.T, id string) routing.GitHubSource {
	t.Helper()
	src, err := f.e.svc.githubSourceOf(f.e.ctx, f.st.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// ghJobs returns the server's storage jobs, newest first.
func (f uploadFixture) ghJobs(t *testing.T) []StorageJobDTO {
	t.Helper()
	jobs, err := f.e.svc.StorageJobs(f.e.ctx, f.owner, f.st.ID, false, 50)
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

// ghCatalogued adds a ready GitHub build of the repository.
func (f uploadFixture) ghCatalogued(t *testing.T, id, version, variant, platform, tag string, published time.Time) {
	t.Helper()
	pub := published
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama", Version: version, Variant: variant, Platform: platform,
		ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceGitHub, GHRepo: ghRepo, GHTag: tag, GHPublishedAt: &pub,
		State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
}

func snapshotOf(t *testing.T, j StorageJobDTO) StorageJobSnapshot {
	t.Helper()
	var snap StorageJobSnapshot
	if err := json.Unmarshal(j.Package, &snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestDueSourceGetsOneListing(t *testing.T) {
	f := newGitHubFixture(t)
	// Only notify and auto sources are checked; manual ones never.
	if _, err := f.e.svc.CreateGitHubSource(f.e.ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: "fork/llama.cpp", Tracked: []routing.GitHubTrack{trackVulkan}}); err != nil {
		t.Fatal(err)
	}
	notify := f.ghSource(t, routing.GitHubModeNotify, trackVulkan)
	f.changed = nil
	rid := f.scheduledListing(t, f.e.now)
	if !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("a scheduled listing did not republish the document: %v", f.changed)
	}
	// At most one outstanding listing per source: further passes ask nothing.
	f.runChecks(t, f.e.now.Add(time.Minute))
	f.runChecks(t, f.e.now.Add(2*time.Minute))
	if lists := f.doc(t).GitHubLists; len(lists) != 1 || lists[0].ID != rid {
		t.Fatalf("lists after more passes = %+v, want only %s", lists, rid)
	}
	// The answer is applied and leaves the document; the source is not due
	// again before its interval has passed.
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13335", ghDay(10), 0)}})
	if lists := f.doc(t).GitHubLists; len(lists) != 0 {
		t.Fatalf("lists after the answer = %+v", lists)
	}
	if src := f.sourceNow(t, notify.ID); !src.LastCheckedAt.Equal(f.e.now) {
		t.Fatalf("last_checked_at = %v, want %v", src.LastCheckedAt, f.e.now)
	}
	f.runChecks(t, f.e.now.Add(6*time.Hour-time.Second))
	if lists := f.doc(t).GitHubLists; len(lists) != 0 {
		t.Fatalf("a source checked within its interval was listed again: %+v", lists)
	}
	f.scheduledListing(t, f.e.now.Add(6*time.Hour))

	// A server whose agent does not declare storage_github is not checked.
	f.reportGitHubListing(t, AgentGitHubListResult{ID: f.doc(t).GitHubLists[0].ID, ErrorCode: "github.unavailable"})
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	f.runChecks(t, f.e.now.Add(30*time.Hour))
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageGitHub}}
	if lists := f.doc(t).GitHubLists; len(lists) != 0 {
		t.Fatalf("a server without storage_github got a scheduled listing: %+v", lists)
	}
}

func TestScheduledListingsLeaveRoomForOperator(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	for i := range 6 {
		repo := "owner/repo" + string(rune('a'+i))
		if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: repo, Mode: routing.GitHubModeNotify}); err != nil {
			t.Fatal(err)
		}
	}
	// Sources without tracked assets have nothing to check.
	f.runChecks(t, f.e.now)
	if lists := f.doc(t).GitHubLists; len(lists) != 0 {
		t.Fatalf("sources without tracked assets were listed: %+v", lists)
	}
	list, _ := svc.routes.GitHubSources(ctx, f.st.ID)
	for _, src := range list {
		src.Tracked = []routing.GitHubTrack{trackVulkan}
		if err := svc.routes.UpdateGitHubSource(ctx, src); err != nil {
			t.Fatal(err)
		}
	}
	// The scheduler takes at most half of a server's pending listings and
	// skips the rest for this pass; the operator keeps the other half.
	f.runChecks(t, f.e.now)
	if lists := f.doc(t).GitHubLists; len(lists) != githubMaxPendingListingsPerServer/2 {
		t.Fatalf("scheduled listings = %d, want %d", len(lists), githubMaxPendingListingsPerServer/2)
	}
	for range githubMaxPendingListingsPerServer / 2 {
		f.ghListing(t)
	}
	if _, err := svc.RequestGitHubListing(ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: ghRepo}); !errors.Is(err, ErrStorageGitHubListingLimit) {
		t.Fatalf("listing beyond the server's bound = %v", err)
	}
	for _, src := range list {
		if st := f.sourceNow(t, src.ID); st.State != "" || st.Error != "" {
			t.Fatalf("a skipped source got a state: %+v", st)
		}
	}

	// A pass that prunes the server's own expired request and then finds no
	// room still republishes the server's document.
	later := f.e.now.Add(githubListingTTL + time.Second)
	svc.clock = func() time.Time { return later }
	for range githubMaxPendingListingsPerServer / 2 {
		f.ghListing(t) // everything older has expired
	}
	past := later.Add(-time.Second)
	svc.storage.mu.Lock()
	svc.storage.ghListings["ghl_old"] = &ghListing{id: "ghl_old", serverID: f.st.ID, sourceID: list[0].ID, repo: ghRepo, state: GitHubListingPending, createdAt: past, expiresAt: past}
	svc.storage.mu.Unlock()
	f.changed = nil
	f.runChecks(t, later)
	if !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("a pruned request left the document unchanged: republished %v", f.changed)
	}
	if lists := f.doc(t).GitHubLists; len(lists) != githubMaxPendingListingsPerServer/2 {
		t.Fatalf("lists after a skipped pass = %+v", lists)
	}
}

func TestNotifySetsAvailableTag(t *testing.T) {
	f := newGitHubFixture(t)
	src := f.ghSource(t, routing.GitHubModeNotify, trackCUDA)
	f.ghCatalogued(t, "spk_old", "b13330", "cuda-12.4", "windows-x86_64", "b13330", ghDay(1))
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{
		ghBuild("b13340", ghDay(12), 300), ghBuild("b13335", ghDay(10), 0), ghBuild("b13330", ghDay(1), 100),
	}})
	got := f.sourceNow(t, src.ID)
	if got.AvailableTag != "b13340" || got.State != "" || got.Error != "" || !got.LastCheckedAt.Equal(f.e.now) {
		t.Fatalf("notify source after a newer release = %+v", got)
	}
	if jobs := f.ghJobs(t); len(jobs) != 0 {
		t.Fatalf("notify created jobs: %+v", jobs)
	}
	// Once the release is catalogued, the next check clears the notice.
	f.ghCatalogued(t, "spk_new", "b13340", "cuda-12.4", "windows-x86_64", "b13340", ghDay(12))
	rid = f.scheduledListing(t, f.e.now.Add(6*time.Hour))
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13340", ghDay(12), 300)}})
	if got := f.sourceNow(t, src.ID); got.AvailableTag != "" {
		t.Fatalf("notice after the release was catalogued = %+v", got)
	}
}

func TestAutoImportsNewestOnly(t *testing.T) {
	f := newGitHubFixture(t)
	src := f.ghSource(t, routing.GitHubModeAuto, trackVulkan)
	f.ghCatalogued(t, "spk_old", "b13330", "vulkan", "linux-x86_64", "b13330", ghDay(1))
	rid := f.scheduledListing(t, f.e.now)
	// Three releases newer than the catalogued one: only the newest is
	// fetched (ties of publication time go by tag).
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{
		ghBuild("b13333", ghDay(5), 300), ghBuild("b13334", ghDay(5), 400), ghBuild("b13331", ghDay(3), 100), ghBuild("b13330", ghDay(1), 0),
	}})
	jobs := f.ghJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("auto jobs = %+v, want one", jobs)
	}
	snap := snapshotOf(t, jobs[0])
	if jobs[0].Kind != routing.StorageJobGitHubImport || jobs[0].InitiatedBy != "" || snap.Reason != githubReasonAutoDownload ||
		snap.Version != "b13334" || snap.GHTag != "b13334" || snap.Variant != "vulkan" || snap.Platform != "linux-x86_64" || snap.GHAssetID != 403 {
		t.Fatalf("auto job = %+v, snapshot %+v", jobs[0], snap)
	}
	if got := f.sourceNow(t, src.ID); got.State != "" || got.Error != "" || got.AvailableTag != "" || !got.LastCheckedAt.Equal(f.e.now) {
		t.Fatalf("auto source after a download = %+v", got)
	}
	// The next check finds the download in the catalog (still ingesting).
	rid = f.scheduledListing(t, f.e.now.Add(6*time.Hour))
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13334", ghDay(5), 400)}})
	if jobs := f.ghJobs(t); len(jobs) != 1 {
		t.Fatalf("a second check fetched the release again: %+v", jobs)
	}
}

func TestAutoFirstCheckDoesNotBackfill(t *testing.T) {
	f := newGitHubFixture(t)
	f.ghSource(t, routing.GitHubModeAuto, trackVulkan)
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{
		ghBuild("b13335", ghDay(10), 0), ghBuild("b13331", ghDay(3), 100), ghBuild("b13330", ghDay(1), 200),
	}})
	jobs := f.ghJobs(t)
	if len(jobs) != 1 || snapshotOf(t, jobs[0]).Version != "b13335" {
		t.Fatalf("first check of a new auto source = %+v, want only b13335", jobs)
	}
}

func TestAutoAttachesCudartDependency(t *testing.T) {
	f := newGitHubFixture(t)
	f.ghSource(t, routing.GitHubModeAuto, trackCUDA)
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13335", ghDay(10), 0)}})
	jobs := f.ghJobs(t)
	if len(jobs) != 2 {
		t.Fatalf("auto jobs = %+v, want the build and its runtime", jobs)
	}
	var build, runtime StorageJobDTO
	for _, j := range jobs {
		if snapshotOf(t, j).Shared {
			runtime = j
		} else {
			build = j
		}
	}
	rs, bs := snapshotOf(t, runtime), snapshotOf(t, build)
	if rs.Name != "cudart-llama" || rs.Version != "12.4" || rs.Reason != githubReasonAutoDownload {
		t.Fatalf("runtime snapshot = %+v", rs)
	}
	if bs.Version != "b13335" || bs.Reason != githubReasonAutoDownload ||
		!slices.Equal(bs.Dependencies, []string{runtime.PackageID}) || !slices.Equal(bs.DependencyJobs, []string{runtime.ID}) {
		t.Fatalf("build snapshot = %+v (runtime %s / %s)", bs, runtime.PackageID, runtime.ID)
	}

	// With the runtime already in the catalog the next build depends on it.
	if err := f.e.routes.SetStoragePackageReady(f.e.ctx, runtime.PackageID, routing.StoragePackageContent{Platform: "windows-x86_64"}); err != nil {
		t.Fatal(err)
	}
	rid = f.scheduledListing(t, f.e.now.Add(6*time.Hour))
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13340", ghDay(12), 100)}})
	jobs = f.ghJobs(t)
	if len(jobs) != 3 {
		t.Fatalf("jobs after the second build = %+v", jobs)
	}
	var next StorageJobSnapshot
	for _, j := range jobs {
		if snap := snapshotOf(t, j); snap.Version == "b13340" {
			next = snap
		}
	}
	if next.Version != "b13340" || !slices.Equal(next.Dependencies, []string{runtime.PackageID}) || len(next.DependencyJobs) != 0 {
		t.Fatalf("second build snapshot = %+v", next)
	}
}

func TestRateLimitedListingMarksSourceWithoutJobs(t *testing.T) {
	f := newGitHubFixture(t)
	src := f.ghSource(t, routing.GitHubModeAuto, trackVulkan)
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, ErrorCode: "github.rate_limited"})
	got := f.sourceNow(t, src.ID)
	if got.State != githubSourceRateLimited || got.Error != "github.rate_limited" || !got.LastCheckedAt.IsZero() {
		t.Fatalf("source after a rate-limited listing = %+v", got)
	}
	if jobs := f.ghJobs(t); len(jobs) != 0 {
		t.Fatalf("a rate-limited listing created jobs: %+v", jobs)
	}
	// The failed check is retried once the next check is due, not at once.
	f.runChecks(t, f.e.now.Add(time.Minute))
	if lists := f.doc(t).GitHubLists; len(lists) != 0 {
		t.Fatalf("a failed check was retried before it was due: %+v", lists)
	}
	rid = f.scheduledListing(t, f.e.now.Add(6*time.Hour))
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, ErrorCode: "github.unavailable"})
	if got := f.sourceNow(t, src.ID); got.State != githubSourceError || got.Error != "github.unavailable" {
		t.Fatalf("source after a failed listing = %+v", got)
	}
	// A successful check clears the state.
	rid = f.scheduledListing(t, f.e.now.Add(12*time.Hour))
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13335", ghDay(10), 0)}})
	if got := f.sourceNow(t, src.ID); got.State != "" || got.Error != "" || !got.LastCheckedAt.Equal(f.e.now) {
		t.Fatalf("source after a successful check = %+v", got)
	}
}

func TestUnchangedReleaseDoesNothing(t *testing.T) {
	f := newGitHubFixture(t)
	auto := f.ghSource(t, routing.GitHubModeAuto, trackVulkan)
	// The release was imported by hand: the same tag counts as catalogued.
	f.ghCatalogued(t, "spk_manual", "b13335", "vulkan", "linux-x86_64", "b13335", ghDay(10))
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13335", ghDay(10), 0), ghBuild("b13331", ghDay(3), 100)}})
	if jobs := f.ghJobs(t); len(jobs) != 0 {
		t.Fatalf("an unchanged release created jobs: %+v", jobs)
	}
	if got := f.sourceNow(t, auto.ID); got.State != "" || got.AvailableTag != "" || !got.LastCheckedAt.Equal(f.e.now) {
		t.Fatalf("source after an unchanged check = %+v", got)
	}
}

func TestAutoCollisionMarksSourceWithoutJobs(t *testing.T) {
	f := newGitHubFixture(t)
	src := f.ghSource(t, routing.GitHubModeAuto, trackVulkan)
	// An uploaded package holds the key the newest build would get.
	up := routing.StoragePackage{
		ID: "spk_up", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64",
		ArchiveFormat: routing.StorageArchiveTarGz, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, up); err != nil {
		t.Fatal(err)
	}
	rid := f.scheduledListing(t, f.e.now)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghBuild("b13335", ghDay(10), 0)}})
	if got := f.sourceNow(t, src.ID); got.State != githubSourceError || got.Error != "storage.package_exists" {
		t.Fatalf("source after a collision = %+v", got)
	}
	if jobs := f.ghJobs(t); len(jobs) != 0 {
		t.Fatalf("a refused auto download created jobs: %+v", jobs)
	}
}

func TestTrackingRequiresCompleteGuess(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	src := f.ghSource(t, routing.GitHubModeManual)
	bad := [][]routing.GitHubTrack{
		// The UI archive's guess is incomplete.
		{{Pattern: "llama-{build}-ui.tar.gz", Name: "llama"}},
		// Windows on arm64 has no platform.
		{{Pattern: "llama-{build}-bin-win-cpu-arm64.zip", Name: "llama", Variant: "cpu"}},
		// No build placeholder, or two.
		{{Pattern: "cudart-llama-bin-win-cuda-12.4-x64.zip", Name: "cudart-llama", Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true}},
		{{Pattern: "llama-{build}-bin-win-{build}-x64.zip", Name: "llama", Variant: "cpu", Platform: "windows-x86_64"}},
		// The placeholder is not the build.
		{{Pattern: "llama-b13335-bin-win-{build}-x64.zip", Name: "llama", Variant: "{build}", Platform: "windows-x86_64"}},
		// Coordinates other than the guess.
		{{Pattern: trackCUDA.Pattern, Name: "llama-cuda", Variant: "cuda-12.4", Platform: "windows-x86_64"}},
		{{Pattern: trackCUDA.Pattern, Name: "llama", Variant: "cuda", Platform: "windows-x86_64"}},
		{{Pattern: trackCUDA.Pattern, Name: "llama", Variant: "cuda-12.4", Platform: "linux-x86_64"}},
		{{Pattern: trackCUDA.Pattern, Name: "llama", Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true}},
	}
	for _, tracked := range bad {
		if _, err := svc.UpdateGitHubSource(ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{Mode: routing.GitHubModeAuto, Tracked: tracked}); !errors.Is(err, ErrStorageGitHubSourceInvalid) {
			t.Errorf("tracking %+v = %v, want storage.github_source_invalid", tracked, err)
		}
	}
	if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: "other/tool", Tracked: []routing.GitHubTrack{{Pattern: "tool-{build}.zip", Name: "tool"}}}); !errors.Is(err, ErrStorageGitHubSourceInvalid) {
		t.Errorf("tracking an asset of another repository = %v, want storage.github_source_invalid", err)
	}
	cpu := routing.GitHubTrack{Pattern: "llama-{build}-bin-ubuntu-x64.tar.gz", Name: "llama", Platform: "linux-x86_64"}
	upd, err := svc.UpdateGitHubSource(ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{Mode: routing.GitHubModeAuto, Tracked: []routing.GitHubTrack{trackCUDA, trackVulkan, cpu}})
	if err != nil || len(upd.Tracked) != 3 {
		t.Fatalf("tracking complete guesses = %+v, %v", upd, err)
	}
}
