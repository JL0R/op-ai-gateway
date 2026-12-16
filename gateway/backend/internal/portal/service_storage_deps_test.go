// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// depsFixture is a copy fixture whose AI target declares shared packages and
// installed binaries, with a shared model spk_sh and a dependant spk_dep.
type depsFixture struct {
	copyFixture
}

func newDepsFixture(t *testing.T) depsFixture {
	t.Helper()
	f := depsFixture{newCopyFixture(t)}
	f.withSharedFeature(true)
	f.tick()
	f.mk("spk_sh", func(p *routing.StoragePackage) { p.Shared = true })
	f.mk("spk_dep", func(*routing.StoragePackage) {})
	return f
}

// withSharedFeature sets the AI target's declared features, with or without
// storage_shared_packages.
func (f depsFixture) withSharedFeature(shared bool) {
	feats := []string{AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureStorageVersions}
	if shared {
		feats = append(feats, AgentFeatureSharedPackages)
	}
	f.e.svc.agentFeatures = fakeAgentFeatures{f.st.ID: {AgentFeatureStorageRole}, f.ai.ID: feats, f.both.ID: {AgentFeatureStorageTarget}}
}

// mk creates a ready model package on the storage server (name n-<id>, one
// file with a content of its own), edited by edit.
func (f depsFixture) mk(id string, edit func(*routing.StoragePackage)) routing.StoragePackage {
	f.e.t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: f.st.ID, Kind: routing.StorageKindModel, Category: "chat", Name: "n-" + id, Version: "1",
		Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
		SizeBytes: 10, Files: []routing.StoragePackageFile{{RelPath: "a.gguf", Size: 10, SHA256: strings.Repeat("b", 63) + id[len(id)-1:]}},
	}
	edit(&p)
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		f.e.t.Fatal(err)
	}
	return p
}

func (f depsFixture) mkBinary(id, platform string, shared bool) {
	f.e.t.Helper()
	f.mk(id, func(p *routing.StoragePackage) {
		p.Kind, p.Category, p.ArchiveFormat, p.Platform, p.Shared = routing.StorageKindBinary, "", routing.StorageArchiveZip, platform, shared
		p.EntriesJSON = `[{"path":"bin/x","size":1}]`
		p.Files = []routing.StoragePackageFile{{RelPath: "1.zip", Size: 10, SHA256: strings.Repeat("c", 63) + id[len(id)-1:]}}
	})
}

func (f depsFixture) setDeps(id string, deps ...string) {
	f.e.t.Helper()
	if err := f.e.routes.SetStoragePackageDeps(f.e.ctx, id, deps); err != nil {
		f.e.t.Fatal(err)
	}
}

func (f depsFixture) jobsOn(serverID string) []routing.StorageJob {
	f.e.t.Helper()
	jobs, err := f.e.routes.StorageJobsByServer(f.e.ctx, serverID, false, 50)
	if err != nil {
		f.e.t.Fatal(err)
	}
	slices.SortFunc(jobs, func(a, b routing.StorageJob) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return jobs
}

func (f depsFixture) snapshot(j routing.StorageJob) StorageJobSnapshot {
	f.e.t.Helper()
	var snap StorageJobSnapshot
	if err := json.Unmarshal([]byte(j.PackageSnapshot), &snap); err != nil {
		f.e.t.Fatal(err)
	}
	return snap
}

func (f depsFixture) copyTo(pkgID string) []CopyJobResultDTO {
	f.e.t.Helper()
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, pkgID, CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}})
	if err != nil {
		f.e.t.Fatal(err)
	}
	return res
}

