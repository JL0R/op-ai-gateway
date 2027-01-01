// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strings"
	"sync"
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
	// usable marks the servers whose sample reports Docker usable.
	usable map[string]bool
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	x := &switchFixture{
		rolloutFixture: newRolloutFixture(t),
		entries:        map[string][]WorkloadImageEntry{}, verdicts: map[string]map[string]bool{},
		statuses: map[string][]WorkloadContainerStatus{}, usable: map[string]bool{},
	}
	x.e.svc.SetAgentInstancesDroppedHook(func(id string, _ bool) { x.dropped = append(x.dropped, id) })
	x.version(t, "spk_img2", "2.17.0", "9", x.e.now.Add(time.Hour))
	// The clock stays frozen: the latest applied switch is well defined with
	// equal timestamps too (imageSwitchAppliedLater).
	x.e.svc.clock = func() time.Time { return x.e.now }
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
	caps := &WorkloadCaps{
		Images:     &WorkloadImageReport{Entries: x.entries[serverID], Verdicts: x.verdicts[serverID]},
		Containers: x.statuses[serverID],
	}
	if x.usable[serverID] {
		caps.Docker = &WorkloadKindCaps{Allowed: true, Available: true}
	}
	x.e.svc.NoteWorkloadCaps(serverID, caps)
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
			DefinitionID: "wlc_gen", DefinitionName: "Name wlc_gen", WorkloadType: routing.WorkloadTypeGeneric, ServerID: x.wl1.ID, ServerName: x.wl1.Name,
			FromImage: testImageRef("1"), FromVersion: "2.16.1", ToImage: testImageRef("9"), ToVersion: "2.17.0",
			ReadyOnServer: true, LiveInstances: 1,
		},
		{
			DefinitionID: "wlc_agent", DefinitionName: "Agent wlc_agent", WorkloadType: routing.WorkloadTypeAgent, ServerID: x.wl1.ID, ServerName: x.wl1.Name,
			FromImage: testImageRef("1"), FromVersion: "2.16.1", ToImage: testImageRef("9"), ToVersion: "2.17.0",
			ReadyOnServer: true, LiveSessions: 1,
		},
		{
			DefinitionID: "wlc_two", DefinitionName: "Name wlc_two", WorkloadType: routing.WorkloadTypeGeneric, ServerID: x.wl2.ID, ServerName: x.wl2.Name,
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
	// "Switch now" never applies a target that is not ready on the server.
	if _, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, x.owner, sw.ID); !errors.Is(err, ErrWorkloadImageSwitchNotReady) {
		t.Fatalf("force of a target not ready = %v", err)
	}
	x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchWaitingIdle)
	x.readyOn(t, x.wl1.ID, "9")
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
// (only while the definition still runs the switch's target on the
// switch's server); a registry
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
	f.definition(t, "wlc_moved", f.wl1.ID, testImageRef("2"))
	at := func(m int) time.Time { return f.e.now.Add(time.Duration(m) * time.Minute) }
	for _, sw := range []routing.WorkloadImageSwitch{
		{ID: "wis_old", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("b"), ToImage: testImageRef("1"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		{ID: "wis_last", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("1"), ToImage: testImageRef("2"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(2)},
		{ID: "wis_open", ContainerID: "wlc_one", ServerID: f.wl1.ID, FromImage: testImageRef("2"), ToImage: testImageRef("a"), State: routing.WorkloadImageSwitchQueued, CreatedAt: at(3)},
		{ID: "wis_reg", ContainerID: "wlc_reg", ServerID: f.wl1.ID, FromImage: testContainerImage, ToImage: testImageRef("2"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		// The definition was edited since: the switch is no longer in effect.
		{ID: "wis_edit", ContainerID: "wlc_edit", ServerID: f.wl1.ID, FromImage: testImageRef("c"), ToImage: testImageRef("d"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
		{ID: "wis_far", ContainerID: "wlc_far", ServerID: f.wl2.ID, FromImage: testImageRef("e"), ToImage: testImageRef("f"), State: routing.WorkloadImageSwitchQueued, CreatedAt: at(1)},
		// Applied on wl2; an editor moved the definition to wl1 since, with
		// the same image: a rollback is refused, so nothing is held.
		{ID: "wis_moved", ContainerID: "wlc_moved", ServerID: f.wl2.ID, FromImage: testImageRef("g"), ToImage: testImageRef("2"), State: routing.WorkloadImageSwitchApplied, CreatedAt: at(1)},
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
	latest, ok, err := x.e.svc.latestAppliedImageSwitch(x.e.ctx, "wlc_gen")
	if len(list) != 2 || err != nil || !ok || latest.ID == open[0].ID || latest.FromImage != testImageRef("1") || latest.ToImage != testImageRef("9") {
		t.Fatalf("switches = %+v, latest %+v", list, latest)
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

// queuedSwitch stores a queued manual switch of the definition id on
// serverID from the image from to the version imageDigest(to).
func (x *switchFixture) queuedSwitch(t *testing.T, swID, id, serverID, from, to string) {
	t.Helper()
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: swID, ContainerID: id, ServerID: serverID, ImageName: testImageName, FromImage: from, ToImage: testImageRef(to),
		Mode: routing.WorkloadImageSwitchManual, State: routing.WorkloadImageSwitchQueued, InitiatedBy: "usr_owner",
		CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}); err != nil {
		t.Fatal(err)
	}
}

// wantSwitchState fails unless the switch id is in state.
func (x *switchFixture) wantSwitchState(t *testing.T, id, state string) {
	t.Helper()
	if sw := x.switchRecord(t, id); sw.State != state {
		t.Fatalf("switch %s = %+v, want %s", id, sw, state)
	}
}

// TestImageSwitchEditorSaveRacesQueuedPass: an editor save of another field
// and the queued pass run at the same time. Whichever runs first, the
// definition ends on the image its latest applied switch wrote: the save
// never writes back the image the pass replaced, and the pass never applies
// a switch whose from-image the save replaced.
func TestImageSwitchEditorSaveRacesQueuedPass(t *testing.T) {
	for i := range 20 {
		x := newSwitchFixture(t)
		var mu sync.Mutex
		x.e.svc.SetWorkloadContainerDocumentChangedHook(func(id string) { mu.Lock(); x.pushed = append(x.pushed, id); mu.Unlock() })
		x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
		x.queuedSwitch(t, "wis_q", "wlc_gen", x.wl1.ID, testImageRef("1"), "9")
		x.readyOn(t, x.wl1.ID, "9")
		// 2.16.1 is ready too: a save after the pass asks for it explicitly
		// and writes it at once.
		x.readyOn(t, x.wl1.ID, "1")
		req := WorkloadContainerRequest{Name: "renamed", ServerID: x.wl1.ID, Image: testImageRef("1"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Go(func() { _, errs[0] = x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req) })
		wg.Go(func() { errs[1] = x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now) })
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		c := x.container(t, "wlc_gen")
		latest, ok, err := x.e.svc.latestAppliedImageSwitch(x.e.ctx, "wlc_gen")
		if err != nil || !ok || latest.ToImage != c.Image || c.Name != "renamed" {
			t.Fatalf("run %d: image %s, latest applied %+v, %v", i, c.Image, latest, err)
		}
		if open, _ := x.e.routes.OpenWorkloadImageSwitches(x.e.ctx); len(open) != 0 {
			t.Fatalf("run %d: open switches %+v", i, open)
		}
	}
}

// TestImageSwitchTwoOpenSwitches: two queued switches of one definition
// (left by an older writer) both become ready. The pass applies one; the
// other's from-image is gone then, so it is superseded, not applied on top.
func TestImageSwitchTwoOpenSwitches(t *testing.T) {
	x := newSwitchFixture(t)
	x.version(t, "spk_img3", "2.18.0", "8", x.e.now.Add(2*time.Hour))
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.queuedSwitch(t, "wis_a", "wlc_gen", x.wl1.ID, testImageRef("1"), "9")
	x.queuedSwitch(t, "wis_b", "wlc_gen", x.wl1.ID, testImageRef("1"), "8")
	x.readyOn(t, x.wl1.ID, "9")
	x.readyOn(t, x.wl1.ID, "8")
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	a, b := x.switchRecord(t, "wis_a"), x.switchRecord(t, "wis_b")
	applied, other := a, b
	if b.State == routing.WorkloadImageSwitchApplied {
		applied, other = b, a
	}
	if applied.State != routing.WorkloadImageSwitchApplied || other.State != routing.WorkloadImageSwitchSuperseded {
		t.Fatalf("switches = %+v, %+v", a, b)
	}
	if c := x.container(t, "wlc_gen"); c.Image != applied.ToImage {
		t.Fatalf("image %s, applied %+v", c.Image, applied)
	}
}

// TestImageSwitchQueuedPassChecksTheDefinition: the pass cancels the switch
// of a definition that is gone, supersedes one whose definition moved to
// another server or runs another image now, and queues the copy again of a
// target with no state on the server.
func TestImageSwitchQueuedPassChecksTheDefinition(t *testing.T) {
	x := newSwitchFixture(t)
	x.readyOn(t, x.wl1.ID, "9")
	x.definition(t, "wlc_gone", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_moved", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_edited", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_nocopy", x.wl2.ID, testImageRef("1"))
	for _, id := range []string{"wlc_gone", "wlc_moved", "wlc_edited"} {
		x.queuedSwitch(t, "wis_"+id, id, x.wl1.ID, testImageRef("1"), "9")
	}
	x.queuedSwitch(t, "wis_wlc_nocopy", "wlc_nocopy", x.wl2.ID, testImageRef("1"), "9")
	// Writers outside the portal's editors: the store directly.
	if err := x.e.routes.DeleteWorkloadContainer(x.e.ctx, "wlc_gone"); err != nil {
		t.Fatal(err)
	}
	moved := x.container(t, "wlc_moved")
	moved.ServerID = x.wl2.ID
	edited := x.container(t, "wlc_edited")
	edited.Image = testContainerImage
	for _, c := range []routing.WorkloadContainer{moved, edited} {
		if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	x.wantSwitchState(t, "wis_wlc_gone", routing.WorkloadImageSwitchCancelled)
	x.wantSwitchState(t, "wis_wlc_moved", routing.WorkloadImageSwitchSuperseded)
	x.wantSwitchState(t, "wis_wlc_edited", routing.WorkloadImageSwitchSuperseded)
	x.wantSwitchState(t, "wis_wlc_nocopy", routing.WorkloadImageSwitchQueued)
	if c := x.container(t, "wlc_edited"); c.Image != testContainerImage {
		t.Fatalf("the pass overwrote an edit: %s", c.Image)
	}
	if jobs := x.switchJobs(t, x.wl2.ID); len(jobs) != 1 {
		t.Fatalf("re-queued copies = %+v", jobs)
	}
}

// TestImageSwitchRollbackWaitsForItsImage: a rollback to a catalog version
// that is not ready on the server is queued with its copy and applied by the
// pass once ready; the switch it reverses is rolled back then.
func TestImageSwitchRollbackWaitsForItsImage(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.readyOn(t, x.wl1.ID, "9")
	first := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	back, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, first.ID)
	if err != nil || back.State != routing.WorkloadImageSwitchQueued || back.ToImage != testImageRef("1") || back.Mode != routing.WorkloadImageSwitchRollback {
		t.Fatalf("rollback = %+v, %v", back, err)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") {
		t.Fatalf("rolled back before ready: %s", c.Image)
	}
	jobs := x.switchJobs(t, x.wl1.ID)
	if len(jobs) != 1 {
		t.Fatalf("switch copies = %+v", jobs)
	}
	if _, digest, _ := imageCopyVersion(jobs[0]); digest != imageDigest("1") {
		t.Fatalf("copy sends %s", digest)
	}
	x.wantSwitchState(t, first.ID, routing.WorkloadImageSwitchApplied)
	x.readyOn(t, x.wl1.ID, "1")
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	x.wantSwitchState(t, back.ID, routing.WorkloadImageSwitchApplied)
	x.wantSwitchState(t, first.ID, routing.WorkloadImageSwitchRolledBack)
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("1") {
		t.Fatalf("image after the rollback = %s", c.Image)
	}
	// A rollback to a registry image needs no copy: applied at once.
	x.definition(t, "wlc_reg", x.wl1.ID, testContainerImage)
	move := x.apply(t, x.owner, "", "wlc_reg")[0]
	back, err = x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, move.ID)
	if err != nil || back.State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("registry rollback = %+v, %v", back, err)
	}
}

// TestImageSwitchToTheRunningVersion: applying the version a definition runs
// supersedes its open switch and records nothing else.
func TestImageSwitchToTheRunningVersion(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	queued := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	if out := x.apply(t, x.owner, "2.16.1", "wlc_gen"); len(out) != 0 {
		t.Fatalf("apply to the running version = %+v", out)
	}
	x.wantSwitchState(t, queued.ID, routing.WorkloadImageSwitchSuperseded)
	if list, _ := x.e.routes.WorkloadImageSwitchesByContainer(x.e.ctx, "wlc_gen"); len(list) != 1 {
		t.Fatalf("switches = %+v", list)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("1") {
		t.Fatalf("image = %s", c.Image)
	}
}

// TestLatestAppliedSwitchOnDefinitions: a definition's DTO carries its latest
// applied switch while it is in effect, and none once an editor moved the
// definition to another server (the rollback hold goes with it).
func TestLatestAppliedSwitchOnDefinitions(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	dto, err := x.e.svc.reloadContainerDTO(x.e.ctx, x.owner, "wlc_gen")
	if err != nil || dto.LatestAppliedSwitch != nil {
		t.Fatalf("before any switch = %+v, %v", dto.LatestAppliedSwitch, err)
	}
	x.readyOn(t, x.wl1.ID, "9")
	sw := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	dto, err = x.e.svc.reloadContainerDTO(x.e.ctx, x.owner, "wlc_gen")
	want := &WorkloadImageSwitchRefDTO{
		ID: sw.ID, Mode: routing.WorkloadImageSwitchManual, FromVersion: "2.16.1", ToVersion: "2.17.0",
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), AppliedAt: sw.AppliedAt,
	}
	if err != nil || !reflect.DeepEqual(dto.LatestAppliedSwitch, want) {
		t.Fatalf("latest applied = %+v, %v", dto.LatestAppliedSwitch, err)
	}
	// The owner manages both servers, so the editor may move the definition.
	if err := x.e.routes.SetServerOwners(x.e.ctx, x.wl2.ID, []string{"usr_owner"}); err != nil {
		t.Fatal(err)
	}
	req := WorkloadContainerRequest{Name: "n", ServerID: x.wl2.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
	if dto, err = x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req); err != nil || dto.LatestAppliedSwitch != nil {
		t.Fatalf("after a move = %+v, %v", dto.LatestAppliedSwitch, err)
	}
	// The move keeps the image, so it records no switch; the image's first
	// copy onto the new server is queued.
	if jobs := x.switchJobs(t, x.wl2.ID); len(jobs) != 1 {
		t.Fatalf("copies onto the new server = %+v", jobs)
	}
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, sw.ID); !errors.Is(err, ErrWorkloadImageRollbackNotLatest) {
		t.Fatalf("rollback after a move = %v", err)
	}
}

// TestImageSwitchTemplateRights: rollback and force on an agent template go
// by template management: the server's manager on an operator template, the
// owner alone on a personal one.
func TestImageSwitchTemplateRights(t *testing.T) {
	x := newSwitchFixture(t)
	x.readyOn(t, x.wl1.ID, "9")
	x.readyOn(t, x.wl1.ID, "1")
	owner := "usr_member"
	x.agentDefinition(t, "wlc_op", x.wl1.ID, testImageRef("1"), nil)
	x.agentDefinition(t, "wlc_own", x.wl1.ID, testImageRef("1"), &owner)
	for _, c := range []struct {
		id             string
		manager, other auth.Token
	}{
		{"wlc_op", x.owner, x.member},
		{"wlc_own", x.member, x.owner},
	} {
		sw := x.apply(t, c.manager, "2.17.0", c.id)[0]
		if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, c.other, sw.ID); !errors.Is(err, ErrWorkloadImageSwitchNotFound) {
			t.Fatalf("rollback of %s by %s = %v", c.id, c.other.UserID, err)
		}
		if back, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, c.manager, sw.ID); err != nil || back.State != routing.WorkloadImageSwitchApplied {
			t.Fatalf("rollback of %s by %s = %+v, %v", c.id, c.manager.UserID, back, err)
		}
		wait := routing.WorkloadImageSwitch{
			ID: "wis_wait_" + c.id, ContainerID: c.id, ServerID: x.wl1.ID, ImageName: testImageName,
			FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
			State: routing.WorkloadImageSwitchWaitingIdle, InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now, UpdatedAt: x.e.now,
		}
		if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, wait); err != nil {
			t.Fatal(err)
		}
		if _, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, c.other, wait.ID); !errors.Is(err, ErrWorkloadImageSwitchNotFound) {
			t.Fatalf("force of %s by %s = %v", c.id, c.other.UserID, err)
		}
		if dto, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, c.manager, wait.ID); err != nil || dto.State != routing.WorkloadImageSwitchApplied {
			t.Fatalf("force of %s by %s = %+v, %v", c.id, c.manager.UserID, dto, err)
		}
	}
}

