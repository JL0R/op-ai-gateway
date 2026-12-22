// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"strings"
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
// sessions on that container instance_lost. The end is queued before StopContainer
// returns, so the relay EOF of the dropped instance, which can only follow, is handled
// after the session began ending and writes no instance_crashed. The session goroutine
// is held while StopContainer runs and the relay breaks, so the EOF is queued right
// behind the end: an end posted any later (from a goroutine, say) would lose to it.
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
	sess, err := f.hub.lookup(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = sess.call(context.Background(), func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	recv(t, entered, "the session goroutine held")
	n, err := f.hub.StopContainer("wc_1", routing.AgentEndInstanceLost)
	if err != nil || n != 1 {
		close(release)
		t.Fatalf("StopContainer = %d, %v; want 1 session", n, err)
	}
	// The end is queued already: StopContainer returned with it in the mailbox.
	sess.mbMu.Lock()
	queued := len(sess.mbItems)
	sess.mbMu.Unlock()
	if queued != 1 {
		close(release)
		t.Fatalf("%d closures queued when StopContainer returned, want the end", queued)
	}
	a.kill()                // the instance drops right after the save
	waitMailbox(t, sess, 2) // the queued end, then the EOF
	close(release)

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

// waitMailbox waits until at least n closures are queued for the session goroutine.
func waitMailbox(t *testing.T, s *session, n int) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		s.mbMu.Lock()
		got := len(s.mbItems)
		s.mbMu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d closures queued, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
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
// checks that a prompt is refused as not ready while the end is being decided, and
// returns the terminal event once the settle delay has passed. The probe must be asked
// about the time shortly before the EOF, not about when the relay opened.
func relayEOFWith(t *testing.T, lost bool) (*fixture, *probeRecorder, routing.AgentSession, Event) {
	t.Helper()
	f := newFixture(t, nil)
	probe := newProbe(lost)
	f.hub.d.ServerAgentLost = probe.fn
	s, a := f.start()
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	f.clock.Advance(time.Hour) // the session lived a while before the relay broke
	eofAt := f.clock.Now()
	a.kill()
	f.clock.WaitWaiter(t, instanceLossSettle)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prompt while the end is decided: %v", err)
	}
	f.clock.Advance(instanceLossSettle)
	recv(t, probe.called, "probe")
	e := fe.next(t, endedEvent)
	noMoreEnds(t, fe)
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if want := eofAt.Add(-lossReconnectMargin); probe.cid != "wc_1" || !probe.since.Equal(want) {
		t.Fatalf("probe asked for %q since %v, want wc_1 since %v (the EOF less the margin)", probe.cid, probe.since, want)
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

// The rule the gateway applies, run against the time the hub passes: a ServerAgent
// whose stream reconnected after the relay opened but well before the EOF, and stayed
// connected, is healthy. Two shapes: a stream blip an hour into the session, and a
// recovered session whose relay reopened (after a gateway restart) before the stream
// reconnected. A later plain crash in either ends instance_crashed.
func TestPlainCrashAfterEarlierReconnectEndsInstanceCrashed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reconnectedIn time.Duration // after the relay opened
	}{
		{"a stream blip during the session", 30 * time.Minute},
		{"the stream reconnects after a recovered relay reopened", 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			openedAt := f.clock.Now()
			reconnectedAt := openedAt.Add(tc.reconnectedIn)
			called := make(chan struct{}, 1)
			f.hub.d.ServerAgentLost = func(_ context.Context, _ string, since time.Time) bool {
				called <- struct{}{}
				return reconnectedAt.After(since) // connected now; lost only if it reconnected since
			}
			s, a := f.start()
			f.clock.Advance(time.Hour)
			a.kill()
			f.clock.WaitWaiter(t, instanceLossSettle)
			f.clock.Advance(instanceLossSettle)
			recv(t, called, "probe")
			f.waitState(s.ID, routing.AgentStateEnded)
			if row := f.row(s.ID); row.EndReason != routing.AgentEndInstanceCrashed {
				t.Fatalf("row %+v, want instance_crashed", row)
			}
		})
	}
}

