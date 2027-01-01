// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// whenIdle is s under a new spec hash, to be applied only when idle.
func whenIdle(s ContainerSpec, hash string) ContainerSpec {
	s.SpecHash, s.Apply = hash, ApplyWhenIdle
	return s
}

// runningSpecs are the spec hash labels of the running Docker containers.
func runningSpecs(fd *fakeDocker) []string {
	var out []string
	for _, c := range fd.running() {
		out = append(out, c.labels["op.workload.spec"])
	}
	return out
}

// waitRunningOn waits until id runs one container, created from spec hash.
func (h *harness) waitRunningOn(id, hash string) {
	h.t.Helper()
	h.waitFor(id+" running on "+hash, func() bool {
		st, _ := h.status(id)
		run := runningSpecs(h.fd)
		return st.State == StateRunning && len(run) == 1 && run[0] == hash
	})
}

func (h *harness) switchPending(id string) bool {
	h.t.Helper()
	st, ok := h.status(id)
	if !ok {
		h.t.Fatalf("%s is not in the status", id)
	}
	return st.SwitchPending
}

func TestWhenIdleKeepsBusyContainer(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "on_demand")
	h.r.Apply(docOf(s))
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("Ensure: %v", res.err)
	}

	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()
	if got := fd.callsWith("stop "); len(got) != 0 {
		t.Fatalf("a busy container was stopped: %v", got)
	}
	if got := runningSpecs(fd); len(got) != 1 || got[0] != "h1-a" {
		t.Fatalf("running = %v, want the old spec", got)
	}
	if !h.switchPending("a") {
		t.Fatal("switch_pending not reported while the old spec runs")
	}

	res.release()
	h.waitRunningOn("a", "h2")
	if h.switchPending("a") {
		t.Fatal("switch_pending still reported after the switch")
	}
	h.settled()
	if got := fd.callsWith("start "); len(got) != 2 {
		t.Fatalf("starts = %v, want exactly two", got)
	}
}

func TestWhenIdleStoppedTakesSpecAtOnce(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "on_demand")
	h.r.Apply(docOf(s))
	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()
	if h.switchPending("a") {
		t.Fatal("a stopped container reports switch_pending")
	}
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("a stopped on_demand container was created: %v", got)
	}
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("Ensure: %v", res.err)
	}
	defer res.release()
	if got := runningSpecs(fd); len(got) != 1 || got[0] != "h2" {
		t.Fatalf("running = %v, want the new spec", got)
	}
}

func TestWhenIdleWaitsForWaiters(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false) // the waiter stays: the container keeps starting
	h := newHarness(t, fd, nil)
	s := wspec("a", "on_demand")
	h.r.Apply(docOf(s))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := h.r.Ensure(ctx, "a")
		done <- err
	}()
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })

	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()
	if got := fd.callsWith("stop "); len(got) != 0 {
		t.Fatalf("a container with a waiter was stopped: %v", got)
	}
	if !h.switchPending("a") {
		t.Fatal("switch_pending not reported while a waiter waits")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure = %v", err)
	}
	h.waitFor("a start on the new spec", func() bool {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		for _, c := range fd.ctrs {
			if c.labels["op.workload.spec"] == "h2" {
				return true
			}
		}
		return false
	})
	if h.switchPending("a") {
		t.Fatal("switch_pending still reported after the switch")
	}
	if got := fd.callsWith("stop "); len(got) != 1 {
		t.Fatalf("stops = %v, want the old container's one", got)
	}
}

func TestWhenIdlePinnedModeSwitchesWhenQuiet(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.startGate = gate
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	h.waitFor("a start in flight", func() bool { return len(fd.callsWith("create ")) >= 1 })

	// Starting (its start pipeline in flight): the new spec waits.
	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()
	if !h.switchPending("a") {
		t.Fatal("switch_pending not reported while starting")
	}
	close(gate) // the old spec comes up, nobody uses it: its first quiet moment
	h.waitRunningOn("a", "h2")
	if h.switchPending("a") {
		t.Fatal("switch_pending still reported after the switch")
	}

	// Running and pinned by an open stream: the switch waits for its release.
	release := h.r.Open("a")
	h.r.Apply(docOf(whenIdle(s, "h3")))
	h.settled()
	if got := runningSpecs(fd); len(got) != 1 || got[0] != "h2" {
		t.Fatalf("running = %v, want h2 while pinned", got)
	}
	release()
	h.waitRunningOn("a", "h3")

	// Running and quiet when the document arrives: the switch is immediate.
	h.r.Apply(docOf(whenIdle(s, "h4")))
	h.waitRunningOn("a", "h4")
	h.settled()
	if got := fd.callsWith("start "); len(got) != 4 {
		t.Fatalf("starts = %v, want one per spec", got)
	}
}

