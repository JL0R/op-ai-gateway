// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/areasync"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	testStateDir    = "/home/node/.codex"
	testLeaseHolder = "srv_wl/ags_0123456789abcdef0123456789abcdef"
)

// stateArea is testAreaB as an instance's state area: no root, mounted at
// testStateDir, synced every interval under the lease of testLeaseHolder.
func stateArea(srv *httptest.Server) InstanceArea {
	a := testArea(srv, testAreaB, "", areaAccessRW)
	a.Kind, a.MountPath, a.LeaseHolder = AreaKindState, testStateDir, testLeaseHolder
	a.Mode, a.IntervalSeconds = areasync.ModeInterval, 30
	return a
}

// newStateAreaServer is newAreaServer with testAreaB exclusive: every
// append to it needs the current lease's epoch.
func newStateAreaServer(t *testing.T, fd *fakeDocker) *httptest.Server {
	t.Helper()
	srv, svc := newAreaListener(t, fd)
	doc := areaGrants()
	for i := range doc.Storage.Areas {
		doc.Storage.Areas[i].Exclusive = doc.Storage.Areas[i].AreaID == testAreaB
	}
	svc.Apply(doc)
	return srv
}

// stateClient is another rw client of the state area (as a second run would
// be, or the gateway).
func stateClient(t *testing.T, srv *httptest.Server) *areaclient.Client {
	t.Helper()
	keys, err := areacrypt.Derive(testAreaB, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return areaclient.New(areaclient.Target{BaseURL: srv.URL, Secret: testAreaRW}, keys, nil)
}

func TestParseInstanceAreasStateKind(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	root := testArea(srv, testAreaA, "/me", areaAccessRW)
	state := stateArea(srv)
	got, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{root, state}))
	if !ok || len(got) != 2 || got[1].Kind != AreaKindState || got[1].MountPath != testStateDir || got[1].LeaseHolder != testLeaseHolder {
		t.Fatalf("a root with a state area: %+v %v", got, ok)
	}
	bad := map[string]func(a *InstanceArea){
		"state with a root":    func(a *InstanceArea) { a.Root = "/state" },
		"no lease holder":      func(a *InstanceArea) { a.LeaseHolder = "" },
		"holder with a space":  func(a *InstanceArea) { a.LeaseHolder = "a b" },
		"read-only":            func(a *InstanceArea) { a.Access = areaAccessRO },
		"relative mount":       func(a *InstanceArea) { a.MountPath = "home/node/.codex" },
		"unclean mount":        func(a *InstanceArea) { a.MountPath = "/home/../etc" },
		"mount at /":           func(a *InstanceArea) { a.MountPath = "/" },
		"mount in /workspace":  func(a *InstanceArea) { a.MountPath = "/workspace/me" },
		"mount at /workspace":  func(a *InstanceArea) { a.MountPath = "/workspace" },
		"mount in /proc":       func(a *InstanceArea) { a.MountPath = "/proc/self" },
		"unknown kind":         func(a *InstanceArea) { a.Kind = "volume" },
		"no mount path":        func(a *InstanceArea) { a.MountPath = "" },
		"root with mount path": func(a *InstanceArea) { a.Kind, a.Root = "", "/state" },
	}
	for name, edit := range bad {
		a := state
		edit(&a)
		if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{root, a})); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	second := state
	second.AreaID = "far_00000000000000000000000000000001"
	if _, ok := parseInstanceAreas(encodeAreas(t, []InstanceArea{root, state, second})); ok {
		t.Error("two state areas were accepted")
	}
}