// TestImageSwitchForceSupersedesAStaleSwitch: a switch waiting for idle whose
// definition was changed since is superseded by force, not applied.
func TestImageSwitchForceSupersedesAStaleSwitch(t *testing.T) {
	x := newSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	wait := routing.WorkloadImageSwitch{
		ID: "wis_wait", ContainerID: "wlc_gen", ServerID: x.wl1.ID, ImageName: testImageName,
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
		State: routing.WorkloadImageSwitchWaitingIdle, InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, wait); err != nil {
		t.Fatal(err)
	}
	c := x.container(t, "wlc_gen")
	c.Image = testContainerImage
	if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
		t.Fatal(err)
	}
	dto, err := x.e.svc.ForceWorkloadImageSwitch(x.e.ctx, x.owner, wait.ID)
	if err != nil || dto.State != routing.WorkloadImageSwitchSuperseded {
		t.Fatalf("force = %+v, %v", dto, err)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testContainerImage {
		t.Fatalf("image = %s", c.Image)
	}
}

// TestImageSwitchAppliedLater: the later AppliedAt wins, then the later
// UpdatedAt, then the later CreatedAt, then the greater id.
func TestImageSwitchAppliedLater(t *testing.T) {
	t0 := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Microsecond)
	sw := func(id string, applied, updated, created time.Time) routing.WorkloadImageSwitch {
		return routing.WorkloadImageSwitch{ID: id, AppliedAt: &applied, UpdatedAt: updated, CreatedAt: created}
	}
	for _, c := range []struct {
		name  string
		later routing.WorkloadImageSwitch
		than  routing.WorkloadImageSwitch
	}{
		{"applied", sw("wis_a", t1, t0, t0), sw("wis_b", t0, t1, t1)},
		{"updated", sw("wis_a", t0, t1, t0), sw("wis_b", t0, t0, t1)},
		{"created", sw("wis_a", t0, t0, t1), sw("wis_b", t0, t0, t0)},
		{"id", sw("wis_b", t0, t0, t0), sw("wis_a", t0, t0, t0)},
		{"applied over none", sw("wis_a", t0, t0, t0), routing.WorkloadImageSwitch{ID: "wis_b", UpdatedAt: t1, CreatedAt: t1}},
	} {
		if !imageSwitchAppliedLater(c.later, c.than) || imageSwitchAppliedLater(c.than, c.later) {
			t.Fatalf("%s: order is wrong", c.name)
		}
	}
}

