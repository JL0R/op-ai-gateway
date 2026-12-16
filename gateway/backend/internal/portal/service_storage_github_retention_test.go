// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// newRetentionFixture is the GitHub fixture with an auto source for the
// CUDA and Vulkan builds that keeps keep versions, and f.ai as a copy target
// (an install directory, storage_target and runtime_installed_binaries)
// whose installed inventory was reported just now (empty).
func newRetentionFixture(t *testing.T, keep int) (uploadFixture, routing.GitHubSource) {
	t.Helper()
	f := newGitHubFixture(t)
	feats := f.e.svc.agentFeatures.(fakeAgentFeatures)
	feats[f.ai.ID] = []string{AgentFeatureStorageTarget, AgentFeatureInstalledBinaries}
	f.retentionInstallCaps(f.ai.ID, InstallCaps{BinariesDir: true, MaxConcurrentTransfers: 2})
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, f.e.now)
	dto, err := f.e.svc.CreateGitHubSource(f.e.ctx, f.owner, f.st.ID, GitHubSourceRequest{
		Repo: ghRepo, Mode: routing.GitHubModeAuto, KeepVersions: keep, Tracked: []routing.GitHubTrack{trackCUDA, trackVulkan},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, f.sourceNow(t, dto.ID)
}

func (f uploadFixture) retentionInstallCaps(id string, c InstallCaps) {
	f.e.t.Helper()
	raw, _ := json.Marshal(c)
	s := string(raw)
	if err := f.e.routes.UpsertTransferCapabilities(f.e.ctx, id, nil, &s, nil, nil, f.e.now); err != nil {
		f.e.t.Fatal(err)
	}
}

// retain runs the retention of the stored source.
func (f uploadFixture) retain(t *testing.T, id string) {
	t.Helper()
	if err := f.e.svc.applyRetention(f.e.ctx, f.sourceNow(t, id)); err != nil {
		t.Fatal(err)
	}
}

// cuda and vulkan catalogue a ready build of the track at hour h.
func (f uploadFixture) cuda(t *testing.T, id string, h int) {
	t.Helper()
	b := "b" + id
	f.ghCatalogued(t, id, b, trackCUDA.Variant, trackCUDA.Platform, b, ghDay(h))
}

func (f uploadFixture) vulkan(t *testing.T, id string, h int) {
	t.Helper()
	b := "b" + id
	f.ghCatalogued(t, id, b, trackVulkan.Variant, trackVulkan.Platform, b, ghDay(h))
}

// ghRuntime catalogues a ready shared runtime of the repository (source
// github unless source says otherwise) that the given packages depend on.
func (f uploadFixture) ghRuntime(t *testing.T, id, version, source string, dependants ...string) {
	t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "cudart-llama", Version: version, Variant: "cuda-" + version,
		Platform: trackCUDA.Platform, ArchiveFormat: routing.StorageArchiveZip, Source: source, Shared: true,
		State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if source == routing.StorageSourceGitHub {
		p.GHRepo, p.GHTag = ghRepo, "b1"
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, d := range dependants {
		cur, err := f.e.routes.StoragePackage(f.e.ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.e.routes.SetStoragePackageDeps(f.e.ctx, d, append(cur.Deps, id)); err != nil {
			t.Fatal(err)
		}
	}
}

// installedOn records pkgID as installed on serverID (the inventory the
// agent reported, with its report time noted).
func (f uploadFixture) installedOn(t *testing.T, serverID string, pkgIDs ...string) {
	t.Helper()
	var rows []routing.InstalledPackage
	for i, id := range pkgIDs {
		rows = append(rows, routing.InstalledPackage{
			ServerID: serverID, InstallJobID: "sjb_inst" + string(rune('a'+i)), PackageID: id, Kind: routing.StorageKindBinary,
			Name: "llama", Version: "v" + id, Digest: hexOf("d"), Path: "/opt/llama/" + id, InstalledAt: f.e.now,
		})
	}
	if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, serverID, rows); err != nil {
		t.Fatal(err)
	}
	f.e.svc.NoteInstalledPackagesReported(serverID, f.e.now)
}

// deleteJobs returns the server's package deletes by package id.
func (f uploadFixture) deleteJobs(t *testing.T) map[string]StorageJobDTO {
	t.Helper()
	out := map[string]StorageJobDTO{}
	for _, j := range f.ghJobs(t) {
		if j.Kind == routing.StorageJobStorageDelete {
			out[j.PackageID] = j
		}
	}
	return out
}

// wantStates fails unless every package has the given state.
func (f uploadFixture) wantStates(t *testing.T, state string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if got := f.state(id); got != state {
			t.Errorf("package %s state = %q, want %q", id, got, state)
		}
	}
}

// finishDelete reports the delete job of pkgID done.
func (f uploadFixture) finishDelete(t *testing.T, pkgID string) {
	t.Helper()
	j, ok := f.deleteJobs(t)[pkgID]
	if !ok {
		t.Fatalf("no delete job of %s", pkgID)
	}
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.st.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: j.ID, Phase: transferPhaseDone}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.routes.StoragePackage(f.e.ctx, pkgID); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("package %s after its delete = %v", pkgID, err)
	}
}

func TestRetentionKeepsNewestPerTrack(t *testing.T) {
	f, src := newRetentionFixture(t, 2)
	for i, id := range []string{"c1", "c2", "c3", "c4"} {
		f.cuda(t, id, 1+i)
	}
	// Vulkan builds newer than every CUDA build: they never push a CUDA
	// build out.
	for i, id := range []string{"v5", "v6", "v7"} {
		f.vulkan(t, id, 5+i)
	}
	// Not this source's: another repository, and an upload of the same name.
	other := routing.StoragePackage{
		ID: "fork1", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama", Version: "bf1", Variant: trackCUDA.Variant,
		Platform: trackCUDA.Platform, ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceGitHub, GHRepo: "fork/llama.cpp",
		GHTag: "bf1", State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, other); err != nil {
		t.Fatal(err)
	}
	upload := other
	upload.ID, upload.Version, upload.Source, upload.GHRepo, upload.GHTag = "up1", "bu1", routing.StorageSourceUpload, "", ""
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, upload); err != nil {
		t.Fatal(err)
	}

	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1", "c2", "v5")
	f.wantStates(t, routing.StoragePackageReady, "c3", "c4", "v6", "v7", "fork1", "up1")
	if n := len(f.deleteJobs(t)); n != 3 {
		t.Fatalf("delete jobs = %d, want 3", n)
	}
	if st := f.sourceNow(t, src.ID); st.State != "" || st.Error != "" {
		t.Fatalf("source after a retention = %q/%q", st.State, st.Error)
	}
	// Idempotent: a second run deletes nothing more (the deleting packages
	// neither count nor are deleted again).
	f.retain(t, src.ID)
	if n := len(f.deleteJobs(t)); n != 3 {
		t.Fatalf("delete jobs after a second run = %d, want 3", n)
	}
}

