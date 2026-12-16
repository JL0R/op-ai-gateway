// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestCatalogDigestMatchesAgentVector pins catalogPackageDigest against the
// vector of the agent's pkgfmt.PackageDigest test (server-agent/internal/pkgfmt
// digest_test.go: bin/a.txt = sha256("alpha"), lib/b.so = sha256("beta")).
func TestCatalogDigestMatchesAgentVector(t *testing.T) {
	files := []routing.StoragePackageFile{
		{RelPath: "lib/b.so", SHA256: "f44e64e75f3948e9f73f8dfa94721c4ce8cbb4f265c4790c702b2d41cfbf2753"},
		{RelPath: "bin/a.txt", SHA256: "8ed3f6ad685b959ead7022518e1af76cd816f8e8ec7ccdda1ed4018e8f2223f8"},
	}
	const want = "d196e6830ffe1ee3f345922f282311cd5e61819891f00f6be3cb250fd29feab4"
	if got := catalogPackageDigest(files); got != want {
		t.Fatalf("catalogPackageDigest = %s, want %s", got, want)
	}
	if files[0].RelPath != "lib/b.so" {
		t.Error("catalogPackageDigest reordered its input")
	}
	if catalogPackageDigest(nil) == want {
		t.Error("empty digest equals the vector")
	}
}

// installedFixture is a copy fixture whose target declares
// runtime_installed_binaries.
func newInstalledFixture(t *testing.T) copyFixture {
	t.Helper()
	f := newCopyFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries},
		f.both.ID: {AgentFeatureStorageTarget},
	}
	return f
}

func (f copyFixture) installed(job, name, digest string) routing.InstalledPackage {
	return routing.InstalledPackage{
		ServerID: f.ai.ID, InstallJobID: job, PackageID: "spk_old", Kind: routing.StorageKindModel, Category: "chat",
		Name: name, Digest: digest, Path: "/models/chat/" + name, Files: 1, Bytes: 10, InstalledAt: f.e.now,
	}
}

func (f copyFixture) setInstalled(rows ...routing.InstalledPackage) {
	f.e.t.Helper()
	if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, f.ai.ID, rows); err != nil {
		f.e.t.Fatal(err)
	}
}

func TestCreateCopyJobsAlreadyPresentAndCollision(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	pkg, err := f.e.routes.StoragePackage(ctx, "spk_c")
	if err != nil {
		t.Fatal(err)
	}
	digest := catalogPackageDigest(pkg.Files)
	req := CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}
	reasonOf := func() string {
		t.Helper()
		targets, err := svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range targets {
			if d.ServerID == f.ai.ID {
				return d.Reason
			}
		}
		t.Fatal("target missing")
		return ""
	}
	noJobs := func() {
		t.Helper()
		if jobs, _ := f.e.routes.StorageJobsByServer(ctx, f.ai.ID, false, 50); len(jobs) != 0 {
			t.Fatalf("a refused copy created %d job(s)", len(jobs))
		}
	}

	// Same coordinates, equal digest: already present.
	f.setInstalled(f.installed("sjb_i1", pkg.Name, digest))
	if got := reasonOf(); got != CopyReasonAlreadyPresent {
		t.Fatalf("equal digest reason = %q", got)
	}
	res, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", req)
	if err != nil || len(res) != 1 || res[0].ErrorCode != CopyReasonAlreadyPresent || res[0].Job != nil {
		t.Fatalf("already present = %+v, %v", res, err)
	}
	noJobs()

	// Same coordinates, another digest: collision.
	f.setInstalled(f.installed("sjb_i1", pkg.Name, strings.Repeat("0", 64)))
	if got := reasonOf(); got != CopyReasonCollision {
		t.Fatalf("different digest reason = %q", got)
	}
	res, _ = svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_c", req)
	if len(res) != 1 || res[0].ErrorCode != CopyReasonCollision || res[0].Job != nil {
		t.Fatalf("collision = %+v", res)
	}
	noJobs()

	// An equal digest among several rows of the coordinates wins over a collision.
	f.setInstalled(f.installed("sjb_i1", pkg.Name, strings.Repeat("0", 64)), f.installed("sjb_i2", pkg.Name, digest))
	if got := reasonOf(); got != CopyReasonAlreadyPresent {
		t.Fatalf("mixed rows reason = %q", got)
	}

	// Other coordinates do not match; the copy proceeds.
	other := f.installed("sjb_i3", "someone-else", digest)
	f.setInstalled(other)
	if got := reasonOf(); got != "" {
		t.Fatalf("other name reason = %q", got)
	}
	other.Kind, other.Name = routing.StorageKindBinary, pkg.Name
	f.setInstalled(other)
	if got := reasonOf(); got != "" {
		t.Fatalf("other kind reason = %q", got)
	}
	other.Kind, other.Category = routing.StorageKindModel, "asr"
	f.setInstalled(other)
	if got := reasonOf(); got != "" {
		t.Fatalf("other category reason = %q", got)
	}
	other.Category, other.Version = "chat", "v2"
	f.setInstalled(other)
	if got := reasonOf(); got != "" {
		t.Fatalf("other version reason = %q", got)
	}

	// The check is order-wise before space: a full disk still says present.
	f.setInstalled(f.installed("sjb_i1", pkg.Name, digest))
	f.installDisk(f.ai.ID, f.e.now, 1, storageDirInstallBinaries, storageDirInstallModels)
	if got := reasonOf(); got != CopyReasonAlreadyPresent {
		t.Fatalf("with no space reason = %q, want present before space", got)
	}
	// ... and after the configuration: an unconfigured target says so.
	f.installCaps(f.ai.ID, InstallCaps{MaxConcurrentTransfers: 2})
	if got := reasonOf(); got != CopyReasonTargetNotConfigured {
		t.Fatalf("unconfigured reason = %q", got)
	}
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2})

	// A target that does not declare the feature is never judged here.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget}}
	f.installDisk(f.ai.ID, f.e.now, uint64(100*gib), storageDirInstallBinaries, storageDirInstallModels)
	if got := reasonOf(); got != "" {
		t.Fatalf("undeclared target reason = %q, want none", got)
	}
	// An unknown feature declaration behaves the same.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}}
	if got := reasonOf(); got == CopyReasonAlreadyPresent || got == CopyReasonCollision {
		t.Fatalf("unknown declaration reason = %q", got)
	}
}

