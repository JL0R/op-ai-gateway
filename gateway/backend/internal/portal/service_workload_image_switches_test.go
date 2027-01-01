// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// switchFixture is the rollout fixture with a second version of
// testImageName: 2.16.1 (index digest 1, spk_img) and 2.17.0 (index digest
// 9, spk_img2), an hour newer and so the latest. dropped records the agent
// definitions whose instances a write drops.
type switchFixture struct {
	*rolloutFixture
	dropped  []string
	entries  map[string][]WorkloadImageEntry
	verdicts map[string]map[string]bool
	statuses map[string][]WorkloadContainerStatus
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	x := &switchFixture{
		rolloutFixture: newRolloutFixture(t),
		entries:        map[string][]WorkloadImageEntry{}, verdicts: map[string]map[string]bool{},
		statuses: map[string][]WorkloadContainerStatus{},
	}
	x.e.svc.SetAgentInstancesDroppedHook(func(id string, _ bool) { x.dropped = append(x.dropped, id) })
	x.version(t, "spk_img2", "2.17.0", "9", x.e.now.Add(time.Hour))
	// Each reading of the clock is a millisecond later, so the switches of
	// one test are ordered by their creation as in production.
	var ticks atomic.Int64
	x.e.svc.clock = func() time.Time { return x.e.now.Add(time.Duration(ticks.Add(1)) * time.Millisecond) }
	return x
}