func TestSetDependenciesValidates(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.mk("spk_plain", func(*routing.StoragePackage) {})
	f.mk("spk_shmissing", func(p *routing.StoragePackage) { p.Shared, p.State = true, routing.StoragePackageMissing })
	f.mk("spk_shingest", func(p *routing.StoragePackage) { p.Shared, p.State = true, routing.StoragePackageIngesting })
	f.mk("spk_shother", func(p *routing.StoragePackage) { p.Shared, p.ServerID = true, f.both.ID })
	f.mkBinary("spk_shbin", "", true)
	f.mkBinary("spk_shwin", "windows-x86_64", true)
	f.mkBinary("spk_shnone", "", true)
	f.mkBinary("spk_binlin", "linux-x86_64", false)
	f.mkBinary("spk_binnone", "", false)

	cases := []struct {
		name         string
		pkg          string
		deps         []string
		wantInvalid  bool
		wantNotFound bool
	}{
		{name: "ok", pkg: "spk_dep", deps: []string{"spk_sh"}},
		{name: "not shared", pkg: "spk_dep", deps: []string{"spk_plain"}, wantInvalid: true},
		{name: "not ready (missing)", pkg: "spk_dep", deps: []string{"spk_shmissing"}, wantInvalid: true},
		{name: "not ready (ingesting)", pkg: "spk_dep", deps: []string{"spk_shingest"}, wantInvalid: true},
		{name: "other server", pkg: "spk_dep", deps: []string{"spk_shother"}, wantInvalid: true},
		{name: "kind differs", pkg: "spk_dep", deps: []string{"spk_shbin"}, wantInvalid: true},
		{name: "platform differs", pkg: "spk_binlin", deps: []string{"spk_shwin"}, wantInvalid: true},
		{name: "platform unset on the dependant", pkg: "spk_binnone", deps: []string{"spk_shwin"}},
		{name: "platform unset on the shared package", pkg: "spk_binlin", deps: []string{"spk_shnone"}},
		{name: "shared depends on something", pkg: "spk_sh", deps: []string{"spk_sh"}, wantInvalid: true},
		{name: "shared depends on a shared package", pkg: "spk_sh", deps: []string{"spk_shmissing"}, wantInvalid: true},
		{name: "itself", pkg: "spk_dep", deps: []string{"spk_dep"}, wantInvalid: true},
		{name: "unknown dependency", pkg: "spk_dep", deps: []string{"spk_nope"}, wantNotFound: true},
		{name: "unknown package", pkg: "spk_nope", deps: []string{"spk_sh"}, wantNotFound: true},
		{name: "duplicates collapse", pkg: "spk_dep", deps: []string{"spk_sh", "spk_sh"}},
		{name: "empty clears", pkg: "spk_dep", deps: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dto, err := svc.SetStoragePackageDependencies(ctx, f.owner, f.st.ID, c.pkg, c.deps)
			switch {
			case c.wantInvalid:
				if !errors.Is(err, ErrStorageInvalidDependency) {
					t.Fatalf("err = %v, want ErrStorageInvalidDependency", err)
				}
			case c.wantNotFound:
				if !errors.Is(err, routing.ErrStoragePackageNotFound) {
					t.Fatalf("err = %v, want ErrStoragePackageNotFound", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				want := routing.CleanStorageDepIDs(c.deps)
				if !slices.Equal(dto.Dependencies, want) {
					t.Fatalf("dependencies = %v, want %v", dto.Dependencies, want)
				}
			}
		})
	}

	// A refused call changes nothing.
	f.setDeps("spk_dep", "spk_sh")
	if _, err := svc.SetStoragePackageDependencies(ctx, f.owner, f.st.ID, "spk_dep", []string{"spk_plain"}); !errors.Is(err, ErrStorageInvalidDependency) {
		t.Fatalf("refused = %v", err)
	}
	if p, _ := f.e.routes.StoragePackage(ctx, "spk_dep"); !reflect.DeepEqual(p.Deps, []string{"spk_sh"}) {
		t.Fatalf("deps after a refusal = %v", p.Deps)
	}
	// Authorization: a viewer may not, a stranger does not see the server.
	if _, err := svc.SetStoragePackageDependencies(ctx, f.member, f.st.ID, "spk_dep", nil); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("viewer = %v", err)
	}
	if _, err := svc.SetStoragePackageDependencies(ctx, f.stranger, f.st.ID, "spk_dep", nil); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("stranger = %v", err)
	}
	// Another server's package is not found through this server.
	if _, err := svc.SetStoragePackageDependencies(ctx, f.owner, f.st.ID, "spk_shother", nil); !errors.Is(err, routing.ErrStoragePackageNotFound) {
		t.Fatalf("other server's package = %v", err)
	}
}

func TestStorageCatalogShowsSharedAndDependencies(t *testing.T) {
	f := newDepsFixture(t)
	f.setDeps("spk_dep", "spk_sh")
	cat, err := f.e.svc.StorageCatalog(f.e.ctx, f.owner, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]StoragePackageDTO{}
	for _, p := range cat.Packages {
		by[p.ID] = p
	}
	if sh := by["spk_sh"]; !sh.Shared || !reflect.DeepEqual(sh.Dependants, []string{"spk_dep"}) || len(sh.Dependencies) != 0 {
		t.Fatalf("shared dto = %+v", sh)
	}
	if d := by["spk_dep"]; d.Shared || !reflect.DeepEqual(d.Dependencies, []string{"spk_sh"}) || len(d.Dependants) != 0 {
		t.Fatalf("dependant dto = %+v", d)
	}
	raw, _ := json.Marshal(by["spk_c"])
	for _, key := range []string{`"shared":false`, `"dependencies":[]`, `"dependants":[]`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("plain dto lacks %s: %s", key, raw)
		}
	}
}

func TestDeleteSharedPackageWithDependantsRefused(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_sh"); !errors.Is(err, routing.ErrStoragePackageHasDependants) {
		t.Fatalf("delete shared with dependants = %v", err)
	}
	if p, _ := f.e.routes.StoragePackage(ctx, "spk_sh"); p.State != routing.StoragePackageReady {
		t.Fatalf("a refused delete changes the state to %s", p.State)
	}
	if jobs := f.jobsOn(f.st.ID); len(jobs) != 0 {
		t.Fatalf("a refused delete creates a job: %+v", jobs)
	}
	// The dependant goes first, then the shared package may follow.
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_dep"); err != nil {
		t.Fatal(err)
	}
	if err := f.e.routes.DeleteStoragePackage(ctx, "spk_dep"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteStoragePackage(ctx, f.owner, f.st.ID, "spk_sh"); err != nil {
		t.Fatalf("delete shared without dependants = %v", err)
	}
}