func TestInstalledPackagesListedFromInventoryNotJobs(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	job := copyJobOf(t, f, "spk_c", f.ai.ID)

	// A late done: the copy job ended cancelled (the agent finished it anyway); the
	// package is in the agent's inventory and is listed regardless.
	if err := svc.CancelStorageJob(ctx, f.owner, job.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, job.ID); j.State != routing.StorageJobCancelled {
		t.Fatalf("job = %s", j.State)
	}
	f.installCaps(f.ai.ID, InstallCaps{BinariesDir: true, ModelsDir: true, MaxConcurrentTransfers: 2, AllowInstalledBinaries: true})
	f.setInstalled(f.installed(job.ID, "n-spk_c", strings.Repeat("a", 64)))
	dto, err := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !dto.Supported || !dto.AllowInstalledBinaries || len(dto.Packages) != 1 || dto.Packages[0].InstallJobID != job.ID ||
		dto.Packages[0].Path != "/models/chat/n-spk_c" || dto.Packages[0].DeleteJob != nil {
		t.Fatalf("dto = %+v", dto)
	}
	// Empty and unauthorized.
	if _, err := svc.InstalledPackages(ctx, f.stranger, f.ai.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	f.setInstalled()
	dto, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if dto.Packages == nil || len(dto.Packages) != 0 {
		t.Fatalf("empty list must be non-nil: %+v", dto)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.ai.ID: {AgentFeatureStorageTarget}}
	if dto, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID); dto.Supported {
		t.Fatalf("an agent without the feature is not supported: %+v", dto)
	}
}

func TestDeleteInstalledPackageGateAndUnsupported(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)))
	f.changed = nil

	// authorizeServer: a stranger and a storage-only server see nothing.
	if _, err := svc.DeleteInstalledPackage(ctx, f.stranger, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	if _, err := svc.DeleteInstalledPackage(ctx, f.owner, f.st.ID, "sjb_i1"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("storage-only server = %v", err)
	}
	if _, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_nope"); !errors.Is(err, ErrInstalledPackageNotFound) {
		t.Fatalf("unknown package = %v", err)
	}

	dto, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	if dto.Kind != routing.StorageJobInstalledDelete || dto.State != routing.StorageJobRunning || dto.SourceServerID != "" ||
		dto.TargetServerID != f.ai.ID || dto.InitiatedBy != "usr_ai" || dto.PackageID != "" {
		t.Fatalf("job = %+v", dto)
	}
	if len(f.changed) != 1 || f.changed[0] != f.ai.ID {
		t.Fatalf("pushed documents = %v, want only the target", f.changed)
	}
	// A second request returns the running job, creating nothing.
	again, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil || again.ID != dto.ID {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
	if active, _ := f.e.routes.ActiveStorageJobs(ctx); len(active) != 1 {
		t.Fatalf("active jobs = %d", len(active))
	}

	// The target document carries the delete; the list shows the job.
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Deletes) != 1 ||
		doc.Target.Deletes[0] != (AgentInstalledDeleteDTO{JobID: dto.ID, InstallJobID: "sjb_i1"}) {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	if raw, _ := json.Marshal(doc.Target.Deletes); !strings.Contains(string(raw), `"install_job_id":"sjb_i1"`) {
		t.Fatalf("wire shape = %s", raw)
	}
	list, _ := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if len(list.Packages) != 1 || list.Packages[0].DeleteJob == nil || list.Packages[0].DeleteJob.ID != dto.ID {
		t.Fatalf("list = %+v", list)
	}
	// It counts against no cap and is not a copy-list entry (server-scope list is copy-only).
	if sj, _ := svc.ServerStorageJobs(ctx, f.aiCM, f.ai.ID, false, 0); len(sj) != 0 {
		t.Fatalf("server-scope list = %+v, want copies only", sj)
	}

	// Cancel (target manager) removes the entry and pushes the target.
	f.changed = nil
	if err := svc.CancelStorageJob(ctx, f.aiCM, dto.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.changed) == 0 || f.changed[0] != f.ai.ID {
		t.Fatalf("cancel pushed %v", f.changed)
	}
	if doc, _ = svc.AgentTransferDocument(ctx, f.ai.ID); len(doc.Target.Deletes) != 0 {
		t.Fatalf("cancelled delete still in the document: %+v", doc.Target.Deletes)
	}
	if err := svc.CancelStorageJob(ctx, f.stranger, dto.ID); !errors.Is(err, ErrServerNotFound) && !errors.Is(err, routing.ErrStorageJobFinished) {
		t.Fatalf("stranger cancel = %v", err)
	}

	// An agent that does not declare the feature: unsupported.
	f.e.svc.agentFeatures = fakeAgentFeatures{f.ai.ID: {AgentFeatureStorageTarget}}
	if _, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledPackagesUnsupported) {
		t.Fatalf("undeclared = %v", err)
	}
	// ... and one whose feature declaration is unknown.
	f.e.svc.agentFeatures = fakeAgentFeatures{}
	if _, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledPackagesUnsupported) {
		t.Fatalf("unknown declaration = %v", err)
	}
}

