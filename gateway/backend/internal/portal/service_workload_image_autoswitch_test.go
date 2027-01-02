// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIdleGate is the agent hub's idle gate: a container with a live session
// is refused, any other has apply run.
type fakeIdleGate struct {
	mu    sync.Mutex
	live  map[string]bool
	calls []string
}

func (g *fakeIdleGate) gate(containerID string, apply func() error) (bool, error) {
	g.mu.Lock()
	g.calls = append(g.calls, containerID)
	live := g.live[containerID]
	g.mu.Unlock()
	if live {
		return false, nil
	}
	if err := apply(); err != nil {
		return false, err
	}
	return true, nil
}

func (g *fakeIdleGate) setLive(containerID string, live bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.live[containerID] = live
}

// newAutoSwitchFixture is the switch fixture with the idle gate wired.
func newAutoSwitchFixture(t *testing.T) (*switchFixture, *fakeIdleGate) {
	t.Helper()
	x := newSwitchFixture(t)
	g := &fakeIdleGate{live: map[string]bool{}}
	x.e.svc.SetAgentIdleSwitchGate(g.gate)
	return x, g
}

// autoUpdate turns image_auto_update on for the definition id.
func (x *switchFixture) autoUpdate(t *testing.T, id string) {
	t.Helper()
	c := x.container(t, id)
	c.ImageAutoUpdate = true
	if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
		t.Fatal(err)
	}
}

// declare adds features to the declaration of serverID's agent.
func (x *switchFixture) declare(serverID string, features ...string) {
	fs := x.e.svc.agentFeatures.(fakeAgentFeatures)
	fs[serverID] = append(slices.Clone(fs[serverID]), features...)
}

// undeclare drops feature from the declaration of serverID's agent.
func (x *switchFixture) undeclare(serverID, feature string) {
	fs := x.e.svc.agentFeatures.(fakeAgentFeatures)
	fs[serverID] = slices.DeleteFunc(slices.Clone(fs[serverID]), func(f string) bool { return f == feature })
}

