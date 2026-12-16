// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const ghRepo = "ggml-org/llama.cpp"

// newGitHubFixture is an upload fixture whose agent declares storage_github.
func newGitHubFixture(t *testing.T) uploadFixture {
	t.Helper()
	f := newUploadFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageGitHub}}
	return f
}

// ghRelease is release b13335 with a CUDA build, its runtime, a Vulkan
// build, a UI archive and an asset without a digest.
func ghRelease() AgentGitHubReleaseDTO {
	return AgentGitHubReleaseDTO{
		Tag: "b13335", PublishedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), Prerelease: true,
		Assets: []AgentGitHubAssetDTO{
			{ID: 1, Name: "llama-b13335-bin-win-cuda-12.4-x64.zip", Size: 100, SHA256: hexOf("1")},
			{ID: 2, Name: "cudart-llama-bin-win-cuda-12.4-x64.zip", Size: 50, SHA256: hexOf("2")},
			{ID: 3, Name: "llama-b13335-bin-ubuntu-vulkan-x64.tar.gz", Size: 70, SHA256: hexOf("3")},
			{ID: 4, Name: "llama-b13335-ui.tar.gz", Size: 10, SHA256: hexOf("4")},
			{ID: 5, Name: "llama-b13335-bin-win-cpu-x64.zip", Size: 10},
			{ID: 6, Name: "llama-b13335-bin-win-cpu-x64.7z", Size: 10, SHA256: hexOf("6")},
		},
	}
}

func (f uploadFixture) ghListing(t *testing.T) string {
	t.Helper()
	dto, err := f.e.svc.RequestGitHubListing(f.e.ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: ghRepo})
	if err != nil {
		t.Fatal(err)
	}
	return dto.RequestID
}

func (f uploadFixture) reportGitHubListing(t *testing.T, res AgentGitHubListResult) {
	t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{GitHubLists: []AgentGitHubListResult{res}}); err != nil {
		t.Fatal(err)
	}
}

func (f uploadFixture) readyGitHubListing(t *testing.T) string {
	t.Helper()
	rid := f.ghListing(t)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{ghRelease()}})
	return rid
}

func (f uploadFixture) reportJob(t *testing.T, jr AgentTransferJobReport) {
	t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{jr}}); err != nil {
		t.Fatal(err)
	}
}

func cudaChoice() GitHubAssetChoice {
	return GitHubAssetChoice{AssetID: 1, Name: "llama", Version: "b13335", Variant: "cuda-12.4", Platform: "windows-x86_64", DependsOnAssetIDs: []int64{2}}
}

func cudartChoice() GitHubAssetChoice {
	return GitHubAssetChoice{AssetID: 2, Name: "cudart-llama", Version: "12.4", Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true}
}

// ghDone is the done report of a GitHub import whose archive is rel with the
// asset's size and digest.
func ghDone(jobID, rel string, size int64, sha string) AgentTransferJobReport {
	return AgentTransferJobReport{JobID: jobID, Phase: transferPhaseDone, Result: &AgentTransferJobResult{
		Files: []AgentFileSpecDTO{{RelPath: rel, Size: size, SHA256: sha}}, Entries: []byte(`[{"p":"llama-server.exe"}]`), UnpackedBytes: size * 2,
	}}
}