// version catalogues a ready two-platform version of testImageName on f.st
// with index digest imageDigest(d), first catalogued at created.
func (x *switchFixture) version(t *testing.T, id, version, d string, created time.Time) {
	t.Helper()
	res := imageResult()
	res.Image.IndexDigest = imageDigest(d)
	res.Files[slices.IndexFunc(res.Files, func(f AgentFileSpecDTO) bool { return f.RelPath == blobRelOf("1") })] = imageBlob(d, 100)
	raw, err := json.Marshal(storageImageMetaOf(res.Image))
	if err != nil {
		t.Fatal(err)
	}
	p := routing.StoragePackage{
		ID: id, ServerID: x.st.ID, Kind: routing.StorageKindImage, Name: testImageName, Version: version,
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady,
		ImageJSON: string(raw), CreatedAt: created, UpdatedAt: created,
	}
	for _, f := range res.Files {
		p.Files = append(p.Files, routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
		p.SizeBytes += f.Size
	}
	if err := x.e.routes.CreateStoragePackage(x.e.ctx, p); err != nil {
		t.Fatal(err)
	}
}

// noteCaps reports serverID's sample: its image entries, verdicts and
// container statuses as the fixture holds them.
func (x *switchFixture) noteCaps(serverID string) {
	x.e.svc.NoteWorkloadCaps(serverID, &WorkloadCaps{
		Images:     &WorkloadImageReport{Entries: x.entries[serverID], Verdicts: x.verdicts[serverID]},
		Containers: x.statuses[serverID],
	})
}

// readyOn makes the version imageDigest(d) ready on serverID: a done copy
// and the agent reporting it present.
func (x *switchFixture) readyOn(t *testing.T, serverID, d string) {
	t.Helper()
	x.imageCopyJob(t, "sjb_ready_"+d+"_"+serverID, serverID, imageDigest(d), routing.StorageJobDone, "", x.e.now)
	x.entries[serverID] = append(x.entries[serverID], WorkloadImageEntry{Image: testImageRef(d), State: "present"})
	x.noteCaps(serverID)
}

// agentDefinition stores an agent definition on serverID running image and
// its template (personal for owner when set).
func (x *switchFixture) agentDefinition(t *testing.T, id, serverID, image string, owner *string) routing.AgentTemplate {
	t.Helper()
	c := routing.WorkloadContainer{
		ID: id, Slug: "agt-" + id, Name: "Agent " + id, ServerID: serverID, Image: image, MemoryMB: 256,
		Mode: routing.WorkloadModeOnDemand, WorkloadType: routing.WorkloadTypeAgent, IdleTimeoutSeconds: 600,
		StartupTimeoutSeconds: 120, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}
	if err := x.e.routes.CreateWorkloadContainer(x.e.ctx, c); err != nil {
		t.Fatal(err)
	}
	tpl, err := x.e.routes.CreateAgentTemplate(x.e.ctx, routing.AgentTemplate{
		ID: "agt_" + id, Slug: "agt-" + strings.ReplaceAll(id, "_", "-"), Name: "Agent " + id, ContainerID: id, OwnerUserID: owner,
		MaxSessions: 10, IdleTimeoutSeconds: 1800, MaxSessionSeconds: 86400, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tpl
}

func (x *switchFixture) container(t *testing.T, id string) routing.WorkloadContainer {
	t.Helper()
	c, err := x.e.routes.WorkloadContainer(x.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (x *switchFixture) switchRecord(t *testing.T, id string) routing.WorkloadImageSwitch {
	t.Helper()
	sw, err := x.e.routes.WorkloadImageSwitch(x.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return sw
}

func (x *switchFixture) apply(t *testing.T, principal auth.Token, version string, ids ...string) []WorkloadImageSwitchDTO {
	t.Helper()
	out, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, principal, ImageSwitchRequest{DefinitionIDs: ids, Name: testImageName, ToVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// switchJobs are the image copies onto serverID whose reason is switch.
func (x *switchFixture) switchJobs(t *testing.T, serverID string) []routing.StorageJob {
	t.Helper()
	jobs, err := x.e.routes.StorageJobsByTargetKind(x.e.ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(jobs, func(j routing.StorageJob) bool {
		snap, ok := parseStorageSnapshot(j)
		return !ok || snap.Reason != ImageCopyReasonSwitch
	})
}

func TestImageSwitchPreview(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	tpl := x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.definition(t, "wlc_two", x.wl2.ID, testImageRef("1"))
	x.readyOn(t, x.wl1.ID, "9")
	x.statuses[x.wl1.ID] = []WorkloadContainerStatus{{ID: "wlc_gen", State: "running"}}
	x.noteCaps(x.wl1.ID)
	if _, err := x.e.routes.CreateAgentSession(x.e.ctx, routing.AgentSession{
		ID: "ags_1", UserID: "usr_owner", TemplateID: tpl.ID, State: routing.AgentStateReady, CreatedAt: x.e.now, LastActivityAt: x.e.now,
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, x.system, ImageSwitchRequest{DefinitionIDs: []string{"wlc_gen", "wlc_agent", "wlc_two"}, Name: testImageName})
	if err != nil {
		t.Fatal(err)
	}
	want := []ImageSwitchPreviewDTO{
		{
			DefinitionID: "wlc_gen", DefinitionName: "Name wlc_gen", ServerID: x.wl1.ID, ServerName: x.wl1.Name,
			FromImage: testImageRef("1"), FromVersion: "2.16.1", ToImage: testImageRef("9"), ToVersion: "2.17.0",
			ReadyOnServer: true, LiveInstances: 1,
		},
		{
			DefinitionID: "wlc_agent", DefinitionName: "Agent wlc_agent", ServerID: x.wl1.ID, ServerName: x.wl1.Name,
			FromImage: testImageRef("1"), FromVersion: "2.16.1", ToImage: testImageRef("9"), ToVersion: "2.17.0",
			ReadyOnServer: true, LiveSessions: 1,
		},
		{
			DefinitionID: "wlc_two", DefinitionName: "Name wlc_two", ServerID: x.wl2.ID, ServerName: x.wl2.Name,
			FromImage: testImageRef("1"), FromVersion: "2.16.1", ToImage: testImageRef("9"), ToVersion: "2.17.0",
			WaitReason: ImageReasonNotReadyOnServer,
		},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("preview = %+v\nwant %+v", rows, want)
	}

	// An explicit older version, and the agent's allowlist refusing the name.
	x.verdicts[x.wl2.ID] = map[string]bool{testImageName: false}
	x.noteCaps(x.wl2.ID)
	rows, err = x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, x.system, ImageSwitchRequest{DefinitionIDs: []string{"wlc_two"}, Name: testImageName, ToVersion: "2.16.1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Refusal != ImageReasonNotAllowed || rows[0].ToVersion != "2.16.1" || rows[0].WaitReason != "" {
		t.Fatalf("refused preview = %+v", rows)
	}

	// Nothing was written.
	if sws, _ := x.e.routes.OpenWorkloadImageSwitches(x.e.ctx); len(sws) != 0 {
		t.Fatalf("a preview recorded %+v", sws)
	}
	for _, req := range []ImageSwitchRequest{
		{DefinitionIDs: []string{"wlc_gen"}, Name: testImageName, ToVersion: "9.9.9"},
		{DefinitionIDs: []string{"wlc_gen"}, Name: "unknown"},
	} {
		if _, err := x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, x.system, req); !errors.Is(err, ErrWorkloadImageNotFound) {
			t.Fatalf("%+v = %v", req, err)
		}
	}
	for _, req := range []ImageSwitchRequest{
		{Name: testImageName},
		{DefinitionIDs: make([]string, 65), Name: testImageName},
		{DefinitionIDs: []string{"wlc_gen"}, Name: "Bad Name"},
		{DefinitionIDs: []string{"wlc_gen"}, Name: testImageName, ToVersion: "../x"},
	} {
		if _, err := x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, x.system, req); !errors.Is(err, ErrWorkloadImageSwitchInvalid) {
			t.Fatalf("%+v = %v", req, err)
		}
	}
}

func TestImageSwitchAppliesWhenReady(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.readyOn(t, x.wl1.ID, "9")
	x.pushed = nil

	out := x.apply(t, x.owner, "", "wlc_gen", "wlc_agent")
	if len(out) != 2 {
		t.Fatalf("switches = %+v", out)
	}
	for _, sw := range out {
		if sw.State != routing.WorkloadImageSwitchApplied || sw.AppliedAt == nil || sw.Mode != routing.WorkloadImageSwitchManual ||
			sw.InitiatedBy != "usr_owner" || sw.FromImage != testImageRef("1") || sw.ToImage != testImageRef("9") ||
			sw.FromVersion != "2.16.1" || sw.ToVersion != "2.17.0" || sw.ImageName != testImageName || sw.ServerID != x.wl1.ID {
			t.Fatalf("switch = %+v", sw)
		}
		if c := x.container(t, sw.ContainerID); c.Image != testImageRef("9") {
			t.Fatalf("%s image = %s", c.ID, c.Image)
		}
	}
	if !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("pushes = %v", x.pushed)
	}
	if !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("dropped = %v, want the agent definition's sessions", x.dropped)
	}
	if jobs := x.switchJobs(t, x.wl1.ID); len(jobs) != 0 {
		t.Fatalf("a ready target queued copies %+v", jobs)
	}
	// A definition already on the target is left alone.
	if again := x.apply(t, x.owner, "", "wlc_gen"); len(again) != 0 {
		t.Fatalf("second apply = %+v", again)
	}
}

func TestImageSwitchQueuedUntilReady(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))

	out := x.apply(t, x.owner, "2.17.0", "wlc_gen")
	if len(out) != 1 || out[0].State != routing.WorkloadImageSwitchQueued || out[0].AppliedAt != nil {
		t.Fatalf("switch = %+v", out)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("1") {
		t.Fatalf("image changed early: %s", c.Image)
	}
	jobs := x.switchJobs(t, x.wl1.ID)
	if len(jobs) != 1 || jobs[0].InitiatedBy != imageRolloutPrincipal.UserID {
		t.Fatalf("switch copies = %+v", jobs)
	}
	if _, digest, _ := imageCopyVersion(jobs[0]); digest != imageDigest("9") {
		t.Fatalf("copy sends %s", digest)
	}

	// The copy is on its way: the pass applies nothing.
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	if sw := x.switchRecord(t, out[0].ID); sw.State != routing.WorkloadImageSwitchQueued {
		t.Fatalf("applied before ready: %+v", sw)
	}
	// Done, but the agent has not reported the image yet: still importing.
	if err := x.e.routes.FinishStorageJob(x.e.ctx, jobs[0].ID, routing.StorageJobDone, x.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	if sw := x.switchRecord(t, out[0].ID); sw.State != routing.WorkloadImageSwitchQueued {
		t.Fatalf("applied while importing: %+v", sw)
	}
	x.entries[x.wl1.ID] = []WorkloadImageEntry{{Image: testImageRef("9"), State: "present"}}
	x.noteCaps(x.wl1.ID)
	x.pushed = nil
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	sw := x.switchRecord(t, out[0].ID)
	if sw.State != routing.WorkloadImageSwitchApplied || sw.AppliedAt == nil || !sw.AppliedAt.Equal(x.e.now.Add(time.Minute)) {
		t.Fatalf("switch after ready = %+v", sw)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") || !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("image %s, pushes %v", c.Image, x.pushed)
	}
}

func TestImageSwitchRollback(t *testing.T) {
	x := newSwitchFixture(t)
	x.version(t, "spk_img3", "2.18.0", "8", x.e.now.Add(2*time.Hour))
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.readyOn(t, x.wl1.ID, "9")
	x.readyOn(t, x.wl1.ID, "8")

	first := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	second := x.apply(t, x.owner, "2.18.0", "wlc_gen")[0]
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, first.ID); !errors.Is(err, ErrWorkloadImageRollbackNotLatest) {
		t.Fatalf("rollback of an older switch = %v", err)
	}
	x.pushed = nil
	back, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Mode != routing.WorkloadImageSwitchRollback || back.State != routing.WorkloadImageSwitchApplied ||
		back.FromImage != testImageRef("8") || back.ToImage != testImageRef("9") || back.ToVersion != "2.17.0" {
		t.Fatalf("rollback = %+v", back)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") || !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("image %s, pushes %v", c.Image, x.pushed)
	}
	if sw := x.switchRecord(t, second.ID); sw.State != routing.WorkloadImageSwitchRolledBack {
		t.Fatalf("rolled back switch = %+v", sw)
	}
	// A rolled back switch is no longer the latest applied one.
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, second.ID); !errors.Is(err, ErrWorkloadImageRollbackNotLatest) {
		t.Fatalf("second rollback = %v", err)
	}
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, "wis_unknown"); !errors.Is(err, ErrWorkloadImageSwitchNotFound) {
		t.Fatalf("unknown switch = %v", err)
	}
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.member, back.ID); !errors.Is(err, ErrWorkloadImageSwitchNotFound) {
		t.Fatalf("a caller without the right = %v", err)
	}

	// A move from a registry image rolls back to that reference as is.
	x.definition(t, "wlc_reg", x.wl1.ID, testContainerImage)
	move := x.apply(t, x.owner, "", "wlc_reg")[0]
	if move.Mode != routing.WorkloadImageSwitchMove || move.FromVersion != "" || move.State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("move = %+v", move)
	}
	back, err = x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, move.ID)
	if err != nil || back.ToImage != testContainerImage {
		t.Fatalf("rollback of a move = %+v, %v", back, err)
	}
	if c := x.container(t, "wlc_reg"); c.Image != testContainerImage {
		t.Fatalf("image after the rollback of a move = %s", c.Image)
	}
}

