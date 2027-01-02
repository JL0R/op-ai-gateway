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

// workloadImagesFixture is the image upload fixture with the workload module
// on and two workload servers: wl1 owned by f.owner, wl2 managed by nobody
// but system scope.
type workloadImagesFixture struct {
	uploadFixture
	wl1, wl2 routing.AIServer
}

const testImageName = "agent-codex"

func newWorkloadImagesFixture(t *testing.T) workloadImagesFixture {
	t.Helper()
	f := newImageUploadFixture(t)
	setWorkloadModule(t, f.e.svc, true)
	wl1 := mustCreateAIServer(t, f.e, routing.AIServer{ID: "srv_wl1", Name: "wl-one", Roles: []string{routing.ServerRoleWorkload}})
	if err := f.e.routes.SetServerOwners(f.e.ctx, wl1.ID, []string{"usr_owner"}); err != nil {
		t.Fatal(err)
	}
	wl2 := mustCreateAIServer(t, f.e, routing.AIServer{ID: "srv_wl2", Name: "wl-two", Roles: []string{routing.ServerRoleWorkload}})
	return workloadImagesFixture{uploadFixture: f, wl1: wl1, wl2: wl2}
}

// image catalogues an image package of name on serverID in state: digest
// imageDigest(d) (no metadata when d is empty), created at created, built at
// built when set.
func (f workloadImagesFixture) image(t *testing.T, id, serverID, name, version, d, state string, created time.Time, built *time.Time) routing.StoragePackage {
	t.Helper()
	p := routing.StoragePackage{
		ID: id, ServerID: serverID, Kind: routing.StorageKindImage, Name: name, Version: version,
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: state,
		CreatedAt: created, UpdatedAt: created,
	}
	if d != "" {
		meta := routing.StorageImageMeta{
			IndexDigest: imageDigest(d), IndexSize: 100, Origin: routing.StorageImageOriginUpload, BuiltAt: built,
			Platforms: []routing.StorageImagePlatform{{Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 10, Layers: 1}},
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		p.ImageJSON = string(raw)
	}
	if err := f.e.routes.CreateStoragePackage(f.e.ctx, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// ready catalogues a ready image of testImageName on f.st.
func (f workloadImagesFixture) ready(t *testing.T, id, version, d string, created time.Time) routing.StoragePackage {
	t.Helper()
	return f.image(t, id, f.st.ID, testImageName, version, d, routing.StoragePackageReady, created, nil)
}

// definition stores a container definition on serverID running image.
func (f workloadImagesFixture) definition(t *testing.T, id, serverID, image string) routing.WorkloadContainer {
	t.Helper()
	c := routing.WorkloadContainer{
		ID: id, Slug: "slug-" + id, Name: "Name " + id, ServerID: serverID, Image: image,
		MemoryMB: 256, Mode: routing.WorkloadModeManual, WorkloadType: routing.WorkloadTypeGeneric,
		CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateWorkloadContainer(f.e.ctx, c); err != nil {
		t.Fatal(err)
	}
	return c
}

func testImageRef(d string) string { return routing.ImageReference(testImageName, imageDigest(d)) }

func (f workloadImagesFixture) hours(h int) time.Time {
	return f.e.now.Add(time.Duration(h) * time.Hour)
}

func TestWorkloadImagesListsMergedVersions(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_a1", "1", "1", f.hours(-3))
	// A later copy of the same image on a second storage server.
	f.image(t, "spk_a2", f.both.ID, testImageName, "1", "1", routing.StoragePackageReady, f.hours(-1), nil)
	f.ready(t, "spk_b", "2", "5", f.hours(-2))

	list, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("images = %+v", list)
	}
	img := list[0]
	// Version 1 appeared first (3 h ago); its later copy does not make it newer.
	if img.Name != testImageName || img.Versions != 2 || img.LatestVersion != "2" ||
		img.LatestIndexDigest != imageDigest("5") ||
		!slices.Equal(img.Platforms, []string{"linux/amd64"}) || img.InUse != 0 {
		t.Fatalf("image = %+v", img)
	}

	detail, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Name != testImageName || detail.LatestVersion != "2" || len(detail.Versions) != 2 {
		t.Fatalf("detail = %+v", detail)
	}
	if detail.Versions[0].Version != "2" || detail.Versions[1].Version != "1" {
		t.Fatalf("versions not newest first: %+v", detail.Versions)
	}
	v1 := detail.Versions[1]
	if v1.IndexDigest != imageDigest("1") || v1.Reference != testImageRef("1") || v1.Image.Reference != testImageRef("1") ||
		!v1.CreatedAt.Equal(f.hours(-3)) {
		t.Fatalf("version 1 = %+v", v1)
	}
	want := []WorkloadImageCopyDTO{
		{ServerID: f.both.ID, ServerName: f.both.Name, PackageID: "spk_a2", State: routing.StoragePackageReady},
		{ServerID: f.st.ID, ServerName: f.st.Name, PackageID: "spk_a1", State: routing.StoragePackageReady},
	}
	if !slices.Equal(v1.Storage, want) {
		t.Fatalf("storage = %+v, want %+v", v1.Storage, want)
	}
	if v1.UsedBy == nil || len(v1.UsedBy) != 0 {
		t.Fatalf("used_by = %#v, want empty", v1.UsedBy)
	}
}

func TestWorkloadImagesLatestPrefersBuiltAt(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	built := f.hours(0)
	f.image(t, "spk_old", f.st.ID, testImageName, "1", "1", routing.StoragePackageReady, f.hours(-3), &built)
	f.ready(t, "spk_new", "2", "5", f.hours(-1))
	// A newer ingest that is not ready is listed but never latest.
	f.image(t, "spk_ing", f.st.ID, testImageName, "3", "", routing.StoragePackageIngesting, f.hours(1), nil)

	list, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].LatestVersion != "1" || list[0].Versions != 3 {
		t.Fatalf("images = %+v", list)
	}
	detail, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, v := range detail.Versions {
		got = append(got, v.Version)
	}
	if !slices.Equal(got, []string{"3", "1", "2"}) {
		t.Fatalf("versions = %v", got)
	}
	ing := detail.Versions[0]
	if ing.IndexDigest != "" || ing.Reference != "" || len(ing.Storage) != 1 || ing.Storage[0].State != routing.StoragePackageIngesting ||
		ing.Image.Platforms == nil {
		t.Fatalf("ingesting version = %+v", ing)
	}
}

func TestWorkloadImageUsedByOnlyManagedDefinitions(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_1", "1", "1", f.hours(-1))
	f.definition(t, "wlc_mine", f.wl1.ID, testImageRef("1"))
	f.definition(t, "wlc_other", f.wl2.ID, testImageRef("1"))
	// A registry image and an uncatalogued digest are nobody's version.
	f.definition(t, "wlc_registry", f.wl1.ID, "registry.example.test/app@"+imageDigest("1"))
	f.definition(t, "wlc_unknown", f.wl1.ID, testImageRef("9"))

	list, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].InUse != 1 {
		t.Fatalf("images = %+v", list)
	}
	detail, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	want := []WorkloadImageUserDTO{{ContainerID: "wlc_mine", Name: "Name wlc_mine", WorkloadType: routing.WorkloadTypeGeneric, ServerID: f.wl1.ID, ServerName: f.wl1.Name}}
	if !slices.Equal(detail.Versions[0].UsedBy, want) {
		t.Fatalf("used_by = %+v, want %+v", detail.Versions[0].UsedBy, want)
	}
	// System scope manages both definitions.
	list, err = f.e.svc.WorkloadImages(f.e.ctx, f.system)
	if err != nil || len(list) != 1 || list[0].InUse != 2 {
		t.Fatalf("system images = %+v, %v", list, err)
	}
}

func TestWorkloadImageUsedByCarriesAutoUpdateAndLatestSwitch(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_1", "1", "1", f.hours(-1))
	auto := routing.WorkloadContainer{
		ID: "wlc_auto", Slug: "slug-auto", Name: "Auto", ServerID: f.wl1.ID, Image: testImageRef("1"),
		MemoryMB: 256, Mode: routing.WorkloadModeManual, WorkloadType: routing.WorkloadTypeGeneric,
		ImageAutoUpdate: true, CreatedAt: f.e.now, UpdatedAt: f.e.now,
	}
	if err := f.e.routes.CreateWorkloadContainer(f.e.ctx, auto); err != nil {
		t.Fatal(err)
	}
	f.definition(t, "wlc_plain", f.wl1.ID, testImageRef("1"))
	// wlc_other is not managed by the owner: its rows and switches never show.
	f.definition(t, "wlc_other", f.wl2.ID, testImageRef("1"))
	applied := f.e.now.Add(-time.Hour)
	if err := f.e.routes.CreateWorkloadImageSwitch(f.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_1", ContainerID: "wlc_auto", ServerID: f.wl1.ID, ImageName: testImageName,
		FromImage: "registry.example.test/app@" + imageDigest("8"), ToImage: testImageRef("1"),
		Mode: routing.WorkloadImageSwitchManual, State: routing.WorkloadImageSwitchApplied, InitiatedBy: "usr_owner",
		CreatedAt: applied, UpdatedAt: applied, AppliedAt: &applied,
	}); err != nil {
		t.Fatal(err)
	}
	detail, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]WorkloadImageUserDTO{}
	for _, u := range detail.Versions[0].UsedBy {
		byID[u.ContainerID] = u
	}
	if len(byID) != 2 {
		t.Fatalf("used_by = %+v", detail.Versions[0].UsedBy)
	}
	a := byID["wlc_auto"]
	if !a.ImageAutoUpdate || a.LatestAppliedSwitch == nil || a.LatestAppliedSwitch.ID != "wis_1" ||
		a.LatestAppliedSwitch.Mode != routing.WorkloadImageSwitchManual || a.LatestAppliedSwitch.ToVersion != "1" {
		t.Fatalf("auto row = %+v (switch %+v)", a, a.LatestAppliedSwitch)
	}
	if p := byID["wlc_plain"]; p.ImageAutoUpdate || p.LatestAppliedSwitch != nil {
		t.Fatalf("plain row = %+v", p)
	}
}