func TestRetentionSkipsInstalledPackage(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.cuda(t, "c4", 4)
	// c1 is installed on an AI server; c2 is being copied to one right now.
	f.installedOn(t, f.ai.ID, "c1")
	now := f.e.now
	if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{
		ID: "sjb_copy", Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: f.st.ID,
		TargetServerID: f.ai.ID, PackageID: "c2", PackageSnapshot: `{}`, CreatedAt: now, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}

	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2", "c4")
	f.wantStates(t, routing.StoragePackageDeleting, "c3")
	if j, err := f.e.routes.StorageJob(f.e.ctx, "sjb_copy"); err != nil || j.State != routing.StorageJobRunning {
		t.Fatalf("the running copy = %+v, %v; retention must not cancel it", j, err)
	}
}

func TestRetentionSkipsExcludedPackage(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)

	if _, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.member, f.st.ID, "c1", true); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("a viewer's exclusion = %v, want ErrStorageManageForbidden", err)
	}
	if _, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.outsider.ID, "c1", true); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("exclusion on another server = %v, want ErrServerNotFound", err)
	}
	if _, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.st.ID, "nope", true); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("exclusion of an unknown package = %v", err)
	}
	dto, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.st.ID, "c1", true)
	if err != nil {
		t.Fatal(err)
	}
	if !dto.ExcludeFromCleanup || dto.ID != "c1" || dto.Dependants == nil {
		t.Fatalf("excluded package = %+v", dto)
	}

	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
	f.wantStates(t, routing.StoragePackageDeleting, "c2")

	// Lifting the exclusion makes it a candidate again.
	dto, err = f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.st.ID, "c1", false)
	if err != nil || dto.ExcludeFromCleanup {
		t.Fatalf("lifted exclusion = %+v, %v", dto, err)
	}
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
}

func TestRetentionKeepsDependencyOfKeptPackage(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	// The runtime both builds depend on stays while the kept c2 needs it.
	f.ghRuntime(t, "rt", "12.4", routing.StorageSourceGitHub, "c1", "c2")

	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
	f.wantStates(t, routing.StoragePackageReady, "c2", "rt")
	f.finishDelete(t, "c1")
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c2", "rt")
	if _, ok := f.deleteJobs(t)["rt"]; ok {
		t.Fatal("the dependency of a kept package was deleted")
	}
}

func TestRetentionBlockedByUnknownInventory(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	wantBlocked := func(why string) {
		t.Helper()
		f.retain(t, src.ID)
		f.wantStates(t, routing.StoragePackageReady, "c1", "c2", "c3")
		st := f.sourceNow(t, src.ID)
		if st.State != githubSourceRetentionBlocked || st.Error != storageReasonRetentionBlocked {
			t.Fatalf("%s: source = %q/%q, want %s/%s", why, st.State, st.Error, githubSourceRetentionBlocked, storageReasonRetentionBlocked)
		}
	}

	// A copy target whose inventory this process never received.
	f.e.svc.storage.mu.Lock()
	delete(f.e.svc.storage.installedMarks, f.ai.ID)
	f.e.svc.storage.mu.Unlock()
	wantBlocked("unknown inventory")

	// Unsupported: the agent declares storage_target without
	// runtime_installed_binaries (it cannot say what it holds).
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, f.e.now)
	feats := f.e.svc.agentFeatures.(fakeAgentFeatures)
	feats[f.ai.ID] = []string{AgentFeatureStorageTarget}
	wantBlocked("unsupported inventory")
	// A declaration not known yet (a gateway restart before the first
	// sample) is unknown too.
	delete(feats, f.ai.ID)
	wantBlocked("undeclared agent")
	feats[f.ai.ID] = []string{AgentFeatureStorageTarget, AgentFeatureInstalledBinaries}

	// Stale: the last report is older than twice the agent's report interval.
	later := f.e.now.Add(2*agentSystemReportInterval + time.Second)
	f.e.svc.clock = func() time.Time { return later }
	wantBlocked("stale inventory")

	// A copy onto the target finished and its inventory does not show the
	// copy yet: the package may be installed without the inventory saying
	// so.
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, later)
	f.e.svc.noteInstalledCopy(routing.StorageJob{ID: "sjb_pending", Kind: routing.StorageJobCopy, TargetServerID: f.ai.ID, PackageID: "pkg_pending"}, false)
	wantBlocked("copy after the report")

	// A check error is never hidden by retention_blocked.
	cur := f.sourceNow(t, src.ID)
	cur.State, cur.Error = githubSourceError, "github.unavailable"
	if err := f.e.routes.UpdateGitHubSource(f.e.ctx, cur); err != nil {
		t.Fatal(err)
	}
	f.retain(t, src.ID)
	if st := f.sourceNow(t, src.ID); st.State != githubSourceError || st.Error != "github.unavailable" {
		t.Fatalf("a check error was replaced: %q/%q", st.State, st.Error)
	}

	// A fresh report after the copy's grace unblocks (the copy is gone
	// again): c1 and c2 go; a successful retention leaves the check error
	// alone.
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, later.Add(installedCopyReportGrace+time.Second))
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1", "c2")
	if st := f.sourceNow(t, src.ID); st.State != githubSourceError || st.Error != "github.unavailable" {
		t.Fatalf("a successful retention cleared the check error: %q/%q", st.State, st.Error)
	}
	// ... and clears its own blocked state.
	cur = f.sourceNow(t, src.ID)
	cur.State, cur.Error = githubSourceRetentionBlocked, storageReasonRetentionBlocked
	if err := f.e.routes.UpdateGitHubSource(f.e.ctx, cur); err != nil {
		t.Fatal(err)
	}
	f.retain(t, src.ID)
	if st := f.sourceNow(t, src.ID); st.State != "" || st.Error != "" {
		t.Fatalf("source after an unblocked retention = %q/%q", st.State, st.Error)
	}
}