func TestGitHubSourceValidation(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx

	src, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: ghRepo})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(src.ID, "gsr_") || len(src.ID) != 36 || src.Mode != routing.GitHubModeManual || src.CheckIntervalSeconds != 21600 ||
		src.KeepVersions != 3 || src.LastCheckedAt != nil || src.Tracked == nil {
		t.Fatalf("created source with defaults = %+v", src)
	}
	if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: ghRepo}); !errors.Is(err, ErrStorageGitHubSourceExists) {
		t.Fatalf("second source for the repository = %v", err)
	}
	// GitHub names are case-insensitive: another spelling is the same source.
	if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: "GGML-org/Llama.CPP"}); !errors.Is(err, ErrStorageGitHubSourceExists) {
		t.Fatalf("second source for the repository in other case = %v", err)
	}
	mixed, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: "Some-Owner/Some.Repo"})
	if err != nil || mixed.Repo != "some-owner/some.repo" {
		t.Fatalf("mixed-case source = %+v, %v (stored in lower case)", mixed, err)
	}
	if err := svc.DeleteGitHubSource(ctx, f.owner, f.st.ID, mixed.ID); err != nil {
		t.Fatal(err)
	}

	bad := []GitHubSourceRequest{
		{Repo: "llama.cpp"},
		{Repo: "owner/name/extra"},
		{Repo: "-owner/name"},
		{Repo: "owner/.."},
		{Repo: "owner/na me"},
		{Repo: "a/b", Mode: "sometimes"},
		{Repo: "a/b", CheckIntervalSeconds: 899},
		{Repo: "a/b", CheckIntervalSeconds: 604801},
		{Repo: "a/b", KeepVersions: -1},
		{Repo: "a/b", KeepVersions: 51},
		{Repo: "a/b", Tracked: []routing.GitHubTrack{{Pattern: "x/y.zip", Name: "llama"}}},
		{Repo: "a/b", Tracked: []routing.GitHubTrack{{Pattern: "x.zip", Name: ".llama"}}},
		{Repo: "a/b", Tracked: []routing.GitHubTrack{{Pattern: "x.zip", Name: "llama", Variant: "_"}}},
		{Repo: "a/b", Tracked: []routing.GitHubTrack{{Pattern: "x.zip", Name: "llama", Platform: "windows-arm64"}}},
		{Repo: "a/b", Tracked: []routing.GitHubTrack{{Pattern: "x.zip", Name: "a"}, {Pattern: "x.zip", Name: "b"}}},
	}
	for _, req := range bad {
		if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageGitHubSourceInvalid) {
			t.Errorf("CreateGitHubSource(%+v) = %v, want storage.github_source_invalid", req, err)
		}
	}
	// The bounds themselves are valid.
	for _, req := range []GitHubSourceRequest{
		{Repo: "a/b", Mode: routing.GitHubModeNotify, CheckIntervalSeconds: 900, KeepVersions: 1},
		{Repo: "a/c", Mode: routing.GitHubModeAuto, CheckIntervalSeconds: 604800, KeepVersions: 50},
	} {
		if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, req); err != nil {
			t.Errorf("CreateGitHubSource(%+v) = %v", req, err)
		}
	}

	track := []routing.GitHubTrack{{Pattern: "llama-{build}-bin-win-cuda-12.4-x64.zip", Name: "llama", Variant: "cuda-12.4", Platform: "windows-x86_64"}}
	upd, err := svc.UpdateGitHubSource(ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{Repo: "other/repo", Mode: routing.GitHubModeAuto, CheckIntervalSeconds: 3600, KeepVersions: 5, Tracked: track})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Repo != ghRepo || upd.Mode != routing.GitHubModeAuto || upd.CheckIntervalSeconds != 3600 || upd.KeepVersions != 5 || !reflect.DeepEqual(upd.Tracked, track) {
		t.Fatalf("updated source = %+v (the repository never changes)", upd)
	}
	if _, err := svc.UpdateGitHubSource(ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{KeepVersions: 99}); !errors.Is(err, ErrStorageGitHubSourceInvalid) {
		t.Fatalf("invalid update = %v", err)
	}
	if _, err := svc.UpdateGitHubSource(ctx, f.owner, f.st.ID, "gsr_nope", GitHubSourceRequest{}); !errors.Is(err, ErrStorageGitHubSourceNotFound) {
		t.Fatalf("update of an unknown source = %v", err)
	}
	list, err := svc.GitHubSources(ctx, f.owner, f.st.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("sources = %+v, %v", list, err)
	}

	// Sources are a manage action: a catalog reader may not see or change them.
	if _, err := svc.GitHubSources(ctx, f.member, f.st.ID); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("member listing sources = %v", err)
	}
	if err := svc.DeleteGitHubSource(ctx, f.member, f.st.ID, src.ID); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("member deleting a source = %v", err)
	}
	if err := svc.DeleteGitHubSource(ctx, f.owner, f.st.ID, src.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteGitHubSource(ctx, f.owner, f.st.ID, src.ID); !errors.Is(err, ErrStorageGitHubSourceNotFound) {
		t.Fatalf("second delete = %v", err)
	}

	// A server whose agent does not declare storage_github gets no source.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	if _, err := svc.CreateGitHubSource(ctx, f.owner, f.st.ID, GitHubSourceRequest{Repo: "x/y"}); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("source on an old agent = %v", err)
	}
}