func TestImageSwitchSupersedes(t *testing.T) {
	x := newSwitchFixture(t)
	x.version(t, "spk_img3", "2.18.0", "8", x.e.now.Add(2*time.Hour))
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))

	first := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	second := x.apply(t, x.owner, "2.18.0", "wlc_gen")[0]
	if sw := x.switchRecord(t, first.ID); sw.State != routing.WorkloadImageSwitchSuperseded {
		t.Fatalf("first = %+v", sw)
	}
	if sw := x.switchRecord(t, second.ID); sw.State != routing.WorkloadImageSwitchQueued {
		t.Fatalf("second = %+v", sw)
	}
	// Force acts on a switch waiting for idle only.
	if _, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, x.owner, second.ID); !errors.Is(err, ErrWorkloadImageSwitchNotWaiting) {
		t.Fatalf("force on a queued switch = %v", err)
	}
	// Deleting the definition cancels its open switch.
	if err := x.e.svc.DeleteWorkloadContainer(x.e.ctx, x.owner, "wlc_gen"); err != nil {
		t.Fatal(err)
	}
	if sw := x.switchRecord(t, second.ID); sw.State != routing.WorkloadImageSwitchCancelled {
		t.Fatalf("after the delete = %+v", sw)
	}
}

func TestImageSwitchForce(t *testing.T) {
	x := newSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	sw := routing.WorkloadImageSwitch{
		ID: "wis_wait", ContainerID: "wlc_agent", ServerID: x.wl1.ID, ImageName: testImageName,
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
		State: routing.WorkloadImageSwitchWaitingIdle, InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, sw); err != nil {
		t.Fatal(err)
	}
	if _, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, x.member, sw.ID); !errors.Is(err, ErrWorkloadImageSwitchNotFound) {
		t.Fatalf("a caller without the right = %v", err)
	}
	dto, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, x.owner, sw.ID)
	if err != nil || dto.State != routing.WorkloadImageSwitchApplied || dto.AppliedAt == nil {
		t.Fatalf("force = %+v, %v", dto, err)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") || !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
	}
}