func TestRetentionRemovesOrphanedSharedFromSource(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	// rt_old, imported by an operator, is needed only by c1, which
	// retention removes.
	f.ghRuntime(t, "rt_old", "12.2", routing.StorageSourceGitHub, "c1")
	// Orphans that stay: an excluded, an installed and an operator-imported
	// standalone runtime of the repository (scheduler-imported, but
	// excluded or installed, for the first two), and an uploaded one.
	f.ghRuntime(t, "rt_ex", "12.3", routing.StorageSourceGitHub)
	f.ghRuntime(t, "rt_inst", "12.5", routing.StorageSourceGitHub)
	f.ghRuntime(t, "rt_alone", "12.7", routing.StorageSourceGitHub)
	f.ghRuntime(t, "rt_up", "12.6", routing.StorageSourceUpload)
	f.autoImported(t, "rt_ex")
	f.autoImported(t, "rt_inst")
	if _, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.st.ID, "rt_ex", true); err != nil {
		t.Fatal(err)
	}
	f.installedOn(t, f.ai.ID, "rt_inst")

	// First pass: the build goes; its runtime waits for the delete.
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
	f.wantStates(t, routing.StoragePackageReady, "rt_old", "rt_ex", "rt_inst", "rt_alone", "rt_up", "c2")
	// The delete still runs: a later pass leaves the runtime alone.
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "rt_old")

	// Once the build is gone, the runtime nothing needs any more goes too.
	f.finishDelete(t, "c1")
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "rt_old")
	f.wantStates(t, routing.StoragePackageReady, "rt_ex", "rt_inst", "rt_alone", "rt_up", "c2")
	if snap := snapshotOf(t, f.deleteJobs(t)["rt_old"]); snap.Reason != githubReasonRetention {
		t.Fatalf("shared delete reason = %q", snap.Reason)
	}
}

// autoImported records a done GitHub import of pkgID that the scheduler
// created (snapshot reason auto_download).
func (f uploadFixture) autoImported(t *testing.T, pkgID string) {
	t.Helper()
	now := f.e.now
	if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{
		ID: "sjb_auto_" + pkgID, Kind: routing.StorageJobGitHubImport, State: routing.StorageJobDone, SourceServerID: f.st.ID,
		PackageID: pkgID, PackageSnapshot: `{"gh_repo":"` + ghRepo + `","reason":"auto_download"}`, CreatedAt: now, StartedAt: &now, FinishedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRetentionSharedNeedsAutoImportOrLostDependant pins Ruling R31: an
// orphaned shared package of the repository goes only when the scheduler
// imported it or retention deleted a package that depended on it, also
// after a gateway restart (both are read from the job history).
func TestRetentionSharedNeedsAutoImportOrLostDependant(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c9", 9)
	// rt_auto: scheduler-imported, its last dependant c1 goes by retention.
	// rt_auto2: scheduler-imported, its dependant removed by an operator.
	// rt_op: operator-imported, its dependant removed by an operator.
	f.ghRuntime(t, "rt_auto", "12.2", routing.StorageSourceGitHub, "c1")
	f.ghRuntime(t, "rt_auto2", "12.3", routing.StorageSourceGitHub, "c2")
	f.ghRuntime(t, "rt_op", "12.4", routing.StorageSourceGitHub, "c2")
	f.autoImported(t, "rt_auto")
	f.autoImported(t, "rt_auto2")
	// c2 is the newest but one: excluded so that only the operator deletes it.
	if _, err := f.e.svc.SetStoragePackageExcluded(f.e.ctx, f.owner, f.st.ID, "c2", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "c2"); err != nil {
		t.Fatal(err)
	}
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
	f.finishDelete(t, "c1")
	f.finishDelete(t, "c2")
	// A restart: the run marks are gone, the job history is not.
	f.e.svc.storage.mu.Lock()
	f.e.svc.storage.ghRetention = nil
	f.e.svc.storage.mu.Unlock()
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "rt_auto", "rt_auto2")
	f.wantStates(t, routing.StoragePackageReady, "rt_op", "c9")
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "rt_op")
	if snap := snapshotOf(t, f.deleteJobs(t)["c1"]); !slices.Equal(snap.Dependencies, []string{"rt_auto"}) {
		t.Fatalf("retention delete of c1 records dependencies %v, want [rt_auto]", snap.Dependencies)
	}
}

// TestRetentionDueAfterSourceChange pins that changing a source makes its
// retention due at the next pass (a lower keep_versions applies at once).
func TestRetentionDueAfterSourceChange(t *testing.T) {
	f, src := newRetentionFixture(t, 3)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	now := f.e.now
	f.runChecks(t, now)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2", "c3")
	if _, err := f.e.svc.UpdateGitHubSource(f.e.ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{
		Mode: routing.GitHubModeAuto, KeepVersions: 1, Tracked: []routing.GitHubTrack{trackCUDA, trackVulkan},
	}); err != nil {
		t.Fatal(err)
	}
	f.runChecks(t, now.Add(time.Minute))
	f.wantStates(t, routing.StoragePackageDeleting, "c1", "c2")
	f.wantStates(t, routing.StoragePackageReady, "c3")
}

func TestRetentionJobsCarryReason(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	// An operator's delete carries no reason.
	if _, err := f.e.svc.DeleteStoragePackage(f.e.ctx, f.owner, f.st.ID, "c1"); err != nil {
		t.Fatal(err)
	}
	f.retain(t, src.ID)
	jobs := f.deleteJobs(t)
	if len(jobs) != 2 {
		t.Fatalf("delete jobs = %+v", jobs)
	}
	if j := jobs["c1"]; snapshotOf(t, j).Reason != "" || j.InitiatedBy != f.owner.UserID {
		t.Fatalf("operator delete = %+v", j)
	}
	j := jobs["c2"]
	if snap := snapshotOf(t, j); snap.Reason != githubReasonRetention || snap.ID != "c2" || snap.PreviousState != routing.StoragePackageReady {
		t.Fatalf("retention delete snapshot = %+v", snap)
	}
	if j.InitiatedBy != "" || j.State != routing.StorageJobRunning {
		t.Fatalf("retention delete = %+v", j)
	}
}