// appliedRecordFailingStore fails every record of a switch as applied while
// fail is set: the definition's image is written, its switch stays open.
type appliedRecordFailingStore struct {
	routing.Store
	fail bool
}

func (f *appliedRecordFailingStore) UpdateWorkloadImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	if f.fail && sw.State == routing.WorkloadImageSwitchApplied {
		return errTestStore
	}
	return f.Store.UpdateWorkloadImageSwitch(ctx, sw)
}

// TestImageSwitchRecoversALostAppliedRecord: a switch whose image was
// written but whose applied record was lost (the store failed, or the
// gateway stopped, between the two writes) is recorded applied by the next
// pass, not superseded, so it keeps its rollback and its rollback hold
// (final review A-M1). An agent definition's is recorded without waiting for
// idle: nothing is written again.
func TestImageSwitchRecoversALostAppliedRecord(t *testing.T) {
	t.Run("manual switch of a generic definition", func(t *testing.T) {
		x := newSwitchFixture(t)
		x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
		x.readyOn(t, x.wl1.ID, "1")
		x.readyOn(t, x.wl1.ID, "9")
		store := &appliedRecordFailingStore{Store: x.e.svc.routes, fail: true}
		x.e.svc.routes = store
		if _, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, x.owner, ImageSwitchRequest{
			DefinitionIDs: []string{"wlc_gen"}, Name: testImageName, ToVersion: "2.17.0",
		}); !errors.Is(err, errTestStore) {
			t.Fatalf("apply = %v", err)
		}
		sw := x.onlySwitch(t, "wlc_gen")
		if sw.State != routing.WorkloadImageSwitchQueued || x.container(t, "wlc_gen").Image != testImageRef("9") {
			t.Fatalf("after the failed record: switch %+v, image %s", sw, x.container(t, "wlc_gen").Image)
		}
		store.fail = false
		if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		held, err := x.e.svc.heldImagesFor(x.e.ctx, x.wl1.ID)
		if err != nil || !slices.Contains(held, AgentHeldImageDTO{Image: testImageRef("1"), Reason: HeldReasonRollback}) {
			t.Fatalf("held images = %+v, %v", held, err)
		}
		if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, sw.ID); err != nil {
			t.Fatalf("rollback of the recovered switch: %v", err)
		}
	})
	t.Run("agent definition with a live session", func(t *testing.T) {
		x, g := newAutoSwitchFixture(t)
		x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
		x.queuedSwitch(t, "wis_lost", "wlc_agent", x.wl1.ID, testImageRef("1"), "9")
		x.readyOn(t, x.wl1.ID, "9")
		c := x.container(t, "wlc_agent")
		c.Image = testImageRef("9")
		if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
			t.Fatal(err)
		}
		g.setLive("wlc_agent", true)
		if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		x.wantSwitchState(t, "wis_lost", routing.WorkloadImageSwitchApplied)
		if len(g.calls) != 0 || len(x.dropped) != 0 {
			t.Fatalf("gate calls %v, dropped %v", g.calls, x.dropped)
		}
	})
}