func TestDeleteInstalledOutcomeOnlyFromTarget(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)))
	dto, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	done := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: dto.ID, Phase: "done"}}}
	for _, other := range []string{f.st.ID, f.both.ID, ""} {
		if accepted, _ := svc.RecordTransferReport(ctx, other, done); len(accepted) != 0 {
			t.Fatalf("a report from %q was accepted", other)
		}
	}
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("job = %s after foreign reports", j.State)
	}

	// The target's refusal ends the job failed with its code; the list keeps
	// the failed job beside the package, and a new delete is allowed.
	fail := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: dto.ID, Phase: "failed", ErrorCode: InstallErrPackageInUse, ErrorMessage: "in use"}}}
	f.changed = nil
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, fail); err != nil || len(accepted) != 1 {
		t.Fatalf("target report = %+v, %v", accepted, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobFailed || j.ErrorCode != InstallErrPackageInUse {
		t.Fatalf("job = %+v", j)
	}
	if len(f.changed) == 0 || f.changed[0] != f.ai.ID {
		t.Fatalf("finish pushed %v", f.changed)
	}
	list, _ := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if len(list.Packages) != 1 || list.Packages[0].DeleteJob == nil || list.Packages[0].DeleteJob.ErrorCode != InstallErrPackageInUse {
		t.Fatalf("list = %+v", list)
	}
	later := f.e.now.Add(time.Minute) // jobs order by creation time: the retry is the newer
	svc.clock = func() time.Time { return later }
	retry, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil || retry.ID == dto.ID {
		t.Fatalf("retry = %+v, %v", retry, err)
	}
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: retry.ID, Phase: "done"}}}); err != nil || len(accepted) != 1 {
		t.Fatalf("done report = %+v, %v", accepted, err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, retry.ID); j.State != routing.StorageJobDone {
		t.Fatalf("retry = %s", j.State)
	}
	// A done delete shows no job (the package is gone once the agent's sample says so).
	list, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if len(list.Packages) != 1 || list.Packages[0].DeleteJob != nil {
		t.Fatalf("after done = %+v", list)
	}
}

// TestSweeperIgnoresInstalledDeleteWithoutSource pins that a delete_installed
// job has an empty source id, which must not read as a deleted server, and an
// unreadable snapshot or a silent agent still fails it.
func TestSweeperIgnoresInstalledDeleteWithoutSource(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)))
	dto, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("a fresh delete was swept: %+v", j)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(StorageJobSilentTimeout+time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrAgentSilent {
		t.Fatalf("a silent delete = %+v", j)
	}

	// A running job with an unreadable snapshot fails snapshot_invalid.
	started := f.e.now
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_bad", Kind: routing.StorageJobInstalledDelete, State: routing.StorageJobRunning, TargetServerID: f.ai.ID,
		PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, "sjb_bad"); j.ErrorCode != StorageErrSnapshotInvalid {
		t.Fatalf("bad snapshot = %+v", j)
	}
	// Only the target being gone fails it as server_deleted.
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_gone", Kind: routing.StorageJobInstalledDelete, State: routing.StorageJobRunning, TargetServerID: "srv_gone",
		PackageSnapshot: `{"install_job_id":"x"}`, CreatedAt: f.e.now, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, "sjb_gone"); j.ErrorCode != StorageErrServerDeleted {
		t.Fatalf("gone target = %+v", j)
	}
}

// TestDeleteInstalledRequiresStorageTarget pins M3: a delete is delivered in the
// target section (gated on storage_target), so an agent declaring only
// runtime_installed_binaries is not supported.
func TestDeleteInstalledRequiresStorageTarget(t *testing.T) {
	f := newInstalledFixture(t)
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)))
	f.e.svc.agentFeatures = fakeAgentFeatures{f.ai.ID: {AgentFeatureInstalledBinaries}}
	if _, err := f.e.svc.DeleteInstalledPackage(f.e.ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledPackagesUnsupported) {
		t.Fatalf("delete without storage_target = %v", err)
	}
	if dto, _ := f.e.svc.InstalledPackages(f.e.ctx, f.aiCM, f.ai.ID); dto.Supported {
		t.Fatalf("supported without storage_target: %+v", dto)
	}
}

// TestStorageJobsListExcludesInstalledDelete pins M2: the storage-scope list of
// a both-role server does not show the AI-side delete_installed jobs.
func TestStorageJobsListExcludesInstalledDelete(t *testing.T) {
	f := newInstalledFixture(t)
	ctx := f.e.ctx
	started := f.e.now
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_del", Kind: routing.StorageJobInstalledDelete, State: routing.StorageJobRunning, TargetServerID: f.both.ID,
		PackageSnapshot: `{"install_job_id":"x"}`, CreatedAt: f.e.now, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_up", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: f.both.ID,
		PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	jobs, err := f.e.svc.StorageJobs(ctx, f.owner, f.both.ID, false, 0)
	if err != nil || len(jobs) != 1 || jobs[0].ID != "sjb_up" {
		t.Fatalf("storage-scope list = %+v, %v", jobs, err)
	}
}