// dockerUsable enables Docker on serverID, declares workload_docker and
// reports Docker usable, so a definition's effective state is its report.
func (x *switchFixture) dockerUsable(t *testing.T, serverID string) {
	t.Helper()
	if err := x.e.routes.ReplaceWorkloadKinds(x.e.ctx, serverID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	x.declare(serverID, AgentFeatureWorkloadDocker)
	x.usable[serverID] = true
	x.noteCaps(serverID)
}

// switchesOf lists the definition's switches, newest first.
func (x *switchFixture) switchesOf(t *testing.T, id string) []routing.WorkloadImageSwitch {
	t.Helper()
	list, err := x.e.routes.WorkloadImageSwitchesByContainer(x.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// onlySwitch is the definition's one switch.
func (x *switchFixture) onlySwitch(t *testing.T, id string) routing.WorkloadImageSwitch {
	t.Helper()
	list := x.switchesOf(t, id)
	if len(list) != 1 {
		t.Fatalf("switches of %s = %+v, want one", id, list)
	}
	return list[0]
}

func (x *switchFixture) autoSwitchPass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.AutoSwitchWorkloadImages(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

func (x *switchFixture) confirmIdlePass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.ConfirmIdleImageSwitches(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

func (x *switchFixture) rollbackPass(t *testing.T, now time.Time) {
	t.Helper()
	if err := x.e.svc.RollBackFailedImageSwitches(x.e.ctx, now); err != nil {
		t.Fatal(err)
	}
}

// copyDone finishes the switch copy onto serverID and has the agent report
// the image imageDigest(d) present.
func (x *switchFixture) copyDone(t *testing.T, serverID, d string) {
	t.Helper()
	for _, j := range x.switchJobs(t, serverID) {
		if _, digest, _ := imageCopyVersion(j); digest == imageDigest(d) && !routing.IsTerminalStorageJobState(j.State) {
			if err := x.e.routes.FinishStorageJob(x.e.ctx, j.ID, routing.StorageJobDone, x.e.now, "", "", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	x.entries[serverID] = append(x.entries[serverID], WorkloadImageEntry{Image: testImageRef(d), State: "present"})
	x.noteCaps(serverID)
}

// documentEntry is the entry of the definition id in serverID's workload
// document, with the document's JSON.
func (x *switchFixture) documentEntry(t *testing.T, serverID, id string) (AgentWorkloadContainerDTO, string) {
	t.Helper()
	doc, err := x.e.svc.AgentWorkloadDocument(x.e.ctx, serverID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(doc.Containers, func(e AgentWorkloadContainerDTO) bool { return e.ID == id })
	if i < 0 {
		t.Fatalf("document of %s lacks %s: %s", serverID, id, raw)
	}
	return doc.Containers[i], string(raw)
}

func TestAutoSwitchAgentDefinitionWhenIdle(t *testing.T) {
	x, g := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_agent")
	// Auto-update off: never switched.
	x.agentDefinition(t, "wlc_off", x.wl1.ID, testImageRef("1"), nil)

	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_agent")
	if sw.Mode != routing.WorkloadImageSwitchAuto || sw.State != routing.WorkloadImageSwitchQueued || sw.InitiatedBy != imageRolloutPrincipal.UserID ||
		sw.FromImage != testImageRef("1") || sw.ToImage != testImageRef("9") || sw.ServerID != x.wl1.ID || sw.AppliedAt != nil {
		t.Fatalf("auto switch = %+v", sw)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") {
		t.Fatalf("applied before ready: %s", c.Image)
	}
	if jobs := x.switchJobs(t, x.wl1.ID); len(jobs) != 1 {
		t.Fatalf("switch copies = %+v", jobs)
	}
	if list := x.switchesOf(t, "wlc_off"); len(list) != 0 {
		t.Fatalf("a definition without auto-update got %+v", list)
	}
	// The copy runs: the next pass records nothing new.
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	if again := x.onlySwitch(t, "wlc_agent"); again.State != routing.WorkloadImageSwitchQueued {
		t.Fatalf("switch while copying = %+v", again)
	}

	x.copyDone(t, x.wl1.ID, "9")
	x.pushed = nil
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	sw = x.switchRecord(t, sw.ID)
	if sw.State != routing.WorkloadImageSwitchApplied || sw.AppliedAt == nil || !sw.AppliedAt.Equal(x.e.now.Add(2*time.Minute)) {
		t.Fatalf("switch once ready = %+v", sw)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") {
		t.Fatalf("image = %s", c.Image)
	}
	if !slices.Equal(x.dropped, []string{"wlc_agent"}) || !slices.Contains(g.calls, "wlc_agent") || !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("dropped %v, gate calls %v, pushes %v", x.dropped, g.calls, x.pushed)
	}
	x.autoSwitchPass(t, x.e.now.Add(3*time.Minute))
	if list := x.switchesOf(t, "wlc_agent"); len(list) != 1 {
		t.Fatalf("switches after the apply = %+v", list)
	}
}

func TestAutoSwitchWaitsForLiveSession(t *testing.T) {
	x, g := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_agent")
	x.readyOn(t, x.wl1.ID, "9")
	g.setLive("wlc_agent", true)

	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_agent")
	if sw.State != routing.WorkloadImageSwitchWaitingIdle || sw.AppliedAt != nil {
		t.Fatalf("switch with a live session = %+v", sw)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") || len(x.dropped) != 0 {
		t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
	}
	// Still live: retried, still waiting, nothing new recorded.
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	if again := x.onlySwitch(t, "wlc_agent"); again.State != routing.WorkloadImageSwitchWaitingIdle {
		t.Fatalf("switch = %+v", again)
	}
	g.setLive("wlc_agent", false)
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	if sw = x.switchRecord(t, sw.ID); sw.State != routing.WorkloadImageSwitchApplied || sw.AppliedAt == nil {
		t.Fatalf("switch after the session ended = %+v", sw)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") || !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
	}
}

func TestAutoSwitchGenericSendsApplyWhenIdle(t *testing.T) {
	x, g := newAutoSwitchFixture(t)
	x.dockerUsable(t, x.wl1.ID)
	x.declare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.autoUpdate(t, "wlc_gen")
	x.definition(t, "wlc_other", x.wl1.ID, testContainerImage)
	x.readyOn(t, x.wl1.ID, "9")
	x.pushed = nil

	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_gen")
	if sw.Mode != routing.WorkloadImageSwitchAuto || sw.State != routing.WorkloadImageSwitchWaitingIdle || sw.AppliedAt != nil {
		t.Fatalf("switch = %+v", sw)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") || !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("image %s, pushes %v", c.Image, x.pushed)
	}
	if len(g.calls) != 0 {
		t.Fatalf("a generic definition went through the agent gate: %v", g.calls)
	}
	entry, raw := x.documentEntry(t, x.wl1.ID, "wlc_gen")
	if entry.Apply != "when_idle" || !strings.Contains(raw, `"apply":"when_idle"`) {
		t.Fatalf("entry apply = %q", entry.Apply)
	}
	bare := entry
	bare.Apply = ""
	if workloadSpecHash(bare) != entry.SpecHash {
		t.Fatal("apply entered the spec hash")
	}
	if other, _ := x.documentEntry(t, x.wl1.ID, "wlc_other"); other.Apply != "" {
		t.Fatalf("another entry carries apply %q", other.Apply)
	}
	// An agent that does not declare the feature is sent no apply at all.
	x.undeclare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	if plain, raw := x.documentEntry(t, x.wl1.ID, "wlc_gen"); plain.Apply != "" || strings.Contains(raw, `"apply"`) || plain.SpecHash != entry.SpecHash {
		t.Fatalf("document without the feature: %s", raw)
	}
}

func TestAutoSwitchGenericNeedsFeature(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.autoUpdate(t, "wlc_gen")
	x.readyOn(t, x.wl1.ID, "9")

	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_gen")
	if sw.Mode != routing.WorkloadImageSwitchAuto || sw.State != routing.WorkloadImageSwitchFailed || sw.ErrorCode != CopyReasonAgentTooOld {
		t.Fatalf("switch without the feature = %+v", sw)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("1") {
		t.Fatalf("image = %s", c.Image)
	}
	dto, err := x.e.svc.reloadContainerDTO(x.e.ctx, x.owner, "wlc_gen")
	if err != nil || dto.ImageUpdate == nil || dto.ImageUpdate.LatestVersion != "2.17.0" {
		t.Fatalf("hint = %+v, %v", dto.ImageUpdate, err)
	}
	// Not recorded again every pass.
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	if list := x.switchesOf(t, "wlc_gen"); len(list) != 1 {
		t.Fatalf("switches = %+v", list)
	}
	// Once the agent declares it, the switch goes ahead.
	x.declare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	if list := x.switchesOf(t, "wlc_gen"); len(list) != 2 || list[0].State != routing.WorkloadImageSwitchWaitingIdle {
		t.Fatalf("switches after the upgrade = %+v", list)
	}
}

func TestConfirmIdleImageSwitch(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.dockerUsable(t, x.wl1.ID)
	x.declare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_stopped", x.wl1.ID, testImageRef("1"))
	x.autoUpdate(t, "wlc_gen")
	x.autoUpdate(t, "wlc_stopped")
	x.readyOn(t, x.wl1.ID, "9")
	x.autoSwitchPass(t, x.e.now)
	waiting, _ := x.documentEntry(t, x.wl1.ID, "wlc_gen")

	// The agent has not taken the new document yet; then it holds the
	// switch back while serving.
	for _, st := range []WorkloadContainerStatus{
		{ID: "wlc_gen", State: "running", RunningImage: testImageRef("1")},
		{ID: "wlc_gen", State: "running", RunningImage: testImageRef("1"), SwitchPending: true},
	} {
		x.statuses[x.wl1.ID] = []WorkloadContainerStatus{st, {ID: "wlc_stopped", State: "stopped"}}
		x.noteCaps(x.wl1.ID)
		x.confirmIdlePass(t, x.e.now)
		x.wantSwitchState(t, x.onlySwitch(t, "wlc_gen").ID, routing.WorkloadImageSwitchWaitingIdle)
	}
	// A stopped container takes the new spec at its next start.
	stopped := x.onlySwitch(t, "wlc_stopped")
	if stopped.State != routing.WorkloadImageSwitchApplied || stopped.AppliedAt == nil {
		t.Fatalf("stopped container's switch = %+v", stopped)
	}

	x.statuses[x.wl1.ID] = []WorkloadContainerStatus{{ID: "wlc_gen", State: "running", RunningImage: testImageRef("9")}, {ID: "wlc_stopped", State: "stopped"}}
	x.noteCaps(x.wl1.ID)
	x.pushed = nil
	x.confirmIdlePass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_gen")
	if sw.State != routing.WorkloadImageSwitchApplied || sw.AppliedAt == nil || !slices.Contains(x.pushed, x.wl1.ID) {
		t.Fatalf("switch = %+v, pushes %v", sw, x.pushed)
	}
	entry, _ := x.documentEntry(t, x.wl1.ID, "wlc_gen")
	if entry.Apply != "" || entry.SpecHash != waiting.SpecHash {
		t.Fatalf("entry after the confirmation: apply %q, hash changed %v", entry.Apply, entry.SpecHash != waiting.SpecHash)
	}
}

func TestParseWorkloadContainerSwitchPending(t *testing.T) {
	caps, ok := ParseWorkloadCaps(json.RawMessage(`{"containers":[{"id":"wlc_a","state":"running","running_image":"img@sha256:1","switch_pending":true},{"id":"wlc_b","state":"running","switch_pending":"yes"}]}`))
	if !ok || len(caps.Containers) != 2 {
		t.Fatalf("caps = %+v, %v", caps, ok)
	}
	if !caps.Containers[0].SwitchPending || caps.Containers[1].SwitchPending {
		t.Fatalf("switch_pending = %v, %v", caps.Containers[0].SwitchPending, caps.Containers[1].SwitchPending)
	}
}

// versionIn catalogues version d of testImageName like switchFixture.version,
// with its package in state.
func (x *switchFixture) versionIn(t *testing.T, id, version, d, state string, created time.Time) {
	t.Helper()
	x.version(t, id, version, d, created)
	p, err := x.e.routes.StoragePackage(x.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.e.routes.DeleteStoragePackage(x.e.ctx, id); err != nil {
		t.Fatal(err)
	}
	p.State = state
	if err := x.e.routes.CreateStoragePackage(x.e.ctx, p); err != nil {
		t.Fatal(err)
	}
}

func TestAutoSwitchNeverDowngrades(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	// 2.18.0 is the newest catalogued version, but its package is not ready:
	// the latest ready version, 2.17.0, is older.
	x.versionIn(t, "spk_img7", "2.18.0", "7", routing.StoragePackageIngesting, x.e.now.Add(2*time.Hour))
	x.agentDefinition(t, "wlc_newest", x.wl1.ID, testImageRef("7"), nil)
	x.agentDefinition(t, "wlc_latest", x.wl1.ID, testImageRef("9"), nil)
	x.autoUpdate(t, "wlc_newest")
	x.autoUpdate(t, "wlc_latest")
	x.readyOn(t, x.wl1.ID, "1")
	x.readyOn(t, x.wl1.ID, "9")

	x.autoSwitchPass(t, x.e.now)
	for _, id := range []string{"wlc_newest", "wlc_latest"} {
		if list := x.switchesOf(t, id); len(list) != 0 {
			t.Fatalf("%s got %+v", id, list)
		}
	}
}

func TestAutoSwitchSkipsFailedOnServer(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_a", x.wl1.ID, testImageRef("1"), nil)
	x.agentDefinition(t, "wlc_b", x.wl1.ID, testImageRef("1"), nil)
	x.agentDefinition(t, "wlc_c", x.wl2.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_a")
	x.autoUpdate(t, "wlc_c")
	x.readyOn(t, x.wl1.ID, "9")
	x.readyOn(t, x.wl2.ID, "9")
	// 2.17.0 was auto-rolled back on wl1 (for another definition).
	applied, rolled := x.e.now.Add(-10*time.Minute), x.e.now.Add(-5*time.Minute)
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_failed", ContainerID: "wlc_b", ServerID: x.wl1.ID, ImageName: testImageName, FromImage: testImageRef("1"), ToImage: testImageRef("9"),
		Mode: routing.WorkloadImageSwitchAuto, State: routing.WorkloadImageSwitchRolledBack, ErrorCode: "start_failed",
		InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: applied, UpdatedAt: rolled, AppliedAt: &applied,
	}); err != nil {
		t.Fatal(err)
	}

	x.autoSwitchPass(t, x.e.now)
	if list := x.switchesOf(t, "wlc_a"); len(list) != 0 {
		t.Fatalf("auto switch to a version failed on the server: %+v", list)
	}
	// Failed on wl1 only.
	if sw := x.onlySwitch(t, "wlc_c"); sw.State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("wl2 switch = %+v", sw)
	}
	// A manual switch to it, applied after the rollback, clears the mark.
	later := x.e.now.Add(-time.Minute)
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_manual", ContainerID: "wlc_b", ServerID: x.wl1.ID, ImageName: testImageName, FromImage: testImageRef("1"), ToImage: testImageRef("9"),
		Mode: routing.WorkloadImageSwitchManual, State: routing.WorkloadImageSwitchApplied, InitiatedBy: "usr_owner",
		CreatedAt: later, UpdatedAt: later, AppliedAt: &later,
	}); err != nil {
		t.Fatal(err)
	}
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	if sw := x.onlySwitch(t, "wlc_a"); sw.State != routing.WorkloadImageSwitchApplied || sw.ToImage != testImageRef("9") {
		t.Fatalf("switch after the manual switch = %+v", sw)
	}
}

// autoSwitchedAgent is an agent definition auto-switched from 2.16.1 to
// 2.17.0 at x.e.now on a server whose Docker is usable.
func autoSwitchedAgent(t *testing.T) (*switchFixture, routing.WorkloadImageSwitch) {
	t.Helper()
	x, sw, _ := autoSwitchedAgentGate(t)
	return x, sw
}

// autoSwitchedAgentGate is autoSwitchedAgent with its idle gate.
func autoSwitchedAgentGate(t *testing.T) (*switchFixture, routing.WorkloadImageSwitch, *fakeIdleGate) {
	t.Helper()
	x, g := newAutoSwitchFixture(t)
	x.dockerUsable(t, x.wl1.ID)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_agent")
	x.readyOn(t, x.wl1.ID, "1")
	x.readyOn(t, x.wl1.ID, "9")
	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_agent")
	if sw.State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("auto switch = %+v", sw)
	}
	x.dropped = nil
	return x, sw, g
}

// session stores a session of the agent template of the definition wlc_agent
// with the instance key key, created at at.
func (x *switchFixture) session(t *testing.T, id, key string, at time.Time) {
	t.Helper()
	if _, err := x.e.routes.CreateAgentSession(x.e.ctx, routing.AgentSession{
		ID: id, UserID: "usr_a", TemplateID: "agt_wlc_agent", InstanceKey: key,
		State: routing.AgentStateReady, CreatedAt: at, LastActivityAt: at,
	}); err != nil {
		t.Fatal(err)
	}
}

// report has the agent report the definition wlc_agent in state with
// reason, since at.
func (x *switchFixture) report(state, reason string, at time.Time) {
	x.statuses[x.wl1.ID] = []WorkloadContainerStatus{{ID: "wlc_agent", State: state, Reason: reason, Since: at}}
	x.noteCaps(x.wl1.ID)
}

func TestAutoRollbackOnStartFailed(t *testing.T) {
	x, sw := autoSwitchedAgent(t)
	x.report("start_failed", "image_not_delivered", x.e.now.Add(30*time.Second))

	x.rollbackPass(t, x.e.now.Add(time.Minute))
	auto := x.switchRecord(t, sw.ID)
	if auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != "start_failed" {
		t.Fatalf("auto switch = %+v", auto)
	}
	list := x.switchesOf(t, "wlc_agent")
	i := slices.IndexFunc(list, func(s routing.WorkloadImageSwitch) bool { return s.Mode == routing.WorkloadImageSwitchRollback })
	if len(list) != 2 || i < 0 {
		t.Fatalf("switches = %+v", list)
	}
	back := list[i]
	if back.State != routing.WorkloadImageSwitchApplied || back.FromImage != testImageRef("9") || back.ToImage != testImageRef("1") ||
		back.InitiatedBy != imageRolloutPrincipal.UserID || back.AppliedAt == nil {
		t.Fatalf("rollback = %+v", back)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") || !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
	}
	// 2.17.0 failed on the server: no auto switch to it again, and the
	// rollback itself is not rolled back.
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	x.rollbackPass(t, x.e.now.Add(2*time.Minute))
	if list := x.switchesOf(t, "wlc_agent"); len(list) != 2 {
		t.Fatalf("switches after the next passes = %+v", list)
	}
}

func TestAutoRollbackIgnoresAgentOffline(t *testing.T) {
	t.Run("agent offline", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.report("crashed", "exited", x.e.now.Add(30*time.Second))
		x.e.svc.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	t.Run("reason that does not count", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		for _, reason := range []string{"admission_wait", "force_stopped", "manual", "idle"} {
			x.report("backoff", reason, x.e.now.Add(30*time.Second))
			x.rollbackPass(t, x.e.now.Add(time.Minute))
			x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		}
	})
	t.Run("after the window", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		// The first start at +30 s; startup timeout 120 s + 5 min grace.
		x.report("running", "", x.e.now.Add(30*time.Second))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.report("crashed", "exited", x.e.now.Add(8*time.Minute))
		x.rollbackPass(t, x.e.now.Add(8*time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	t.Run("a failure from before the switch", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.report("crashed", "exited", x.e.now.Add(-time.Minute))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	t.Run("a manual switch", func(t *testing.T) {
		x, _ := newAutoSwitchFixture(t)
		x.dockerUsable(t, x.wl1.ID)
		x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
		x.readyOn(t, x.wl1.ID, "9")
		manual := x.apply(t, x.owner, "2.17.0", "wlc_agent")[0]
		x.report("start_failed", "image_not_delivered", x.e.now.Add(30*time.Second))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, manual.ID, routing.WorkloadImageSwitchApplied)
	})
}

// TestImageSwitchQueuedManualAgentWaitsForIdle: a queued manual switch of an
// agent definition that becomes ready later goes through the idle gate:
// waiting_idle while a session is live, applied by the pass once none is.
func TestImageSwitchQueuedManualAgentWaitsForIdle(t *testing.T) {
	x, g := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	out := x.apply(t, x.owner, "2.17.0", "wlc_agent")
	if len(out) != 1 || out[0].State != routing.WorkloadImageSwitchQueued {
		t.Fatalf("switch = %+v", out)
	}
	x.copyDone(t, x.wl1.ID, "9")
	g.setLive("wlc_agent", true)
	for i := range 2 {
		if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		x.wantSwitchState(t, out[0].ID, routing.WorkloadImageSwitchWaitingIdle)
		if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") || len(x.dropped) != 0 {
			t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
		}
	}
	g.setLive("wlc_agent", false)
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	x.wantSwitchState(t, out[0].ID, routing.WorkloadImageSwitchApplied)
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") || !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("image %s, dropped %v", c.Image, x.dropped)
	}
}

// lockProbeStore records, for each storage job written, whether
// imageSwitchMu was free, and fails the write with fail when set.
type lockProbeStore struct {
	routing.Store
	svc  *Service
	mu   sync.Mutex
	free []bool
	fail error
}

func (p *lockProbeStore) CreateStorageJob(ctx context.Context, job routing.StorageJob) error {
	free := p.svc.imageSwitchMu.TryLock()
	if free {
		p.svc.imageSwitchMu.Unlock()
	}
	p.mu.Lock()
	p.free = append(p.free, free)
	fail := p.fail
	p.mu.Unlock()
	if fail != nil {
		return fail
	}
	return p.Store.CreateStorageJob(ctx, job)
}

// TestImageSwitchCopiesQueuedOutsideTheLock: every switch path queues its
// copy (which can run a NetBird policy pass) after imageSwitchMu is
// released.
func TestImageSwitchCopiesQueuedOutsideTheLock(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	probe := &lockProbeStore{Store: x.e.svc.routes, svc: x.e.svc}
	x.e.svc.routes = probe
	x.version(t, "spk_img3", "2.18.0", "8", x.e.now.Add(2*time.Hour))
	x.definition(t, "wlc_manual", x.wl1.ID, testImageRef("1"))
	x.definition(t, "wlc_editor", x.wl2.ID, testImageRef("1"))
	x.agentDefinition(t, "wlc_auto", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_auto")

	// A manual switch, an editor save and an auto switch, each to a version
	// not ready on the server.
	x.apply(t, x.owner, "2.17.0", "wlc_manual")
	req := WorkloadContainerRequest{Name: "editor", ServerID: x.wl2.ID, Image: testImageRef("9"), MemoryMB: 256, Mode: routing.WorkloadModeManual}
	if _, err := x.e.svc.UpdateWorkloadContainer(x.e.ctx, x.system, "wlc_editor", req); err != nil {
		t.Fatal(err)
	}
	x.autoSwitchPass(t, x.e.now)
	if len(probe.free) != 3 || slices.Contains(probe.free, false) {
		t.Fatalf("copies queued with the lock free: %v", probe.free)
	}
	for _, id := range []string{"wlc_manual", "wlc_editor", "wlc_auto"} {
		if sw := x.onlySwitch(t, id); sw.State != routing.WorkloadImageSwitchQueued || sw.ErrorCode != "" {
			t.Fatalf("%s switch = %+v", id, sw)
		}
	}
	// A copy that cannot be queued fails its switch.
	probe.fail = errors.New("store down")
	x.definition(t, "wlc_fail", x.wl2.ID, testImageRef("1"))
	x.version(t, "spk_img4", "2.19.0", "6", x.e.now.Add(3*time.Hour))
	if _, err := x.e.svc.ApplyWorkloadImageSwitch(x.e.ctx, x.system, ImageSwitchRequest{DefinitionIDs: []string{"wlc_fail"}, Name: testImageName, ToVersion: "2.19.0"}); err == nil {
		t.Fatal("a failed copy went unreported")
	}
	if sw := x.onlySwitch(t, "wlc_fail"); sw.State != routing.WorkloadImageSwitchFailed || sw.ErrorCode != CopyResultFailed {
		t.Fatalf("switch whose copy failed = %+v", sw)
	}
	if slices.Contains(probe.free, false) {
		t.Fatalf("copies queued with the lock held: %v", probe.free)
	}
}

// TestImageSwitchQueuedRollbackCopyFailure: a rollback whose copy cannot be
// queued fails, so no later pass applies it behind the caller's back.
func TestImageSwitchQueuedRollbackCopyFailure(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.readyOn(t, x.wl1.ID, "9")
	first := x.apply(t, x.owner, "2.17.0", "wlc_gen")[0]
	probe := &lockProbeStore{Store: x.e.svc.routes, svc: x.e.svc, fail: errors.New("store down")}
	x.e.svc.routes = probe
	if _, err := x.e.svc.RollbackWorkloadImageSwitch(x.e.ctx, x.owner, first.ID); err == nil {
		t.Fatal("a failed rollback copy went unreported")
	}
	list := x.switchesOf(t, "wlc_gen")
	i := slices.IndexFunc(list, func(s routing.WorkloadImageSwitch) bool { return s.Mode == routing.WorkloadImageSwitchRollback })
	if i < 0 || list[i].State != routing.WorkloadImageSwitchFailed || list[i].ErrorCode != CopyResultFailed {
		t.Fatalf("switches = %+v", list)
	}
	if slices.Contains(probe.free, false) {
		t.Fatalf("copy queued with the lock held: %v", probe.free)
	}
	probe.fail = nil
	x.copyDone(t, x.wl1.ID, "1")
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now); err != nil {
		t.Fatal(err)
	}
	if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") {
		t.Fatalf("the failed rollback was applied: %s", c.Image)
	}
	x.wantSwitchState(t, first.ID, routing.WorkloadImageSwitchApplied)
}

// autoSwitchedGeneric is a definition wlc_gen of workloadType auto-switched
// from 2.16.1 to 2.17.0 at x.e.now, waiting for idle with its image written,
// on a server whose Docker is usable and whose agent applies when idle.
func autoSwitchedGeneric(t *testing.T, workloadType string) (*switchFixture, routing.WorkloadImageSwitch) {
	t.Helper()
	x, _ := newAutoSwitchFixture(t)
	x.dockerUsable(t, x.wl1.ID)
	x.declare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	c := x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	c.WorkloadType, c.ImageAutoUpdate = workloadType, true
	if err := x.e.routes.UpdateWorkloadContainer(x.e.ctx, c); err != nil {
		t.Fatal(err)
	}
	x.readyOn(t, x.wl1.ID, "1")
	x.readyOn(t, x.wl1.ID, "9")
	x.autoSwitchPass(t, x.e.now)
	sw := x.onlySwitch(t, "wlc_gen")
	if sw.State != routing.WorkloadImageSwitchWaitingIdle || !sw.UpdatedAt.Equal(x.e.now) || x.container(t, "wlc_gen").Image != testImageRef("9") {
		t.Fatalf("auto switch = %+v", sw)
	}
	return x, sw
}

// reportAt has the agent report st, its sample received at at.
func (x *switchFixture) reportAt(at time.Time, st WorkloadContainerStatus) {
	x.e.svc.clock = func() time.Time { return at }
	x.statuses[x.wl1.ID] = []WorkloadContainerStatus{st}
	x.noteCaps(x.wl1.ID)
	x.e.svc.clock = func() time.Time { return x.e.now }
}

// wantRolledBack checks that the auto switch sw was rolled back with code by
// an applied rollback switch, and its definition runs 2.16.1 again.
func (x *switchFixture) wantRolledBack(t *testing.T, sw routing.WorkloadImageSwitch, code string) {
	t.Helper()
	if auto := x.switchRecord(t, sw.ID); auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != code {
		t.Fatalf("auto switch = %+v", auto)
	}
	list := x.switchesOf(t, sw.ContainerID)
	i := slices.IndexFunc(list, func(s routing.WorkloadImageSwitch) bool { return s.Mode == routing.WorkloadImageSwitchRollback })
	if len(list) != 2 || i < 0 || list[i].State != routing.WorkloadImageSwitchApplied || list[i].ToImage != testImageRef("1") {
		t.Fatalf("switches = %+v", list)
	}
	if c := x.container(t, sw.ContainerID); c.Image != testImageRef("1") {
		t.Fatalf("image = %s", c.Image)
	}
}

// TestAutoRollbackGenericFailsBeforeConfirmation: a generic or MCP
// definition whose new container fails fast, between the agent taking the
// spec and the confirmation pass, is rolled back: the failure is judged from
// the time the spec was sent, not the confirmation.
func TestAutoRollbackGenericFailsBeforeConfirmation(t *testing.T) {
	for _, typ := range []string{routing.WorkloadTypeGeneric, routing.WorkloadTypeMcp} {
		for _, running := range []string{testImageRef("9"), ""} {
			t.Run(typ+" running "+running, func(t *testing.T) {
				x, sw := autoSwitchedGeneric(t, typ)
				failed := x.e.now.Add(30 * time.Second)
				x.reportAt(failed, WorkloadContainerStatus{ID: "wlc_gen", State: "start_failed", Reason: "exited", Since: failed, RunningImage: running})
				tick := x.e.now.Add(time.Minute)
				x.confirmIdlePass(t, tick)
				confirmed := x.switchRecord(t, sw.ID)
				if confirmed.State != routing.WorkloadImageSwitchApplied || !confirmed.AppliedAt.Equal(tick) || !confirmed.UpdatedAt.Equal(x.e.now) {
					t.Fatalf("confirmed switch = %+v", confirmed)
				}
				x.rollbackPass(t, tick)
				x.wantRolledBack(t, sw, "start_failed")
				// The version failed on the server: no auto switch to it again.
				x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
				x.confirmIdlePass(t, x.e.now.Add(2*time.Minute))
				if list := x.switchesOf(t, "wlc_gen"); len(list) != 2 {
					t.Fatalf("switches after the next passes = %+v", list)
				}
			})
		}
	}
}

// TestAutoRollbackGenericIgnoresOldSpec: a failure the report dates before
// the switch sent the new spec, or one of a container still running the old
// image, is not the new version's.
func TestAutoRollbackGenericIgnoresOldSpec(t *testing.T) {
	for _, tc := range []struct {
		name    string
		since   time.Duration
		running string
	}{
		{"since before the switch", -time.Minute, ""},
		{"old image", 20 * time.Second, testImageRef("1")},
	} {
		for _, typ := range []string{routing.WorkloadTypeGeneric, routing.WorkloadTypeMcp} {
			t.Run(tc.name+" "+typ, func(t *testing.T) {
				x, sw := autoSwitchedGeneric(t, typ)
				st := WorkloadContainerStatus{ID: "wlc_gen", State: "crashed", Reason: "exited", Since: x.e.now.Add(tc.since), RunningImage: tc.running}
				x.reportAt(x.e.now.Add(30*time.Second), st)
				tick := x.e.now.Add(time.Minute)
				x.confirmIdlePass(t, tick)
				x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
				x.rollbackPass(t, tick)
				x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
				if c := x.container(t, "wlc_gen"); c.Image != testImageRef("9") {
					t.Fatalf("image = %s", c.Image)
				}
			})
		}
	}
	t.Run("sample from before the switch", func(t *testing.T) {
		x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
		x.reportAt(x.e.now.Add(-time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "start_failed", Reason: "exited", RunningImage: testImageRef("9")})
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchWaitingIdle)
	})
}

// TestAutoRollbackWhileWaitingIdle: a failing start reported while the
// switch still waits for idle, the container running its target, rolls it
// back; without the target reported it waits for the confirmation.
func TestAutoRollbackWhileWaitingIdle(t *testing.T) {
	for _, state := range []string{"start_failed", "crashed", "backoff"} {
		t.Run(state, func(t *testing.T) {
			x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeMcp)
			at := x.e.now.Add(30 * time.Second)
			x.reportAt(at, WorkloadContainerStatus{ID: "wlc_gen", State: state, Reason: "exited", Since: at, RunningImage: testImageRef("9"), SwitchPending: true})
			x.rollbackPass(t, x.e.now.Add(time.Minute))
			x.wantRolledBack(t, sw, state)
			if auto := x.switchRecord(t, sw.ID); auto.AppliedAt != nil {
				t.Fatalf("a switch never applied got applied_at: %+v", auto)
			}
			if entry, _ := x.documentEntry(t, x.wl1.ID, "wlc_gen"); entry.Apply != "" || entry.Image != testImageRef("1") {
				t.Fatalf("entry after the rollback = %+v", entry)
			}
		})
	}
	t.Run("target not reported", func(t *testing.T) {
		x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
		at := x.e.now.Add(30 * time.Second)
		x.reportAt(at, WorkloadContainerStatus{ID: "wlc_gen", State: "crashed", Reason: "exited", Since: at, SwitchPending: true})
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchWaitingIdle)
	})
}

// failingSwitchStore fails the rollback's definition write
// (failContainer) or its record as applied (failApplied).
type failingSwitchStore struct {
	routing.Store
	failContainer, failApplied bool
}

var errTestStore = errors.New("store down")

func (f *failingSwitchStore) UpdateWorkloadContainer(ctx context.Context, c routing.WorkloadContainer) error {
	if f.failContainer {
		return errTestStore
	}
	return f.Store.UpdateWorkloadContainer(ctx, c)
}

func (f *failingSwitchStore) UpdateWorkloadImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	if f.failApplied && sw.Mode == routing.WorkloadImageSwitchRollback && sw.State == routing.WorkloadImageSwitchApplied {
		return errTestStore
	}
	return f.Store.UpdateWorkloadImageSwitch(ctx, sw)
}

// TestAutoRollbackFailureKeepsAutoSwitch: a rollback that fails leaves the
// auto switch applied, and the next pass rolls it back; one that wrote the
// definition's image before it failed took effect, and the auto switch is
// rolled back.
func TestAutoRollbackFailureKeepsAutoSwitch(t *testing.T) {
	t.Run("definition write fails", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		store := &failingSwitchStore{Store: x.e.svc.routes, failContainer: true}
		x.e.svc.routes = store
		x.report("start_failed", "exited", x.e.now.Add(30*time.Second))
		if err := x.e.svc.RollBackFailedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); !errors.Is(err, errTestStore) {
			t.Fatalf("pass error = %v", err)
		}
		kept := x.switchRecord(t, sw.ID)
		if kept.State != routing.WorkloadImageSwitchApplied || kept.ErrorCode != "" || !kept.UpdatedAt.Equal(sw.UpdatedAt) {
			t.Fatalf("auto switch after the failed rollback = %+v", kept)
		}
		if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") {
			t.Fatalf("image = %s", c.Image)
		}
		store.failContainer = false
		x.rollbackPass(t, x.e.now.Add(2*time.Minute))
		if auto := x.switchRecord(t, sw.ID); auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != "start_failed" {
			t.Fatalf("auto switch after the retry = %+v", auto)
		}
		if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") {
			t.Fatalf("image after the retry = %s", c.Image)
		}
	})
	t.Run("rollback record fails after the write", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.e.svc.routes = &failingSwitchStore{Store: x.e.svc.routes, failApplied: true}
		x.report("start_failed", "exited", x.e.now.Add(30*time.Second))
		if err := x.e.svc.RollBackFailedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); !errors.Is(err, errTestStore) {
			t.Fatalf("pass error = %v", err)
		}
		if auto := x.switchRecord(t, sw.ID); auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != "start_failed" {
			t.Fatalf("auto switch = %+v", auto)
		}
		if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") {
			t.Fatalf("image = %s", c.Image)
		}
	})
	t.Run("queued rollback whose copy fails", func(t *testing.T) {
		x, _ := newAutoSwitchFixture(t)
		x.dockerUsable(t, x.wl1.ID)
		x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
		x.autoUpdate(t, "wlc_agent")
		x.readyOn(t, x.wl1.ID, "9")
		x.autoSwitchPass(t, x.e.now)
		sw := x.onlySwitch(t, "wlc_agent")
		probe := &lockProbeStore{Store: x.e.svc.routes, svc: x.e.svc, fail: errTestStore}
		x.e.svc.routes = probe
		x.report("crashed", "exited", x.e.now.Add(30*time.Second))
		if err := x.e.svc.RollBackFailedImageSwitches(x.e.ctx, x.e.now.Add(time.Minute)); !errors.Is(err, errTestStore) {
			t.Fatalf("pass error = %v", err)
		}
		if kept := x.switchRecord(t, sw.ID); kept.State != routing.WorkloadImageSwitchApplied || kept.ErrorCode != "" || !kept.UpdatedAt.Equal(sw.UpdatedAt) {
			t.Fatalf("auto switch after the failed copy = %+v", kept)
		}
		probe.fail = nil
		x.rollbackPass(t, x.e.now.Add(2*time.Minute))
		if auto := x.switchRecord(t, sw.ID); auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != "crashed" {
			t.Fatalf("auto switch after the retry = %+v", auto)
		}
		var queued, failed int
		for _, s := range x.switchesOf(t, "wlc_agent") {
			switch {
			case s.Mode != routing.WorkloadImageSwitchRollback:
			case s.State == routing.WorkloadImageSwitchQueued:
				queued++
			case s.State == routing.WorkloadImageSwitchFailed && s.ErrorCode == CopyResultFailed:
				failed++
			}
		}
		if queued != 1 || failed != 1 || len(x.switchJobs(t, x.wl1.ID)) == 0 {
			t.Fatalf("rollbacks: %d queued, %d failed; switches %+v", queued, failed, x.switchesOf(t, "wlc_agent"))
		}
	})
}