// The state area is mounted at its state_dir, outside /workspace, and never
// excluded from or nested in a root. Its copy holds the area's lease under
// the session's holder for as long as the instance runs; the stop makes the
// final push under that lease and then releases it.
func TestStateAreaMountedAtStateDirUnderItsLease(t *testing.T) {
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newStateAreaServer(t, fd)
	key := ikey(1)
	iid := InstanceID("ag", key)
	res := h.ensureWithAreas("ag", key, []InstanceArea{testArea(srv, testAreaA, "/me", areaAccessRW), stateArea(srv)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	c := fd.byName("op-wl-ag-u-" + key)
	if c == nil {
		t.Fatalf("no container: %v", fd.allCalls())
	}
	want := []docker.Mount{
		{Type: docker.MountTypeBind, Source: workDir(dir, iid, testAreaB), Target: testStateDir},
		{Type: docker.MountTypeBind, Source: workDir(dir, iid, testAreaA), Target: "/workspace/me"},
	}
	if len(c.mounts) != 2 || c.mounts[0] != want[0] || c.mounts[1] != want[1] {
		t.Fatalf("mounts %+v, want %+v", c.mounts, want)
	}
	other := stateClient(t, srv)
	lease, err := other.Lease(context.Background())
	if err != nil || lease.Holder != testLeaseHolder || lease.Epoch == 0 {
		t.Fatalf("lease while running %+v, %v", lease, err)
	}
	// The agent writes its thread into its home.
	if err := os.WriteFile(filepath.Join(workDir(dir, iid, testAreaB), "thread.jsonl"), []byte(`{"turn":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	states, err := h.r.InstanceAreaStates(context.Background(), "ag", key)
	if err != nil || len(states) != 2 || states[0].Root != "/me" || states[1].Kind != AreaKindState || states[1].Mode != areasync.ModeInterval {
		t.Fatalf("states %+v, %v", states, err)
	}
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	tree, err := other.LoadTree(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tree.Nodes["/thread.jsonl"]; !ok {
		t.Fatalf("the final push left out the state: %v", tree.Paths())
	}
	if lease, err := other.Lease(context.Background()); err != nil || lease.Holder != "" {
		t.Fatalf("lease after the stop %+v, %v (want released)", lease, err)
	}
	if _, err := h.r.InstanceAreaStates(context.Background(), "ag", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("states of a gone instance: %v", err)
	}
}

// A state area another live holder leases (the session running elsewhere)
// refuses the start with area_leased before Docker creates anything.
func TestStateAreaLeasedElsewhereRefusesTheStart(t *testing.T) {
	fd := newFakeDocker()
	h, _ := areaHarness(t, fd, nil)
	srv := newStateAreaServer(t, nil)
	if _, err := stateClient(t, srv).Acquire(context.Background(), "srv_other/ags_1", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	res := h.ensureWithAreas("ag", ikey(1), []InstanceArea{testArea(srv, testAreaA, "/me", areaAccessRW), stateArea(srv)})
	if res.err == nil {
		res.release()
		t.Fatal("the instance started beside another holder")
	}
	var un ErrUnavailable
	if !errors.As(res.err, &un) || un.Reason != ReasonAreaLeased {
		t.Fatalf("err %v, want area_leased", res.err)
	}
	h.settled()
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Errorf("Docker was asked to create: %v", fd.allCalls())
	}
}

// The same holder's earlier run (an agent that crashed without releasing)
// does not block: the new run takes the lease over with a new epoch, so the
// old run's late appends are fenced.
func TestStateAreaTakesItsOwnLeaseOver(t *testing.T) {
	fd := newFakeDocker()
	h, _ := areaHarness(t, fd, nil)
	srv := newStateAreaServer(t, nil)
	old, err := stateClient(t, srv).Acquire(context.Background(), testLeaseHolder, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	res := h.ensureWithAreas("ag", ikey(1), []InstanceArea{testArea(srv, testAreaA, "/me", areaAccessRW), stateArea(srv)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	lease, err := stateClient(t, srv).Lease(context.Background())
	if err != nil || lease.Holder != testLeaseHolder || lease.Epoch <= old.Epoch {
		t.Fatalf("lease %+v (old epoch %d), %v", lease, old.Epoch, err)
	}
}

// A state area's tree mounts at its own state_dir only, and a root's tree
// never at a state_dir.
func TestPolicyStateAreaTarget(t *testing.T) {
	h, dir := areaHarness(t, newFakeDocker(), nil)
	state := filepath.Join(dir, "i", testAreaB, "work")
	root := filepath.Join(dir, "i", testAreaA, "work")
	h.r.areas.addFixed(state, testStateDir, false)
	h.r.areas.addCreated(root)
	bind := func(src, target string) []docker.Mount {
		return []docker.Mount{{Type: docker.MountTypeBind, Source: src, Target: target}}
	}
	if err := h.r.policyMounts(bind(state, testStateDir)); err != nil {
		t.Fatalf("the state dir mount was refused: %v", err)
	}
	for name, m := range map[string][]docker.Mount{
		"state elsewhere":       bind(state, "/home/node/.other"),
		"state in workspace":    bind(state, "/workspace/me"),
		"root at the state dir": bind(root, testStateDir),
	} {
		if err := h.r.policyMounts(m); reasonOf(err) != ReasonMountRefused {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// GET /c/<id>/u/<key>/areas answers the instance's sync states as a JSON
// array, 404 instance_not_found for an unknown instance; other methods are
// refused.
func TestRouterServesInstanceAreaStates(t *testing.T) {
	push := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	fe := &fakeEnsurer{addr: "127.0.0.1:1", wtype: WorkloadTypeAgent, areaStates: []AreaSyncState{
		{Root: "/me", Mode: areasync.ModeLive, Path: areasync.PathDirect, RTTMillis: 3, LastPush: &push},
		{Root: "/chat", Mode: areasync.ModeInterval, Path: areasync.PathRelay, Paused: true, PendingLocal: 2},
	}}
	rs := routerServer(t, fe)
	resp := authedGet(t, rs.URL+"/c/abc/u/"+testInstanceKey+"/areas", nil)
	var got []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, %v", resp.StatusCode, err)
	}
	if len(got) != 2 || got[0]["root"] != "/me" || got[0]["path"] != "direct" || got[0]["rtt_ms"] != float64(3) ||
		got[0]["last_push"] != "2026-12-24T09:00:00Z" || got[0]["last_pull"] != nil ||
		got[1]["path"] != "relay" || got[1]["paused"] != true || got[1]["pending_local"] != float64(2) {
		t.Fatalf("states %v", got)
	}
	fe.areaStatesErr = ErrNotFound
	resp = authedGet(t, rs.URL+"/c/abc/u/"+testInstanceKey+"/areas", nil)
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusNotFound || body["reason"] != ReasonInstanceNotFound {
		t.Fatalf("unknown instance: %d %v", resp.StatusCode, body)
	}
	req, _ := http.NewRequest(http.MethodPost, rs.URL+"/c/abc/u/"+testInstanceKey+"/areas", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	post, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = post.Body.Close()
	if post.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", post.StatusCode)
	}
}

// A state area whose lease is lost for good (taken over elsewhere) gives up its
// final push at the stop, as a volume does: the push can never be made, so
// the stop is not answered final_push_failed and the set is not left pending.
func TestStateAreaWithALeaseLostForGoodGivesUpItsFinalPush(t *testing.T) {
	fastLease(t)
	fd := newFakeDocker()
	h, dir := areaHarness(t, fd, nil)
	srv := newStateAreaServer(t, fd)
	key := ikey(1)
	iid := InstanceID("ag", key)
	res := h.ensureWithAreas("ag", key, []InstanceArea{stateArea(srv)})
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.release()
	if err := os.WriteFile(filepath.Join(workDir(dir, iid, testAreaB), "thread.jsonl"), []byte(`{"turn":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A later run of the same session took the lease over elsewhere.
	if _, err := stateClient(t, srv).Acquire(context.Background(), testLeaseHolder, time.Minute); err != nil {
		t.Fatal(err)
	}
	var set *instanceAreas
	h.r.call(func() { set = h.r.ctrs[iid].areaSet })
	h.waitFor("the lease lost for good", func() bool { return closed(set.leases[0].Lost()) })
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatalf("stop of an instance whose state lease is lost for good: %v", err)
	}
	if h.r.areas.pendingFor(iid) {
		t.Fatal("the set waits for a final push that can never be made")
	}
}
