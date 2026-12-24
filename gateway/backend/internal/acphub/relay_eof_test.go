// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	bootA = strings.Repeat("a", 32) // the relay's agent process
	bootB = strings.Repeat("b", 32) // a restarted agent process
)

// eofFixture is a fixture whose relays carry boot id bootA. ServerAgentLost fails the
// test: with a boot id the hub decides by the router probe, never by the stream rule.
func eofFixture(t *testing.T, edit func(*routing.AgentTemplate)) *fixture {
	t.Helper()
	f := newFixture(t, edit)
	f.relay.boot = bootA
	f.hub.d.ServerAgentLost = func(context.Context, string, time.Time) bool {
		t.Error("ServerAgentLost asked although the relay has a boot id")
		return false
	}
	return f
}

// attached starts a session and attaches a frontend to it.
func (f *fixture) attached() (routing.AgentSession, *fakeAgent, *testFrontend) {
	f.t.Helper()
	s, a := f.start()
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(detach)
	return s, a, fe
}

func eventDetail(e Event) string {
	var d struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(e.Raw, &d)
	return d.Detail
}

// wantEnd waits for fe's terminal state and checks reason, detail and the row.
func (f *fixture) wantEnd(fe *testFrontend, id, reason, detail string) {
	f.t.Helper()
	e := fe.next(f.t, endedEvent)
	if e.State != routing.AgentStateEnded || e.EndReason != reason || eventDetail(e) != detail {
		f.t.Fatalf("end %+v (detail %q), want %s with %q", e, eventDetail(e), reason, detail)
	}
	noMoreEnds(f.t, fe)
	if row := f.row(id); row.State != routing.AgentStateEnded || row.EndReason != reason {
		f.t.Fatalf("row %+v, want ended %s", row, reason)
	}
	if !f.tokens.isRevoked(id) {
		f.t.Fatal("run token not revoked at the end")
	}
}

// The probe answers with the relay's boot id: the ServerAgent is alive and the instance
// itself ended. No settle delay: the clock never moves.
func TestEOFSameBootIDTailIsCrashedWithLine(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{tail: Tail{Text: "x\nfatal: boom\n\n", BootID: bootA}})
	s, a, fe := f.attached()
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "fatal: boom")
	if n := f.relay.probeCount(); n != 1 {
		t.Fatalf("%d probes, want 1", n)
	}
}

func TestEOFSameBootID404IsCrashedEmpty(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootA}, err: ErrInstanceGone})
	s, a, fe := f.attached()
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "")
}

// Review Focus 2: a ServerAgent that restarted within the probe answers with a new boot
// id (its adoption removed the instance, so a 404): instance_lost, not a crash.
func TestEOFDifferentBootIDIsLost(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
	s, a, fe := f.attached()
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
}

// A router 503 is an answer too: with another process's boot id it is a restart.
func TestEOFDifferentBootIDOnRefusalIsLost(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{tail: Tail{BootID: bootB}, err: fmt.Errorf("%w: 503", ErrRouterUnreachable)})
	s, a, fe := f.attached()
	a.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
}

// The router still has the instance's live ring when the probe arrives (it has not
// removed the instance yet): one more probe 250 ms later decides. An instance removed by
// then ends instance_crashed with the retained tail's line; another process's answer is a
// restart, instance_lost.
func TestEOFSameBootIDLiveReprobesForTheDetail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second tailAnswer
		reason string
		detail string
	}{
		{"retained tail", tailAnswer{tail: Tail{Text: "x\nfatal: later\n", BootID: bootA}}, routing.AgentEndInstanceCrashed, "fatal: later"},
		{"gone", tailAnswer{tail: Tail{BootID: bootA}, err: ErrInstanceGone}, routing.AgentEndInstanceCrashed, ""},
		// The ServerAgent restarted within the 250 ms: its answer is about no instance of
		// this relay, and the restart removed the instance.
		{"another process", tailAnswer{tail: Tail{Text: "other\n", BootID: bootB}}, routing.AgentEndInstanceLost, ""},
		{"another process 404", tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone}, routing.AgentEndInstanceLost, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := eofFixture(t, nil)
			f.relay.setTails(tailAnswer{tail: Tail{Text: "first\n", BootID: bootA, Live: true}}, tc.second)
			s, a, fe := f.attached()
			a.kill()
			recv(t, f.relay.tailProbes, "first probe")
			f.clock.WaitWaiter(t, relayReprobeDelay)
			select {
			case e := <-fe.events:
				if endedEvent(e) {
					t.Fatalf("ended before the second probe: %+v", e)
				}
			case <-time.After(50 * time.Millisecond):
			}
			f.clock.Advance(relayReprobeDelay)
			f.wantEnd(fe, s.ID, tc.reason, tc.detail)
			if n := f.relay.probeCount(); n != 2 {
				t.Fatalf("%d probes, want 2", n)
			}
		})
	}
}