// TestAutoRollbackInstanceBackoffIgnored: an instance in backoff (it reports
// no reason) does not roll the switch back; a crashed one does.
func TestAutoRollbackInstanceBackoffIgnored(t *testing.T) {
	x, sw := autoSwitchedAgent(t)
	x.session(t, "ags_new", "ik_new", x.e.now.Add(10*time.Second))
	for _, state := range []string{"backoff", "crashed"} {
		x.statuses[x.wl1.ID] = []WorkloadContainerStatus{{ID: "wlc_agent", State: "stopped", Instances: []WorkloadInstanceStatus{{Key: "ik_new", State: state}}}}
		x.noteCaps(x.wl1.ID)
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		if state == "backoff" {
			x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		}
	}
	x.wantRolledBack(t, sw, "crashed")
}

// TestAutoSwitchCopyFailureBacksOff: an auto switch whose copy could not be
// queued is not recorded again every pass, only after autoSwitchCopyRetry.
func TestAutoSwitchCopyFailureBacksOff(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	probe := &lockProbeStore{Store: x.e.svc.routes, svc: x.e.svc, fail: errTestStore}
	x.e.svc.routes = probe
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_agent")
	had := 0
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {time.Minute, 1}, {9 * time.Minute, 1}, {10 * time.Minute, 2}} {
		// A pass that records a switch reports its copy's failure.
		err := x.e.svc.AutoSwitchWorkloadImages(x.e.ctx, x.e.now.Add(step.after))
		if recorded := step.want > had; recorded != errors.Is(err, errTestStore) {
			t.Fatalf("pass at +%s: %v", step.after, err)
		}
		had = step.want
		list := x.switchesOf(t, "wlc_agent")
		if len(list) != step.want || list[0].State != routing.WorkloadImageSwitchFailed || list[0].ErrorCode != CopyResultFailed {
			t.Fatalf("switches at +%s = %+v", step.after, list)
		}
	}
}