func TestWorkloadImageUsedByOwnPersonalTemplate(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_1", "1", "1", f.hours(-1))
	for _, c := range []struct{ id, owner string }{{"wlc_own", "usr_owner"}, {"wlc_foreign", "usr_st"}} {
		def := f.definition(t, c.id, f.wl2.ID, testImageRef("1"))
		owner := c.owner
		if _, err := f.e.routes.CreateAgentTemplate(f.e.ctx, routing.AgentTemplate{
			ID: "agt_" + c.id, Slug: "agt-" + c.id, Name: c.id, ContainerID: def.ID, OwnerUserID: &owner,
			CreatedAt: f.e.now, UpdatedAt: f.e.now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	detail, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName)
	if err != nil {
		t.Fatal(err)
	}
	if u := detail.Versions[0].UsedBy; len(u) != 1 || u[0].ContainerID != "wlc_own" || u[0].ServerName != f.wl2.Name {
		t.Fatalf("used_by = %+v", u)
	}
}

func TestWorkloadImagesHidesUnreadableStorage(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_1", "1", "1", f.hours(-2))
	f.image(t, "spk_out", f.outsider.ID, testImageName, "2", "5", routing.StoragePackageReady, f.hours(-1), nil)
	f.image(t, "spk_tool", f.outsider.ID, "my-tool", "1", "6", routing.StoragePackageReady, f.hours(-1), nil)
	// Packages of other kinds and deleting images are not versions.
	f.pkg("spk_model", routing.StoragePackageReady)
	f.image(t, "spk_del", f.st.ID, testImageName, "0", "7", routing.StoragePackageDeleting, f.hours(-5), nil)

	list, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != testImageName || list[0].Versions != 1 || list[0].LatestVersion != "1" {
		t.Fatalf("images = %+v", list)
	}
	for _, name := range []string{"my-tool", "nope", "Bad_Name", "../x"} {
		if _, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, name); !errors.Is(err, ErrWorkloadImageNotFound) {
			t.Fatalf("detail %q = %v, want ErrWorkloadImageNotFound", name, err)
		}
	}
	// System scope reads every storage server.
	list, err = f.e.svc.WorkloadImages(f.e.ctx, f.system)
	if err != nil || len(list) != 2 || list[0].Name != testImageName || list[0].Versions != 2 || list[1].Name != "my-tool" {
		t.Fatalf("system images = %+v, %v", list, err)
	}
}

func TestWorkloadImagesModuleGuards(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	setWorkloadModule(t, f.e.svc, false)
	if _, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("list, workload off = %v", err)
	}
	if _, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("detail, workload off = %v", err)
	}
	setWorkloadModule(t, f.e.svc, true)
	setStorageModules(t, f.e.svc, false, false)
	if _, err := f.e.svc.WorkloadImages(f.e.ctx, f.owner); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("list, storage off = %v", err)
	}
	if _, err := f.e.svc.WorkloadImage(f.e.ctx, f.owner, testImageName); !errors.Is(err, ErrStorageModuleDisabled) {
		t.Fatalf("detail, storage off = %v", err)
	}
}