// TestImageEditorMoveWithAPendingImage: a move to another server together
// with a change to a catalog image not ready there writes the requested
// image when the old one is not ready there either, and queues its copy; a
// move whose old image is ready on the new server keeps it and queues the
// switch (final review A-M3).
func TestImageEditorMoveWithAPendingImage(t *testing.T) {
	for _, oldReady := range []bool{false, true} {
		t.Run(map[bool]string{false: "old image not on the new server", true: "old image on the new server"}[oldReady], func(t *testing.T) {
			x := newSwitchFixture(t)
			if err := x.e.routes.SetServerOwners(x.e.ctx, x.wl2.ID, []string{"usr_owner"}); err != nil {
				t.Fatal(err)
			}
			x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
			x.readyOn(t, x.wl1.ID, "1")
			if oldReady {
				x.readyOn(t, x.wl2.ID, "1")
			}
			req := WorkloadContainerRequest{Name: "n", ServerID: x.wl2.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
			dto, err := x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.owner, "wlc_gen", req)
			if err != nil {
				t.Fatal(err)
			}
			sw := x.onlySwitch(t, "wlc_gen")
			var copied []string
			for _, j := range x.switchJobs(t, x.wl2.ID) {
				_, digest, _ := imageCopyVersion(j)
				copied = append(copied, digest)
			}
			if oldReady {
				if dto.Image != testImageRef("1") || sw.State != routing.WorkloadImageSwitchQueued || !slices.Equal(copied, []string{imageDigest("9")}) {
					t.Fatalf("image %s, switch %+v, copies %v", dto.Image, sw, copied)
				}
				return
			}
			if dto.Image != testImageRef("9") || sw.State != routing.WorkloadImageSwitchApplied || sw.ServerID != x.wl2.ID ||
				!slices.Equal(copied, []string{imageDigest("9")}) {
				t.Fatalf("image %s, switch %+v, copies %v", dto.Image, sw, copied)
			}
		})
	}
}