func TestGitHubListingRoundTrip(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx

	dto, err := svc.RequestGitHubListing(ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: ghRepo})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.RequestID, "ghl_") || len(dto.RequestID) != 36 || dto.State != GitHubListingPending || dto.Releases == nil {
		t.Fatalf("pending listing = %+v", dto)
	}
	if got := f.doc(t).GitHubLists; !reflect.DeepEqual(got, []AgentGitHubListDTO{{ID: dto.RequestID, Repo: ghRepo}}) {
		t.Fatalf("document lists = %+v", got)
	}

	// An answer takes the request out of the document at once and is
	// recorded once; the agent's repeats change nothing.
	f.changed = nil
	f.reportGitHubListing(t, AgentGitHubListResult{ID: dto.RequestID, Releases: []AgentGitHubReleaseDTO{ghRelease()}, Truncated: true})
	if !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("no push after the result: %v", f.changed)
	}
	if got := f.doc(t).GitHubLists; len(got) != 0 {
		t.Fatalf("answered listing still in the document: %+v", got)
	}
	f.changed = nil
	f.reportGitHubListing(t, AgentGitHubListResult{ID: dto.RequestID, ErrorCode: "github.not_found"})
	if len(f.changed) != 0 {
		t.Fatalf("a repeated result pushed: %v", f.changed)
	}
	got, err := svc.GitHubListing(ctx, f.owner, f.st.ID, dto.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != GitHubListingReady || !got.Truncated || len(got.Releases) != 1 || len(got.Releases[0].Assets) != 6 {
		t.Fatalf("ready listing = %+v", got)
	}
	importable := map[int64]bool{}
	for _, a := range got.Releases[0].Assets {
		importable[a.ID] = a.Importable
	}
	if want := map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: false, 6: false}; !reflect.DeepEqual(importable, want) {
		t.Fatalf("importable = %v, want %v (no digest, not .zip or .tar.gz)", importable, want)
	}
	if a := got.Releases[0].Assets[0]; a.Guess != (AssetGuess{Name: "llama", Version: "b13335", Variant: "cuda-12.4", Platform: "windows-x86_64", Complete: true}) {
		t.Fatalf("guess = %+v", a.Guess)
	}

	// A failed listing keeps a known code and the reset of a rate limit; an
	// unknown code is github.bad_response, as is a malformed result.
	reset := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		res       AgentGitHubListResult
		code      string
		withReset bool
	}{
		{AgentGitHubListResult{ErrorCode: "github.rate_limited", RateLimitReset: &reset}, "github.rate_limited", true},
		{AgentGitHubListResult{ErrorCode: "github.weird"}, storageErrGitHubBadResponse, false},
		{AgentGitHubListResult{Releases: []AgentGitHubReleaseDTO{{Tag: "", Assets: []AgentGitHubAssetDTO{}}}}, storageErrGitHubBadResponse, false},
		{AgentGitHubListResult{Releases: []AgentGitHubReleaseDTO{{Tag: "b1", Assets: []AgentGitHubAssetDTO{{ID: 1, Name: "a/b.zip", Size: 1}}}}}, storageErrGitHubBadResponse, false},
		{AgentGitHubListResult{Releases: []AgentGitHubReleaseDTO{{Tag: "b1", Assets: []AgentGitHubAssetDTO{{ID: 1, Name: "a.zip", Size: 1, SHA256: "SHA"}}}}}, storageErrGitHubBadResponse, false},
	} {
		rid := f.ghListing(t)
		c.res.ID = rid
		f.reportGitHubListing(t, c.res)
		l, err := svc.GitHubListing(ctx, f.owner, f.st.ID, rid)
		if err != nil {
			t.Fatal(err)
		}
		if l.State != GitHubListingFailed || l.ErrorCode != c.code || (l.RateLimitReset != nil) != c.withReset {
			t.Errorf("listing after %+v = %+v", c.res, l)
		}
	}

	// A result from another server or for an unknown id is ignored.
	rid := f.ghListing(t)
	if _, err := svc.RecordTransferReport(ctx, "srv_other", AgentTransferReport{GitHubLists: []AgentGitHubListResult{{ID: rid, Releases: []AgentGitHubReleaseDTO{ghRelease()}}}}); err != nil {
		t.Fatal(err)
	}
	if l, _ := svc.GitHubListing(ctx, f.owner, f.st.ID, rid); l.State != GitHubListingPending {
		t.Fatalf("listing after another server's result = %+v", l)
	}
	if _, err := svc.GitHubListing(ctx, f.owner, f.st.ID, "ghl_nope"); !errors.Is(err, ErrStorageGitHubListingExpired) {
		t.Fatalf("unknown listing = %v", err)
	}
	if _, err := svc.RequestGitHubListing(ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: "nope"}); !errors.Is(err, ErrStorageGitHubSourceInvalid) {
		t.Fatalf("invalid repo = %v", err)
	}
	if _, err := svc.RequestGitHubListing(ctx, f.member, f.st.ID, GitHubListingRequest{Repo: ghRepo}); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("member listing = %v", err)
	}
}

func TestGitHubListingNeedsTheFeature(t *testing.T) {
	f := newUploadFixture(t) // storage_role and storage_versions only
	svc, ctx := f.e.svc, f.e.ctx
	if _, err := svc.RequestGitHubListing(ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: ghRepo}); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("listing on an old agent = %v", err)
	}
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: "ghl_x"}); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("import on an old agent = %v", err)
	}

	// A pending listing of an agent that withdrew the feature stays out of
	// its document.
	g := newGitHubFixture(t)
	g.ghListing(t)
	g.e.svc.agentFeatures = fakeAgentFeatures{g.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	if sec := g.doc(t); sec.GitHubLists != nil {
		t.Fatalf("lists sent to an agent without storage_github: %+v", sec.GitHubLists)
	}
}

func TestGitHubListingSuggestsCudartDependency(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)

	suggestions := func() map[int64][]GitHubDependencyDTO {
		t.Helper()
		l, err := svc.GitHubListing(ctx, f.owner, f.st.ID, rid)
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64][]GitHubDependencyDTO{}
		for _, a := range l.Releases[0].Assets {
			if a.SuggestedDependencies == nil {
				t.Fatalf("asset %d has null suggestions", a.ID)
			}
			out[a.ID] = a.SuggestedDependencies
		}
		return out
	}
	got := suggestions()
	if want := []GitHubDependencyDTO{{AssetID: 2}}; !reflect.DeepEqual(got[1], want) {
		t.Fatalf("CUDA build suggests %+v, want the cudart asset of the release", got[1])
	}
	for _, id := range []int64{2, 3, 4} {
		if len(got[id]) != 0 {
			t.Fatalf("asset %d suggests %+v, want none (shared, other variant, incomplete)", id, got[id])
		}
	}

	// Once the runtime is a shared package of the catalog, that package is
	// suggested instead of importing the asset again.
	pub := ghRelease().PublishedAt
	shared := routing.StoragePackage{
		ID: "spk_cudart", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "cudart-llama", Version: "12.4", Variant: "cuda-12.4",
		Platform: "windows-x86_64", Source: routing.StorageSourceGitHub, GHRepo: ghRepo, GHTag: "b13300", GHPublishedAt: &pub,
		State: routing.StoragePackageIngesting, Shared: true, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(ctx, shared); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.SetStoragePackageReady(ctx, shared.ID, routing.StoragePackageContent{Platform: "windows-x86_64", Files: []routing.StoragePackageFile{fileOf("12.4/windows-x86_64/cuda-12.4.zip", 50)}}); err != nil {
		t.Fatal(err)
	}
	if got := suggestions(); !reflect.DeepEqual(got[1], []GitHubDependencyDTO{{SharedID: "spk_cudart"}}) {
		t.Fatalf("with the runtime in the catalog: %+v", got[1])
	}

	// A release without a runtime asset suggests the existing shared package.
	rel := ghRelease()
	rel.Tag, rel.Assets = "b13336", []AgentGitHubAssetDTO{{ID: 11, Name: "llama-b13336-bin-win-cuda-12.4-x64.zip", Size: 100, SHA256: hexOf("b")}}
	rid2 := f.ghListing(t)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid2, Releases: []AgentGitHubReleaseDTO{rel}})
	l, err := svc.GitHubListing(ctx, f.owner, f.st.ID, rid2)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Releases[0].Assets[0].SuggestedDependencies; !reflect.DeepEqual(got, []GitHubDependencyDTO{{SharedID: "spk_cudart"}}) {
		t.Fatalf("release without a runtime suggests %+v", got)
	}
}

