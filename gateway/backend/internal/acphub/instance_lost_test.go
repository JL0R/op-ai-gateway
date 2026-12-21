// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"sync"
	"testing"
	"time"
)

// noMoreEnds fails when fe receives another terminal state within a short wait.
func noMoreEnds(t *testing.T, fe *testFrontend) {
	t.Helper()
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case e := <-fe.events:
			if endedEvent(e) {
				t.Fatalf("frontend %s: a second terminal state %+v", fe.id, e)
			}
		case <-deadline:
			return
		}
	}
}

// A dropped container definition (a spec-hash change saved in the portal) ends the
// sessions on that container instance_lost. The end is queued before the call returns,
// so the relay EOF of the dropped instance, which can only follow, finds the session
// ending and writes no instance_crashed.
func TestStopContainerEndsInstanceLost(t *testing.T) {
	f := newFixture(t, nil)
	s, a := f.start()
	otherReq := f.startReq()
	otherReq.ContainerID = "wc_2"
	other, err := f.hub.Start(f.ctx, otherReq)
	if err != nil {
		t.Fatal(err)
	}
	recv(t, f.relay.dialed, "dial of the other session")
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)

	if _, err := f.hub.StopContainer("wc_1", "bogus"); !errors.Is(err, ErrInvalidEndReason) {
		t.Fatalf("bogus reason: %v", err)
	}
	n, err := f.hub.StopContainer("wc_1", routing.AgentEndInstanceLost)
	if err != nil || n != 1 {
		t.Fatalf("StopContainer = %d, %v; want 1 session", n, err)
	}
	a.kill() // the instance drops right after the save

	if e := fe.next(t, endedEvent); e.State != routing.AgentStateEnded || e.EndReason != routing.AgentEndInstanceLost {
		t.Fatalf("end %+v", e)
	}
	noMoreEnds(t, fe)
	row := f.row(s.ID)
	if row.State != routing.AgentStateEnded || row.EndReason != routing.AgentEndInstanceLost {
		t.Fatalf("row %+v", row)
	}
	if !f.tokens.isRevoked(s.ID) {
		t.Fatal("run token not revoked")
	}
	// The session on another container is untouched.
	if r := f.row(other.ID); r.State != routing.AgentStateReady || r.EndReason != "" {
		t.Fatalf("other session %+v", r)
	}
	if n, err := f.hub.StopContainer("wc_1", routing.AgentEndInstanceLost); err != nil || n != 0 {
		t.Fatalf("second StopContainer = %d, %v; want 0", n, err)
	}
}

// probeRecorder is a ServerAgentLost answer that records its calls.
type probeRecorder struct {
	mu     sync.Mutex
	lost   bool
	calls  int
	cid    string
	since  time.Time
	called chan struct{}
}

func newProbe(lost bool) *probeRecorder {
	return &probeRecorder{lost: lost, called: make(chan struct{}, 8)}
}

func (p *probeRecorder) fn(_ context.Context, containerID string, since time.Time) bool {
	p.mu.Lock()
	p.calls++
	p.cid, p.since = containerID, since
	lost := p.lost
	p.mu.Unlock()
	p.called <- struct{}{}
	return lost
}

// relayEOFWith starts a session whose ServerAgent probe answers lost, kills the agent,
// checks that a prompt is refused while the end is being decided, and returns the
// terminal event once the settle delay has passed.
func relayEOFWith(t *testing.T, lost bool) (*fixture, *probeRecorder, routing.AgentSession, Event) {
	t.Helper()
	f := newFixture(t, nil)
	probe := newProbe(lost)
	f.hub.d.ServerAgentLost = probe.fn
	openedAt := f.clock.Now()
	s, a := f.start()
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	a.kill()
	f.clock.WaitWaiter(t, instanceLossSettle)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("prompt while the end is decided: %v", err)
	}
	f.clock.Advance(instanceLossSettle)
	recv(t, probe.called, "probe")
	e := fe.next(t, endedEvent)
	noMoreEnds(t, fe)
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.cid != "wc_1" || !probe.since.Equal(openedAt) {
		t.Fatalf("probe asked for %q since %v, want wc_1 since %v", probe.cid, probe.since, openedAt)
	}
	return f, probe, s, e
}

// A ServerAgent restart takes every instance with it (adoption force-removes them): the
// relay ends while the agent's stream is gone or new, and the session ends instance_lost.
func TestRelayEOFWithLostServerAgentEndsInstanceLost(t *testing.T) {
	f, _, s, e := relayEOFWith(t, true)
	if e.State != routing.AgentStateEnded || e.EndReason != routing.AgentEndInstanceLost {
		t.Fatalf("end %+v", e)
	}
	if row := f.row(s.ID); row.EndReason != routing.AgentEndInstanceLost {
		t.Fatalf("row %+v", row)
	}
}

// A plain crash, with the ServerAgent's stream connected throughout, stays
// instance_crashed.
func TestRelayEOFWithHealthyServerAgentEndsInstanceCrashed(t *testing.T) {
	f, _, s, e := relayEOFWith(t, false)
	if e.State != routing.AgentStateEnded || e.EndReason != routing.AgentEndInstanceCrashed {
		t.Fatalf("end %+v", e)
	}
	if row := f.row(s.ID); row.EndReason != routing.AgentEndInstanceCrashed {
		t.Fatalf("row %+v", row)
	}
}

// A stop while the end of a broken relay is being decided wins; the late decision
// changes nothing.
func TestStopDuringInstanceLossSettleWins(t *testing.T) {
	f := newFixture(t, nil)
	probe := newProbe(true)
	f.hub.d.ServerAgentLost = probe.fn
	s, a := f.start()
	a.kill()
	f.clock.WaitWaiter(t, instanceLossSettle)
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(instanceLossSettle)
	if row := f.row(s.ID); row.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("row %+v", row)
	}
	select {
	case <-probe.called:
		t.Fatal("the probe ran for an ended session")
	case <-time.After(100 * time.Millisecond):
	}
}
