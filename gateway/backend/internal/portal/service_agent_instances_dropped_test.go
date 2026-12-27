// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// testNextImage is another pinned image than testContainerImage.
const testNextImage = "registry.example.test/team/app@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

// dropRecorder records, in order, the agent-instances-dropped hook ("drop:<container>")
// and the workload document push ("doc:<server>").
type dropRecorder struct {
	mu     sync.Mutex
	events []string
}

func recordDrops(x *mcpContainerFixture) *dropRecorder {
	r := &dropRecorder{}
	x.s.SetAgentInstancesDroppedHook(func(containerID string, deleted bool) {
		r.add("drop:" + containerID)
		if deleted {
			r.add("deleted:" + containerID)
		}
	})
	x.s.SetWorkloadContainerDocumentChangedHook(func(serverID string) { r.add("doc:" + serverID) })
	return r
}

func (r *dropRecorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// take returns the events since the last take and forgets them.
func (r *dropRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.events
	r.events = nil
	return out
}

// dropsBeforePush fails unless events hold exactly one drop for containerID and it
// precedes every document push.
func dropsBeforePush(t *testing.T, events []string, containerID string) {
	t.Helper()
	drop := slices.Index(events, "drop:"+containerID)
	if drop < 0 || slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, "drop:") }) != drop ||
		slices.IndexFunc(events[drop+1:], func(e string) bool { return strings.HasPrefix(e, "drop:") }) >= 0 {
		t.Fatalf("events %v, want exactly one drop:%s", events, containerID)
	}
	for _, e := range events[:drop] {
		if strings.HasPrefix(e, "doc:") {
			t.Fatalf("events %v: the document was pushed before the drop", events)
		}
	}
	if !slices.ContainsFunc(events[drop:], func(e string) bool { return strings.HasPrefix(e, "doc:") }) {
		t.Fatalf("events %v: no document push after the drop", events)
	}
}

func noDrop(t *testing.T, events []string) {
	t.Helper()
	if slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "drop:") }) {
		t.Fatalf("events %v, want no drop", events)
	}
}

// A template save that changes the container's spec hash drops the live instances, so
// the gateway is told before the new document goes out (and ends the sessions
// instance_lost, spec §7); a save that leaves the hash alone drops nothing.
func TestAgentTemplateSpecChangeDropsInstances(t *testing.T) {
	x := newAgentTemplateFixture(t)
	dto := x.create(t, x.wlCM, x.input("drops"))
	r := recordDrops(x.mcpContainerFixture)

	t.Run("no spec change", func(t *testing.T) {
		upd := dto.Input()
		registry := testRegistryAuth
		upd.Name, upd.MaxSessions, upd.IdleTimeoutSeconds, upd.MaxSessionSeconds = "Renamed", 3, 600, 3600
		upd.StartupTimeoutSeconds, upd.RegistryAuth, upd.ApprovalWaitSeconds = 90, &registry, 120
		if _, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd); err != nil {
			t.Fatal(err)
		}
		events := r.take()
		noDrop(t, events)
		if !slices.Contains(events, "doc:"+x.wl.ID) {
			t.Fatalf("events %v: the document was not pushed", events)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*AgentTemplateInput)
	}{
		{"image", func(in *AgentTemplateInput) { in.Image = testNextImage }},
		{"env", func(in *AgentTemplateInput) { in.Env = map[string]string{"MODE": "fast"} }},
		{"args", func(in *AgentTemplateInput) { in.Args = []string{"--verbose"} }},
		{"memory", func(in *AgentTemplateInput) { in.MemoryMB = 512 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur, err := x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID)
			if err != nil {
				t.Fatal(err)
			}
			upd := cur.Input()
			tc.edit(&upd)
			if _, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd); err != nil {
				t.Fatal(err)
			}
			events := r.take()
			dropsBeforePush(t, events, dto.ContainerID)
			if slices.Contains(events, "deleted:"+dto.ContainerID) {
				t.Fatalf("events %v: a changed definition reported as deleted", events)
			}
		})
	}
	t.Run("delete", func(t *testing.T) {
		if err := x.s.DeleteAgentTemplate(x.ctx, x.wlCM, dto.ID); err != nil {
			t.Fatal(err)
		}
		events := r.take()
		dropsBeforePush(t, events, dto.ContainerID)
		if !slices.Contains(events, "deleted:"+dto.ContainerID) {
			t.Fatalf("events %v: the delete was not reported as one", events)
		}
	})
}