// TestInstalledStateChanged pins the witness rule: the reported snapshot
// digest differing from the install job's (both non-empty), or a failed
// verification, is a changed state; a legacy row is not.
func TestInstalledStateChanged(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for name, c := range map[string]struct {
		reported, install, state string
		want                     bool
	}{
		"equal digests":             {a, a, routing.InstalledVerificationOK, false},
		"different digests":         {a, b, routing.InstalledVerificationOK, true},
		"verification failed":       {"", a, routing.InstalledVerificationFailed, true},
		"failed with equal digests": {a, a, routing.InstalledVerificationFailed, true},
		"legacy (no digests)":       {"", "", "", false},
		"reported empty, ok":        {"", a, routing.InstalledVerificationOK, false},
		"no install digest":         {a, "", routing.InstalledVerificationOK, false},
		"before the first check":    {"", a, "", false},
	} {
		if got := installedStateChanged(c.reported, c.install, c.state); got != c.want {
			t.Errorf("%s: installedStateChanged = %v, want %v", name, got, c.want)
		}
	}
}

// TestInstalledPackagesWitness pins the DTO: target, the reported snapshot
// digest, the install job's snapshot digest and the verification are shown,
// state_changed follows installedStateChanged, and none of it changes a copy
// verdict or the delete.
func TestInstalledPackagesWitness(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	installDigest, otherDigest := strings.Repeat("c", 64), strings.Repeat("d", 64)
	install := routing.StorageJob{
		ID: "sjb_inst", Kind: routing.StorageJobCopy, State: routing.StorageJobRunning, SourceServerID: f.st.ID,
		TargetServerID: f.ai.ID, PackageSnapshot: "{}", CreatedAt: f.e.now,
	}
	if err := f.e.routes.CreateStorageJob(ctx, install); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.FinishStorageCopyJob(ctx, install.ID, routing.StorageJobOutcome{State: routing.StorageJobDone, At: f.e.now, SnapshotDigest: installDigest}); err != nil {
		t.Fatal(err)
	}
	pkg, _ := f.e.routes.StoragePackage(ctx, "spk_c")
	at := f.e.now.Add(-time.Hour)
	row := f.installed(install.ID, pkg.Name, catalogPackageDigest(pkg.Files))
	row.Target, row.SnapshotDigest = routing.StorageInstallTargetNative, otherDigest
	row.VerificationState, row.VerifiedAt = routing.InstalledVerificationOK, &at
	legacy := f.installed("sjb_legacy", "other", strings.Repeat("a", 64))
	f.setInstalled(row, legacy)

	dto, err := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if err != nil || len(dto.Packages) != 2 {
		t.Fatalf("dto = %+v, %v", dto, err)
	}
	byID := map[string]InstalledPackageDTO{}
	for _, p := range dto.Packages {
		byID[p.InstallJobID] = p
	}
	got := byID[install.ID]
	if got.Target != "native" || got.SnapshotDigest != otherDigest || got.InstallSnapshotDigest != installDigest || !got.StateChanged ||
		got.Verification == nil || got.Verification.State != "ok" || got.Verification.Class != "" || !got.Verification.At.Equal(at) {
		t.Fatalf("witness row = %+v (verification %+v)", got, got.Verification)
	}
	if l := byID["sjb_legacy"]; l.Target != "native" || l.SnapshotDigest != "" || l.InstallSnapshotDigest != "" || l.StateChanged || l.Verification != nil {
		t.Fatalf("legacy row = %+v", l)
	}
	raw, _ := json.Marshal(byID["sjb_legacy"])
	for _, k := range []string{`"target":"native"`, `"snapshot_digest":""`, `"install_snapshot_digest":""`, `"state_changed":false`} {
		if !strings.Contains(string(raw), k) {
			t.Fatalf("legacy wire shape lacks %s: %s", k, raw)
		}
	}
	if strings.Contains(string(raw), `"verification"`) {
		t.Fatalf("legacy row carries a verification: %s", raw)
	}

	// The witness never changes a verdict: a changed or failed package with
	// the catalog digest is still already present, and it can be deleted.
	row.VerificationState, row.VerificationClass = routing.InstalledVerificationFailed, "file changed"
	f.setInstalled(row, legacy)
	dto, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	for _, p := range dto.Packages {
		if p.InstallJobID == install.ID && (!p.StateChanged || p.Verification == nil || p.Verification.Class != "file changed") {
			t.Fatalf("failed verification = %+v", p)
		}
	}
	targets, err := svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_c")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range targets {
		if d.ServerID == f.ai.ID && d.Reason != CopyReasonAlreadyPresent {
			t.Fatalf("verdict with a failed witness = %+v", d)
		}
	}
	if _, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, install.ID); err != nil {
		t.Fatalf("delete with a failed witness: %v", err)
	}
}