func TestRetainWorkloadImages(t *testing.T) {
	cases := []struct {
		name       string
		versions   int
		referenced []int
		busy       int // 1-based version with a running copy, 0 none
		excluded   int
		tagged     bool // the definitions write the reference with a tag
		deleted    []int
	}{
		{name: "four versions keep three", versions: 4, deleted: []int{1}},
		{name: "a referenced old version is kept, the next older one goes", versions: 5, referenced: []int{1}, deleted: []int{2}},
		{name: "referenced old versions are all kept", versions: 5, referenced: []int{1, 2}},
		{name: "a busy oldest is skipped and nothing else goes", versions: 4, busy: 1},
		{name: "an excluded oldest is skipped", versions: 4, excluded: 1},
		{name: "three versions keep all", versions: 3},
		{name: "a tagged reference in the store still pins", versions: 4, referenced: []int{1}, tagged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkloadImagesFixture(t)
			ids := map[int]string{}
			for v := 1; v <= tc.versions; v++ {
				id := "spk_v" + string(rune('0'+v))
				ids[v] = id
				f.ready(t, id, string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
			}
			// Another name and another server's copy of version 1 are other tracks.
			f.image(t, "spk_tool", f.st.ID, "my-tool", "1", "a", routing.StoragePackageReady, f.hours(-20), nil)
			f.image(t, "spk_both1", f.both.ID, testImageName, "1", "1", routing.StoragePackageReady, f.hours(-20), nil)
			for _, v := range tc.referenced {
				// A definition nobody but system scope manages still counts.
				ref := testImageRef(string(rune('0' + v)))
				if tc.tagged {
					// Saved before the canonical form was enforced.
					ref = routing.ImageRegistryHost + "/" + testImageName + ":1.0@" + imageDigest(string(rune('0'+v)))
				}
				f.definition(t, "wlc_ref"+ids[v], f.wl2.ID, ref)
			}
			if tc.busy > 0 {
				f.runningCopy(t, "sjb_busy", ids[tc.busy])
			}
			if tc.excluded > 0 {
				if err := f.e.routes.SetStoragePackageExcluded(f.e.ctx, ids[tc.excluded], true); err != nil {
					t.Fatal(err)
				}
			}

			f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)

			jobs := f.deleteJobs(t)
			for v := 1; v <= tc.versions; v++ {
				want := routing.StoragePackageReady
				if slices.Contains(tc.deleted, v) {
					want = routing.StoragePackageDeleting
					j, err := f.e.routes.StorageJob(f.e.ctx, jobs[ids[v]].ID)
					if err != nil {
						t.Fatal(err)
					}
					if snap, ok := parseStorageSnapshot(j); !ok || snap.Reason != githubReasonRetention || j.InitiatedBy != "" {
						t.Fatalf("delete job of %s = %+v", ids[v], j)
					}
				}
				f.wantStates(t, want, ids[v])
			}
			if len(jobs) != len(tc.deleted) {
				t.Fatalf("delete jobs = %v, want %d", jobs, len(tc.deleted))
			}
			f.wantStates(t, routing.StoragePackageReady, "spk_tool", "spk_both1")
		})
	}
}