// TestBudgetEntryApplyOnlyWhereItCanGo: the budget entry carries apply only
// for a generic or MCP definition on an agent not known to lack the feature.
func TestBudgetEntryApplyOnlyWhereItCanGo(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	gen := x.definition(t, "wlc_gen", x.wl1.ID, testImageRef("1"))
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	agent := x.container(t, "wlc_agent")
	apply := func(c routing.WorkloadContainer) string {
		t.Helper()
		e, err := x.e.svc.budgetContainerEntry(x.e.ctx, c, nil, "", x.e.svc.readVolumeAreaIndex(x.e.ctx))
		if err != nil {
			t.Fatal(err)
		}
		return e.Apply
	}
	x.declare(x.wl1.ID, AgentFeatureWorkloadDocker)
	if apply(gen) != "" || apply(agent) != "" {
		t.Fatal("apply budgeted for an agent lacking the feature")
	}
	x.declare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	if apply(gen) != workloadApplyWhenIdle || apply(agent) != "" {
		t.Fatalf("budgeted apply: generic %q, agent %q", apply(gen), apply(agent))
	}
}

// TestAutoRollbackJudgesTheFirstStart: the window of the auto-rollback runs
// from the new image's first start, not from the switch: an agent definition
// switched while idle fails at its first session hours later, a generic
// on-demand one at its first start, and both are rolled back (final review
// A-I1).
func TestAutoRollbackJudgesTheFirstStart(t *testing.T) {
	t.Run("agent definition", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.report("stopped", "idle", x.e.now.Add(30*time.Second))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.rollbackPass(t, x.e.now.Add(2*time.Hour))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		first := x.e.now.Add(6 * time.Hour)
		x.session(t, "ags_first", "ik_first", first)
		x.reportAt(first.Add(20*time.Second), WorkloadContainerStatus{
			ID: "wlc_agent", State: "stopped", Instances: []WorkloadInstanceStatus{{Key: "ik_first", State: "start_failed"}},
		})
		x.rollbackPass(t, first.Add(time.Minute))
		x.wantRolledBack(t, sw, "start_failed")
	})
	t.Run("generic on demand", func(t *testing.T) {
		x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
		x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "stopped", Reason: "idle", Since: x.e.now.Add(-time.Hour)})
		x.confirmIdlePass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		first := x.e.now.Add(3 * time.Hour)
		x.reportAt(first, WorkloadContainerStatus{ID: "wlc_gen", State: "start_failed", Reason: "image_load_failed", Since: first, RunningImage: testImageRef("9")})
		x.rollbackPass(t, first.Add(time.Minute))
		x.wantRolledBack(t, sw, "start_failed")
	})
	t.Run("a later start after a good first one", func(t *testing.T) {
		x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
		x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "running", Since: x.e.now.Add(20 * time.Second), RunningImage: testImageRef("9")})
		x.confirmIdlePass(t, x.e.now.Add(time.Minute))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		later := x.e.now.Add(3 * time.Hour)
		x.reportAt(later, WorkloadContainerStatus{ID: "wlc_gen", State: "crashed", Reason: "exited", Since: later, RunningImage: testImageRef("9")})
		x.rollbackPass(t, later.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
}