// TestDeleteInstalledWSLPackage pins that a package installed in a WSL distro
// is deleted by its install job id like a native one: the agent's ledger keys
// both by the copy job, and its delete takes the WSL path from the record.
func TestDeleteInstalledWSLPackage(t *testing.T) {
	f := newInstalledFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	native := f.installed("sjb_n", "n-spk_c", strings.Repeat("a", 64))
	wsl := native
	wsl.InstallJobID, wsl.Target, wsl.Path = "sjb_w", "wsl:Ubuntu-24.04", "/opt/op/models/chat/n-spk_c"
	f.setInstalled(native, wsl)
	dto, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_w")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Deletes) != 1 ||
		doc.Target.Deletes[0] != (AgentInstalledDeleteDTO{JobID: dto.ID, InstallJobID: "sjb_w"}) {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	list, _ := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	for _, p := range list.Packages {
		if (p.InstallJobID == "sjb_w") != (p.DeleteJob != nil) {
			t.Fatalf("delete job shown on the wrong row: %+v", list.Packages)
		}
	}
}

func TestInstalledVerdictDistinguishesVariant(t *testing.T) {
	f := newInstalledFixture(t)
	vulkan := routing.StoragePackage{
		ID: "spk_vk", ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: "llama", Version: "b1", Variant: "vulkan",
		ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady,
		CreatedAt: f.e.now, UpdatedAt: f.e.now, Files: []routing.StoragePackageFile{fileOf("llama.zip", 10)},
	}
	cuda := vulkan
	cuda.ID, cuda.Variant = "spk_cu", "cuda-12.4"
	for _, p := range []routing.StoragePackage{vulkan, cuda} {
		if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	f.setInstalled(routing.InstalledPackage{
		ServerID: f.ai.ID, InstallJobID: "sjb_vk", PackageID: vulkan.ID, Kind: vulkan.Kind, Name: "llama", Version: "b1", Variant: "vulkan",
		Digest: catalogPackageDigest(vulkan.Files), Path: "/bin/llama/b1/vulkan", Files: 1, Bytes: 10, InstalledAt: f.e.now,
	})
	got := func(p routing.StoragePackage) (string, error) {
		reason, _, err := f.e.svc.installedCopyVerdict(f.e.ctx, f.target(), routing.StorageInstallTargetNative, p)
		return reason, err
	}
	if r, err := got(cuda); err != nil || r != "" {
		t.Fatalf("other variant = %q, %v; want eligible", r, err)
	}
	if r, err := got(vulkan); err != nil || r != CopyReasonAlreadyPresent {
		t.Fatalf("same variant = %q, %v", r, err)
	}
	changed := vulkan
	changed.Files = []routing.StoragePackageFile{fileOf("other.zip", 11)}
	if r, err := got(changed); err != nil || r != CopyReasonCollision {
		t.Fatalf("same variant, other digest = %q, %v", r, err)
	}
}

// TestInstalledPackagesShowSharedFields: the installed inventory exposes
// shared, as_dependency and the dependencies by key and digest (an empty
// array for a package without any).
func TestInstalledPackagesShowSharedFields(t *testing.T) {
	f := newInstalledFixture(t)
	sh := f.installed("sjb_sh", "cudart", strings.Repeat("a", 64))
	sh.Shared, sh.AsDependency = true, true
	dep := f.installed("sjb_dep", "llama", strings.Repeat("b", 64))
	dep.Dependencies = []routing.InstalledDependency{{Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version, Digest: sh.Digest}}
	f.setInstalled(sh, dep)
	dto, err := f.e.svc.InstalledPackages(f.e.ctx, f.aiCM, f.ai.ID)
	if err != nil || len(dto.Packages) != 2 {
		t.Fatalf("dto = %+v, %v", dto, err)
	}
	by := map[string]InstalledPackageDTO{}
	for _, p := range dto.Packages {
		by[p.InstallJobID] = p
	}
	if p := by["sjb_sh"]; !p.Shared || !p.AsDependency || p.Dependencies == nil || len(p.Dependencies) != 0 {
		t.Fatalf("shared = %+v", p)
	}
	if p := by["sjb_dep"]; p.Shared || p.AsDependency || !reflect.DeepEqual(p.Dependencies, dep.Dependencies) {
		t.Fatalf("dependant = %+v", p)
	}
}

// recordEarlier gives pkg the content history of a package that held
// earlier and then its current files: it is made ready with each in turn
// (SetStoragePackageReady records every content digest).
func (f copyFixture) recordEarlier(t *testing.T, pkg routing.StoragePackage, earlier []routing.StoragePackageFile) {
	t.Helper()
	for _, files := range [][]routing.StoragePackageFile{earlier, pkg.Files} {
		if err := f.e.routes.SetStoragePackageReady(f.e.ctx, pkg.ID, routing.StoragePackageContent{
			Files: files, EntriesJSON: pkg.EntriesJSON, DescriptorJSON: pkg.DescriptorJSON, Platform: pkg.Platform, SizeBytes: pkg.SizeBytes,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestInstalledEarlierContentIsNotCollision: a copy installed from a content
// the same catalog package had earlier (its digest is in the history) is not
// a collision; another package's digest at the same coordinates still is.
func TestInstalledEarlierContentIsNotCollision(t *testing.T) {
	f := newInstalledFixture(t)
	ctx := f.e.ctx
	earlier := []routing.StoragePackageFile{fileOf("old.gguf", 10)}
	now := routing.StoragePackage{
		ID: "spk_hist", ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "hist", Version: "1",
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		Files: []routing.StoragePackageFile{fileOf("new.gguf", 11)},
	}
	if err := f.e.routes.CreateStoragePackage(ctx, now); err != nil {
		t.Fatal(err)
	}
	row := func(job, pkgID string, files []routing.StoragePackageFile) routing.InstalledPackage {
		r := f.installed(job, "hist", catalogPackageDigest(files))
		r.PackageID, r.Version = pkgID, "1"
		return r
	}
	verdict := func() string {
		reason, _, err := f.e.svc.installedCopyVerdict(ctx, f.target(), routing.StorageInstallTargetNative, now)
		if err != nil {
			t.Fatal(err)
		}
		return reason
	}
	f.setInstalled(row("sjb_e", "spk_hist", earlier))
	if r := verdict(); r != CopyReasonCollision {
		t.Fatalf("no history yet: %q, want collision", r)
	}
	f.recordEarlier(t, now, earlier)
	if r := verdict(); r != CopyReasonInstalledEarlier {
		t.Fatalf("in history: %q, want installed_earlier", r)
	}
	// The same digest installed from another catalog package is no earlier content of this one.
	f.setInstalled(row("sjb_e", "spk_foreign", earlier))
	if r := verdict(); r != CopyReasonCollision {
		t.Fatalf("other package: %q, want collision", r)
	}
	// An equal current digest still wins as already present.
	f.setInstalled(row("sjb_e", "spk_hist", earlier), row("sjb_c", "spk_hist", now.Files))
	if r := verdict(); r != CopyReasonAlreadyPresent {
		t.Fatalf("current digest installed: %q, want already_present", r)
	}
}

// TestInstalledEarlierWithForeignCollisionIsCollision: one row from an
// earlier content and another row of a different package at the same
// coordinates: the collision wins, in either row order.
func TestInstalledEarlierWithForeignCollisionIsCollision(t *testing.T) {
	f := newInstalledFixture(t)
	ctx := f.e.ctx
	earlier := []routing.StoragePackageFile{fileOf("old.gguf", 10)}
	foreign := []routing.StoragePackageFile{fileOf("zzz.gguf", 12)}
	cur := routing.StoragePackage{
		ID: "spk_mix", ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "mix", Version: "1",
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		Files: []routing.StoragePackageFile{fileOf("new.gguf", 11)},
	}
	if err := f.e.routes.CreateStoragePackage(ctx, cur); err != nil {
		t.Fatal(err)
	}
	f.recordEarlier(t, cur, earlier)
	row := func(job, pkgID string, files []routing.StoragePackageFile) routing.InstalledPackage {
		r := f.installed(job, "mix", catalogPackageDigest(files))
		r.PackageID, r.Version = pkgID, "1"
		return r
	}
	a, b := row("sjb_a", "spk_mix", earlier), row("sjb_b", "spk_other", foreign)
	for name, rows := range map[string][]routing.InstalledPackage{"earlier first": {a, b}, "collision first": {b, a}} {
		f.setInstalled(rows...)
		reason, _, err := f.e.svc.installedCopyVerdict(ctx, f.target(), routing.StorageInstallTargetNative, cur)
		if err != nil || reason != CopyReasonCollision {
			t.Errorf("%s: %q, %v; want collision", name, reason, err)
		}
	}
}

// TestInstalledPackagesFlagEarlierContent: the installed view flags a record
// whose digest is in its catalog package's history but is not the current
// one, and no other (current digest, unknown package, no package id).
func TestInstalledPackagesFlagEarlierContent(t *testing.T) {
	f := newInstalledFixture(t)
	ctx := f.e.ctx
	earlier := []routing.StoragePackageFile{fileOf("old.gguf", 10)}
	cur := routing.StoragePackage{
		ID: "spk_view", ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "view", Version: "1",
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		Files: []routing.StoragePackageFile{fileOf("new.gguf", 11)},
	}
	if err := f.e.routes.CreateStoragePackage(ctx, cur); err != nil {
		t.Fatal(err)
	}
	f.recordEarlier(t, cur, earlier)
	mk := func(job, pkgID string, files []routing.StoragePackageFile) routing.InstalledPackage {
		r := f.installed(job, "n-"+job, catalogPackageDigest(files))
		r.PackageID = pkgID
		return r
	}
	f.setInstalled(
		mk("sjb_old", "spk_view", earlier), mk("sjb_old2", "spk_view", earlier), mk("sjb_cur", "spk_view", cur.Files),
		mk("sjb_unk", "spk_gone", earlier), mk("sjb_none", "", earlier),
	)
	dto, err := f.e.svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range dto.Packages {
		got[p.InstallJobID] = p.InstalledEarlier
	}
	want := map[string]bool{"sjb_old": true, "sjb_old2": true, "sjb_cur": false, "sjb_unk": false, "sjb_none": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("installed_earlier = %v, want %v", got, want)
	}
}

// TestInstalledOtherPackagesEarlierContentIsCollision: a row installed from
// package B's earlier content, at the coordinates of package A, is a
// collision for A even though the digest is in B's history.
func TestInstalledOtherPackagesEarlierContentIsCollision(t *testing.T) {
	f := newInstalledFixture(t)
	ctx := f.e.ctx
	mk := func(id, platform string, files []routing.StoragePackageFile) routing.StoragePackage {
		return routing.StoragePackage{
			ID: id, ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "twin", Version: "1", Platform: platform,
			Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now, Files: files,
		}
	}
	earlierB := []routing.StoragePackageFile{fileOf("old-b.gguf", 10)}
	a := mk("spk_a", "", []routing.StoragePackageFile{fileOf("a.gguf", 11)})
	b := mk("spk_b", "linux-x86_64", []routing.StoragePackageFile{fileOf("b.gguf", 12)})
	for _, p := range []routing.StoragePackage{a, b} {
		if err := f.e.routes.CreateStoragePackage(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	f.recordEarlier(t, b, earlierB)
	r := f.installed("sjb_b", "twin", catalogPackageDigest(earlierB))
	r.PackageID, r.Version = "spk_b", "1"
	f.setInstalled(r)
	reason, _, err := f.e.svc.installedCopyVerdict(ctx, f.target(), routing.StorageInstallTargetNative, a)
	if err != nil || reason != CopyReasonCollision {
		t.Fatalf("other package's earlier content: %q, %v; want collision", reason, err)
	}
}

// newVerifyFixture is an installed fixture whose target also declares
// installed_verify, with one installed package (sjb_i1).
func newVerifyFixture(t *testing.T) copyFixture {
	t.Helper()
	f := newInstalledFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureInstalledVerify},
	}
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)))
	f.changed = nil
	return f
}

// TestVerifyInstalledPackageCreatesJob pins the on-demand verify: the rights
// of a delete (authorizeServer), a running installed_verify job with the
// server as target and no source, delivered as a target-section verify
// entry; a repeat returns the running job; the list shows it beside the
// package; the outcome is accepted from the target alone, a mismatch stays
// visible with its relative path, and a done verify is shown too.
func TestVerifyInstalledPackageCreatesJob(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx

	if _, err := svc.VerifyInstalledPackage(ctx, f.stranger, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	if _, err := svc.VerifyInstalledPackage(ctx, f.owner, f.st.ID, "sjb_i1"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("storage-only server = %v", err)
	}
	if _, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_nope"); !errors.Is(err, ErrInstalledPackageNotFound) {
		t.Fatalf("unknown package = %v", err)
	}
	dto, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	if dto.Kind != routing.StorageJobInstalledVerify || dto.State != routing.StorageJobRunning || dto.SourceServerID != "" ||
		dto.TargetServerID != f.ai.ID || dto.InitiatedBy != "usr_ai" || dto.PackageID != "" {
		t.Fatalf("job = %+v", dto)
	}
	if len(f.changed) != 1 || f.changed[0] != f.ai.ID {
		t.Fatalf("pushed documents = %v, want only the target", f.changed)
	}
	if again, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); err != nil || again.ID != dto.ID {
		t.Fatalf("repeat = %+v, %v", again, err)
	}

	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Verifies) != 1 || len(doc.Target.Deletes) != 0 ||
		doc.Target.Verifies[0] != (AgentInstalledVerifyDTO{JobID: dto.ID, InstallJobID: "sjb_i1"}) {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	if raw, _ := json.Marshal(doc.Target); !strings.Contains(string(raw), `"verifies":[{"job_id":"`+dto.ID+`","install_job_id":"sjb_i1"}]`) {
		t.Fatalf("wire shape = %s", raw)
	}
	list, _ := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if !list.VerifySupported || len(list.Packages) != 1 || list.Packages[0].VerifyJob == nil || list.Packages[0].VerifyJob.ID != dto.ID ||
		list.Packages[0].DeleteJob != nil {
		t.Fatalf("list = %+v", list)
	}
	if sj, _ := svc.ServerStorageJobs(ctx, f.aiCM, f.ai.ID, false, 0); len(sj) != 0 {
		t.Fatalf("server-scope list = %+v, want copies only", sj)
	}

	// Only the target's report settles it; a mismatch keeps its path.
	fail := AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: dto.ID, Phase: "failed", ErrorCode: InstallErrVerifyMismatch, ErrorMessage: "sub/b.gguf"}}}
	if accepted, _ := svc.RecordTransferReport(ctx, f.st.ID, fail); len(accepted) != 0 {
		t.Fatal("a report from the storage server was accepted")
	}
	f.changed = nil
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, fail); err != nil || len(accepted) != 1 {
		t.Fatalf("target report = %+v, %v", accepted, err)
	}
	if len(f.changed) == 0 || f.changed[0] != f.ai.ID {
		t.Fatalf("finish pushed %v", f.changed)
	}
	if doc, _ = svc.AgentTransferDocument(ctx, f.ai.ID); len(doc.Target.Verifies) != 0 {
		t.Fatalf("finished verify still in the document: %+v", doc.Target.Verifies)
	}
	list, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if v := list.Packages[0].VerifyJob; v == nil || v.State != routing.StorageJobFailed || v.ErrorCode != InstallErrVerifyMismatch || v.ErrorMessage != "sub/b.gguf" {
		t.Fatalf("list after mismatch = %+v", list.Packages[0].VerifyJob)
	}

	// A new verify is allowed and its done result replaces the mismatch.
	later := f.e.now.Add(time.Minute)
	svc.clock = func() time.Time { return later }
	retry, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil || retry.ID == dto.ID {
		t.Fatalf("retry = %+v, %v", retry, err)
	}
	if accepted, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: retry.ID, Phase: "done"}}}); err != nil || len(accepted) != 1 {
		t.Fatalf("done report = %+v, %v", accepted, err)
	}
	list, _ = svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if v := list.Packages[0].VerifyJob; v == nil || v.ID != retry.ID || v.State != routing.StorageJobDone {
		t.Fatalf("list after done = %+v", list.Packages[0].VerifyJob)
	}

	// The target's manager may cancel a running verify.
	third, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelStorageJob(ctx, f.aiCM, third.ID); err != nil {
		t.Fatal(err)
	}
	if doc, _ = svc.AgentTransferDocument(ctx, f.ai.ID); len(doc.Target.Verifies) != 0 {
		t.Fatalf("cancelled verify still in the document: %+v", doc.Target.Verifies)
	}
}