func TestGitHubImportCreatesPackagesAndDependencies(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)

	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice(), cudartChoice()}})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Kind != routing.StorageJobGitHubImport || jobs[1].Kind != routing.StorageJobGitHubImport {
		t.Fatalf("jobs = %+v", jobs)
	}
	cudart, llama := jobs[0], jobs[1] // shared assets first
	if cudart.State != routing.StorageJobRunning || llama.State != routing.StorageJobQueued {
		t.Fatalf("states: runtime %s, build %s (the build waits for the runtime)", cudart.State, llama.State)
	}
	rt, _ := f.e.routes.StoragePackage(ctx, cudart.PackageID)
	pub := ghRelease().PublishedAt
	if rt.Name != "cudart-llama" || rt.Version != "12.4" || rt.Variant != "cuda-12.4" || rt.Platform != "windows-x86_64" || !rt.Shared ||
		rt.Source != routing.StorageSourceGitHub || rt.GHRepo != ghRepo || rt.GHTag != "b13335" || rt.GHPublishedAt == nil || !rt.GHPublishedAt.Equal(pub) ||
		rt.State != routing.StoragePackageIngesting || rt.ArchiveFormat != routing.StorageArchiveZip {
		t.Fatalf("runtime package = %+v", rt)
	}

	sec := f.doc(t)
	want := []AgentGitHubImportDTO{{
		JobID: cudart.ID, PackageID: cudart.PackageID, Repo: ghRepo, Tag: "b13335", AssetID: 2, AssetName: "cudart-llama-bin-win-cuda-12.4-x64.zip",
		Size: 50, SHA256: hexOf("2"), Name: "cudart-llama", Version: "12.4", Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true,
	}}
	if !reflect.DeepEqual(sec.GitHubImports, want) {
		t.Fatalf("document imports = %+v, want %+v", sec.GitHubImports, want)
	}

	// The sweeper does not start the build while its runtime downloads.
	svc.SweepStorageJobs(ctx, f.e.now, nil)
	if j := f.jobState(t, llama.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("build started before its runtime was ready: %+v", j)
	}

	// The runtime is done: the build starts with its dependency recorded.
	f.reportJob(t, ghDone(cudart.ID, "12.4/windows-x86_64/cuda-12.4.zip", 50, hexOf("2")))
	if rt, _ := f.e.routes.StoragePackage(ctx, cudart.PackageID); rt.State != routing.StoragePackageReady {
		t.Fatalf("runtime after done = %+v", rt)
	}
	if j := f.jobState(t, llama.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("build after the runtime is ready = %+v", j)
	}
	build, _ := f.e.routes.StoragePackage(ctx, llama.PackageID)
	if !reflect.DeepEqual(build.Deps, []string{cudart.PackageID}) {
		t.Fatalf("build dependencies = %v, want the runtime", build.Deps)
	}
	if len(f.doc(t).GitHubImports) != 1 || f.doc(t).GitHubImports[0].JobID != llama.ID {
		t.Fatalf("document imports after the start = %+v", f.doc(t).GitHubImports)
	}

	// A done report with another digest is refused as github.result_mismatch.
	f.reportJob(t, ghDone(llama.ID, "b13335/windows-x86_64/cuda-12.4.zip", 100, hexOf("9")))
	if j := f.jobState(t, llama.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrGitHubResultMismatch {
		t.Fatalf("mismatching build = %+v", j)
	}
}

func TestGitHubImportDependencyFailureFailsDependant(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)
	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice(), cudartChoice()}})
	if err != nil {
		t.Fatal(err)
	}
	f.reportJob(t, AgentTransferJobReport{JobID: jobs[0].ID, Phase: transferPhaseFailed, ErrorCode: "github.digest_mismatch"})
	j := f.jobState(t, jobs[1].ID)
	if j.State != routing.StorageJobFailed || j.ErrorCode != ErrStorageInvalidDependency.Error() {
		t.Fatalf("build after its runtime failed = %+v", j)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, jobs[1].PackageID); pkg.State != routing.StoragePackageFailed || pkg.Error != ErrStorageInvalidDependency.Error() {
		t.Fatalf("build package = %+v", pkg)
	}
}

