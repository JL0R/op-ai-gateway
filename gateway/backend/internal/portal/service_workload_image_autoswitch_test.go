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
	x, _ := newAutoSwitchFixture(t)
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
	return x, sw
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
		x.report("crashed", "exit", x.e.now.Add(30*time.Second))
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
		// startup timeout 120 s + 5 min grace
		x.report("crashed", "exit", x.e.now.Add(8*time.Minute))
		x.rollbackPass(t, x.e.now.Add(8*time.Minute))
		x.wantSwitchState(t, sw.ID, routing.WorkloadImageSwitchApplied)
	})
	t.Run("a failure from before the switch", func(t *testing.T) {
		x, sw := autoSwitchedAgent(t)
		x.report("crashed", "exit", x.e.now.Add(-time.Minute))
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