// TestVerifyNeedsFeature pins the gate: an agent that does not declare
// installed_verify (or whose declaration is unknown) is refused
// ErrInstalledVerifyUnsupported and the list says so; one that does not
// support installed packages at all is ErrInstalledPackagesUnsupported.
func TestVerifyNeedsFeature(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.e.svc.agentFeatures = fakeAgentFeatures{f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries}}
	if _, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledVerifyUnsupported) {
		t.Fatalf("without installed_verify = %v", err)
	}
	if list, _ := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID); !list.Supported || list.VerifySupported {
		t.Fatalf("list without installed_verify = %+v", list)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.ai.ID: {AgentFeatureInstalledVerify}}
	if _, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledPackagesUnsupported) {
		t.Fatalf("without installed packages = %v", err)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{}
	if _, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); !errors.Is(err, ErrInstalledPackagesUnsupported) {
		t.Fatalf("unknown declaration = %v", err)
	}
	if active, _ := f.e.routes.ActiveStorageJobs(ctx); len(active) != 0 {
		t.Fatalf("a refused verify created jobs: %+v", active)
	}
}

// TestSweeperFailsSilentVerify pins that a verify, like a delete, has no
// source that could read as deleted, and a silent agent or an unreadable
// snapshot fails it.
func TestSweeperFailsSilentVerify(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	dto, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("a fresh verify was swept: %+v", j)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(StorageJobSilentTimeout+time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, dto.ID); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrAgentSilent {
		t.Fatalf("a silent verify = %+v", j)
	}
	started := f.e.now
	if err := f.e.routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_bad", Kind: routing.StorageJobInstalledVerify, State: routing.StorageJobRunning, TargetServerID: f.ai.ID,
		PackageSnapshot: `{}`, CreatedAt: f.e.now, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Minute), nil)
	if j, _ := f.e.routes.StorageJob(ctx, "sjb_bad"); j.ErrorCode != StorageErrSnapshotInvalid {
		t.Fatalf("bad snapshot = %+v", j)
	}
}