func TestRetainWorkloadImagesRanksByFirstCatalogued(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	// Version 0 was catalogued on the other storage server long before
	// versions 1-3, and copied here only now: it is the oldest version.
	f.image(t, "spk_v0_both", f.both.ID, testImageName, "0", "9", routing.StoragePackageReady, f.hours(-20), nil)
	f.ready(t, "spk_v0", "0", "9", f.hours(-1))
	for v := 1; v <= 3; v++ {
		f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
	}
	f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
	f.wantStates(t, routing.StoragePackageDeleting, "spk_v0")
	f.wantStates(t, routing.StoragePackageReady, "spk_v1", "spk_v2", "spk_v3", "spk_v0_both")
}

func TestRetainWorkloadImagesKeepsUnreadableMetadata(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	// The oldest ready image has no metadata that parses: it cannot be
	// judged, so it stays, and the three readable versions are all kept.
	f.image(t, "spk_broken", f.st.ID, testImageName, "0", "", routing.StoragePackageReady, f.hours(-20), nil)
	for v := 1; v <= 3; v++ {
		f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
	}
	f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
	f.wantStates(t, routing.StoragePackageReady, "spk_broken", "spk_v1", "spk_v2", "spk_v3")
	if jobs := f.deleteJobs(t); len(jobs) != 0 {
		t.Fatalf("delete jobs = %v", jobs)
	}
}