// TestRetentionRunsFromSchedulerPass pins when retention runs: in a
// scheduler pass for an auto source whose imports are all finished (not
// while one is queued or running), at once after a restart, again when a
// job of its server finishes, and otherwise once per check interval.
func TestRetentionRunsFromSchedulerPass(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	// An import of the repository is still running: retention waits.
	now := f.e.now
	imp := routing.StorageJob{
		ID: "sjb_imp", Kind: routing.StorageJobGitHubImport, State: routing.StorageJobRunning, SourceServerID: f.st.ID,
		PackageID: "c2", PackageSnapshot: `{"gh_repo":"` + ghRepo + `"}`, CreatedAt: now, StartedAt: &now,
	}
	if err := f.e.routes.CreateStorageJob(f.e.ctx, imp); err != nil {
		t.Fatal(err)
	}
	f.runChecks(t, now)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
	if err := f.e.routes.FinishStorageJob(f.e.ctx, "sjb_imp", routing.StorageJobDone, now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	f.runChecks(t, now.Add(time.Minute))
	f.wantStates(t, routing.StoragePackageDeleting, "c1")

	// Not again before the interval, unless a job of the server finishes.
	f.cuda(t, "c3", 3)
	f.runChecks(t, now.Add(2*time.Minute))
	f.wantStates(t, routing.StoragePackageReady, "c2")
	f.finishDelete(t, "c1")
	f.runChecks(t, now.Add(3*time.Minute))
	f.wantStates(t, routing.StoragePackageDeleting, "c2")

	// A source that is not in mode auto gets none.
	f.cuda(t, "c4", 4)
	if _, err := f.e.svc.UpdateGitHubSource(f.e.ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{Mode: routing.GitHubModeNotify, KeepVersions: 1, Tracked: []routing.GitHubTrack{trackCUDA}}); err != nil {
		t.Fatal(err)
	}
	f.runChecks(t, now.Add(30*time.Hour))
	f.wantStates(t, routing.StoragePackageReady, "c3", "c4")
	if jobs := f.deleteJobs(t); slices.ContainsFunc([]string{"c3", "c4"}, func(id string) bool { _, ok := jobs[id]; return ok }) {
		t.Fatalf("a notify source got a retention: %+v", jobs)
	}
}

// TestRetentionBlockedStateSurvivesCheck pins the precedence on the source:
// a successful check keeps retention_blocked (only retention clears it), a
// failed check replaces it, and leaving mode auto clears it.
func TestRetentionBlockedStateSurvivesCheck(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.e.svc.storage.mu.Lock()
	delete(f.e.svc.storage.installedMarks, f.ai.ID)
	f.e.svc.storage.mu.Unlock()
	f.retain(t, src.ID)
	cur := f.sourceNow(t, src.ID)
	if cur.State != githubSourceRetentionBlocked {
		t.Fatalf("state = %q", cur.State)
	}
	f.e.svc.recordGitHubCheck(f.e.ctx, cur, ghCheckOutcome{})
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRetentionBlocked || st.Error != storageReasonRetentionBlocked {
		t.Fatalf("a successful check cleared retention_blocked: %q/%q", st.State, st.Error)
	}
	f.e.svc.recordGitHubCheck(f.e.ctx, cur, ghCheckOutcome{failed: true, state: githubSourceRateLimited, code: storageReasonGitHubRateLimited})
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRateLimited {
		t.Fatalf("a failed check left %q", st.State)
	}
	f.retain(t, src.ID)
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRateLimited {
		t.Fatalf("retention replaced a failed check: %q", st.State)
	}
	cur = f.sourceNow(t, src.ID)
	cur.State, cur.Error = githubSourceRetentionBlocked, storageReasonRetentionBlocked
	if err := f.e.routes.UpdateGitHubSource(f.e.ctx, cur); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.svc.UpdateGitHubSource(f.e.ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{Mode: routing.GitHubModeNotify, KeepVersions: 1, Tracked: []routing.GitHubTrack{trackCUDA}}); err != nil {
		t.Fatal(err)
	}
	if st := f.sourceNow(t, src.ID); st.State != "" || st.Error != "" {
		t.Fatalf("leaving auto kept %q/%q", st.State, st.Error)
	}
}

// installedJobs records the inventory of serverID, reported at at: pairs of
// install (copy) job id and package id.
func (f uploadFixture) installedJobs(t *testing.T, serverID string, at time.Time, pairs ...string) {
	t.Helper()
	var rows []routing.InstalledPackage
	for i := 0; i+1 < len(pairs); i += 2 {
		rows = append(rows, routing.InstalledPackage{
			ServerID: serverID, InstallJobID: pairs[i], PackageID: pairs[i+1], Kind: routing.StorageKindBinary,
			Name: "llama", Version: "v" + pairs[i+1], Digest: hexOf("d"), Path: "/opt/llama/" + pairs[i+1], InstalledAt: at,
		})
	}
	if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, serverID, rows); err != nil {
		t.Fatal(err)
	}
	f.e.svc.NoteInstalledPackagesReported(serverID, at)
}

// runningCopy creates a running copy job of pkgID onto f.ai.
func (f uploadFixture) runningCopy(t *testing.T, id, pkgID string) {
	t.Helper()
	now := f.e.now
	if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: f.st.ID,
		TargetServerID: f.ai.ID, PackageID: pkgID, PackageSnapshot: `{}`, CreatedAt: now, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
}

// reportCopy reports the copy job id finished in phase (done, failed).
func (f uploadFixture) reportCopy(t *testing.T, id, phase string) {
	t.Helper()
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: id, Phase: phase, ErrorCode: "copy.io_failed"}}}); err != nil {
		t.Fatal(err)
	}
}

// TestRetentionWaitsForInventoryAfterCopy pins that a copy reported done
// before the target's inventory shows it makes retention wait for an
// inventory that does: one that holds the copy's install job, or one
// stored clearly after the copy without it (installed and removed again).
func TestRetentionWaitsForInventoryAfterCopy(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.runningCopy(t, "sjb_copy", "c1")
	later := f.e.now.Add(time.Second)
	f.e.svc.clock = func() time.Time { return later }
	f.reportCopy(t, "sjb_copy", transferPhaseDone)
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRetentionBlocked {
		t.Fatalf("source after a copy = %q", st.State)
	}
	// An inventory within the grace that does not hold the copy (sampled
	// before the install) still blocks.
	f.installedJobs(t, f.ai.ID, later.Add(time.Second))
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
	// The inventory that holds the copy: c1 is installed and stays, c2 goes.
	f.installedJobs(t, f.ai.ID, later.Add(2*time.Second), "sjb_copy", "c1")
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
	f.wantStates(t, routing.StoragePackageDeleting, "c2")
	if st := f.sourceNow(t, src.ID); st.State != "" {
		t.Fatalf("source after the inventory = %q", st.State)
	}
}