// TestImageSwitchSetsAutoUpdate: a switch request with image_auto_update set
// also sets the auto-update of each definition it switches, a move off a
// registry image included, and of one already on the target; without it
// each definition keeps its setting (final review D-I3).
func TestImageSwitchSetsAutoUpdate(t *testing.T) {
	x := newSwitchFixture(t)
	x.readyOn(t, x.wl1.ID, "9")
	x.definition(t, "wlc_reg", x.wl1.ID, testContainerImage)
	x.definition(t, "wlc_on", x.wl1.ID, testImageRef("9"))
	x.definition(t, "wlc_keep", x.wl1.ID, testContainerImage)
	on := true
	out, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, x.owner, ImageSwitchRequest{
		DefinitionIDs: []string{"wlc_reg", "wlc_on"}, Name: testImageName, ImageAutoUpdate: &on,
	})
	if err != nil || len(out) != 1 || out[0].Mode != routing.WorkloadImageSwitchMove || out[0].State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("switches = %+v, %v", out, err)
	}
	for _, id := range []string{"wlc_reg", "wlc_on"} {
		if c := x.container(t, id); !c.ImageAutoUpdate {
			t.Fatalf("%s: auto-update off after the switch", id)
		}
	}
	x.apply(t, x.owner, "", "wlc_keep")
	if c := x.container(t, "wlc_keep"); c.ImageAutoUpdate || c.Image != testImageRef("9") {
		t.Fatalf("without the field: %+v", c)
	}
}