// TestAutoRollbackCountsOnlyTheNewImage: an instance whose session began
// before the switch (it crashed and stays crashed while its stop runs) and a
// container failure with a reason that is not the image's do not roll an
// auto switch back (final review A-I2).
func TestAutoRollbackCountsOnlyTheNewImage(t *testing.T) {
	t.Run("instance of an older session", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.session(t, "ags_old", "ik_old", x.e.now.Add(-time.Hour))
		x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{
			ID: "wlc_agent", State: "stopped", Instances: []WorkloadInstanceStatus{{Key: "ik_old", State: "crashed"}},
		})
		x.session(t, "ags_new", "ik_new", x.e.now.Add(40*time.Second))
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	t.Run("instance without a session", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.session(t, "ags_new", "ik_new", x.e.now.Add(10*time.Second))
		x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{
			ID: "wlc_agent", State: "stopped", Instances: []WorkloadInstanceStatus{{Key: "ik_unknown", State: "start_failed"}},
		})
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	for _, reason := range []string{"volume_lease_lost", "area_sync_failed", "docker_unreachable", ""} {
		t.Run("reason "+reason, func(t *testing.T) {
			x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeMcp)
			at := x.e.now.Add(30 * time.Second)
			x.reportAt(at, WorkloadContainerStatus{ID: "wlc_gen", State: "crashed", Reason: reason, Since: at, RunningImage: testImageRef("9")})
			x.confirmIdlePass(t, x.e.now.Add(time.Minute))
			x.rollbackPass(t, x.e.now.Add(time.Minute))
			x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
		})
	}
	// A failed start call counts with the backend's reason, but only in
	// start_failed (fix wave re-review N2): Docker's docker_error for a
	// start the daemon refuses, the VM backend's start_failed.
	for _, tc := range []struct {
		state, reason string
		rolled        bool
	}{
		{"start_failed", "docker_error", true},
		{"start_failed", "start_failed", true},
		{"crashed", "docker_error", false},
		{"backoff", "start_failed", false},
	} {
		t.Run(tc.state+" "+tc.reason, func(t *testing.T) {
			x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
			at := x.e.now.Add(30 * time.Second)
			x.reportAt(at, WorkloadContainerStatus{ID: "wlc_gen", State: tc.state, Reason: tc.reason, Since: at, RunningImage: testImageRef("9")})
			x.confirmIdlePass(t, x.e.now.Add(time.Minute))
			x.rollbackPass(t, x.e.now.Add(time.Minute))
			want := routing.WorkloadImageSwitchApplied
			if tc.rolled {
				want = routing.WorkloadImageSwitchRolledBack
			}
			x.wantSwitchState(t, sw.ID, want)
		})
	}
	t.Run("generic instances before the confirmation", func(t *testing.T) {
		x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeMcp)
		at := x.e.now.Add(30 * time.Second)
		// The report the switch waits on still lists an instance of the old
		// spec: it does not count, though the container runs the target.
		x.reportAt(at, WorkloadContainerStatus{
			ID: "wlc_gen", State: "running", Since: at, RunningImage: testImageRef("9"), SwitchPending: true,
			Instances: []WorkloadInstanceStatus{{Key: "ik_user", State: "crashed"}},
		})
		x.rollbackPass(t, x.e.now.Add(time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchWaitingIdle)
	})
}