// TestDeleteInstalledPackageCancelsVerify: a delete of a package with a
// running verify finishes that verify as cancelled (no code, like a cancel)
// and the pushed document carries the delete without the verify; a verify
// of another package keeps running.
func TestDeleteInstalledPackageCancelsVerify(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	f.setInstalled(f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64)), f.installed("sjb_i2", "n-spk_c", strings.Repeat("b", 64)))
	verify, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i2")
	if err != nil {
		t.Fatal(err)
	}
	del, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.e.routes.StorageJob(ctx, verify.ID)
	if err != nil || got.State != routing.StorageJobCancelled || got.ErrorCode != "" || got.ErrorMessage != "" {
		t.Fatalf("verify after the delete = %+v, %v; want cancelled without a code", got, err)
	}
	if kept, err := f.e.routes.StorageJob(ctx, other.ID); err != nil || kept.State != routing.StorageJobRunning {
		t.Fatalf("verify of another package = %+v, %v; want running", kept, err)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Deletes) != 1 || doc.Target.Deletes[0].JobID != del.ID ||
		len(doc.Target.Verifies) != 1 || doc.Target.Verifies[0].JobID != other.ID {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	if again, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); err != nil || again.ID != del.ID {
		t.Fatalf("repeat delete = %+v, %v", again, err)
	}
}