func TestGitHubImportExistingSharedDependency(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)
	shared := routing.StoragePackage{
		ID: "spk_rt", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "cudart-llama", Version: "12.4", Variant: "cuda-12.4", Platform: "windows-x86_64",
		Source: routing.StorageSourceGitHub, GHRepo: ghRepo, State: routing.StoragePackageIngesting, Shared: true, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(ctx, shared); err != nil {
		t.Fatal(err)
	}
	choice := cudaChoice()
	choice.DependsOnAssetIDs, choice.DependsOnSharedIDs = nil, []string{"spk_rt"}
	req := GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{choice}}
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, req); !errors.Is(err, ErrStorageInvalidDependency) {
		t.Fatalf("dependency on a shared package that is not ready = %v", err)
	}
	if err := f.e.routes.SetStoragePackageReady(ctx, "spk_rt", routing.StoragePackageContent{Platform: "windows-x86_64"}); err != nil {
		t.Fatal(err)
	}
	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].State != routing.StorageJobRunning {
		t.Fatalf("job = %+v", jobs[0])
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, jobs[0].PackageID); !reflect.DeepEqual(pkg.Deps, []string{"spk_rt"}) {
		t.Fatalf("dependencies recorded at the start = %v", pkg.Deps)
	}
	// A failed import drops its dependencies, so the runtime stays deletable.
	f.reportJob(t, AgentTransferJobReport{JobID: jobs[0].ID, Phase: transferPhaseFailed, ErrorCode: "github.unavailable"})
	if pkg, _ := f.e.routes.StoragePackage(ctx, jobs[0].PackageID); pkg.State != routing.StoragePackageFailed || len(pkg.Deps) != 0 {
		t.Fatalf("failed import = %+v", pkg)
	}
}

// TestGitHubImportRefusedWhenPathTakenAcrossSharedness: the import is the
// second caller of the archive-path check (binaryPathTaken). A shared asset
// whose archive path a plain package of another key records (its descriptor
// set a platform) is refused before anything is sent, like an upload.
func TestGitHubImportRefusedWhenPathTakenAcrossSharedness(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)
	plain := routing.StoragePackage{
		ID: "spk_ui", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama-ui", Version: "b13335",
		Platform: "linux-x86_64", ArchiveFormat: routing.StorageArchiveTarGz, Source: routing.StorageSourceUpload,
		State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		Files: []routing.StoragePackageFile{{RelPath: storageBinaryArchiveRel("b13335", "", "", ".tar.gz"), Size: 10}},
	}
	if err := f.e.routes.CreateStoragePackage(ctx, plain); err != nil {
		t.Fatal(err)
	}
	shared := GitHubAssetChoice{AssetID: 4, Name: "llama-ui", Version: "b13335", Shared: true}
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{shared}}); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("shared import over a plain package's path = %v, want %v", err, routing.ErrStoragePackageExists)
	}
	if list, _ := f.e.routes.StoragePackagesByServer(ctx, f.st.ID); len(list) != 1 {
		t.Fatalf("a refused import created packages: %+v", list)
	}
}

func TestGitHubImportValidation(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)
	vulkan := GitHubAssetChoice{AssetID: 3, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64"}
	cases := []struct {
		name string
		req  GitHubImportRequest
		want error
	}{
		{"unknown listing", GitHubImportRequest{RequestID: "ghl_x", Tag: "b13335", Assets: []GitHubAssetChoice{vulkan}}, ErrStorageGitHubListingExpired},
		{"unknown tag", GitHubImportRequest{RequestID: rid, Tag: "b1", Assets: []GitHubAssetChoice{vulkan}}, ErrStorageGitHubImportInvalid},
		{"no assets", GitHubImportRequest{RequestID: rid, Tag: "b13335"}, ErrStorageGitHubImportInvalid},
		{"unknown asset", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 99, Name: "x", Version: "1"}}}, ErrStorageGitHubImportInvalid},
		{"no digest", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 5, Name: "llama", Version: "b13335"}}}, ErrStorageGitHubImportInvalid},
		{"not an archive", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 6, Name: "llama", Version: "b13335"}}}, ErrStorageGitHubImportInvalid},
		{"no version", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 4, Name: "llama"}}}, ErrStorageGitHubImportInvalid},
		{"bad platform", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 3, Name: "llama", Version: "b1", Platform: "windows-arm64"}}}, ErrStorageInvalidPlatform},
		{"asset twice", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{vulkan, {AssetID: 3, Name: "llama", Version: "b2"}}}, ErrStorageGitHubImportInvalid},
		{"same key twice", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{vulkan, {AssetID: 4, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64"}}}, ErrStorageGitHubImportInvalid},
		{"dependency outside the request", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice()}}, ErrStorageGitHubImportInvalid},
		{"dependency not shared", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice(), func() GitHubAssetChoice { c := cudartChoice(); c.Shared = false; return c }()}}, ErrStorageInvalidDependency},
		{"shared with a dependency", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{func() GitHubAssetChoice { c := cudartChoice(); c.DependsOnSharedIDs = []string{"spk_x"}; return c }()}}, ErrStorageInvalidDependency},
		{"dependency for another platform", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice(), func() GitHubAssetChoice { c := cudartChoice(); c.Platform = "linux-x86_64"; return c }()}}, ErrStorageInvalidDependency},
		{"unknown shared dependency", GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{{AssetID: 3, Name: "llama", Version: "b13335", DependsOnSharedIDs: []string{"spk_nope"}}}}, routing.ErrStoragePackageNotFound},
	}
	for _, c := range cases {
		if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, c.req); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if list, _ := f.e.routes.StoragePackagesByServer(ctx, f.st.ID); len(list) != 0 {
		t.Fatalf("a refused import created packages: %+v", list)
	}

	// A package that exists refuses the whole request.
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{vulkan}}); err != nil {
		t.Fatal(err)
	}
	other := GitHubAssetChoice{AssetID: 4, Name: "llama-ui", Version: "b13335"}
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{other, vulkan}}); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("import of an existing key = %v", err)
	}
	if list, _ := f.e.routes.StoragePackagesByServer(ctx, f.st.ID); len(list) != 1 {
		t.Fatalf("a refused import created packages: %+v", list)
	}

	// A variant or platform needs storage_versions (R10).
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageGitHub}}
	cpu := GitHubAssetChoice{AssetID: 1, Name: "llama", Version: "b13335", Variant: "cuda-12.4"}
	if _, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cpu}}); !errors.Is(err, ErrStorageAgentTooOld) {
		t.Fatalf("variant on an agent without storage_versions = %v", err)
	}
}