// TestRetentionCopyGoneAfterGrace pins that a done copy whose package an
// inventory stored after the grace does not hold (removed again) no longer
// blocks.
func TestRetentionCopyGoneAfterGrace(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.runningCopy(t, "sjb_copy", "c1")
	f.reportCopy(t, "sjb_copy", transferPhaseDone)
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1")
	f.installedJobs(t, f.ai.ID, f.e.now.Add(installedCopyReportGrace+time.Second))
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
}

// TestRetentionCopyInventoryBeforeDone pins the other order: the target's
// inventory already holds the copy when its done report arrives, so
// retention does not wait.
func TestRetentionCopyInventoryBeforeDone(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.runningCopy(t, "sjb_copy", "c1")
	f.installedJobs(t, f.ai.ID, f.e.now, "sjb_copy", "c1")
	f.e.svc.clock = func() time.Time { return f.e.now.Add(time.Second) }
	f.reportCopy(t, "sjb_copy", transferPhaseDone)
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
	f.wantStates(t, routing.StoragePackageDeleting, "c2")
	if st := f.sourceNow(t, src.ID); st.State != "" {
		t.Fatalf("source = %q, want no retention_blocked", st.State)
	}
}

// TestRetentionFailedCopyDoesNotBlock pins that a failed copy (the agent
// undid its install) does not make retention wait for an inventory.
func TestRetentionFailedCopyDoesNotBlock(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.runningCopy(t, "sjb_copy", "c1")
	f.e.svc.clock = func() time.Time { return f.e.now.Add(time.Second) }
	f.reportCopy(t, "sjb_copy", transferPhaseFailed)
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1", "c2")
	if st := f.sourceNow(t, src.ID); st.State != "" {
		t.Fatalf("source after a failed copy = %q", st.State)
	}
}

// retentionHookStore runs a hook once before the next read of a kind, to
// force an interleaving of a retention run with an ingest or an operator.
type retentionHookStore struct {
	routing.Store
	beforeInstalled func(serverID string) bool // true: the hook ran, drop it
	beforeActive    func()
	beforePackages  func()
}

func (h *retentionHookStore) InstalledPackages(ctx context.Context, serverID string) ([]routing.InstalledPackage, error) {
	rows, err := h.Store.InstalledPackages(ctx, serverID)
	if hook := h.beforeInstalled; hook != nil && hook(serverID) {
		h.beforeInstalled = nil
	}
	return rows, err
}

func (h *retentionHookStore) ActiveStorageJobs(ctx context.Context) ([]routing.StorageJob, error) {
	if hook := h.beforeActive; hook != nil {
		h.beforeActive = nil
		hook()
	}
	return h.Store.ActiveStorageJobs(ctx)
}

func (h *retentionHookStore) StoragePackagesByServer(ctx context.Context, serverID string) ([]routing.StoragePackage, error) {
	if hook := h.beforePackages; hook != nil {
		h.beforePackages = nil
		hook()
	}
	return h.Store.StoragePackagesByServer(ctx, serverID)
}

func (f uploadFixture) hookRetention() *retentionHookStore {
	h := &retentionHookStore{Store: f.e.svc.routes}
	f.e.svc.routes = h
	return h
}

// TestRetentionInventoryNotedDuringRowsRead pins the read order: an
// inventory stored and noted after the run read the target's rows (which
// do not hold a copy yet) must not settle that copy by time, or the copied
// package, missing from the rows, would be deleted while installed.
func TestRetentionInventoryNotedDuringRowsRead(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.runningCopy(t, "sjb_copy", "c1")
	done := f.e.now.Add(time.Second)
	f.e.svc.clock = func() time.Time { return done }
	f.reportCopy(t, "sjb_copy", transferPhaseDone)
	h := f.hookRetention()
	// The run has read the old rows (no c1); the new inventory holding the
	// copy is stored and noted, well after the copy's grace, before the run
	// judges the copies.
	h.beforeInstalled = func(serverID string) bool {
		if serverID != f.ai.ID {
			return false
		}
		f.installedJobs(t, f.ai.ID, done.Add(installedCopyReportGrace+time.Second), "sjb_copy", "c1")
		return true
	}
	f.retain(t, src.ID)
	if _, ok := f.deleteJobs(t)["c1"]; ok {
		t.Fatal("retention deleted the package a copy installed while the run read the older inventory")
	}
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRetentionBlocked {
		t.Fatalf("source = %q, want retention_blocked while the copy is unsettled", st.State)
	}
	// The next run reads the inventory that holds the copy.
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
	f.wantStates(t, routing.StoragePackageDeleting, "c2")
}