// liveAtEOF kills a ready session's relay with the first probe answering that the
// instance still runs and the re-probe 250 ms later answering second, then answers the
// recovery's probes with then.
func liveAtEOF(t *testing.T, f *fixture, second tailAnswer, then ...tailAnswer) (routing.AgentSession, *testFrontend) {
	t.Helper()
	f.relay.setTails(append([]tailAnswer{{tail: Tail{Text: "first\n", BootID: bootA, Live: true}}, second}, then...)...)
	s, a, fe := f.attached()
	a.kill()
	recv(t, f.relay.tailProbes, "first probe")
	f.clock.WaitWaiter(t, relayReprobeDelay)
	f.clock.Advance(relayReprobeDelay)
	recv(t, f.relay.tailProbes, "re-probe")
	return s, fe
}

// I1: the instance still runs after the re-probe (the relay was lost, not the process: a
// router token rotation or a listener rebind closes every relay, as does a short network
// drop), or the router stopped answering in between. A ready session is not ended
// crashed with a live process's line: it enters the live recovery, keeps its instance and
// its run token, and the recovery's probes decide.
func TestEOFSameBootIDStillLiveRecovers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second tailAnswer
	}{
		{"still live", tailAnswer{tail: Tail{Text: "still here\n", BootID: bootA, Live: true}}},
		{"no answer", tailAnswer{err: ErrRouterUnreachable}},
		{"a refusal of the same process", tailAnswer{tail: Tail{BootID: bootA}, err: ErrRouterUnreachable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := eofFixture(t, nil)
			s, fe := liveAtEOF(t, f, tc.second, tailAnswer{err: ErrRouterUnreachable})
			f.waitState(s.ID, routing.AgentStateStarting)
			if !f.recovering(s.ID) {
				t.Fatal("not recovering")
			}
			noMoreEnds(t, fe)
			if row := f.row(s.ID); row.State != routing.AgentStateStarting || row.EndReason != "" {
				t.Fatalf("row %+v, want starting", row)
			}
			if f.tokens.isRevoked(s.ID) {
				t.Fatal("run token revoked")
			}
			if n := len(f.relay.stopped()); n != 0 {
				t.Fatalf("instance stopped: %v", f.relay.stopped())
			}
			if n := f.relay.probeCount(); n != 2 {
				t.Fatalf("%d probes, want 2", n)
			}
		})
	}
}

// I1, the live outcome: the recovery's probe finds the instance still running, so the
// relay is dialed again and session/load reattaches the agent session: ready.
func TestEOFSameBootIDStillLiveRedialsAndReloads(t *testing.T) {
	f := eofFixture(t, nil)
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	live := tailAnswer{tail: Tail{Text: "still here\n", BootID: bootA, Live: true}}
	s, fe := liveAtEOF(t, f, live, live)
	f.waitState(s.ID, routing.AgentStateStarting)
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	a2 := recv(t, f.relay.dialed, "redial")
	f.waitState(s.ID, routing.AgentStateReady)
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a2.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-1" {
		t.Fatalf("load %+v %v", load, err)
	}
	if f.recovering(s.ID) || f.tokens.isRevoked(s.ID) {
		t.Fatal("still recovering, or the token was revoked")
	}
	recv(t, exited, "recovery loop exit after the reattach")
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	fe.next(t, kind(EventTurnEnd))
}