// The generic container routes can edit an agent definition too; the same rule holds
// there, and a non-agent container never reports a drop.
func TestAgentContainerGenericPathDropsInstances(t *testing.T) {
	x := newMcpContainerFixture(t)
	noPort := func(r *WorkloadContainerRequest) { r.Port = nil }
	c := x.container(t, routing.WorkloadTypeAgent, noPort)
	generic := x.container(t, routing.WorkloadTypeGeneric, nil)
	r := recordDrops(x)
	agentReq := func(edit func(*WorkloadContainerRequest)) WorkloadContainerRequest {
		req := validContainerRequest(x.wl.ID)
		req.Name, req.WorkloadType, req.Port = c.Name, routing.WorkloadTypeAgent, nil
		if edit != nil {
			edit(&req)
		}
		return req
	}

	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, agentReq(func(q *WorkloadContainerRequest) { q.IdleTimeoutSeconds = 900 })); err != nil {
		t.Fatal(err)
	}
	noDrop(t, r.take())
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, agentReq(func(q *WorkloadContainerRequest) { q.Image = testNextImage })); err != nil {
		t.Fatal(err)
	}
	dropsBeforePush(t, r.take(), c.ID)
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"TOKEN": "v1"}, nil); err != nil {
		t.Fatal(err)
	}
	dropsBeforePush(t, r.take(), c.ID)

	genReq := validContainerRequest(x.wl.ID)
	genReq.Name, genReq.Image = generic.Name, testNextImage
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, generic.ID, genReq); err != nil {
		t.Fatal(err)
	}
	noDrop(t, r.take())

	if err := x.s.DeleteWorkloadContainer(x.ctx, x.wlCM, c.ID); err != nil {
		t.Fatal(err)
	}
	events := r.take()
	dropsBeforePush(t, events, c.ID)
	if !slices.Contains(events, "deleted:"+c.ID) {
		t.Fatalf("events %v: the delete was not reported as one", events)
	}
}

// A switch of the server's isolation policy recreates every agent definition
// whose effective isolation it changes, so their running sessions end before the
// document goes out; one that is vm on its own, or a non-agent definition,
// drops nothing.
func TestServerIsolationPolicyDropsAgentInstances(t *testing.T) {
	x := newMcpContainerFixture(t)
	noPort := func(r *WorkloadContainerRequest) { r.Port = nil }
	c := x.container(t, routing.WorkloadTypeAgent, noPort)
	x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port, r.Isolation = nil, routing.WorkloadIsolationVM })
	x.container(t, routing.WorkloadTypeGeneric, nil)
	r := recordDrops(x)

	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.wlCM, x.wl.ID, routing.WorkloadIsolationVM); err != nil {
		t.Fatal(err)
	}
	dropsBeforePush(t, r.take(), c.ID)
	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.wlCM, x.wl.ID, routing.WorkloadIsolationVM); err != nil {
		t.Fatal(err)
	}
	noDrop(t, r.take())
	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.wlCM, x.wl.ID, routing.WorkloadIsolationContainer); err != nil {
		t.Fatal(err)
	}
	dropsBeforePush(t, r.take(), c.ID)
}

// failingListStore fails the next fail lists of a server's definitions.
type failingListStore struct {
	routing.Store
	fail *atomic.Int32
}

func (f failingListStore) WorkloadContainersByServer(ctx context.Context, id string) ([]routing.WorkloadContainer, error) {
	if f.fail.Add(-1) >= 0 {
		return nil, errors.New("list down")
	}
	return f.Store.WorkloadContainersByServer(ctx, id)
}

// A definition list that cannot be read before an isolation switch counts as
// changed, like a hash that cannot be computed: every agent definition on the
// server has its instances dropped before the push, a non-agent one does not.
func TestServerIsolationPolicyListFailureDropsEveryAgent(t *testing.T) {
	x := newMcpContainerFixture(t)
	noPort := func(r *WorkloadContainerRequest) { r.Port = nil }
	a := x.container(t, routing.WorkloadTypeAgent, noPort)
	b := x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port, r.Isolation = nil, routing.WorkloadIsolationVM })
	x.container(t, routing.WorkloadTypeGeneric, nil)
	r := recordDrops(x)
	fail := &atomic.Int32{}
	fail.Store(1)
	x.s.routes = failingListStore{Store: x.s.routes, fail: fail}

	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.wlCM, x.wl.ID, routing.WorkloadIsolationVM); err != nil {
		t.Fatal(err)
	}
	events := r.take()
	var drops []string
	for _, e := range events {
		if strings.HasPrefix(e, "drop:") {
			drops = append(drops, strings.TrimPrefix(e, "drop:"))
		}
		if strings.HasPrefix(e, "doc:") && len(drops) < 2 {
			t.Fatalf("events %v: the document was pushed before the drops", events)
		}
	}
	slices.Sort(drops)
	want := []string{a.ID, b.ID}
	slices.Sort(want)
	if !slices.Equal(drops, want) || !slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "doc:") }) {
		t.Fatalf("events %v, want drops %v then a push", events, want)
	}
}