// TestRetentionCopyDoneDuringRunStopsDeletes pins that a copy created and
// reported done after the run read the inventories (so neither busy nor in
// them) stops the run's deletes, and the next pass runs it again.
func TestRetentionCopyDoneDuringRunStopsDeletes(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	h := f.hookRetention()
	h.beforePackages = func() {
		f.runningCopy(t, "sjb_late", "c1")
		f.reportCopy(t, "sjb_late", transferPhaseDone)
	}
	again, err := f.e.svc.retainGitHubSource(f.e.ctx, f.sourceNow(t, src.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !again {
		t.Fatal("a run whose deletes a copy stopped did not ask to run again")
	}
	if jobs := f.deleteJobs(t); len(jobs) != 0 {
		t.Fatalf("retention deleted %v after a copy finished during the run", slices.Collect(maps.Keys(jobs)))
	}
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
}

// TestRetentionSourceChangedDuringRun pins that a change of the source while
// its retention runs keeps it due: the run, working from the old row, does
// not write its mark over the change's forget.
func TestRetentionSourceChangedDuringRun(t *testing.T) {
	f, src := newRetentionFixture(t, 3)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	h := f.hookRetention()
	h.beforeActive = func() {
		if _, err := f.e.svc.UpdateGitHubSource(f.e.ctx, f.owner, f.st.ID, src.ID, GitHubSourceRequest{
			Mode: routing.GitHubModeAuto, KeepVersions: 1, Tracked: []routing.GitHubTrack{trackCUDA, trackVulkan},
		}); err != nil {
			t.Error(err)
		}
	}
	now := f.e.now
	if err := f.e.svc.retainGitHubSources(f.e.ctx, f.st.ID, []routing.GitHubSource{src}, f.e.svc.githubRetentionGens(), now); err != nil {
		t.Fatal(err)
	}
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
	if !f.e.svc.githubRetentionDue(f.sourceNow(t, src.ID), false, now) {
		t.Fatal("the run overwrote the forget of a source changed while it ran")
	}
	if err := f.e.svc.retainGitHubSources(f.e.ctx, f.st.ID, []routing.GitHubSource{f.sourceNow(t, src.ID)}, f.e.svc.githubRetentionGens(), now); err != nil {
		t.Fatal(err)
	}
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
	if f.e.svc.githubRetentionDue(f.sourceNow(t, src.ID), false, now) {
		t.Fatal("an unchanged source is still due right after its run")
	}
}

// pendingCopies is how many copies onto serverID wait to be settled.
func (f uploadFixture) pendingCopies(serverID string) int {
	f.e.svc.storage.mu.Lock()
	defer f.e.svc.storage.mu.Unlock()
	return len(f.e.svc.storage.installedMarks[serverID].copies)
}

// copyNote is the installed-mark note of copy job jobID onto serverID, read
// under the storage lock.
func (f uploadFixture) copyNote(serverID, jobID string) (installedCopy, bool) {
	f.e.svc.storage.mu.Lock()
	defer f.e.svc.storage.mu.Unlock()
	c, ok := f.e.svc.storage.installedMarks[serverID].copies[jobID]
	return c, ok
}

// TestInstalledCopiesPrunedWithoutRetention pins that done copies do not
// pile up when no retention run settles them: a noted inventory drops those
// it settles by time, and a copy older than twice the inventory age limit
// is dropped when the next copy is noted.
func TestInstalledCopiesPrunedWithoutRetention(t *testing.T) {
	f, _ := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.runningCopy(t, "sjb_a", "c1")
	f.reportCopy(t, "sjb_a", transferPhaseDone)
	// Within the grace the copy stays.
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, f.e.now.Add(time.Second))
	if n := f.pendingCopies(f.ai.ID); n != 1 {
		t.Fatalf("copies within the grace = %d, want 1", n)
	}
	f.e.svc.NoteInstalledPackagesReported(f.ai.ID, f.e.now.Add(installedCopyReportGrace+time.Second))
	if n := f.pendingCopies(f.ai.ID); n != 0 {
		t.Fatalf("copies after an inventory past the grace = %d, want 0", n)
	}
	// No inventory any more: an aged copy goes when the next is noted.
	f.runningCopy(t, "sjb_b", "c2")
	f.reportCopy(t, "sjb_b", transferPhaseDone)
	f.e.svc.clock = func() time.Time { return f.e.now.Add(2*installedInventoryMaxAge + time.Second) }
	f.runningCopy(t, "sjb_c", "c1")
	f.reportCopy(t, "sjb_c", transferPhaseDone)
	if n := f.pendingCopies(f.ai.ID); n != 1 {
		t.Fatalf("copies after an aged one = %d, want 1 (the new one)", n)
	}
}

// TestRetentionCopyOfInstalledPackageSettles pins that an explicit copy of
// a package already installed (the agent adopts the earlier record, so no
// inventory row carries the new job id) is settled by the row holding its
// package and does not block retention.
func TestRetentionCopyOfInstalledPackageSettles(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.installedJobs(t, f.ai.ID, f.e.now, "sjb_first", "c1")
	f.runningCopy(t, "sjb_again", "c1")
	done := f.e.now.Add(time.Second)
	f.e.svc.clock = func() time.Time { return done }
	f.reportCopy(t, "sjb_again", transferPhaseDone)
	f.installedJobs(t, f.ai.ID, done.Add(time.Second), "sjb_first", "c1")
	f.retain(t, src.ID)
	if st := f.sourceNow(t, src.ID); st.State != "" {
		t.Fatalf("source = %q, want no retention_blocked", st.State)
	}
	f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
	f.wantStates(t, routing.StoragePackageDeleting, "c2")
}

// TestRetentionStaleRowDoesNotSettleCopy pins that a row of the copied
// package stored before the copy's done report does not settle it: the
// package may have been removed since, and the removal inventory, sampled
// before the new copy installed it, may still arrive within the grace.
func TestRetentionStaleRowDoesNotSettleCopy(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	// The stored inventory still shows c1 from an earlier copy.
	f.installedJobs(t, f.ai.ID, f.e.now, "sjb_first", "c1")
	f.runningCopy(t, "sjb_again", "c1")
	done := f.e.now.Add(time.Second)
	f.e.svc.clock = func() time.Time { return done }
	f.reportCopy(t, "sjb_again", transferPhaseDone)
	f.retain(t, src.ID)
	if st := f.sourceNow(t, src.ID); st.State != githubSourceRetentionBlocked {
		t.Fatalf("source = %q: a row stored before the done report settled the copy", st.State)
	}
	// The removal of the earlier c1, sampled before the new copy installed
	// it, arrives within the grace.
	f.installedJobs(t, f.ai.ID, done.Add(time.Second))
	f.retain(t, src.ID)
	if _, ok := f.deleteJobs(t)["c1"]; ok {
		t.Fatal("retention deleted the package the new copy installed")
	}
	f.wantStates(t, routing.StoragePackageReady, "c1", "c2")
}

// TestSettledCopiesMatchesPackageOnSameTarget pins that the package rule
// holds only for a row of the copy's install target stored after it.
func TestSettledCopiesMatchesPackageOnSameTarget(t *testing.T) {
	done := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	mark := func(reported time.Time, target string) installedMark {
		return installedMark{reportedAt: reported, copies: map[string]installedCopy{
			"sjb_again": {doneAt: done, packageID: "c1", target: routing.StorageJobInstallTarget(target)},
		}}
	}
	row := func(target string) []routing.InstalledPackage {
		return []routing.InstalledPackage{{InstallJobID: "sjb_first", PackageID: "c1", Target: target}}
	}
	for _, tc := range []struct {
		name                  string
		reported              time.Time
		copyTarget, rowTarget string
		wantSettled           bool
	}{
		{"same target after the copy", done.Add(time.Second), "", routing.StorageInstallTargetNative, true},
		{"same WSL target after the copy", done.Add(time.Second), "wsl:Ubuntu", "wsl:Ubuntu", true},
		{"native row for a WSL copy", done.Add(time.Second), "wsl:Ubuntu", "", false},
		{"WSL row for a native copy", done.Add(time.Second), "", "wsl:Ubuntu", false},
		{"row stored with the copy", done, "", "", false},
	} {
		settled, pending, _ := settledCopies(mark(tc.reported, tc.copyTarget), row(tc.rowTarget))
		if got := len(settled) == 1; got != tc.wantSettled || pending == tc.wantSettled {
			t.Errorf("%s: settled %v pending %v, want settled %v", tc.name, settled, pending, tc.wantSettled)
		}
	}
}

// TestRetentionSourceChangedDuringOtherSourceRun pins that a change of a
// source while another source of the same server is retained keeps the
// changed source due: its run in the same pass works from the row read
// before the change.
func TestRetentionSourceChangedDuringOtherSourceRun(t *testing.T) {
	f, _ := newRetentionFixture(t, 3)
	if _, err := f.e.svc.CreateGitHubSource(f.e.ctx, f.owner, f.st.ID, GitHubSourceRequest{
		Repo: "other/llama.cpp", Mode: routing.GitHubModeAuto, KeepVersions: 3, Tracked: []routing.GitHubTrack{trackCUDA},
	}); err != nil {
		t.Fatal(err)
	}
	sources, err := f.e.routes.GitHubSources(f.e.ctx, f.st.ID)
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources = %v, %v", sources, err)
	}
	// The hook fires in the first source's run and changes the second.
	changed := sources[1]
	h := f.hookRetention()
	h.beforeActive = func() {
		if _, err := f.e.svc.UpdateGitHubSource(f.e.ctx, f.owner, f.st.ID, changed.ID, GitHubSourceRequest{
			Mode: routing.GitHubModeAuto, KeepVersions: 1, Tracked: []routing.GitHubTrack{trackCUDA},
		}); err != nil {
			t.Error(err)
		}
	}
	now := f.e.now
	f.runChecks(t, now)
	if !f.e.svc.githubRetentionDue(f.sourceNow(t, changed.ID), false, now) {
		t.Fatal("a source changed during another source's run was marked from its old row")
	}
	if f.e.svc.githubRetentionDue(f.sourceNow(t, sources[0].ID), false, now) {
		t.Fatal("the unchanged source is still due right after its run")
	}
}