// TestGitHubImportRateLimitFreesSlot: a running import that waits for a
// GitHub rate-limit reset has given its slot back on the agent, so the
// gateway releases the next queued import and counts the waiting one again
// once it reports progress.
func TestGitHubImportRateLimitFreesSlot(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	rid := f.readyGitHubListing(t)
	f.tick()
	importOne := func(c GitHubAssetChoice) StorageJobDTO {
		t.Helper()
		jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{c}})
		if err != nil {
			t.Fatal(err)
		}
		return jobs[0]
	}
	a := importOne(GitHubAssetChoice{AssetID: 3, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64"})
	b := importOne(GitHubAssetChoice{AssetID: 4, Name: "llama-ui", Version: "b13335"})
	c := importOne(cudartChoice())
	if a.State != routing.StorageJobRunning || b.State != routing.StorageJobQueued || c.State != routing.StorageJobQueued {
		t.Fatalf("states = %s %s %s", a.State, b.State, c.State)
	}

	// Ordinary progress keeps the slot.
	f.reportJob(t, AgentTransferJobReport{JobID: a.ID, Phase: "transferring", BytesDone: 10, BytesTotal: 70})
	if j := f.jobState(t, b.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("queued import started during ordinary progress: %+v", j)
	}
	// A rate-limit wait frees it: the next queued import starts.
	f.reportJob(t, AgentTransferJobReport{JobID: a.ID, Phase: "queued", ErrorCode: "github.rate_limited", ErrorMessage: "github rate limit until 2026-12-16T13:00:00Z"})
	if j := f.jobState(t, b.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("queued import during a rate-limit wait = %+v", j)
	}
	if j := f.jobState(t, a.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("waiting import = %+v (a wait is not a failure)", j)
	}
	// The waiting import continues and counts again: nothing more starts.
	f.reportJob(t, AgentTransferJobReport{JobID: a.ID, Phase: "transferring", BytesDone: 20, BytesTotal: 70})
	svc.SweepStorageJobs(ctx, f.e.now, nil)
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("third import started while both run: %+v", j)
	}
	// Its outcome frees a slot again.
	f.reportJob(t, AgentTransferJobReport{JobID: b.ID, Phase: transferPhaseFailed, ErrorCode: "github.unavailable"})
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobQueued {
		t.Fatalf("third import started while the first still runs: %+v", j)
	}
	f.reportJob(t, AgentTransferJobReport{JobID: a.ID, Phase: transferPhaseFailed, ErrorCode: "github.unavailable"})
	if j := f.jobState(t, c.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("third import after both ended = %+v", j)
	}
}

// TestGitHubImportWithdrawnFeatureFails: a running import of an agent that
// no longer declares storage_github is failed as storage.agent_too_old
// instead of being delivered.
func TestGitHubImportWithdrawnFeatureFails(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rid := f.readyGitHubListing(t)
	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudartChoice()}})
	if err != nil {
		t.Fatal(err)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole, AgentFeatureStorageVersions}}
	if sec := f.doc(t); len(sec.GitHubImports) != 0 {
		t.Fatalf("import delivered to an agent without storage_github: %+v", sec.GitHubImports)
	}
	if j := f.jobState(t, jobs[0].ID); j.State != routing.StorageJobFailed || j.ErrorCode != ErrStorageAgentTooOld.Error() {
		t.Fatalf("job = %+v", j)
	}
}

// TestGitHubListingRepoIsLowerCase: a listing asks for, and records, the
// repository in lower case, so an import's gh_repo matches its source.
func TestGitHubListingRepoIsLowerCase(t *testing.T) {
	f := newGitHubFixture(t)
	dto, err := f.e.svc.RequestGitHubListing(f.e.ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: "GGML-org/Llama.cpp"})
	if err != nil {
		t.Fatal(err)
	}
	if dto.Repo != ghRepo {
		t.Fatalf("listing repo = %q", dto.Repo)
	}
	if lists := f.doc(t).GitHubLists; len(lists) != 1 || lists[0].Repo != ghRepo {
		t.Fatalf("document list requests = %+v", lists)
	}
}