// I1, the crash outcome: the instance was crashing and the ServerAgent only removed it
// slowly. The re-probe still finds it live, the session recovers, and the recovery's next
// probe finds it removed: instance_crashed with the retained tail's line, without a
// redial that would start a fresh process.
func TestEOFSameBootIDStillLiveThenGoneIsCrashed(t *testing.T) {
	f := eofFixture(t, nil)
	s, fe := liveAtEOF(t, f,
		tailAnswer{tail: Tail{Text: "still here\n", BootID: bootA, Live: true}},
		tailAnswer{tail: Tail{Text: "x\nfatal: slow removal\n", BootID: bootA}})
	f.waitState(s.ID, routing.AgentStateStarting)
	if !f.recovering(s.ID) {
		t.Fatal("not recovering after the re-probe")
	}
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "fatal: slow removal")
	if n := f.relay.probeCount(); n != 3 {
		t.Fatalf("%d probes, want 3", n)
	}
	f.relay.mu.Lock()
	dials := f.relay.dials
	f.relay.mu.Unlock()
	if dials != 1 {
		t.Fatalf("%d dials, want no redial", dials)
	}
}

// A session that was never ready has no agent session to reload: a relay that ends during
// the start with the instance still live after the re-probe fails the start
// instance_crashed with the re-probe's line, as before the live recovery existed.
func TestEOFDuringStartStillLiveIsCrashed(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{hangInit: true} }
	f.relay.setTails(
		tailAnswer{tail: Tail{Text: "first\n", BootID: bootA, Live: true}},
		tailAnswer{tail: Tail{Text: "still here\n", BootID: bootA, Live: true}})
	type res struct {
		row routing.AgentSession
		err error
	}
	got := make(chan res, 1)
	go func() {
		row, err := f.hub.Start(f.ctx, f.startReq())
		got <- res{row, err}
	}()
	a := recv(t, f.relay.dialed, "dial")
	a.waitFor(t, acp.MethodInitialize)
	a.kill()
	recv(t, f.relay.tailProbes, "first probe")
	f.clock.WaitWaiter(t, relayReprobeDelay)
	f.clock.Advance(relayReprobeDelay)
	r := recv(t, got, "start result")
	var se *StartError
	if !errors.As(r.err, &se) || se.EndReason != routing.AgentEndInstanceCrashed || se.Detail != "still here" {
		t.Fatalf("start = %+v, %v", r.row, r.err)
	}
}

// A probe that runs into its own 2 s deadline is no answer: the session recovers.
func TestEOFProbeDeadlineIsNoAnswer(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{wait: true})
	s, a, _ := f.attached()
	a.kill()
	f.waitState(s.ID, routing.AgentStateStarting)
	if !f.recovering(s.ID) {
		t.Fatal("not recovering after a probe deadline")
	}
}

// recovering reports the session's recovering flag (read on its goroutine).
func (f *fixture) recovering(id string) bool {
	f.t.Helper()
	sess, err := f.hub.lookup(id)
	if err != nil {
		f.t.Fatal(err)
	}
	var rec bool
	if err := sess.call(context.Background(), func() error { rec = sess.recovering && !sess.ready; return nil }); err != nil {
		f.t.Fatal(err)
	}
	return rec
}