// TestRetentionKeepsPackageOfCancelledCopy pins that a running copy the
// gateway cancels (an operator) or fails (the sweeper), which its agent may
// still finish, keeps its package as installed until an inventory stored
// after the grace settles it; an agent-reported failure does not
// (TestRetentionFailedCopyDoesNotBlock).
func TestRetentionKeepsPackageOfCancelledCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		giveUp func(f uploadFixture, t *testing.T) time.Time
	}{
		{"operator cancel", func(f uploadFixture, t *testing.T) time.Time {
			if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, "sjb_copy"); err != nil {
				t.Fatal(err)
			}
			return f.e.now
		}},
		{"sweeper", func(f uploadFixture, t *testing.T) time.Time {
			at := f.e.now.Add(StorageJobSilentTimeout + time.Minute)
			f.e.svc.clock = func() time.Time { return at }
			f.e.svc.SweepStorageJobs(f.e.ctx, at, nil)
			return at
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, src := newRetentionFixture(t, 1)
			f.cuda(t, "c1", 1)
			f.cuda(t, "c2", 2)
			f.cuda(t, "c3", 3)
			f.runningCopy(t, "sjb_copy", "c1")
			at := tc.giveUp(f, t)
			if j, err := f.e.routes.StorageJob(f.e.ctx, "sjb_copy"); err != nil || !routing.IsTerminalStorageJobState(j.State) {
				t.Fatalf("copy after giving up = %+v, %v", j, err)
			}
			f.installedJobs(t, f.ai.ID, at)
			f.retain(t, src.ID)
			if _, ok := f.deleteJobs(t)["c1"]; ok {
				t.Fatal("retention deleted the package of a copy its agent may still finish")
			}
			f.wantStates(t, routing.StoragePackageReady, "c1", "c3")
			f.wantStates(t, routing.StoragePackageDeleting, "c2")
			if st := f.sourceNow(t, src.ID); st.State != "" {
				t.Fatalf("source = %q: an unsure copy blocked the whole target", st.State)
			}
			// An inventory stored after the grace without c1: the agent never
			// finished it.
			f.installedJobs(t, f.ai.ID, at.Add(installedCopyReportGrace+time.Second))
			f.retain(t, src.ID)
			f.wantStates(t, routing.StoragePackageDeleting, "c1")
		})
	}
}

// TestInstalledMarksPrunedWithServer pins that the installed mark of an AI
// server that no longer exists is dropped by the scheduler pass.
func TestInstalledMarksPrunedWithServer(t *testing.T) {
	f, _ := newRetentionFixture(t, 1)
	f.e.svc.NoteInstalledPackagesReported("srv_gone", f.e.now)
	f.runChecks(t, f.e.now)
	f.e.svc.storage.mu.Lock()
	_, gone := f.e.svc.storage.installedMarks["srv_gone"]
	_, kept := f.e.svc.storage.installedMarks[f.ai.ID]
	f.e.svc.storage.mu.Unlock()
	if gone || !kept {
		t.Fatalf("marks after a pass: removed server kept %v, live server kept %v", gone, kept)
	}
}

// TestRetentionGivenUpCopyStillReportedKeepsPackage: a copy the gateway gave
// up on that its target still reports as running keeps its package as
// installed for an installedCopyReportGrace after each such report, so an
// inventory stored after the give-up's grace but before the agent finished
// does not settle it.
func TestRetentionGivenUpCopyStillReportedKeepsPackage(t *testing.T) {
	f, src := newRetentionFixture(t, 1)
	f.cuda(t, "c1", 1)
	f.cuda(t, "c2", 2)
	f.cuda(t, "c3", 3)
	f.runningCopy(t, "sjb_copy", "c1")
	if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, "sjb_copy"); err != nil {
		t.Fatal(err)
	}
	at := f.e.now.Add(time.Minute)
	f.e.svc.clock = func() time.Time { return at }
	if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: "sjb_copy", Phase: "transferring"}}}); err != nil {
		t.Fatal(err)
	}
	f.installedJobs(t, f.ai.ID, at.Add(time.Second))
	f.retain(t, src.ID)
	if _, ok := f.deleteJobs(t)["c1"]; ok {
		t.Fatal("retention deleted the package of a given-up copy its agent still runs")
	}
	f.installedJobs(t, f.ai.ID, at.Add(installedCopyReportGrace+time.Second))
	f.retain(t, src.ID)
	f.wantStates(t, routing.StoragePackageDeleting, "c1")
}