// TestGitHubImportDependenciesRecordedOnlyWhenStarting: a dependant that is
// ready to start but held back by the server's cap records nothing; its
// dependencies are written when it passes the cap and starts.
func TestGitHubImportDependenciesRecordedOnlyWhenStarting(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.caps(StorageCaps{BinariesDir: true, ModelsDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	rid := f.readyGitHubListing(t)
	f.tick()
	f.readySharedRuntime(t, "spk_rt", routing.StorageSourceUpload)
	first, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{
		{AssetID: 3, Name: "llama", Version: "b13335", Variant: "vulkan", Platform: "linux-x86_64"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	choice := cudaChoice()
	choice.DependsOnAssetIDs, choice.DependsOnSharedIDs = nil, []string{"spk_rt"}
	dep, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{choice}})
	if err != nil {
		t.Fatal(err)
	}
	if first[0].State != routing.StorageJobRunning || dep[0].State != routing.StorageJobQueued {
		t.Fatalf("states = %s %s", first[0].State, dep[0].State)
	}
	for range 3 {
		svc.SweepStorageJobs(ctx, f.e.now, nil)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, dep[0].PackageID); len(pkg.Deps) != 0 {
		t.Fatalf("dependencies recorded while held back by the cap: %v", pkg.Deps)
	}
	f.reportJob(t, AgentTransferJobReport{JobID: first[0].ID, Phase: transferPhaseFailed, ErrorCode: "github.unavailable"})
	if j := f.jobState(t, dep[0].ID); j.State != routing.StorageJobRunning {
		t.Fatalf("dependant after the slot freed = %+v", j)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, dep[0].PackageID); !reflect.DeepEqual(pkg.Deps, []string{"spk_rt"}) {
		t.Fatalf("dependencies at the start = %v", pkg.Deps)
	}
}

// readySharedRuntime creates the ready shared package cudart-llama
// 12.4/cuda-12.4/windows-x86_64 with source src.
func (f uploadFixture) readySharedRuntime(t *testing.T, id, src string) {
	t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "cudart-llama", Version: "12.4", Variant: "cuda-12.4",
		Platform: "windows-x86_64", Source: src, ArchiveFormat: routing.StorageArchiveZip, State: routing.StoragePackageIngesting,
		Shared: true, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.SetStoragePackageReady(f.e.ctx, id, routing.StoragePackageContent{Platform: "windows-x86_64", Files: []routing.StoragePackageFile{fileOf("12.4/windows-x86_64/cuda-12.4.zip", 50)}}); err != nil {
		t.Fatal(err)
	}
}

// TestGitHubListingSuggestsUploadedSharedPackage: an uploaded shared
// package with the coordinates of a release's runtime asset is suggested
// instead of the asset (whose import would collide with it), and an import
// that depends on it succeeds.
func TestGitHubListingSuggestsUploadedSharedPackage(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.readySharedRuntime(t, "spk_up", routing.StorageSourceUpload)
	rid := f.readyGitHubListing(t)
	l, err := svc.GitHubListing(ctx, f.owner, f.st.ID, rid)
	if err != nil {
		t.Fatal(err)
	}
	var got []GitHubDependencyDTO
	for _, a := range l.Releases[0].Assets {
		if a.ID == 1 {
			got = a.SuggestedDependencies
		}
	}
	if !reflect.DeepEqual(got, []GitHubDependencyDTO{{SharedID: "spk_up"}}) {
		t.Fatalf("CUDA build suggests %+v, want the uploaded runtime", got)
	}
	choice := cudaChoice()
	choice.DependsOnAssetIDs, choice.DependsOnSharedIDs = nil, []string{"spk_up"}
	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{choice}})
	if err != nil {
		t.Fatalf("import with the suggested dependency = %v", err)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, jobs[0].PackageID); jobs[0].State != routing.StorageJobRunning || !reflect.DeepEqual(pkg.Deps, []string{"spk_up"}) {
		t.Fatalf("job %+v, package %+v", jobs[0], pkg)
	}
	// An uploaded shared package of other coordinates is no fallback
	// suggestion for a release without a runtime asset.
	rel := ghRelease()
	rel.Tag, rel.Assets = "b13336", []AgentGitHubAssetDTO{{ID: 11, Name: "llama-b13336-bin-win-cuda-12.4-x64.zip", Size: 100, SHA256: hexOf("b")}}
	rid2 := f.ghListing(t)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid2, Releases: []AgentGitHubReleaseDTO{rel}})
	l2, err := svc.GitHubListing(ctx, f.owner, f.st.ID, rid2)
	if err != nil {
		t.Fatal(err)
	}
	if got := l2.Releases[0].Assets[0].SuggestedDependencies; len(got) != 0 {
		t.Fatalf("release without a runtime suggests %+v (the fallback is the repository's own imports)", got)
	}
}