// TestAutoRollbackOfAnAgentWaitsForIdle: the rollback of an auto-switched
// agent definition goes through the idle gate: while a session still lives
// on the new version, it waits (the auto switch is rolled back, nothing is
// dropped), and it applies once the definition is idle (final review A-I2,
// ADR-201: an automatic switch never ends a live session).
func TestAutoRollbackOfAnAgentWaitsForIdle(t *testing.T) {
	x, sw, g := autoSwitchedAgentGate(t)
	x.session(t, "ags_fail", "ik_fail", x.e.now.Add(10*time.Second))
	x.session(t, "ags_live", "ik_live", x.e.now.Add(20*time.Second))
	x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{
		ID: "wlc_agent", State: "stopped", Instances: []WorkloadInstanceStatus{
			{Key: "ik_fail", State: "crashed"}, {Key: "ik_live", State: "running"},
		},
	})
	g.setLive("wlc_agent", true)
	x.rollbackPass(t, x.e.now.Add(time.Minute))
	if auto := x.switchRecord(t, sw.ID); auto.State != routing.WorkloadImageSwitchRolledBack || auto.ErrorCode != "crashed" {
		t.Fatalf("auto switch = %+v", auto)
	}
	list := x.switchesOf(t, "wlc_agent")
	i := slices.IndexFunc(list, func(s routing.WorkloadImageSwitch) bool { return s.Mode == routing.WorkloadImageSwitchRollback })
	if i < 0 || list[i].State != routing.WorkloadImageSwitchWaitingIdle {
		t.Fatalf("switches = %+v", list)
	}
	back := list[i]
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("9") || len(x.dropped) != 0 {
		t.Fatalf("image %s, dropped %v while a session is live", c.Image, x.dropped)
	}
	// The next passes record nothing new while it waits.
	x.rollbackPass(t, x.e.now.Add(2*time.Minute))
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	x.wantSwitchState(t, back.ID, routing.WorkloadImageSwitchWaitingIdle)
	if list := x.switchesOf(t, "wlc_agent"); len(list) != 2 {
		t.Fatalf("switches while waiting = %+v", list)
	}
	g.setLive("wlc_agent", false)
	if err := x.e.svc.ApplyQueuedImageSwitches(x.e.ctx, x.e.now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	x.wantSwitchState(t, back.ID, routing.WorkloadImageSwitchApplied)
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("1") || !slices.Equal(x.dropped, []string{"wlc_agent"}) {
		t.Fatalf("image %s, dropped %v once idle", c.Image, x.dropped)
	}
}