func TestImageSwitchRights(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	// A personal template on wl1: the workload right on wl1 does not manage it.
	owner := "usr_member"
	x.agentDefinition(t, "wlc_own", x.wl1.ID, testImageRef("1"), &owner)
	cases := []struct {
		principal auth.Token
		id        string
	}{
		{x.member, "wlc_gen"},
		{x.owner, "wlc_own"},
		{x.owner, "wlc_unknown"},
	}
	for _, c := range cases {
		req := ImageSwitchRequest{DefinitionIDs: []string{c.id}, Name: testImageName}
		if _, err := x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, c.principal, req); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("preview %s by %s = %v", c.id, c.principal.UserID, err)
		}
		if _, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, c.principal, req); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("apply %s by %s = %v", c.id, c.principal.UserID, err)
		}
	}
	// The template's owner manages it, without any workload right.
	if _, err := x.e.svc.PreviewWorkloadImageSwitch(x.e.ctx, x.member, ImageSwitchRequest{DefinitionIDs: []string{"wlc_own"}, Name: testImageName}); err != nil {
		t.Fatalf("owner preview = %v", err)
	}
	if sws, _ := x.e.routes.OpenWorkloadImageSwitches(x.e.ctx); len(sws) != 0 {
		t.Fatalf("a refused apply recorded %+v", sws)
	}
}