func TestCopyAddsMissingDependencyJobs(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")

	res := f.copyTo("spk_dep")
	if len(res) != 1 || res[0].Job == nil || res[0].ErrorCode != "" {
		t.Fatalf("result = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 2 || jobs[0].PackageID != "spk_sh" || jobs[1].PackageID != "spk_dep" {
		t.Fatalf("jobs = %+v, want the dependency first then the dependant", jobs)
	}
	if res[0].Job.ID != jobs[1].ID {
		t.Fatalf("the result carries the dependant's job, got %s", res[0].Job.ID)
	}
	snap := f.snapshot(jobs[1])
	if !reflect.DeepEqual(snap.Dependencies, []string{"spk_sh"}) || !reflect.DeepEqual(snap.DependencyJobs, []string{jobs[0].ID}) || !snap.NeedsSharedPackages {
		t.Fatalf("dependant snapshot = %+v", snap)
	}
	if dep := f.snapshot(jobs[0]); !dep.Shared || !dep.NeedsSharedPackages || len(dep.Dependencies) != 0 || !dep.AsDependency {
		t.Fatalf("dependency snapshot = %+v", dep)
	}
	if snap.AsDependency {
		t.Fatal("the dependant's own job is marked as a dependency")
	}
	// The dependency starts; the dependant waits until it is done.
	if jobs[0].State != routing.StorageJobRunning || jobs[1].State != routing.StorageJobQueued {
		t.Fatalf("states = %s, %s", jobs[0].State, jobs[1].State)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 || doc.Target.Copies[0].Package.ID != "spk_sh" ||
		!doc.Target.Copies[0].Package.Shared || !doc.Target.Copies[0].AsDependency {
		t.Fatalf("document while the dependency runs = %+v, %v", doc.Target, err)
	}

	if err := f.e.routes.FinishStorageJob(ctx, jobs[0].ID, routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.releaseQueuedStorageJobs(ctx, f.ai.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, jobs[1].ID); j.State != routing.StorageJobRunning {
		t.Fatalf("dependant after the dependency is done = %s", j.State)
	}
	doc, err = svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	shPkg, _ := f.e.routes.StoragePackage(ctx, "spk_sh")
	wantRef := AgentDependencyRef{Kind: shPkg.Kind, Category: shPkg.Category, Name: shPkg.Name, Version: shPkg.Version, Variant: shPkg.Variant, Digest: catalogPackageDigest(shPkg.Files)}
	if e := doc.Target.Copies[0]; e.Package.ID != "spk_dep" || e.Package.Shared || e.AsDependency || !reflect.DeepEqual(e.Dependencies, []AgentDependencyRef{wantRef}) {
		t.Fatalf("dependant entry = %+v", e)
	}
}

func TestCopySkipsInstalledDependency(t *testing.T) {
	f := newDepsFixture(t)
	ctx := f.e.ctx
	f.setDeps("spk_dep", "spk_sh")
	sh, _ := f.e.routes.StoragePackage(ctx, "spk_sh")
	row := routing.InstalledPackage{
		InstallJobID: "sjb_old", PackageID: sh.ID, Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version,
		Digest: catalogPackageDigest(sh.Files), Path: "/install/.shared/x", Files: 1, Bytes: 10, InstalledAt: f.e.now, Shared: true,
	}
	if err := f.e.routes.ReplaceInstalledPackages(ctx, f.ai.ID, []routing.InstalledPackage{row}); err != nil {
		t.Fatal(err)
	}
	res := f.copyTo("spk_dep")
	if len(res) != 1 || res[0].Job == nil {
		t.Fatalf("result = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 1 || jobs[0].PackageID != "spk_dep" || jobs[0].State != routing.StorageJobRunning {
		t.Fatalf("jobs = %+v, want only the dependant, running", jobs)
	}
	snap := f.snapshot(jobs[0])
	if !reflect.DeepEqual(snap.Dependencies, []string{"spk_sh"}) || len(snap.DependencyJobs) != 0 {
		t.Fatalf("snapshot = %+v", snap)
	}

	// A different package of the same key installed: the dependant is refused
	// with the dependency's own reason.
	if err := f.e.routes.FinishStorageJob(ctx, jobs[0].ID, routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	row.Digest = strings.Repeat("0", 64)
	if err := f.e.routes.ReplaceInstalledPackages(ctx, f.ai.ID, []routing.InstalledPackage{row}); err != nil {
		t.Fatal(err)
	}
	res = f.copyTo("spk_dep")
	if len(res) != 1 || res[0].Job != nil || res[0].ErrorCode != CopyReasonCollision {
		t.Fatalf("collision on the dependency = %+v", res)
	}
	if n := len(f.jobsOn(f.ai.ID)); n != 1 {
		t.Fatalf("jobs after a refused copy = %d", n)
	}
}

func TestCopyInstalledDependencyUnderAnotherPackageID(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")
	sh, _ := f.e.routes.StoragePackage(ctx, "spk_sh")
	row := routing.InstalledPackage{
		InstallJobID: "sjb_old", PackageID: "spk_from_another_server", Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version,
		Digest: catalogPackageDigest(sh.Files), Path: "/install/.shared/x", Files: 1, Bytes: 10, InstalledAt: f.e.now, Shared: true,
	}
	if err := f.e.routes.ReplaceInstalledPackages(ctx, f.ai.ID, []routing.InstalledPackage{row}); err != nil {
		t.Fatal(err)
	}
	res := f.copyTo("spk_dep")
	if len(res) != 1 || res[0].Job == nil {
		t.Fatalf("result = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 1 || jobs[0].PackageID != "spk_dep" || jobs[0].State != routing.StorageJobRunning {
		t.Fatalf("jobs = %+v, want only the running dependant", jobs)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	want := []AgentDependencyRef{{Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version, Variant: sh.Variant, Digest: catalogPackageDigest(sh.Files)}}
	if got := doc.Target.Copies[0].Dependencies; !reflect.DeepEqual(got, want) {
		t.Fatalf("entry dependencies = %+v, want %+v", got, want)
	}
}

func TestCopyReusesActiveDependencyJob(t *testing.T) {
	f := newDepsFixture(t)
	f.setDeps("spk_dep", "spk_sh")
	first := f.copyTo("spk_sh")
	if len(first) != 1 || first[0].Job == nil {
		t.Fatalf("shared copy = %+v", first)
	}
	if res := f.copyTo("spk_dep"); len(res) != 1 || res[0].Job == nil || res[0].ErrorCode != "" {
		t.Fatalf("dependant copy = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 2 {
		t.Fatalf("jobs = %d, want the running dependency reused", len(jobs))
	}
	if snap := f.snapshot(jobs[1]); !reflect.DeepEqual(snap.DependencyJobs, []string{first[0].Job.ID}) {
		t.Fatalf("dependant waits on %v, want %s", snap.DependencyJobs, first[0].Job.ID)
	}
	if f.snapshot(jobs[0]).AsDependency {
		t.Fatal("an explicitly requested shared copy is marked as a dependency")
	}
}

func TestCopyWithDependenciesToWSLRefused(t *testing.T) {
	f := newWSLFixture(t)
	f.e.svc.agentFeatures = fakeAgentFeatures{
		f.st.ID: {AgentFeatureStorageRole},
		f.ai.ID: {AgentFeatureStorageTarget, AgentFeatureInstalledBinaries, AgentFeatureInstallScripts, AgentFeatureInstallWSLTargets, AgentFeatureSharedPackages},
	}
	desc := `{"platform":"linux-x86_64","entrypoints":["bin/x"]}`
	for _, id := range []string{"spk_shw", "spk_dw"} {
		p := routing.StoragePackage{
			ID: id, ServerID: f.st.ID, Kind: routing.StorageKindBinary, Name: id, Version: "1", ArchiveFormat: routing.StorageArchiveTarGz,
			Source: routing.StorageSourceUpload, State: routing.StoragePackageReady, CreatedAt: f.e.now, UpdatedAt: f.e.now,
			EntriesJSON: `[{"path":"bin/x","size":1}]`, SizeBytes: 10, UnpackedBytes: 1, DescriptorJSON: desc, Platform: "linux-x86_64",
			Files: []routing.StoragePackageFile{fileOf("1.tar.gz", 10)}, Shared: id == "spk_shw",
		}
		if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.e.routes.SetStoragePackageDeps(f.e.ctx, "spk_dw", []string{"spk_shw"}); err != nil {
		t.Fatal(err)
	}

	rows := f.rows("spk_dw")
	if d := rows[wslTestTarget]; d.Eligible || d.Reason != CopyReasonDependenciesUnsupported {
		t.Fatalf("dependant wsl row = %+v", d)
	}
	if d := f.rows("spk_shw")[wslTestTarget]; d.Eligible || d.Reason != CopyReasonDependenciesUnsupported {
		t.Fatalf("shared wsl row = %+v", d)
	}
	if d := rows["native"]; d.Reason == CopyReasonDependenciesUnsupported {
		t.Fatalf("native row = %+v", d)
	}
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_dw", CreateCopyJobsRequest{Targets: []CopyTargetRef{{ServerID: f.ai.ID, Target: wslTestTarget}}})
	if err != nil || len(res) != 1 || res[0].Job != nil || res[0].ErrorCode != CopyReasonDependenciesUnsupported {
		t.Fatalf("create = %+v, %v", res, err)
	}
	// Nothing was queued, not even the dependency.
	if jobs, _ := f.e.routes.StorageJobsByServer(f.e.ctx, f.ai.ID, false, 10); len(jobs) != 0 {
		t.Fatalf("jobs = %+v", jobs)
	}
}

func TestDependencyFailureFailsDependant(t *testing.T) {
	for _, depEnd := range []string{routing.StorageJobFailed, routing.StorageJobCancelled} {
		t.Run(depEnd, func(t *testing.T) {
			f := newDepsFixture(t)
			ctx, svc := f.e.ctx, f.e.svc
			f.setDeps("spk_dep", "spk_sh")
			f.copyTo("spk_dep")
			jobs := f.jobsOn(f.ai.ID)
			if len(jobs) != 2 {
				t.Fatalf("jobs = %d", len(jobs))
			}
			if err := f.e.routes.FinishStorageJob(ctx, jobs[0].ID, depEnd, f.e.now, "copy.install_failed", "boom", ""); err != nil {
				t.Fatal(err)
			}
			if err := svc.releaseQueuedStorageJobs(ctx, f.ai.ID); err != nil {
				t.Fatal(err)
			}
			dep, _ := f.e.routes.StorageJob(ctx, jobs[1].ID)
			if dep.State != routing.StorageJobFailed || dep.ErrorCode != CopyReasonDependencyFailed {
				t.Fatalf("dependant = %s %q, want failed %s", dep.State, dep.ErrorCode, CopyReasonDependencyFailed)
			}
			if doc, _ := svc.AgentTransferDocument(ctx, f.ai.ID); doc.Target != nil && len(doc.Target.Copies) != 0 {
				t.Fatalf("a failed dependant stays in the document: %+v", doc.Target.Copies)
			}
		})
	}
}

func TestDependencyFailureReachedBySweeper(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")
	f.copyTo("spk_dep")
	jobs := f.jobsOn(f.ai.ID)
	if err := f.e.routes.FinishStorageJob(ctx, jobs[0].ID, routing.StorageJobFailed, f.e.now, "copy.install_failed", "boom", ""); err != nil {
		t.Fatal(err)
	}
	svc.SweepStorageJobs(ctx, f.e.now.Add(time.Second), func(string) (time.Time, bool) { return f.e.now.Add(time.Second), true })
	if dep, _ := f.e.routes.StorageJob(ctx, jobs[1].ID); dep.State != routing.StorageJobFailed || dep.ErrorCode != CopyReasonDependencyFailed {
		t.Fatalf("dependant = %s %q", dep.State, dep.ErrorCode)
	}
}

func TestSharedNeedsFeature(t *testing.T) {
	f := newDepsFixture(t)
	ctx := f.e.ctx
	f.setDeps("spk_dep", "spk_sh")
	f.withSharedFeature(false)
	for _, id := range []string{"spk_sh", "spk_dep"} {
		got, err := f.e.svc.CopyTargets(ctx, f.owner, f.st.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range got {
			if d.ServerID == f.ai.ID && (d.Eligible || d.Reason != CopyReasonAgentTooOld) {
				t.Fatalf("%s without the feature = %+v", id, d)
			}
		}
		if res := f.copyTo(id); res[0].Job != nil || res[0].ErrorCode != CopyReasonAgentTooOld {
			t.Fatalf("%s create without the feature = %+v", id, res)
		}
	}
	// A package without dependencies and not shared needs nothing.
	if res := f.copyTo("spk_c"); res[0].Job == nil {
		t.Fatalf("plain copy = %+v", res)
	}
	f.withSharedFeature(true)
	for _, id := range []string{"spk_sh", "spk_dep"} {
		got, _ := f.e.svc.CopyTargets(ctx, f.owner, f.st.ID, id)
		for _, d := range got {
			if d.ServerID == f.ai.ID && !d.Eligible {
				t.Fatalf("%s with the feature = %+v", id, d)
			}
		}
	}

	// A job created while the agent declared it never reaches an agent that
	// stopped declaring it: the sweeper fails it with the same code.
	res := f.copyTo("spk_sh")
	if res[0].Job == nil {
		t.Fatalf("create = %+v", res)
	}
	f.withSharedFeature(false)
	doc, err := f.e.svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	for _, c := range doc.Target.Copies {
		if c.Package.ID == "spk_sh" {
			t.Fatalf("a shared copy reaches an agent without the feature: %+v", c)
		}
	}
	f.e.svc.SweepStorageJobs(ctx, f.e.now.Add(time.Second), func(string) (time.Time, bool) { return f.e.now.Add(time.Second), true })
	if j, _ := f.e.routes.StorageJob(ctx, res[0].Job.ID); j.State != routing.StorageJobFailed || j.ErrorCode != CopyReasonAgentTooOld {
		t.Fatalf("job = %+v", j)
	}
}

func TestUploadAndImportMarkSharedPackages(t *testing.T) {
	f := newUploadFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	req := modelUpload()
	req.Shared = true
	dto, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := f.e.routes.StoragePackage(ctx, dto.PackageID)
	if !pkg.Shared {
		t.Fatalf("upload package = %+v", pkg)
	}
	if got := f.doc(t).Uploads; len(got) != 1 || !got[0].Package.Shared {
		t.Fatalf("upload session spec = %+v", got)
	}
	// A package of the same key is never replaced, shared or not (C9).
	if err := f.e.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageReady, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, req); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("re-upload of a ready shared package = %v", err)
	}
	plain := modelUpload()
	if _, err := svc.CreateStorageUpload(ctx, f.owner, f.st.ID, plain); !errors.Is(err, routing.ErrStoragePackageExists) {
		t.Fatalf("a non-shared upload over a ready shared key = %v", err)
	}

	rid := f.readyListing(t)
	job, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: "mm", Paths: []string{"model.gguf"}, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	if hp, _ := f.e.routes.StoragePackage(ctx, job.PackageID); !hp.Shared {
		t.Fatalf("import package = %+v", hp)
	}
	other, err := svc.CreateHFImport(ctx, f.owner, f.st.ID, CreateHFImportRequest{RequestID: rid, Category: "chat", Name: "mm2", Paths: []string{"model.gguf"}})
	if err != nil {
		t.Fatal(err)
	}
	if op, _ := f.e.routes.StoragePackage(ctx, other.PackageID); op.Shared {
		t.Fatalf("an import is not shared unless asked: %+v", op)
	}
}

func TestDependencyQueuedByAnotherRequestIsLinked(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.mk("spk_dep2", func(*routing.StoragePackage) {})
	f.setDeps("spk_dep", "spk_sh")
	f.setDeps("spk_dep2", "spk_sh")

	// The first request queues the shared package. The second one judged the
	// target before that (a stale active list), so it meets the race inside
	// insertCopyJob and must link the existing job instead of refusing.
	first := f.copyTo("spk_dep")
	if len(first) != 1 || first[0].Job == nil {
		t.Fatalf("first = %+v", first)
	}
	p2, _ := f.e.routes.StoragePackage(ctx, "spk_dep2")
	deps, err := svc.copyDependencies(ctx, copyPackage{StoragePackage: p2})
	if err != nil {
		t.Fatal(err)
	}
	dst := f.target()
	links, created, code, err := svc.dependencyJobs(ctx, depRoute{f.owner, f.server(), dst, svc.copyTargetView(ctx, dst), "native"}, deps, nil)
	if err != nil || code != "" || len(created) != 0 || len(links.jobs) != 1 {
		t.Fatalf("links = %+v created = %+v code = %q err = %v", links, created, code, err)
	}
	if shJobs := f.jobsOnPackage(f.ai.ID, "spk_sh"); len(shJobs) != 1 || links.jobs[0] != shJobs[0].ID {
		t.Fatalf("shared jobs = %+v, linked %v", shJobs, links.jobs)
	}
}

func (f depsFixture) jobsOnPackage(serverID, pkgID string) []routing.StorageJob {
	var out []routing.StorageJob
	for _, j := range f.jobsOn(serverID) {
		if j.PackageID == pkgID {
			out = append(out, j)
		}
	}
	return out
}

func TestQueuedCopyWithUnreadableSnapshotFailsClosed(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	job := routing.StorageJob{
		ID: "sjb_bad", Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, SourceServerID: f.st.ID, TargetServerID: f.ai.ID,
		PackageID: "spk_c", PackageSnapshot: "{not json", CreatedAt: f.e.now, InstallTarget: "native",
	}
	if err := f.e.routes.CreateStorageJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := svc.releaseQueuedStorageJobs(ctx, f.ai.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, "sjb_bad"); j.State != routing.StorageJobFailed || j.ErrorCode != StorageErrSnapshotInvalid {
		t.Fatalf("job = %s %q", j.State, j.ErrorCode)
	}
}

func TestSetDependenciesCapped(t *testing.T) {
	f := newDepsFixture(t)
	ids := make([]string, 0, maxStorageDependencies+1)
	for i := 0; i <= maxStorageDependencies; i++ {
		ids = append(ids, "spk_x"+strings.Repeat("a", i+1))
	}
	if _, err := f.e.svc.SetStoragePackageDependencies(f.e.ctx, f.owner, f.st.ID, "spk_dep", ids); !errors.Is(err, ErrStorageInvalidDependency) {
		t.Fatalf("over the cap = %v", err)
	}
}

func TestCopyRefusedWhenDependencyNotReady(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")
	if err := f.e.routes.SetStoragePackageState(ctx, "spk_sh", routing.StoragePackageMissing, storageErrFilesMissing); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateCopyJobs(ctx, f.owner, f.st.ID, "spk_dep", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}}); !errors.Is(err, ErrStoragePackageNotReady) {
		t.Fatalf("create = %v, want ErrStoragePackageNotReady", err)
	}
	// copy-targets judges the package only, not its dependencies.
	got, err := svc.CopyTargets(ctx, f.owner, f.st.ID, "spk_dep")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range got {
		if d.ServerID == f.ai.ID && !d.Eligible {
			t.Fatalf("row = %+v", d)
		}
	}
	if n := len(f.jobsOn(f.ai.ID)); n != 0 {
		t.Fatalf("jobs = %d", n)
	}
}

// verdictOf is the copy-targets row of the native AI target for pkgID.
func (f depsFixture) verdictOf(pkgID string) CopyTargetDTO {
	f.e.t.Helper()
	rows, err := f.e.svc.CopyTargets(f.e.ctx, f.owner, f.st.ID, pkgID)
	if err != nil {
		f.e.t.Fatal(err)
	}
	for _, r := range rows {
		if r.ServerID == f.ai.ID && r.Target == routing.StorageInstallTargetNative {
			return r
		}
	}
	f.e.t.Fatal("native AI target missing")
	return CopyTargetDTO{}
}

// installShared records spk_sh as installed on the AI target, shared and,
// when asDependency, installed only for a dependant.
func (f depsFixture) installShared(asDependency bool) {
	f.e.t.Helper()
	sh, _ := f.e.routes.StoragePackage(f.e.ctx, "spk_sh")
	row := routing.InstalledPackage{
		InstallJobID: "sjb_auto", PackageID: sh.ID, Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version,
		Digest: catalogPackageDigest(sh.Files), Path: "/models/.shared/chat/n-spk_sh/1", Files: 1, Bytes: 10, InstalledAt: f.e.now,
		Shared: true, AsDependency: asDependency,
	}
	if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, f.ai.ID, []routing.InstalledPackage{row}); err != nil {
		f.e.t.Fatal(err)
	}
}

// TestCopyKeepsSharedInstalledAsDependency: an explicit copy of a shared
// package the target holds only as a dependency (same key and digest,
// as_dependency) is eligible with keep instead of copy.already_present; its
// job is a normal copy without as_dependency (the agent then keeps the
// installed package). A dependant still counts it as installed, and a shared
// package installed on its own stays already present.
func TestCopyKeepsSharedInstalledAsDependency(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.installShared(true)
	if v := f.verdictOf("spk_sh"); !v.Eligible || !v.Keep || v.Reason != "" {
		t.Fatalf("verdict = %+v, want eligible with keep", v)
	}
	res := f.copyTo("spk_sh")
	if len(res) != 1 || res[0].Job == nil || res[0].ErrorCode != "" {
		t.Fatalf("keep copy = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 1 || f.snapshot(jobs[0]).AsDependency || len(f.snapshot(jobs[0]).DependencyJobs) != 0 {
		t.Fatalf("jobs = %+v", jobs)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil || len(doc.Target.Copies) != 1 || doc.Target.Copies[0].Package.ID != "spk_sh" ||
		doc.Target.Copies[0].AsDependency || !doc.Target.Copies[0].Package.Shared {
		t.Fatalf("document = %+v, %v", doc.Target, err)
	}
	if v := f.verdictOf("spk_sh"); v.Eligible || v.Reason != CopyReasonAlreadyRunning {
		t.Fatalf("verdict while the keep copy runs = %+v", v)
	}

	t.Run("a dependant counts it as installed", func(t *testing.T) {
		f := newDepsFixture(t)
		f.setDeps("spk_dep", "spk_sh")
		f.installShared(true)
		if res := f.copyTo("spk_dep"); len(res) != 1 || res[0].Job == nil {
			t.Fatalf("dependant copy = %+v", res)
		}
		jobs := f.jobsOn(f.ai.ID)
		if len(jobs) != 1 || jobs[0].PackageID != "spk_dep" || len(f.snapshot(jobs[0]).DependencyJobs) != 0 {
			t.Fatalf("jobs = %+v, want only the dependant", jobs)
		}
	})
	t.Run("a dependant delete makes it absent", func(t *testing.T) {
		// The agent removes a dependency-only shared package with its last
		// dependant: while such a delete is active, a new dependant gets a
		// dependency job instead of relying on the installed row.
		f := newDepsFixture(t)
		f.setDeps("spk_dep", "spk_sh")
		f.installShared(true)
		sh, _ := f.e.routes.StoragePackage(f.e.ctx, "spk_sh")
		rows, _ := f.e.routes.InstalledPackages(f.e.ctx, f.ai.ID)
		old := routing.InstalledPackage{
			InstallJobID: "sjb_old_dep", Kind: routing.StorageKindModel, Category: "chat", Name: "old", Version: "1",
			Digest: strings.Repeat("cd", 32), Path: "/models/chat/old/1", Files: 1, Bytes: 10, InstalledAt: f.e.now,
			Dependencies: []routing.InstalledDependency{{
				Kind: sh.Kind, Category: sh.Category, Name: sh.Name, Version: sh.Version, Variant: sh.Variant,
				Digest: catalogPackageDigest(sh.Files),
			}},
		}
		if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, f.ai.ID, append(rows, old)); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(StorageJobSnapshot{
			Kind: old.Kind, Category: old.Category, Name: old.Name, Version: old.Version,
			Files: []StorageSnapshotFile{}, InstallJobID: old.InstallJobID,
		})
		now := f.e.now
		if err := f.e.routes.CreateStorageJob(f.e.ctx, routing.StorageJob{
			ID: "sjb_del_old", Kind: routing.StorageJobInstalledDelete, State: routing.StorageJobRunning,
			TargetServerID: f.ai.ID, PackageSnapshot: string(raw), CreatedAt: now, StartedAt: &now,
		}); err != nil {
			t.Fatal(err)
		}
		if res := f.copyTo("spk_dep"); len(res) != 1 || res[0].Job == nil {
			t.Fatalf("dependant copy = %+v", res)
		}
		var copies []routing.StorageJob
		for _, j := range f.jobsOn(f.ai.ID) {
			if j.Kind == routing.StorageJobCopy {
				copies = append(copies, j)
			}
		}
		if len(copies) != 2 || copies[0].PackageID != "spk_sh" || !f.snapshot(copies[0]).AsDependency ||
			!reflect.DeepEqual(f.snapshot(copies[1]).DependencyJobs, []string{copies[0].ID}) {
			t.Fatalf("copies = %+v, want a dependency job the dependant waits for", copies)
		}
	})
	t.Run("installed on its own stays already present", func(t *testing.T) {
		f := newDepsFixture(t)
		f.installShared(false)
		if v := f.verdictOf("spk_sh"); v.Eligible || v.Keep || v.Reason != CopyReasonAlreadyPresent {
			t.Fatalf("verdict = %+v", v)
		}
	})
}

// TestExplicitCopyWhileDependencyJobRuns: an explicit copy of a shared package
// whose dependency job onto the same target is queued or running is accepted
// (keep) and ordered after that job instead of copy.already_running; its
// entry carries no as_dependency. A second explicit copy is already running.
func TestExplicitCopyWhileDependencyJobRuns(t *testing.T) {
	f := newDepsFixture(t)
	ctx, svc := f.e.ctx, f.e.svc
	f.setDeps("spk_dep", "spk_sh")
	if res := f.copyTo("spk_dep"); len(res) != 1 || res[0].Job == nil {
		t.Fatalf("dependant copy = %+v", res)
	}
	jobs := f.jobsOn(f.ai.ID)
	if len(jobs) != 2 || !f.snapshot(jobs[0]).AsDependency {
		t.Fatalf("jobs = %+v", jobs)
	}
	depJob := jobs[0]
	if v := f.verdictOf("spk_sh"); !v.Eligible || !v.Keep {
		t.Fatalf("verdict while the dependency job runs = %+v, want eligible with keep", v)
	}
	res := f.copyTo("spk_sh")
	if len(res) != 1 || res[0].Job == nil || res[0].ErrorCode != "" {
		t.Fatalf("explicit copy = %+v", res)
	}
	explicit, err := f.e.routes.StorageJob(ctx, res[0].Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap := f.snapshot(explicit)
	if snap.AsDependency || !reflect.DeepEqual(snap.DependencyJobs, []string{depJob.ID}) || explicit.State != routing.StorageJobQueued {
		t.Fatalf("explicit job = %s %+v", explicit.State, snap)
	}
	if again := f.copyTo("spk_sh"); len(again) != 1 || again[0].Job != nil || again[0].ErrorCode != CopyReasonAlreadyRunning {
		t.Fatalf("second explicit copy = %+v", again)
	}

	if err := f.e.routes.FinishStorageJob(ctx, depJob.ID, routing.StorageJobDone, f.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.releaseQueuedStorageJobs(ctx, f.ai.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.routes.StorageJob(ctx, explicit.ID); j.State != routing.StorageJobRunning {
		t.Fatalf("explicit job after the dependency job = %s", j.State)
	}
	doc, err := svc.AgentTransferDocument(ctx, f.ai.ID)
	if err != nil || doc.Target == nil {
		t.Fatalf("document = %+v, %v", doc, err)
	}
	for _, e := range doc.Target.Copies {
		if e.JobID == explicit.ID && e.AsDependency {
			t.Fatalf("explicit entry = %+v", e)
		}
	}
}

// installRow records package id as installed on the AI target with the
// given shared marks (at a path that fits them).
func (f depsFixture) installRow(id string, shared, asDependency bool) {
	f.e.t.Helper()
	p, _ := f.e.routes.StoragePackage(f.e.ctx, id)
	path := "/models/chat/" + p.Name + "/1"
	if shared {
		path = "/models/.shared/chat/" + p.Name + "/1"
	}
	row := routing.InstalledPackage{
		InstallJobID: "sjb_row_" + id, PackageID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version,
		Digest: catalogPackageDigest(p.Files), Path: path, Files: 1, Bytes: 10, InstalledAt: f.e.now,
		Shared: shared, AsDependency: asDependency,
	}
	if err := f.e.routes.ReplaceInstalledPackages(f.e.ctx, f.ai.ID, []routing.InstalledPackage{row}); err != nil {
		f.e.t.Fatal(err)
	}
}

// TestInstalledVerdictMatchesSharedness: a shared package and a plain one
// install at different places (below .shared or not), so an installed row
// only counts for a package of the same sharedness: a plain row with a
// shared package's key and digest neither makes the shared package present
// (its dependants would wait for it forever) nor collides with it, and a
// shared dependency row never makes a plain package's copy a keep copy.
func TestInstalledVerdictMatchesSharedness(t *testing.T) {
	t.Run("plain row, shared package", func(t *testing.T) {
		f := newDepsFixture(t)
		f.setDeps("spk_dep", "spk_sh")
		f.installRow("spk_sh", false, false)
		if v := f.verdictOf("spk_sh"); v.Keep || v.Reason == CopyReasonAlreadyPresent || v.Reason == CopyReasonCollision {
			t.Fatalf("verdict = %+v, want the shared package judged without the plain row", v)
		}
		if res := f.copyTo("spk_dep"); len(res) != 1 || res[0].Job == nil {
			t.Fatalf("dependant copy = %+v", res)
		}
		jobs := f.jobsOn(f.ai.ID)
		if len(jobs) != 2 || jobs[0].PackageID != "spk_sh" || !f.snapshot(jobs[0]).AsDependency {
			t.Fatalf("jobs = %+v, want a dependency job for the shared package", jobs)
		}
	})
	t.Run("shared dependency row, plain package", func(t *testing.T) {
		f := newDepsFixture(t)
		f.mk("spk_plain", func(*routing.StoragePackage) {})
		f.installRow("spk_plain", true, true)
		if v := f.verdictOf("spk_plain"); v.Keep || v.Reason == CopyReasonAlreadyPresent || v.Reason == CopyReasonCollision {
			t.Fatalf("verdict = %+v, want the plain package judged without the shared row", v)
		}
	})
}