// TestDeleteInstalledInsertFailureKeepsVerify: a delete whose job cannot be
// created leaves a running verify of the package running (the delete job is
// created before the verify is cancelled).
func TestDeleteInstalledInsertFailureKeepsVerify(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	verify, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	svc.routes = &flakyStore{Store: f.e.routes, failCreateJob: true}
	if _, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1"); err == nil {
		t.Fatal("delete with a failing insert succeeded")
	}
	if got, err := f.e.routes.StorageJob(ctx, verify.ID); err != nil || got.State != routing.StorageJobRunning {
		t.Fatalf("verify after a failed delete = %+v, %v; want running", got, err)
	}
}

// TestInstalledJobSnapshotCarriesVariant: the delete and verify jobs of an
// installed package name its variant, so the jobs view can tell two variants
// of one name apart.
func TestInstalledJobSnapshotCarriesVariant(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	row := f.installed("sjb_i1", "n-spk_c", strings.Repeat("a", 64))
	row.Version, row.Variant = "1", "q4"
	f.setInstalled(row)
	verify, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	del, err := svc.DeleteInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{verify.ID, del.ID} {
		j, err := f.e.routes.StorageJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := parseStorageSnapshot(j)
		if !ok || snap.Variant != "q4" || snap.Version != "1" {
			t.Fatalf("snapshot of %s = %+v", j.Kind, snap)
		}
	}
}

// targetKindLimits records the reads of jobs by target and kind.
type targetKindLimits struct {
	routing.Store
	unbounded int
}

func (s *targetKindLimits) StorageJobsByTargetKind(ctx context.Context, serverID, kind string, active bool, limit int) ([]routing.StorageJob, error) {
	if !active && limit == 0 {
		s.unbounded++
	}
	return s.Store.StorageJobsByTargetKind(ctx, serverID, kind, active, limit)
}

// TestInstalledListReadsBoundedJobHistory: a list poll reads the active
// delete and verify jobs and a bounded window of finished ones, never the
// whole job history, and still shows the running and the newest finished
// job of a package.
func TestInstalledListReadsBoundedJobHistory(t *testing.T) {
	f := newVerifyFixture(t)
	svc, ctx := f.e.svc, f.e.ctx
	first, err := svc.VerifyInstalledPackage(ctx, f.aiCM, f.ai.ID, "sjb_i1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordTransferReport(ctx, f.ai.ID, AgentTransferReport{Jobs: []AgentTransferJobReport{{JobID: first.ID, Phase: "done"}}}); err != nil {
		t.Fatal(err)
	}
	rec := &targetKindLimits{Store: f.e.routes}
	svc.routes = rec
	list, err := svc.InstalledPackages(ctx, f.aiCM, f.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.unbounded != 0 {
		t.Fatalf("%d unbounded job history reads", rec.unbounded)
	}
	if v := list.Packages[0].VerifyJob; v == nil || v.ID != first.ID || v.State != routing.StorageJobDone {
		t.Fatalf("verify shown = %+v", v)
	}
}