// TestHeldImagesFromSwitches: an open switch holds its target as next, a
// definition's latest applied switch holds the version it left as rollback
// (only while the definition still runs the switch's target); a registry
// from-image, an older applied switch and another server's switch hold
// nothing.
func TestHeldImagesFromSwitches(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_va", "va", "a", f.hours(-1))
	f.ready(t, "spk_v1", "v1", "1", f.hours(0))
	f.ready(t, "spk_v2", "v2", "2", f.hours(1))
	f.definition(t, "wlc_one", f.wl1.ID, testImageRef("2"))
	f.definition(t, "wlc_reg", f.wl1.ID, testImageRef("2"))
	f.definition(t, "wlc_edit", f.wl1.ID, testImageRef("2"))
	f.definition(t, "wlc_far", f.wl2.ID, testImageRef("2"))
	at := func(m int) time.Time { return f.e.now.Add(time.Duration(m) * time.Minute) }
	for _, sw := range []routing.WorkloadImageSwitch{
		{ID: "wis_old", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("b"), ToImage: testImageRef("1"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		{ID: "wis_last", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("1"), ToImage: testImageRef("2"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(2)},
		{ID: "wis_open", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("2"), ToImage: testImageRef("a"), State: routing.WorkloadImageSwitchQueued, CreatedAt: at(3)},
		{ID: "wis_reg", ContainerID: "wlc_reg", ServerID: f.wl1.ID, FromImage: testContainerImage, ToImage: testImageRef("2"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		// The definition was edited since: the switch is no longer in effect.
		{ID: "wis_edit", ContainerID: "wlc_edit", ServerID: f.wl1.ID, FromImage: testImageRef("c"), ToImage: testImageRef("d"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		{ID: "wis_far", ContainerID: "wlc_far", ServerID: f.wl2.ID, FromImage: testImageRef("e"), ToImage: testImageRef("f"), State: routing.WorkloadImageSwitchQueued, CreatedAt: at(1)},
	} {
		sw.ImageName, sw.Mode, sw.UpdatedAt = testImageName, routing.WorkloadImageSwitchManual, sw.CreatedAt
		if err := f.e.routes.CreateWorkloadImageSwitch(f.e.ctx, sw); err != nil {
			t.Fatal(err)
		}
	}
	held, err := f.e.svc.heldImagesFor(f.e.ctx, f.wl1.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []AgentHeldImageDTO{
		{Image: testImageRef("1"), Reason: HeldReasonRollback},
		{Image: testImageRef("a"), Reason: HeldReasonNext},
	}
	slices.SortFunc(want, func(a, b AgentHeldImageDTO) int { return strings.Compare(a.Image, b.Image) })
	if !reflect.DeepEqual(held, want) {
		t.Fatalf("held = %+v, want %+v", held, want)
	}
}

// TestRetentionKeepsHeldImages: the oldest of four versions is beyond the
// three kept, but a definition's latest applied switch left it, so it is
// its rollback target and is kept.
func TestRetentionKeepsHeldImages(t *testing.T) {
	for _, held := range []bool{false, true} {
		f := newWorkloadImagesFixture(t)
		for v := 1; v <= 4; v++ {
			d := string(rune('0' + v))
			f.ready(t, "spk_v"+d, d, d, f.hours(v-10))
		}
		f.definition(t, "wlc_one", f.wl2.ID, testImageRef("4"))
		if held {
			if err := f.e.routes.CreateWorkloadImageSwitch(f.e.ctx, routing.WorkloadImageSwitch{
				ID: "wis_1", ContainerID: "wlc_one", ServerID: f.wl2.ID, ImageName: testImageName, FromImage: testImageRef("1"),
				ToImage: testImageRef("4"), Mode: routing.WorkloadImageSwitchManual, State: routing.WorkloadImageSwitchApplied,
				CreatedAt: f.e.now, UpdatedAt: f.e.now,
			}); err != nil {
				t.Fatal(err)
			}
		}
		f.e.svc.retainWorkloadImages(f.e.ctx, f.st.ID, testImageName)
		want := routing.StoragePackageDeleting
		if held {
			want = routing.StoragePackageReady
		}
		f.wantStates(t, want, "spk_v1")
		f.wantStates(t, routing.StoragePackageReady, "spk_v2", "spk_v3", "spk_v4")
	}
}

func TestImageAutoUpdateDefaults(t *testing.T) {
	x := newSwitchFixture(t)
	setAgentsModule(t, x.e.svc, true)
	x.e.svc.agentFeatures = fakeAgentFeatures{
		x.st.ID:  {AgentFeatureStorageRole, AgentFeatureStorageVersions, AgentFeatureStorageImages},
		x.wl1.ID: {AgentFeatureWorkloadRole, AgentFeatureStorageTarget, AgentFeatureWorkloadImages, AgentFeatureWorkloadMcp},
	}
	agent := func(slug, image string, auto *bool) AgentTemplateDTO {
		t.Helper()
		dto, err := x.e.svc.CreateAgentTemplate(x.e.ctx, x.owner, AgentTemplateInput{Slug: slug, ServerID: x.wl1.ID, Image: image, MemoryMB: 256, ImageAutoUpdate: auto})
		if err != nil {
			t.Fatal(err)
		}
		return dto
	}
	if dto := agent("from-catalog", testImageRef("9"), nil); !dto.Container.ImageAutoUpdate || !x.container(t, dto.ContainerID).ImageAutoUpdate {
		t.Fatalf("a catalog agent template = %+v", dto.Container)
	}
	if dto := agent("from-registry", testContainerImage, nil); dto.Container.ImageAutoUpdate {
		t.Fatalf("a registry agent template = %+v", dto.Container)
	}
	off := false
	if dto := agent("catalog-off", testImageRef("9"), &off); dto.Container.ImageAutoUpdate {
		t.Fatalf("an explicit off = %+v", dto.Container)
	}
	for _, typ := range []string{routing.WorkloadTypeGeneric, routing.WorkloadTypeMcp} {
		dto, err := x.e.svc.CreateWorkloadContainer(x.e.ctx, x.owner, WorkloadContainerRequest{
			Slug: "def-" + typ, ServerID: x.wl1.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual, WorkloadType: typ,
		})
		if err != nil {
			t.Fatal(err)
		}
		if dto.ImageAutoUpdate {
			t.Fatalf("a new %s definition = %+v", typ, dto)
		}
	}
	on := true
	dto, err := x.e.svc.CreateWorkloadContainer(x.e.ctx, x.owner, WorkloadContainerRequest{
		Slug: "def-on", ServerID: x.wl1.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual, ImageAutoUpdate: &on,
	})
	if err != nil || !dto.ImageAutoUpdate {
		t.Fatalf("explicit on = %+v, %v", dto, err)
	}
	// An update without the field keeps it; with it, it changes.
	upd, err := x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, dto.ID, WorkloadContainerRequest{
		Name: "renamed", ServerID: x.wl1.ID, Image: dto.Image, MemoryMB: 256, Mode: routing.WorkloadModeManual,
	})
	if err != nil || !upd.ImageAutoUpdate {
		t.Fatalf("update without the field = %+v, %v", upd, err)
	}
	upd, err = x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, dto.ID, WorkloadContainerRequest{
		ServerID: x.wl1.ID, Image: dto.Image, MemoryMB: 256, Mode: routing.WorkloadModeManual, ImageAutoUpdate: &off,
	})
	if err != nil || upd.ImageAutoUpdate {
		t.Fatalf("update with false = %+v, %v", upd, err)
	}
	tpl := agent("keep-auto", testImageRef("9"), nil)
	in := tpl.Input()
	in.ImageAutoUpdate = nil
	got, err := x.e.svc.UpdateAgentTemplate(x.e.ctx, x.owner, tpl.ID, in)
	if err != nil || !got.Container.ImageAutoUpdate {
		t.Fatalf("template update without the field = %+v, %v", got.Container, err)
	}
	// The first copy of a catalog image not ready on the server is queued.
	if jobs := x.switchJobs(t, x.wl1.ID); len(jobs) != 1 {
		t.Fatalf("switch copies = %+v", jobs)
	}
}

// TestImageEditorUpdateQueuesSwitch: an update to a catalog reference that
// is not ready keeps the stored image and records a queued switch; one that
// is ready is written and recorded as applied.
func TestImageEditorUpdateQueuesSwitch(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	req := WorkloadContainerRequest{Name: "n", ServerID: x.wl1.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
	dto, err := x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Image != testImageRef("1") || dto.Name != "n" {
		t.Fatalf("update = %+v", dto)
	}
	open, err := x.e.routes.OpenWorkloadImageSwitches(x.e.ctx)
	if err != nil || len(open) != 1 || open[0].ToImage != testImageRef("9") || open[0].Mode != routing.WorkloadImageSwitchManual ||
		open[0].InitiatedBy != "usr_owner" {
		t.Fatalf("open switches = %+v, %v", open, err)
	}
	if jobs := x.switchJobs(t, x.wl1.ID); len(jobs) != 1 {
		t.Fatalf("switch copies = %+v", jobs)
	}
	// Once ready, the editor writes the image at once and records the switch.
	x.entries[x.wl1.ID] = []WorkloadImageEntry{{Image: testImageRef("9"), State: "present"}}
	x.noteCaps(x.wl1.ID)
	if err := x.e.routes.FinishStorageJob(x.e.ctx, x.switchJobs(t, x.wl1.ID)[0].ID, routing.StorageJobDone, x.e.now, "", "", ""); err != nil {
		t.Fatal(err)
	}
	dto, err = x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req)
	if err != nil || dto.Image != testImageRef("9") {
		t.Fatalf("update when ready = %+v, %v", dto, err)
	}
	if sw := x.switchRecord(t, open[0].ID); sw.State != routing.WorkloadImageSwitchSuperseded {
		t.Fatalf("the queued switch = %+v", sw)
	}
	list, _ := x.e.routes.WorkloadImageSwitchesByContainer(x.e.ctx, "wlc_gen")
	if len(list) != 2 || list[0].State != routing.WorkloadImageSwitchApplied || list[0].FromImage != testImageRef("1") {
		t.Fatalf("switches = %+v", list)
	}
}

func TestNewAgentTemplateDefaultsToLatestAgentCodex(t *testing.T) {
	x := newSwitchFixture(t)
	setAgentsModule(t, x.e.svc, true)
	dto, err := x.e.svc.CreateAgentTemplate(x.e.ctx, x.owner, AgentTemplateInput{Slug: "codex", ServerID: x.wl1.ID, MemoryMB: 256})
	if err != nil {
		t.Fatal(err)
	}
	if dto.Container.Image != testImageRef("9") || !dto.Container.ImageAutoUpdate {
		t.Fatalf("container = %+v", dto.Container)
	}

	// Without an agent-codex in the catalog the image stays required.
	y := newWorkloadImagesFixture(t)
	setAgentsModule(t, y.e.svc, true)
	if _, err := y.e.svc.CreateAgentTemplate(y.e.ctx, y.owner, AgentTemplateInput{Slug: "codex", ServerID: y.wl1.ID, MemoryMB: 256}); !errors.Is(err, ErrContainerImageDigestRequired) {
		t.Fatalf("without a catalog = %v", err)
	}
}

func TestImageMoveCandidate(t *testing.T) {
	names := []string{"agent-codex", "my-tool"}
	sha := "@sha256:" + strings.Repeat("a", 64)
	for _, c := range []struct {
		image, want string
	}{
		{"ghcr.io/x/op-agent-codex" + sha, "agent-codex"},
		{"reg/agent-codex" + sha, "agent-codex"},
		{"reg.example.test:5000/team/my-tool:1.2" + sha, "my-tool"},
		{"agent-codex" + sha, "agent-codex"},
		{"reg/other" + sha, ""},
		{"reg/op-other" + sha, ""},
		{"reg/xop-agent-codex" + sha, ""},
	} {
		got, ok := imageMoveCandidate(c.image, names)
		if got != c.want || ok != (c.want != "") {
			t.Fatalf("%s = %q %v, want %q", c.image, got, ok, c.want)
		}
	}
}

func TestImageHintsOnDefinitions(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_old", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_new", x.wl1.ID, testImageRef("9"))
	x.definition(t, "wlc_reg", x.wl1.ID, "ghcr.io/x/op-agent-codex@sha256:"+strings.Repeat("b", 64))
	x.definition(t, "wlc_other", x.wl1.ID, testContainerImage)
	x.readyOn(t, x.wl1.ID, "9")
	list, err := x.e.svc.ListWorkloadContainers(x.e.ctx, x.owner)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]WorkloadContainerDTO{}
	for _, d := range list {
		by[d.ID] = d
	}
	want := WorkloadImageHintDTO{Name: testImageName, CurrentVersion: "2.16.1", LatestVersion: "2.17.0", LatestReference: testImageRef("9"), ReadyOnServer: true}
	if h := by["wlc_old"].ImageUpdate; h == nil || *h != want || by["wlc_old"].ImageMove != nil {
		t.Fatalf("old = %+v %+v", h, by["wlc_old"].ImageMove)
	}
	if by["wlc_new"].ImageUpdate != nil || by["wlc_new"].ImageMove != nil {
		t.Fatalf("new = %+v", by["wlc_new"])
	}
	wantMove := WorkloadImageMoveDTO{Name: testImageName, LatestVersion: "2.17.0", LatestReference: testImageRef("9")}
	if m := by["wlc_reg"].ImageMove; m == nil || *m != wantMove || by["wlc_reg"].ImageUpdate != nil {
		t.Fatalf("registry = %+v", by["wlc_reg"])
	}
	if by["wlc_other"].ImageUpdate != nil || by["wlc_other"].ImageMove != nil {
		t.Fatalf("other = %+v", by["wlc_other"])
	}
}

func TestImageChoicesNeedNoStorageRight(t *testing.T) {
	x := newSwitchFixture(t)
	// A workload manager of wl2 who reads no storage server.
	x.e.createUser("usr_wlonly", "admin")
	if err := x.e.routes.SetServerOwners(x.e.ctx, x.wl2.ID, []string{"usr_wlonly"}); err != nil {
		t.Fatal(err)
	}
	wlOnly := token("usr_wlonly")
	if list, err := x.e.svc.WorkloadImages(x.e.ctx, wlOnly); err != nil || len(list) != 0 {
		t.Fatalf("catalog = %+v, %v", list, err)
	}
	choices, err := x.e.svc.WorkloadImageChoices(x.e.ctx, wlOnly)
	if err != nil {
		t.Fatal(err)
	}
	want := []WorkloadImageChoiceDTO{{Name: testImageName, Versions: []WorkloadImageChoiceVersionDTO{
		{Version: "2.17.0", Reference: testImageRef("9"), BuiltAt: x.e.now.Add(time.Hour), Latest: true},
		{Version: "2.16.1", Reference: testImageRef("1"), BuiltAt: x.e.now},
	}}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices = %+v\nwant %+v", choices, want)
	}
	setWorkloadModule(t, x.e.svc, false)
	if _, err := x.e.svc.WorkloadImageChoices(x.e.ctx, wlOnly); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("module off = %v", err)
	}
}