// TestAutoSwitchSupersedesAnOutdatedTarget: a queued auto switch whose copy
// failed does not hold the definition back once a newer version is the
// latest: it is superseded and the definition switches to the newer one
// (final review A-I3). An outdated switch that wrote its image already is
// left to its own pass.
func TestAutoSwitchSupersedesAnOutdatedTarget(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("1"), nil)
	x.autoUpdate(t, "wlc_agent")
	x.autoSwitchPass(t, x.e.now)
	stale := x.onlySwitch(t, "wlc_agent")
	for _, j := range x.switchJobs(t, x.wl1.ID) {
		if err := x.e.routes.FinishStorageJob(x.e.ctx, j.ID, routing.StorageJobFailed, x.e.now, "image.load_failed", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	// The copy failed for good: the switch stays queued.
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	x.wantSwitchState(t, stale.ID, routing.WorkloadImageSwitchQueued)
	// 2.18.0 becomes the latest and is ready on the server.
	x.version(t, "spk_img5", "2.18.0", "5", x.e.now.Add(2*time.Hour))
	x.readyOn(t, x.wl1.ID, "5")
	x.autoSwitchPass(t, x.e.now.Add(2*time.Minute))
	x.wantSwitchState(t, stale.ID, routing.WorkloadImageSwitchSuperseded)
	list := x.switchesOf(t, "wlc_agent")
	if len(list) != 2 || list[0].ToImage != testImageRef("5") || list[0].State != routing.WorkloadImageSwitchApplied {
		t.Fatalf("switches = %+v", list)
	}
	if c := x.container(t, "wlc_agent"); c.Image != testImageRef("5") {
		t.Fatalf("image = %s", c.Image)
	}
}

// TestConfirmIdleSwitchAfterAgentDowngrade: a generic switch waiting for
// idle whose agent was replaced by one without apply when_idle is sent no
// apply, so the older agent takes the new spec at once and reports no
// running image: its next report confirms the switch (final review A-M5).
func TestConfirmIdleSwitchAfterAgentDowngrade(t *testing.T) {
	x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
	x.undeclare(x.wl1.ID, AgentFeatureWorkloadImageApplyWhenIdle)
	if entry, _ := x.documentEntry(t, x.wl1.ID, "wlc_gen"); entry.Apply != "" || entry.Image != testImageRef("9") {
		t.Fatalf("entry for the older agent = %+v", entry)
	}
	x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "running", Since: x.e.now.Add(20 * time.Second)})
	x.confirmIdlePass(t, x.e.now.Add(time.Minute))
	x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
}