// TestListingRequestRepublishesOtherServersExpiredRequests: a new list
// request prunes the expired ones, and a server that lost a pending request
// that way gets its document republished, for GitHub and Hugging Face.
func TestListingRequestRepublishesOtherServersExpiredRequests(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	past := f.e.now.Add(-time.Hour)
	svc.storage.mu.Lock()
	svc.storage.ghListings = map[string]*ghListing{"ghl_old": {id: "ghl_old", serverID: "srv_gh", repo: ghRepo, state: GitHubListingPending, createdAt: past, expiresAt: past}}
	svc.storage.hfListings = map[string]*hfListing{"hfl_old": {requestID: "hfl_old", serverID: "srv_hf", repo: "o/r", state: HFListingPending, createdAt: past, expiresAt: past}}
	svc.storage.mu.Unlock()
	f.changed = nil
	if _, err := svc.RequestGitHubListing(ctx, f.owner, f.st.ID, GitHubListingRequest{Repo: ghRepo}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.changed, "srv_gh") || !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("GitHub: republished %v, want srv_gh and the requesting server", f.changed)
	}
	f.changed = nil
	if _, err := svc.RequestHFListing(ctx, f.owner, f.st.ID, HFListingRequest{Repo: "o/r"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.changed, "srv_hf") || !slices.Contains(f.changed, f.st.ID) {
		t.Fatalf("Hugging Face: republished %v, want srv_hf and the requesting server", f.changed)
	}
}

// TestGitHubImportWithoutPublicationTime: a release without a publication
// time leaves gh_published_at NULL rather than the zero time.
func TestGitHubImportWithoutPublicationTime(t *testing.T) {
	f := newGitHubFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	rel := ghRelease()
	rel.PublishedAt = time.Time{}
	rid := f.ghListing(t)
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: []AgentGitHubReleaseDTO{rel}})
	jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudartChoice()}})
	if err != nil {
		t.Fatal(err)
	}
	if pkg, _ := f.e.routes.StoragePackage(ctx, jobs[0].PackageID); pkg.GHPublishedAt != nil || pkg.GHTag != "b13335" {
		t.Fatalf("package = %+v, want no publication time", pkg)
	}
}

// TestGitHubImportDependencyOrderSurvivesRestart: after a gateway restart
// (the in-memory runtime gone, only the store left) a queued dependant
// still waits for its dependency's job, starts once that is done, and fails
// with storage.invalid_dependency when it fails.
func TestGitHubImportDependencyOrderSurvivesRestart(t *testing.T) {
	for _, outcome := range []string{transferPhaseDone, transferPhaseFailed} {
		t.Run(outcome, func(t *testing.T) {
			f := newGitHubFixture(t)
			svc, ctx := f.e.svc, f.e.ctx
			rid := f.readyGitHubListing(t)
			jobs, err := svc.CreateGitHubImport(ctx, f.owner, f.st.ID, GitHubImportRequest{RequestID: rid, Tag: "b13335", Assets: []GitHubAssetChoice{cudaChoice(), cudartChoice()}})
			if err != nil {
				t.Fatal(err)
			}
			cudart, llama := jobs[0], jobs[1]
			svc.storage = storageRuntime{processStart: f.e.now} // a gateway restart
			svc.SweepStorageJobs(ctx, f.e.now, nil)
			if j := f.jobState(t, llama.ID); j.State != routing.StorageJobQueued {
				t.Fatalf("dependant after the restart = %+v, want queued behind its runtime", j)
			}
			if outcome == transferPhaseDone {
				f.reportJob(t, ghDone(cudart.ID, "12.4/windows-x86_64/cuda-12.4.zip", 50, hexOf("2")))
				j := f.jobState(t, llama.ID)
				pkg, _ := f.e.routes.StoragePackage(ctx, llama.PackageID)
				if j.State != routing.StorageJobRunning || !reflect.DeepEqual(pkg.Deps, []string{cudart.PackageID}) {
					t.Fatalf("dependant after its runtime is ready = %+v, deps %v", j, pkg.Deps)
				}
				return
			}
			f.reportJob(t, AgentTransferJobReport{JobID: cudart.ID, Phase: transferPhaseFailed, ErrorCode: "github.digest_mismatch"})
			if j := f.jobState(t, llama.ID); j.State != routing.StorageJobFailed || j.ErrorCode != ErrStorageInvalidDependency.Error() {
				t.Fatalf("dependant after its runtime failed = %+v", j)
			}
		})
	}
}

// TestGitHubListingResultTooLarge: a result that encodes larger than the
// agent's bound fails as github.bad_response.
func TestGitHubListingResultTooLarge(t *testing.T) {
	f := newGitHubFixture(t)
	rid := f.ghListing(t)
	var releases []AgentGitHubReleaseDTO
	for r := range 6 {
		rel := AgentGitHubReleaseDTO{Tag: "b" + strconv.Itoa(r), PublishedAt: f.e.now}
		for a := range githubMaxReleaseAssets {
			rel.Assets = append(rel.Assets, AgentGitHubAssetDTO{ID: int64(a + 1), Name: strings.Repeat("x", 240) + strconv.Itoa(a) + ".zip", Size: 1, SHA256: hexOf("1")})
		}
		releases = append(releases, rel)
	}
	f.reportGitHubListing(t, AgentGitHubListResult{ID: rid, Releases: releases})
	l, err := f.e.svc.GitHubListing(f.e.ctx, f.owner, f.st.ID, rid)
	if err != nil {
		t.Fatal(err)
	}
	if l.State != GitHubListingFailed || l.ErrorCode != storageErrGitHubBadResponse {
		t.Fatalf("oversized listing = %s %s", l.State, l.ErrorCode)
	}
}