func TestWhenIdleNewerDocumentReplacesPending(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	h.waitRunningOn("a", "h1-a")
	release := h.r.Open("a")

	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.r.Apply(docOf(whenIdle(s, "h3")))
	h.settled()
	if !h.switchPending("a") || len(fd.callsWith("stop ")) != 0 {
		t.Fatalf("pending = %v, stops = %v", h.switchPending("a"), fd.callsWith("stop "))
	}
	// Back to the spec that runs: nothing is pending any more.
	h.r.Apply(docOf(whenIdle(s, "h1-a")))
	h.settled()
	if h.switchPending("a") {
		t.Fatal("switch_pending after the document returned to the running spec")
	}
	h.r.Apply(docOf(whenIdle(s, "h3")))
	release()
	h.waitRunningOn("a", "h3")
	h.settled()
	if got := fd.callsWith("start "); len(got) != 2 {
		t.Fatalf("starts = %v, want the first and the one on h3", got)
	}
}

func TestWhenIdleAdminStateActsAtOnce(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	h.waitRunningOn("a", "h1-a")
	release := h.r.Open("a")
	defer release()
	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()

	// force_stopped is not part of the spec hash: it stops the container
	// now, pending switch or not.
	stopped := whenIdle(s, "h2")
	stopped.AdminState = "force_stopped"
	h.r.Apply(docOf(stopped))
	st := h.waitState("a", StateStopped)
	if st.Reason != ReasonForceStopped {
		t.Fatalf("status = %+v", st)
	}
}

func TestWhenIdlePerUserInstances(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := mcpSpec("m", 0)
	h.r.Apply(docOf(s))
	old := h.mustInstance("m", ikey(1), map[string]string{}) // held: busy

	h.r.Apply(docOf(whenIdle(s, "h2")))
	h.settled()
	if c := fd.byName("op-wl-m-u-" + ikey(1)); c == nil || !c.running || c.labels["op.workload.spec"] != "h1-m" {
		t.Fatalf("busy instance = %+v, want it running on the old spec", c)
	}
	if !h.switchPending("m") {
		t.Fatal("switch_pending not reported while an instance runs the old spec")
	}
	// The busy instance still serves its user on the old spec.
	again := h.mustInstance("m", ikey(1), nil)
	again.release()

	fresh := h.mustInstance("m", ikey(2), map[string]string{})
	defer fresh.release()
	if c := fd.byName("op-wl-m-u-" + ikey(2)); c == nil || c.labels["op.workload.spec"] != "h2" {
		t.Fatalf("new instance = %+v, want the new spec", c)
	}

	old.release()
	h.waitInstanceGone("m", ikey(1))
	if h.switchPending("m") {
		t.Fatal("switch_pending still reported after the old instance went")
	}
	if c := fd.byName("op-wl-m-u-" + ikey(2)); c == nil || !c.running {
		t.Fatal("the new instance stopped with the old one")
	}
}

func TestWithoutApplyRestartsAsBefore(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "on_demand")
	h.r.Apply(docOf(s))
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("Ensure: %v", res.err)
	}
	defer res.release()

	changed := s
	changed.SpecHash = "h2"
	h.r.Apply(docOf(changed))
	h.waitRunningOn("a", "h2")
	if h.switchPending("a") {
		t.Fatal("switch_pending without apply")
	}

	// The per-user instances of a changed definition go at once.
	m := mcpSpec("m", 0)
	h.r.Apply(docOf(changed, m))
	inst := h.mustInstance("m", ikey(1), map[string]string{})
	defer inst.release()
	m.SpecHash = "h2-m"
	h.r.Apply(docOf(changed, m))
	h.waitFor("busy instance removed on a spec change", func() bool { return fd.byName("op-wl-m-u-"+ikey(1)) == nil })
	if h.switchPending("m") {
		t.Fatal("switch_pending for a definition without apply")
	}

	// The document without apply keeps its JSON shape.
	raw, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"apply"`) {
		t.Fatalf("spec without apply marshals %s", raw)
	}
}

func TestWhenIdleKeepsThePendingImage(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	h.waitRunningOn("a", "h1-a")
	release := h.r.Open("a")
	defer release()

	next := whenIdle(s, "h2")
	next.Image = "ghcr.io/acme/next" + testDigest
	h.r.Apply(docOf(next))
	var keep []string
	h.r.call(func() { keep = h.r.imageKeep() })
	if !slices.Contains(keep, testImage) || !slices.Contains(keep, next.Image) {
		t.Fatalf("keep = %v, want the running and the pending image", keep)
	}
}