// TestImageSwitchAutoUpdateToggleKeepsOpenSwitches: a request to the
// version a definition runs with image_auto_update set (the catalog's
// toggle) changes only the flag: a generic switch waiting for idle with its
// image written and a queued manual switch elsewhere stay open, and a
// refusal of the target on the server does not hold the flag back. Without
// the flag, choosing the running version again still supersedes a switch
// heading elsewhere but keeps the written one (fix wave re-review N1).
func TestImageSwitchAutoUpdateToggleKeepsOpenSwitches(t *testing.T) {
	x := newSwitchFixture(t)
	x.readyOn(t, x.wl1.ID, "9")
	x.definition(t, "wlc_idle", x.wl1.ID, testImageRef("9"))
	x.autoUpdate(t, "wlc_idle")
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_idle", ContainerID: "wlc_idle", ServerID: x.wl1.ID, ImageName: testImageName,
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
		State: routing.WorkloadImageSwitchWaitingIdle, InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}); err != nil {
		t.Fatal(err)
	}
	x.definition(t, "wlc_q", x.wl1.ID, testImageRef("1"))
	x.queuedSwitch(t, "wis_q", "wlc_q", x.wl1.ID, testImageRef("1"), "9")
	toggle := func(id, version string, on bool) {
		t.Helper()
		out, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, x.owner, ImageSwitchRequest{
			DefinitionIDs: []string{id}, Name: testImageName, ToVersion: version, ImageAutoUpdate: &on,
		})
		if err != nil || len(out) != 0 {
			t.Fatalf("toggle %s = %+v, %v", id, out, err)
		}
		if c := x.container(t, id); c.ImageAutoUpdate != on {
			t.Fatalf("%s auto-update = %v, want %v", id, c.ImageAutoUpdate, on)
		}
	}

	toggle("wlc_idle", "2.17.0", false)
	x.wantSwitchState(t, "wis_idle", routing.WorkloadImageSwitchWaitingIdle)
	toggle("wlc_q", "2.16.1", true)
	x.wantSwitchState(t, "wis_q", routing.WorkloadImageSwitchQueued)

	// The server refuses the image now: the toggle still sets the flag.
	x.verdicts[x.wl1.ID] = map[string]bool{testImageName: false}
	x.noteCaps(x.wl1.ID)
	toggle("wlc_idle", "2.17.0", true)
	x.wantSwitchState(t, "wis_idle", routing.WorkloadImageSwitchWaitingIdle)

	// Choosing the running version without the flag: the switch heading
	// elsewhere is superseded, the written one kept.
	delete(x.verdicts, x.wl1.ID)
	x.noteCaps(x.wl1.ID)
	x.apply(t, x.owner, "2.16.1", "wlc_q")
	x.wantSwitchState(t, "wis_q", routing.WorkloadImageSwitchSuperseded)
	x.apply(t, x.owner, "2.17.0", "wlc_idle")
	x.wantSwitchState(t, "wis_idle", routing.WorkloadImageSwitchWaitingIdle)
}