func TestWorkloadImageRetentionDeleteRechecksTheRanking(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	for v := 1; v <= 3; v++ {
		f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
	}
	// A plan made while four versions were ready names spk_v1; by the time
	// the delete runs only three are, so deleting it would leave two.
	var err error
	_ = f.e.svc.runStoragePackageDelete(f.e.ctx, func() ([]string, error) {
		_, err = f.e.svc.workloadImageRetentionDeleteLocked(f.e.ctx, f.server(), "spk_v1", testImageName, 3, nil)
		return nil, err
	})
	if !errors.Is(err, errRetentionSkip) {
		t.Fatalf("err = %v, want errRetentionSkip", err)
	}
	f.wantStates(t, routing.StoragePackageReady, "spk_v1")
}

func TestWorkloadDefinitionCatalogImageMustBeCanonical(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.e.svc.cipher = newTestCipher(t)
	for i, img := range []string{
		routing.ImageRegistryHost + "/" + testImageName + ":2.16.1@" + imageDigest("1"),
		routing.ImageRegistryHost + "/Agent_Codex@" + imageDigest("1"),
		routing.ImageRegistryHost + "/" + testImageName + "/sub@" + imageDigest("1"),
	} {
		req := validContainerRequest(f.wl1.ID)
		req.Slug, req.Image = "bad-"+string(rune('a'+i)), img
		if _, err := f.e.svc.CreateWorkloadContainer(f.e.ctx, f.owner, req); !errors.Is(err, ErrContainerImageReferenceInvalid) {
			t.Fatalf("create %q = %v, want ErrContainerImageReferenceInvalid", img, err)
		}
	}
	req := validContainerRequest(f.wl1.ID)
	req.Image = testImageRef("1")
	dto, err := f.e.svc.CreateWorkloadContainer(f.e.ctx, f.owner, req)
	if err != nil {
		t.Fatalf("canonical create = %v", err)
	}
	req.Image = routing.ImageRegistryHost + "/" + testImageName + ":2@" + imageDigest("1")
	if _, err := f.e.svc.UpdateWorkloadContainer(f.e.ctx, f.owner, dto.ID, req); !errors.Is(err, ErrContainerImageReferenceInvalid) {
		t.Fatalf("tagged update = %v, want ErrContainerImageReferenceInvalid", err)
	}
}