// TestRetentionGivenUpCopyLateFailureDropsNote: a copy the gateway gave up
// on whose target reports it failed or cancelled afterwards installed
// nothing (the agent undid it), so its unsure note goes at once and the
// package is no longer kept as installed, without waiting for an inventory
// stored after the grace. A done note is never touched by such a report.
func TestRetentionGivenUpCopyLateFailureDropsNote(t *testing.T) {
	for _, phase := range []string{transferPhaseFailed, transferPhaseCancelled} {
		t.Run(phase, func(t *testing.T) {
			f, src := newRetentionFixture(t, 1)
			f.cuda(t, "c1", 1)
			f.cuda(t, "c2", 2)
			f.cuda(t, "c3", 3)
			f.runningCopy(t, "sjb_copy", "c1")
			if err := f.e.svc.CancelStorageJob(f.e.ctx, f.owner, "sjb_copy"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.svc.RecordTransferReport(f.e.ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: "sjb_copy", Phase: phase, ErrorCode: "copy.io_failed"}}}); err != nil {
				t.Fatal(err)
			}
			if _, ok := f.copyNote(f.ai.ID, "sjb_copy"); ok {
				t.Fatalf("a late %s kept the unsure note", phase)
			}
			// An inventory stored at the give-up time could not settle the
			// note by itself (installedCopyReportGrace).
			f.installedJobs(t, f.ai.ID, f.e.now)
			f.retain(t, src.ID)
			f.wantStates(t, routing.StoragePackageDeleting, "c1", "c2")
		})
	}
	t.Run("done note", func(t *testing.T) {
		f, _ := newRetentionFixture(t, 1)
		job := routing.StorageJob{ID: "sjb_copy", Kind: routing.StorageJobCopy, State: routing.StorageJobCancelled, TargetServerID: f.ai.ID, PackageID: "c1"}
		f.e.svc.noteInstalledCopy(job, false)
		f.e.svc.noteLateCopyReport(job, transferPhaseFailed)
		if c, ok := f.copyNote(f.ai.ID, "sjb_copy"); !ok || c.unsure {
			t.Fatalf("note after a late failure = %+v (kept %v), want the done note", c, ok)
		}
	})
}

// TestCancelAfterDoneKeepsDoneNote: an operator's cancel that races the
// target's done report never turns the done note into an unsure one.
func TestCancelAfterDoneKeepsDoneNote(t *testing.T) {
	f, _ := newRetentionFixture(t, 1)
	job := routing.StorageJob{ID: "sjb_copy", Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, TargetServerID: f.ai.ID, PackageID: "c1"}
	f.e.svc.noteInstalledCopy(job, false)
	f.e.svc.noteCopyGivenUp(job)
	if c, _ := f.copyNote(f.ai.ID, "sjb_copy"); c.unsure {
		t.Fatalf("note after a cancel racing done = %+v, want the done note", c)
	}
}

// TestInstalledMarksUseMonotonicClock: without an injected clock the
// retention marks carry a monotonic reading, so a wall-clock step on the
// gateway host never reorders an inventory against a copy note; an injected
// clock is used as is.
func TestInstalledMarksUseMonotonicClock(t *testing.T) {
	svc := NewService(ServiceDeps{Routes: routing.NewMemoryStore()})
	job := routing.StorageJob{ID: "sjb_copy", Kind: routing.StorageJobCopy, TargetServerID: "srv_ai", PackageID: "c1"}
	svc.noteInstalledCopy(job, false)
	if c := svc.storage.installedMarks["srv_ai"].copies["sjb_copy"]; !strings.Contains(c.doneAt.String(), " m=") {
		t.Fatalf("copy note time %v has no monotonic reading", c.doneAt)
	}
	fixed := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	svc = NewService(ServiceDeps{Routes: routing.NewMemoryStore(), Clock: func() time.Time { return fixed }})
	svc.noteInstalledCopy(job, false)
	if c := svc.storage.installedMarks["srv_ai"].copies["sjb_copy"]; !c.doneAt.Equal(fixed) {
		t.Fatalf("copy note time %v, want the injected %v", c.doneAt, fixed)
	}
}

// TestRetentionMissingFillsNoKeepSlot: a missing package never fills a keep
// slot (its track would be left without a usable package), and is surplus
// only once it is older than the oldest ready package kept.
func TestRetentionMissingFillsNoKeepSlot(t *testing.T) {
	src := routing.GitHubSource{Repo: ghRepo, KeepVersions: 1}
	pkg := func(id, state string, h int) routing.StoragePackage {
		pub := ghDay(h)
		return routing.StoragePackage{
			ID: id, Kind: routing.StorageKindBinary, Name: "llama", Version: "b" + id, Variant: trackCUDA.Variant, Platform: trackCUDA.Platform,
			Source: routing.StorageSourceGitHub, GHRepo: ghRepo, GHTag: "b" + id, GHPublishedAt: &pub, State: state,
		}
	}
	for _, tc := range []struct {
		name string
		pkgs []routing.StoragePackage
		want []string
	}{
		{"newest missing keeps the older ready", []routing.StoragePackage{
			pkg("m3", routing.StoragePackageMissing, 3), pkg("r2", routing.StoragePackageReady, 2), pkg("r1", routing.StoragePackageReady, 1),
		}, []string{"r1"}},
		{"missing older than the kept ready goes", []routing.StoragePackage{
			pkg("r3", routing.StoragePackageReady, 3), pkg("m2", routing.StoragePackageMissing, 2), pkg("r1", routing.StoragePackageReady, 1),
		}, []string{"m2", "r1"}},
		{"no ready package: nothing goes", []routing.StoragePackage{
			pkg("m2", routing.StoragePackageMissing, 2), pkg("m1", routing.StoragePackageMissing, 1),
		}, nil},
	} {
		got := slices.Sorted(maps.Keys(githubTrackSurplus(src, tc.pkgs)))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: surplus = %v, want %v", tc.name, got, tc.want)
		}
	}
}