// enterRecovery starts a session with a turn waiting on a permission, kills the relay
// with the router unreachable, and checks the interrupted turn: the pending request is
// withdrawn, the turn ends interrupted in the chat and at the frontend, a prompt is
// refused as not ready, and the run token stays.
func enterRecovery(t *testing.T, f *fixture, then ...tailAnswer) (routing.AgentSession, *testFrontend) {
	t.Helper()
	outcome := make(chan acp.PermissionOutcome, 1)
	f.relay.script = func(n int) agentScript {
		if n == 1 {
			return agentScript{prompt: permissionPrompt(allowReject, outcome)}
		}
		return agentScript{replay: 3}
	}
	f.relay.setTails(append([]tailAnswer{{err: fmt.Errorf("%w: connection refused", ErrRouterUnreachable)}}, then...)...)
	s, a, fe := f.attached()
	turn, err := f.hub.PromptTurn(f.ctx, s.ID, fe.ID(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := fe.next(t, kind(EventPermission))
	f.clock.Advance(time.Minute) // the turn ran a while
	eofAt := f.clock.Now()
	a.kill()
	f.waitState(s.ID, routing.AgentStateStarting)
	if res := fe.next(t, kind(EventPermissionResolved)); res.RequestID != req.RequestID {
		t.Fatalf("resolved %+v, want %s", res, req.RequestID)
	}
	end := fe.next(t, kind(EventTurnEnd))
	var pr acp.PromptResponse
	if err := json.Unmarshal(end.Raw, &pr); err != nil || pr.StopReason != StopInterrupted || end.Turn != turn || end.From != fe.ID() {
		t.Fatalf("turn end %+v (%s)", end, end.Raw)
	}
	if c := recv(t, f.chat.commits, "commit"); c.StopReason != StopInterrupted || len(c.Updates) != 1 {
		t.Fatalf("commit %+v", c)
	}
	if !f.recovering(s.ID) {
		t.Fatal("not recovering")
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("prompt while recovering: %v", err)
	}
	// The stored row carries the interrupted turn's end as its last activity, so a gateway
	// restart during the recovery measures the idle time from there.
	if row := f.row(s.ID); row.State != routing.AgentStateStarting || row.EndReason != "" || !row.LastActivityAt.Equal(eofAt) {
		t.Fatalf("row %+v, want starting with last activity %v", row, eofAt)
	}
	if f.tokens.isRevoked(s.ID) {
		t.Fatal("run token revoked during recovery")
	}
	if n := len(f.relay.stopped()); n != 0 {
		t.Fatalf("instance stopped during recovery: %v", f.relay.stopped())
	}
	return s, fe
}

// The router is unreachable at the EOF and comes back with the same process and the
// instance still live: the relay is dialed again, the agent session reloaded, and the
// session is ready with its frontend still attached. The replay of session/load reaches
// neither the frontend nor the chat.
func TestEOFUnreachableRecoversSameProcess(t *testing.T) {
	f := eofFixture(t, nil)
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{Text: "busy\n", BootID: bootA, Live: true}})
	opsBefore := len(f.chat.ops())
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	a2 := recv(t, f.relay.dialed, "redial")
	f.waitState(s.ID, routing.AgentStateReady)
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a2.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-1" || load.CWD != workspaceCWD {
		t.Fatalf("load %+v %v", load, err)
	}
	var auth struct {
		Meta struct {
			Gateway struct {
				Headers map[string]string `json:"headers"`
			} `json:"gateway"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(a2.call(t, acp.MethodAuthenticate), &auth)
	if auth.Meta.Gateway.Headers["Authorization"] != "Bearer opagt_test_"+s.ID {
		t.Fatalf("authenticate with %+v, want the session's run token", auth)
	}
	// Up to ready: no replayed update, only the state change.
	for {
		e := fe.next(t, func(Event) bool { return true })
		if e.Kind == EventAgentUpdate {
			t.Fatalf("replayed update reached the attached frontend: %s", e.Raw)
		}
		if e.Kind == EventState && e.State == routing.AgentStateReady {
			break
		}
	}
	if ops := f.chat.ops(); len(ops) != opsBefore {
		t.Fatalf("the replay reached the chat: %+v", ops[opsBefore:])
	}
	if f.recovering(s.ID) || f.tokens.isRevoked(s.ID) {
		t.Fatal("still recovering, or the token was revoked")
	}
	sess, _ := f.hub.lookup(s.ID)
	var boot string
	_ = sess.call(context.Background(), func() error { boot = sess.relayBootID; return nil })
	if boot != bootA {
		t.Fatalf("relay boot id %q after the redial", boot)
	}
	// The session works again, with the same frontend.
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	fe.next(t, kind(EventTurnEnd))
	if row := f.row(s.ID); row.State != routing.AgentStateReady || row.EndReason != "" {
		t.Fatalf("row %+v", row)
	}
}

// The redialed relay ends again during the reattach: the end is classified like any relay
// EOF (here the instance died: instance_crashed with its line), not as a failed gateway
// restart recovery.
func TestEOFRedialEndsDuringReattach(t *testing.T) {
	f := eofFixture(t, nil)
	s, fe := enterRecovery(t, f,
		tailAnswer{tail: Tail{BootID: bootA, Live: true}},
		tailAnswer{tail: Tail{Text: "fatal: second\n", BootID: bootA}})
	f.redialTo(agentScript{hangInit: true})
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	a2 := recv(t, f.relay.dialed, "redial")
	a2.waitFor(t, acp.MethodInitialize)
	a2.kill()
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, "fatal: second")
}

// redialTo makes every dial after the first answer with script (the redial of a recovery).
func (f *fixture) redialTo(script agentScript) {
	f.relay.mu.Lock()
	defer f.relay.mu.Unlock()
	first := f.relay.script
	f.relay.script = func(n int) agentScript {
		if n == 1 {
			return first(n)
		}
		return script
	}
}

// liveThenRedial enters recovery, lets the next probe find the instance live with the
// redial answering with script, and returns the redialed agent once it got initialize.
func liveThenRedial(t *testing.T, f *fixture, script agentScript) (routing.AgentSession, *testFrontend, *fakeAgent) {
	t.Helper()
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootA, Live: true}})
	f.redialTo(script)
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	a2 := recv(t, f.relay.dialed, "redial")
	a2.waitFor(t, acp.MethodInitialize)
	return s, fe, a2
}

// noReady fails when the session becomes ready within a short wait.
func (f *fixture) noReady(id string) {
	f.t.Helper()
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case c := <-f.states:
			if c.id == id && c.state == routing.AgentStateReady {
				f.t.Fatalf("session %s became ready", id)
			}
		case <-deadline:
			return
		}
	}
}

// I1: the end of the hub's Run cancels a reattach in flight (the agent hangs in
// initialize): the loop exits at once, and the session is neither made ready nor ended, so
// the next process recovers it.
func TestEOFReattachEndsWithHubRun(t *testing.T) {
	f := eofFixture(t, nil)
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	cancel, done := f.runCancelable()
	s, fe, _ := liveThenRedial(t, f, agentScript{hangInit: true})
	cancel()
	<-done
	recv(t, exited, "recovery loop exit")
	f.clock.Advance(time.Hour) // a connEndGrace or start timeout armed by mistake fires now
	f.noReady(s.ID)
	noMoreEnds(t, fe)
	if row := f.row(s.ID); row.State != routing.AgentStateStarting || row.EndReason != "" || row.EndedAt != nil {
		t.Fatalf("row %+v, want the session left starting", row)
	}
	if !f.recovering(s.ID) {
		t.Fatal("the session is no longer recovering")
	}
}

// M5: an explicit stop during the reattach ends the session as usual and ends the
// recovery; nothing makes it ready later.
func TestEOFStopDuringReattach(t *testing.T) {
	f := eofFixture(t, nil)
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	s, fe, _ := liveThenRedial(t, f, agentScript{hangInit: true})
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.wantEnd(fe, s.ID, routing.AgentEndUserStopped, "")
	recv(t, exited, "recovery loop exit")
	f.clock.Advance(time.Hour)
	f.noReady(s.ID)
}

// M5: max_session_seconds firing during a recovery ends the session max_duration (the
// sweep, as always) and ends the recovery loop.
func TestEOFMaxDurationDuringRecovery(t *testing.T) {
	f := eofFixture(t, func(tpl *routing.AgentTemplate) { tpl.MaxSessionSeconds = 120 })
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	f.run()
	s, fe := enterRecovery(t, f, tailAnswer{err: ErrRouterUnreachable})
	// enterRecovery moved the clock one minute; the sweep at two minutes ends the session.
	f.clock.WaitWaiter(t, sweepInterval)
	f.clock.Advance(sweepInterval)
	f.wantEnd(fe, s.ID, routing.AgentEndMaxDuration, "")
	recv(t, exited, "recovery loop exit")
}

// A redial that reaches another agent process (its 101 carries another boot id): the
// ServerAgent restarted between the probe and the dial, the session ends instance_lost,
// and the new relay is closed unused.
func TestEOFRedialToAnotherProcessIsLost(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.bootFor = func(n int) string {
		if n == 1 {
			return bootA
		}
		return bootB
	}
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootA, Live: true}})
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	a2 := recv(t, f.relay.dialed, "redial")
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
	select {
	case <-a2.conn.Done():
	case <-time.After(testWait):
		t.Fatal("the redialed relay was not closed")
	}
	if n := a2.count(acp.MethodInitialize); n != 0 {
		t.Fatalf("the other process got %d initialize calls", n)
	}
}

// A refused session/load in a live recovery ends agent_error with the step (the gateway
// restart's gateway_restart_unrecoverable does not apply).
func TestEOFReattachRefusedIsAgentError(t *testing.T) {
	f := eofFixture(t, nil)
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootA, Live: true}})
	f.redialTo(agentScript{refuseLoad: true})
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantEnd(fe, s.ID, routing.AgentEndAgentError, fmt.Sprintf("session/load refused (%d)", acp.CodeSessionNotFound))
}

func TestEOFUnreachableThenRestartedIsLost(t *testing.T) {
	f := eofFixture(t, nil)
	s, fe := enterRecovery(t, f, tailAnswer{tail: Tail{BootID: bootB}, err: ErrInstanceGone})
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "")
	f.relay.mu.Lock()
	dials := f.relay.dials
	f.relay.mu.Unlock()
	if dials != 1 {
		t.Fatalf("%d dials, want no redial", dials)
	}
}

// The process is the same but the instance died meanwhile: its retained tail (or a 404)
// ends the session instance_crashed, without a redial that would start a fresh process.
func TestEOFUnreachableThenGoneIsCrashed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer tailAnswer
		detail string
	}{
		{"retained tail", tailAnswer{tail: Tail{Text: "x\nfatal: died offline\n", BootID: bootA}}, "fatal: died offline"},
		{"404", tailAnswer{tail: Tail{BootID: bootA}, err: ErrInstanceGone}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := eofFixture(t, nil)
			s, fe := enterRecovery(t, f, tc.answer)
			f.clock.WaitWaiter(t, recoverBackoffFirst)
			f.clock.Advance(recoverBackoffFirst)
			f.wantEnd(fe, s.ID, routing.AgentEndInstanceCrashed, tc.detail)
			f.relay.mu.Lock()
			dials := f.relay.dials
			f.relay.mu.Unlock()
			if dials != 1 {
				t.Fatalf("%d dials, want no redial", dials)
			}
		})
	}
}

// No answer for min(idle_timeout_seconds, 10 min): the tries back off as in the gateway
// restart recovery (2 s, 4 s, then cut to the window), and the session ends instance_lost.
func TestEOFUnreachableWindowPassesIsLost(t *testing.T) {
	f := eofFixture(t, func(tpl *routing.AgentTemplate) { tpl.IdleTimeoutSeconds = 10 })
	// A missing boot id is no answer either.
	s, fe := enterRecovery(t, f, tailAnswer{err: ErrRouterUnreachable}, tailAnswer{tail: Tail{Text: "?"}})
	entered := f.clock.Now()
	for _, step := range []time.Duration{2 * time.Second, 4 * time.Second, 4 * time.Second} {
		f.clock.WaitWaiter(t, step)
		f.clock.Advance(step)
		recv(t, f.relay.tailProbes, "probe")
	}
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "the workload server did not come back")
	if got := f.clock.Now().Sub(entered); got != 10*time.Second {
		t.Fatalf("gave up after %v, want 10s", got)
	}
}

// The window is capped at 10 minutes.
func TestEOFRecoveryWindowCappedAtTenMinutes(t *testing.T) {
	f := eofFixture(t, nil) // idle 1800 s
	s, fe := enterRecovery(t, f, tailAnswer{err: ErrRouterUnreachable})
	entered := f.clock.Now()
	backoff := recoverBackoffFirst
	for f.clock.Now().Sub(entered) < recoverWindowMax {
		step := min(backoff, recoverWindowMax-f.clock.Now().Sub(entered))
		f.clock.WaitWaiter(t, step)
		f.clock.Advance(step)
		recv(t, f.relay.tailProbes, "probe")
		backoff = min(backoff*2, recoverBackoffCap)
	}
	f.wantEnd(fe, s.ID, routing.AgentEndInstanceLost, "the workload server did not come back")
}

// An explicit stop during recovery ends the session as usual and ends the recovery loop.
func TestEOFRecoveryStopEndsAndCancelsLoop(t *testing.T) {
	f := eofFixture(t, nil)
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	s, fe := enterRecovery(t, f, tailAnswer{err: ErrRouterUnreachable})
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.wantEnd(fe, s.ID, routing.AgentEndUserStopped, "")
	if id := recv(t, exited, "recovery loop exit"); id != s.ID {
		t.Fatalf("exit of %s", id)
	}
	n := f.relay.probeCount()
	f.clock.Advance(time.Hour)
	time.Sleep(50 * time.Millisecond)
	if got := f.relay.probeCount(); got != n {
		t.Fatalf("probes after the stop: %d, then %d", n, got)
	}
}

// Ending the hub's Run ends the recovery loop; the session is left for the next process.
func TestEOFRecoveryEndsWithHubRun(t *testing.T) {
	f := eofFixture(t, nil)
	exited := make(chan string, 1)
	f.hub.recoverExitHook = func(id string) { exited <- id }
	cancel, done := f.runCancelable()
	s, _ := enterRecovery(t, f, tailAnswer{err: ErrRouterUnreachable})
	cancel()
	<-done
	recv(t, exited, "recovery loop exit")
	if row := f.row(s.ID); row.State != routing.AgentStateStarting || row.EndReason != "" {
		t.Fatalf("row %+v, want the session left as it was", row)
	}
}

// A relay that ends before the session was ever ready has no agent session to reload: with
// the router unreachable the start fails instance_lost instead of recovering.
func TestEOFDuringStartUnreachableIsLost(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{hangInit: true} }
	f.relay.setTails(tailAnswer{err: ErrRouterUnreachable})
	type res struct {
		row routing.AgentSession
		err error
	}
	got := make(chan res, 1)
	go func() {
		row, err := f.hub.Start(f.ctx, f.startReq())
		got <- res{row, err}
	}()
	a := recv(t, f.relay.dialed, "dial")
	a.waitFor(t, acp.MethodInitialize)
	a.kill()
	r := recv(t, got, "start result")
	var se *StartError
	if !errors.As(r.err, &se) || se.EndReason != routing.AgentEndInstanceLost || se.Detail != detailUnreachableAtStart {
		t.Fatalf("start = %+v, %v", r.row, r.err)
	}
	if row := f.row(r.row.ID); row.State != routing.AgentStateFailed || row.EndReason != routing.AgentEndInstanceLost {
		t.Fatalf("row %+v", row)
	}
}

// A probe answer that arrives after the session ended changes nothing.
func TestEOFProbeAfterEndIsIgnored(t *testing.T) {
	f := eofFixture(t, nil)
	f.relay.setTails(tailAnswer{wait: true})
	s, a, fe := f.attached()
	a.kill()
	recv(t, f.relay.tailProbes, "probe")
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.wantEnd(fe, s.ID, routing.AgentEndUserStopped, "")
}

func TestLastLine(t *testing.T) {
	long := strings.Repeat("é", 400)
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"\n\n  \n", ""},
		{"only", "only"},
		{"x\nfatal: boom\n\n", "fatal: boom"},
		{"first\r\n  last line  \r\n\r\n", "last line"},
		{"a\n\tindented\t\n", "indented"},
		{"x\n" + long + "\n", strings.Repeat("é", 300)},
		{strings.Repeat("y", 301), strings.Repeat("y", 300)},
	} {
		got := lastLine(tc.in)
		if got != tc.want {
			t.Errorf("lastLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) > 300 {
			t.Errorf("lastLine(%q) = %q: not valid or longer than 300 characters", tc.in, got)
		}
	}
}

// countingEnv is fakeEnv that counts its builds and fails them while fail is set.
type countingEnv struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (e *countingEnv) InstanceEnv(ctx context.Context, s routing.AgentSession, runToken string) (InstanceSpec, error) {
	e.calls.Add(1)
	if e.fail.Load() {
		return InstanceSpec{}, errors.New("the areas could not be read")
	}
	return fakeEnv{}.InstanceEnv(ctx, s, runToken)
}

// TestLiveRedialNeverBuildsTheSpec: a live recovery redials an instance that is still
// there without building its environment and areas again, so a transient failure to build
// them neither ends the healthy session agent_error nor touches its area keys.
func TestLiveRedialNeverBuildsTheSpec(t *testing.T) {
	f := eofFixture(t, nil)
	env := &countingEnv{}
	f.hub.d.Env = env
	live := tailAnswer{tail: Tail{Text: "still here\n", BootID: bootA, Live: true}}
	s, _ := liveAtEOF(t, f, live, live)
	env.fail.Store(true)
	f.waitState(s.ID, routing.AgentStateStarting)
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	f.clock.Advance(recoverBackoffFirst)
	recv(t, f.relay.dialed, "redial")
	f.waitState(s.ID, routing.AgentStateReady)
	if n := env.calls.Load(); n != 1 {
		t.Fatalf("%d environment builds, want 1 (the start only)", n)
	}
}