// TestAutoRollbackFirstStartIsPersisted: the first start of the new image
// is stored on the switch, set once, so after a gateway restart (nothing in
// memory) a crash hours later, whose since lies inside the startup window
// of the pass, is not taken for the first start (fix wave re-review N3).
func TestAutoRollbackFirstStartIsPersisted(t *testing.T) {
	x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
	started := x.e.now.Add(20 * time.Second)
	x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "running", Since: started, RunningImage: testImageRef("9")})
	x.confirmIdlePass(t, x.e.now.Add(time.Minute))
	x.rollbackPass(t, x.e.now.Add(time.Minute))
	got := x.switchRecord(t, sw.ID)
	if got.State != routing.WorkloadImageSwitchApplied || got.FirstStartedAt == nil || !got.FirstStartedAt.Equal(started) {
		t.Fatalf("switch = %+v, want applied with first start %v", got, started)
	}
	later := x.e.now.Add(3 * time.Hour)
	x.reportAt(later, WorkloadContainerStatus{ID: "wlc_gen", State: "crashed", Reason: "exited", Since: later, RunningImage: testImageRef("9")})
	x.rollbackPass(t, later.Add(time.Minute))
	got = x.switchRecord(t, sw.ID)
	if got.State != routing.WorkloadImageSwitchApplied || got.FirstStartedAt == nil || !got.FirstStartedAt.Equal(started) {
		t.Fatalf("switch after the later crash = %+v", got)
	}
}

// TestAutoSwitchOutdatedRecoversALostAppliedRecord: a queued auto switch
// whose image was written but whose applied record was lost is recorded
// applied, not superseded, when a newer latest appears before the next pass
// (fix wave re-review N4); the definition then switches on from there.
func TestAutoSwitchOutdatedRecoversALostAppliedRecord(t *testing.T) {
	x, _ := newAutoSwitchFixture(t)
	x.agentDefinition(t, "wlc_agent", x.wl1.ID, testImageRef("9"), nil)
	x.autoUpdate(t, "wlc_agent")
	if err := x.e.routes.CreateWorkloadImageSwitch(x.e.ctx, routing.WorkloadImageSwitch{
		ID: "wis_lost", ContainerID: "wlc_agent", ServerID: x.wl1.ID, ImageName: testImageName,
		FromImage: testImageRef("1"), ToImage: testImageRef("9"), Mode: routing.WorkloadImageSwitchAuto,
		State: routing.WorkloadImageSwitchQueued, InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: x.e.now, UpdatedAt: x.e.now,
	}); err != nil {
		t.Fatal(err)
	}
	x.version(t, "spk_img5", "2.18.0", "5", x.e.now.Add(2*time.Hour))
	x.readyOn(t, x.wl1.ID, "5")
	x.autoSwitchPass(t, x.e.now.Add(time.Minute))
	x.wantSwitchState(t, "wis_lost", routing.WorkloadImageSwitchApplied)
	list := x.switchesOf(t, "wlc_agent")
	if len(list) != 2 || list[0].FromImage != testImageRef("9") || list[0].ToImage != testImageRef("5") {
		t.Fatalf("switches = %+v", list)
	}
}

// TestWaitingIdleSwitchHoldsItsFromImage: a generic or MCP auto switch
// waiting for idle has written its target, and the agent takes the new
// spec before the confirmation; its from-image is held as rollback from
// then, in the workload document and for retention, so the agent does not
// collect the version a rollback returns to (live check, bug 2).
func TestWaitingIdleSwitchHoldsItsFromImage(t *testing.T) {
	x, sw := autoSwitchedGeneric(t, routing.WorkloadTypeGeneric)
	if sw.FromImage != testImageRef("1") {
		t.Fatalf("switch = %+v", sw)
	}
	held, err := x.e.svc.heldImagesFor(x.e.ctx, x.wl1.ID)
	if err != nil || !slices.Contains(held, AgentHeldImageDTO{Image: testImageRef("1"), Reason: HeldReasonRollback}) {
		t.Fatalf("held images while the switch waits = %+v, %v", held, err)
	}
	digests, err := x.e.svc.heldImageDigests(x.e.ctx, testImageName)
	if err != nil || !digests[imageDigest("1")] {
		t.Fatalf("retention holds = %v, %v", digests, err)
	}
	// Confirmed: the latest applied switch keeps holding it.
	x.reportAt(x.e.now.Add(30*time.Second), WorkloadContainerStatus{ID: "wlc_gen", State: "running", Since: x.e.now.Add(20 * time.Second), RunningImage: testImageRef("9")})
	x.confirmIdlePass(t, x.e.now.Add(time.Minute))
	x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	if held, err := x.e.svc.heldImagesFor(x.e.ctx, x.wl1.ID); err != nil || !slices.Contains(held, AgentHeldImageDTO{Image: testImageRef("1"), Reason: HeldReasonRollback}) {
		t.Fatalf("held images after the confirmation = %+v, %v", held, err)
	}
}