func TestRetainWorkloadImagesHonoursTheSetting(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	for v := 1; v <= 3; v++ {
		f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('0'+v)), f.hours(v-10))
	}
	n := 1
	if _, err := f.e.svc.UpdateSystemSettings(f.e.ctx, f.system, UpdateSystemSettingsRequest{WorkloadImagesRetention: &n}); err != nil {
		t.Fatal(err)
	}
	f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
	f.wantStates(t, routing.StoragePackageDeleting, "spk_v1", "spk_v2")
	f.wantStates(t, routing.StoragePackageReady, "spk_v3")
}

func TestImageIngestRunsRetention(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	for v := 1; v <= 3; v++ {
		f.ready(t, "spk_v"+string(rune('0'+v)), string(rune('0'+v)), string(rune('5'+v)), f.hours(v-10))
	}
	dto, err := f.e.svc.CreateStorageUpload(f.e.ctx, f.owner, f.st.ID, imageUpload("4"))
	if err != nil {
		t.Fatal(err)
	}
	f.reportDone(dto.JobID, imageResult())
	if got := f.state(dto.PackageID); got != routing.StoragePackageReady {
		t.Fatalf("uploaded package = %s", got)
	}
	f.wantStates(t, routing.StoragePackageDeleting, "spk_v1")
	f.wantStates(t, routing.StoragePackageReady, "spk_v2", "spk_v3")
}

func TestWorkloadImagesRetentionSetting(t *testing.T) {
	svc, _ := newStorageModuleService(t)
	admin := token("usr_s", "system", "admin")
	ctx := t.Context()
	if dto := svc.SystemSettingsView(ctx); dto.WorkloadImagesRetention != 3 {
		t.Fatalf("default = %d, want 3", dto.WorkloadImagesRetention)
	}
	if got := WorkloadImagesRetention(nil); got != 3 {
		t.Fatalf("WorkloadImagesRetention(nil) = %d", got)
	}
	for _, bad := range []int{0, 101} {
		n := bad
		if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{WorkloadImagesRetention: &n}); !errors.Is(err, ErrWorkloadImagesRetentionInvalid) {
			t.Fatalf("retention %d: err = %v, want ErrWorkloadImagesRetentionInvalid", bad, err)
		}
	}
	n := 5
	if _, err := svc.UpdateSystemSettings(ctx, admin, UpdateSystemSettingsRequest{WorkloadImagesRetention: &n}); err != nil {
		t.Fatal(err)
	}
	if dto := svc.SystemSettingsView(ctx); dto.WorkloadImagesRetention != 5 {
		t.Fatalf("view = %d, want 5", dto.WorkloadImagesRetention)
	}
	values, err := svc.settings.SystemSettings(ctx)
	if err != nil || WorkloadImagesRetention(values) != 5 || values[workloadImagesRetentionKey] != "5" {
		t.Fatalf("stored = %v, %v", values, err)
	}
	for raw, want := range map[string]int{"0": 3, "101": 3, "x": 3, " 7 ": 7, "100": 100, "1": 1} {
		if got := WorkloadImagesRetention(map[string]string{workloadImagesRetentionKey: raw}); got != want {
			t.Fatalf("WorkloadImagesRetention(%q) = %d, want %d", raw, got, want)
		}
	}
}