// goneRowStore is the memory store with the session rows deleted underneath the hub
// (the cascade of a template, container or chat delete).
type goneRowStore struct {
	*routing.MemoryStore
}

func (goneRowStore) UpdateAgentSession(context.Context, routing.AgentSession) error {
	return storeerr.ErrNotFound
}

// levelRecorder is a slog handler that keeps each record's level and message.
type levelRecorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (r *levelRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *levelRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec)
	return nil
}
func (r *levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *levelRecorder) WithGroup(string) slog.Handler      { return r }

// A session ended by the delete that cascaded its row away has nothing to record: the
// failed save is expected and logged at debug level, never as an error.
func TestEndAfterCascadedDeleteIsNotAnError(t *testing.T) {
	f := newFixture(t, nil)
	logs := &levelRecorder{}
	f.hub.log = slog.New(logs)
	s, _ := f.start()
	f.hub.d.Store = goneRowStore{f.store}
	if n, err := f.hub.StopContainer("wc_1", routing.AgentEndInstanceLost); err != nil || n != 1 {
		t.Fatalf("StopContainer = %d, %v", n, err)
	}
	f.waitState(s.ID, routing.AgentStateEnded)
	waitGone(t, f.hub, s.ID)
	logs.mu.Lock()
	defer logs.mu.Unlock()
	sawDebug := false
	for _, rec := range logs.recs {
		if rec.Level >= slog.LevelError {
			t.Fatalf("error logged: %q", rec.Message)
		}
		if rec.Level == slog.LevelDebug && strings.Contains(rec.Message, "row gone") {
			sawDebug = true
		}
	}
	if !sawDebug {
		t.Fatal("no debug record for the gone row")
	}
}

// waitGone waits until the session left the hub's live set (end has finished).
func waitGone(t *testing.T, h *Hub, id string) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		h.mu.Lock()
		_, live := h.sessions[id]
		h.mu.Unlock()
		if !live {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s still live", id)
		}
		time.Sleep(time.Millisecond)
	}
}

// Review Focus 5: without a relay boot id (a ServerAgent before 0.39.0) the settle and
// ServerAgentLost rule is unchanged (relayEOFWith and the tests around it). A crash it
// decides takes its detail from the tail when the router has one.
func TestEOFEmptyBootIDKeepsLegacyRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lost   bool
		tails  []tailAnswer
		reason string
		detail string
		probes int
	}{
		{"crash with a tail", false, []tailAnswer{{tail: Tail{Text: "x\nfatal: old\n"}}}, routing.AgentEndInstanceCrashed, "fatal: old", 1},
		{"crash on a server without the route", false, nil, routing.AgentEndInstanceCrashed, "", 1},
		{"crash with a failing fetch", false, []tailAnswer{{err: ErrRouterUnreachable}}, routing.AgentEndInstanceCrashed, "", 1},
		{"lost needs no tail", true, []tailAnswer{{tail: Tail{Text: "never read\n"}}}, routing.AgentEndInstanceLost, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.relay.setTails(tc.tails...)
			probe := newProbe(tc.lost)
			f.hub.d.ServerAgentLost = probe.fn
			s, a, fe := f.attached()
			a.kill()
			f.clock.WaitWaiter(t, instanceLossSettle)
			if n := f.relay.probeCount(); n != 0 {
				t.Fatalf("tail read before the settle: %d", n)
			}
			f.clock.Advance(instanceLossSettle)
			recv(t, probe.called, "ServerAgentLost")
			f.wantEnd(fe, s.ID, tc.reason, tc.detail)
			if n := f.relay.probeCount(); n != tc.probes {
				t.Fatalf("%d tail reads, want %d", n, tc.probes)
			}
		})
	}
	// Without ServerAgentLost at all the end is a crash, with the tail's line.
	f := newFixture(t, nil)
	f.relay.setTails(tailAnswer{tail: Tail{Text: "fatal: no probe\n"}})
	s, a, fe := f.attached()
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "fatal: no probe")
}
