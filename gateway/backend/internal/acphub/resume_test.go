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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestEndSetsStateCleanOnRemovedStop: a stop the router answered by removing the instance
// (its final push done) marks the ended row's state clean.
func TestEndSetsStateCleanOnRemovedStop(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if !f.row(s.ID).StateClean {
		t.Fatal("StateClean = false after a removed stop")
	}
}

// TestEndNotCleanOnNotFoundStop: a router that no longer knew the instance says nothing
// about its saved state, and neither does a result left at its zero value (StopUnknown).
func TestEndNotCleanOnNotFoundStop(t *testing.T) {
	for _, res := range []StopResult{StopNotFound, StopUnknown} {
		f := newFixture(t, nil)
		f.relay.setStopResult(res)
		s, _ := f.start()
		if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
			t.Fatal(err)
		}
		if f.row(s.ID).StateClean {
			t.Fatalf("StateClean = true after a stop with result %d", res)
		}
	}
}

// TestStopResultZeroIsUnknown: an unset StopResult is StopUnknown, never a removal.
func TestStopResultZeroIsUnknown(t *testing.T) {
	var res StopResult
	if res != StopUnknown || res == StopRemoved {
		t.Fatalf("zero StopResult = %d, want StopUnknown", res)
	}
}

// TestEndNotCleanOnFailedStop: an unconfirmed stop leaves the state not clean.
func TestEndNotCleanOnFailedStop(t *testing.T) {
	shortStopTimeout(t)
	f := newFixture(t, nil)
	f.relay.setStop(errors.New("router unreachable"), false)
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if f.row(s.ID).StateClean {
		t.Fatal("StateClean = true after a failed stop")
	}
}

// TestStateResumeWithoutDialInheritsClean: a state resume whose every dial the router
// refused as leased (before any instance existed) left the handed-over state untouched,
// so it is clean although no stop removed anything. The refusals are retried for
// stateLeaseWindow, then the start fails as a leased start does.
func TestStateResumeWithoutDialInheritsClean(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = "/state" })
	f.relay.dialErr = fmt.Errorf("%w: area_leased", ErrStateAreaLeased)
	f.relay.setStopResult(StopNotFound)
	_, wait, err := f.hub.Launch(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: "acp-old"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 15 * time.Second} {
		f.clock.WaitWaiter(t, step)
		f.clock.Advance(step)
	}
	row, err := wait(f.ctx)
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError || se.Detail != detailStateAreaLeased {
		t.Fatalf("start = %v, want agent_error %q", err, detailStateAreaLeased)
	}
	if n := len(f.relay.dialTries); n != 6 {
		t.Fatalf("%d dials, want 6 (the first and five retries within the window)", n)
	}
	if !f.row(row.ID).StateClean {
		t.Fatal("StateClean = false for a state resume that never dialed")
	}

	// The same refused start as a fresh one is not retried and not clean.
	f.relay.dialTries = make(chan struct{}, 64)
	if _, err := f.hub.Start(f.ctx, f.startReq()); err == nil {
		t.Fatal("start succeeded without a relay")
	}
	if n := len(f.relay.dialTries); n != 1 {
		t.Fatalf("a fresh start dialed %d times, want 1", n)
	}
	rows, _ := f.store.AgentSessionsByUser(f.ctx, "usr_1")
	for _, r := range rows {
		if r.ResumeMode == "" && r.StateClean {
			t.Fatal("a fresh session that never dialed is clean")
		}
	}
}

// TestStateResumeFailedDialNotClean: a dial that failed for any other reason may have
// failed after the router created the instance and its entrypoint wrote into the state,
// so the state resume does not claim it clean.
func TestStateResumeFailedDialNotClean(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = "/state" })
	f.relay.dialErr = errors.New("no route")
	f.relay.setStopResult(StopNotFound)
	row, wait, err := f.hub.Launch(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: "acp-old"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wait(f.ctx); err == nil {
		t.Fatal("start succeeded without a relay")
	}
	if f.row(row.ID).StateClean {
		t.Fatal("StateClean = true for a state resume whose dial failed")
	}
}

// TestLaunchStoresResumeFields: Launch copies the resume input and the template's state
// directory onto the new row; a state resume takes the ended session's ACP session id.
func TestLaunchStoresResumeFields(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = "/state" })
	req := f.startReq()
	req.Resume = ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: "acp-old", WorktreeKey: "ags_first", Transcript: "text"}
	row, _, err := f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumedFrom != "ags_old" || row.ResumeMode != routing.AgentResumeState || row.WorktreeKey != "ags_first" ||
		row.StateDir != "/state" || row.ACPSessionID != "acp-old" {
		t.Fatalf("row = %+v", row)
	}

	req.Resume = ResumeSpec{Mode: routing.AgentResumeTranscript, ResumedFrom: "ags_old", ACPSessionID: "acp-old", Transcript: "text"}
	row, _, err = f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumeMode != routing.AgentResumeTranscript || row.ACPSessionID != "" || row.StateDir != "/state" {
		t.Fatalf("transcript row = %+v", row)
	}

	req.Resume = ResumeSpec{}
	row, _, err = f.hub.Launch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if row.ResumedFrom != "" || row.ResumeMode != "" || row.StateDir != "/state" {
		t.Fatalf("fresh row = %+v", row)
	}
}

// resumeReq is startReq resuming an ended session as spec says.
func (f *fixture) resumeReq(spec ResumeSpec) StartRequest {
	req := f.startReq()
	req.Resume = spec
	return req
}

// stateResume is the spec of a state resume of ags_old, whose agent session is acpID.
func stateResume(acpID, transcript string) ResumeSpec {
	return ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: "ags_old", ACPSessionID: acpID, Transcript: transcript}
}

func textBlocks(texts ...string) []acp.ContentBlock {
	out := make([]acp.ContentBlock, 0, len(texts))
	for _, t := range texts {
		out = append(out, acp.ContentBlock{Type: "text", Text: t})
	}
	return out
}

// blockTexts is the texts of blocks, each prefixed with its type unless it is text.
func blockTexts(blocks []acp.ContentBlock) []string {
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != "text" {
			out = append(out, b.Type+":"+b.Text)
			continue
		}
		out = append(out, b.Text)
	}
	return out
}

// promptTexts is blockTexts of the agent's n-th (0-based) session/prompt.
func promptTexts(t *testing.T, a *fakeAgent, n int) []string {
	t.Helper()
	calls := a.callsOf(acp.MethodSessionPrompt)
	if len(calls) <= n {
		t.Fatalf("the agent received %d prompts, want at least %d", len(calls), n+1)
	}
	var req acp.PromptRequest
	if err := json.Unmarshal(calls[n], &req); err != nil {
		t.Fatal(err)
	}
	return blockTexts(req.Prompt)
}

// turnEvents collects fe's events up to and including the next turn_end.
func turnEvents(t *testing.T, fe *testFrontend) []Event {
	t.Helper()
	var out []Event
	fe.next(t, func(e Event) bool {
		out = append(out, e)
		return e.Kind == EventTurnEnd
	})
	return out
}

// TestResumeStateLoadsThread: a state resume loads the ended session's agent session
// with session/load instead of creating one; what the load replays is history the chat
// already shows, so it reaches neither the chat nor a frontend attached during the
// start. The row is ready with the loaded id, and the first prompt carries no transcript.
func TestResumeStateLoadsThread(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	gate := make(chan struct{})
	f.relay.script = func(int) agentScript { return agentScript{replay: 3, loadGate: gate} }
	row, wait, err := f.hub.Launch(f.ctx, f.resumeReq(stateResume("acp-old", "earlier")))
	if err != nil {
		t.Fatal(err)
	}
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(row.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	a := recv(t, f.relay.dialed, "dial")
	a.waitFor(t, acp.MethodSessionLoad)
	close(gate)
	got, err := wait(f.ctx)
	if err != nil || got.State != routing.AgentStateReady || got.ACPSessionID != "acp-old" || got.ResumeMode != routing.AgentResumeState {
		t.Fatalf("start = %+v, %v", got, err)
	}
	if stored := f.row(row.ID); stored.ACPSessionID != "acp-old" || stored.ResumeMode != routing.AgentResumeState {
		t.Fatalf("stored row %+v", stored)
	}
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-old" || load.CWD != workspaceCWD {
		t.Fatalf("load %+v %v", load, err)
	}
	if n := a.count(acp.MethodSessionNew); n != 0 {
		t.Fatalf("%d session/new, want none", n)
	}
	// The chat sink only ever gets a turn's updates and no turn runs during the start, so
	// the frontend attached during the load is where a replay leak would show.
	if err := f.hub.Prompt(f.ctx, row.ID, fe.ID(), textBlocks("hi")); err != nil {
		t.Fatal(err)
	}
	for _, e := range turnEvents(t, fe) {
		if e.Kind == EventAgentUpdate && strings.Contains(string(e.Raw), "old ") {
			t.Fatalf("a replayed update reached the frontend: %s", e.Raw)
		}
	}
	if got := promptTexts(t, a, 0); !slices.Equal(got, []string{"hi"}) {
		t.Fatalf("prompt = %q, want the user's block only", got)
	}
}

// TestResumeLoadRefusedFallsBack: an agent that refuses the load (an error answer) or
// cannot load at all gets session/new on the same connection; the resume continues from
// the chat text (transcript), or with nothing when there is none.
func TestResumeLoadRefusedFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name       string
		script     agentScript
		transcript string
		mode       string
		prompt     []string
	}{
		{"refused", agentScript{refuseLoad: true}, "earlier", routing.AgentResumeTranscript, []string{"earlier", "hi"}},
		{"no load capability", agentScript{noLoad: true}, "earlier", routing.AgentResumeTranscript, []string{"earlier", "hi"}},
		{"refused without a transcript", agentScript{refuseLoad: true}, "", routing.AgentResumeNone, []string{"hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
			f.relay.script = func(int) agentScript { return tc.script }
			got, err := f.hub.Start(f.ctx, f.resumeReq(stateResume("acp-old", tc.transcript)))
			if err != nil || got.State != routing.AgentStateReady || got.ResumeMode != tc.mode || got.ACPSessionID != "acp-1" {
				t.Fatalf("start = %+v, %v", got, err)
			}
			if stored := f.row(got.ID); stored.ResumeMode != tc.mode {
				t.Fatalf("stored resume_mode %q, want %q", stored.ResumeMode, tc.mode)
			}
			a := recv(t, f.relay.dialed, "dial")
			if n := a.count(acp.MethodSessionNew); n != 1 {
				t.Fatalf("%d session/new, want 1", n)
			}
			fe := newFrontend("portal")
			_, detach, _ := f.hub.Attach(got.ID, fe)
			t.Cleanup(detach)
			if err := f.hub.Prompt(f.ctx, got.ID, fe.ID(), textBlocks("hi")); err != nil {
				t.Fatal(err)
			}
			fe.next(t, kind(EventTurnEnd))
			if p := promptTexts(t, a, 0); !slices.Equal(p, tc.prompt) {
				t.Fatalf("prompt = %q, want %q", p, tc.prompt)
			}
		})
	}
}

// TestResumeLoadCrashEndsLoadFailed: the agent process ending during the load (a state it
// cannot read) fails the start agent_error with resume_mode load_failed; no session/new is
// tried on the same state.
func TestResumeLoadCrashEndsLoadFailed(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	f.relay.script = func(int) agentScript { return agentScript{crashLoad: true} }
	row, wait, err := f.hub.Launch(f.ctx, f.resumeReq(stateResume("acp-old", "earlier")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = wait(f.ctx)
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError || se.Detail != detailLoadFailed {
		t.Fatalf("start = %v, want agent_error %q", err, detailLoadFailed)
	}
	stored := f.row(row.ID)
	if stored.ResumeMode != routing.AgentResumeLoadFailed || stored.State != routing.AgentStateFailed {
		t.Fatalf("row %+v, want failed with load_failed", stored)
	}
	a := recv(t, f.relay.dialed, "dial")
	if n := a.count(acp.MethodSessionNew); n != 0 {
		t.Fatalf("%d session/new after the crash, want none", n)
	}
}

// TestTranscriptOnlyToAgent: the transcript goes to the agent before the user's blocks of
// the first prompt only; the chat document and the echo to another frontend carry the
// user's blocks as typed, and the second prompt has no transcript.
func TestTranscriptOnlyToAgent(t *testing.T) {
	f := newFixture(t, nil)
	got, err := f.hub.Start(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeTranscript, ResumedFrom: "ags_old", Transcript: "earlier"}))
	if err != nil || got.ResumeMode != routing.AgentResumeTranscript {
		t.Fatalf("start = %+v, %v", got, err)
	}
	a := recv(t, f.relay.dialed, "dial")
	fe1, fe2 := newFrontend("one"), newFrontend("two")
	for _, fe := range []*testFrontend{fe1, fe2} {
		_, detach, err := f.hub.Attach(got.ID, fe)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
	}
	if err := f.hub.Prompt(f.ctx, got.ID, fe1.ID(), textBlocks("hi")); err != nil {
		t.Fatal(err)
	}
	fe1.next(t, kind(EventTurnEnd))
	var echoed []string
	for _, e := range turnEvents(t, fe2) {
		if !e.Echo {
			continue
		}
		var u struct {
			Content acp.ContentBlock `json:"content"`
		}
		_ = json.Unmarshal(e.Raw, &u)
		echoed = append(echoed, u.Content.Text)
	}
	if !slices.Equal(echoed, []string{"hi"}) {
		t.Fatalf("echo = %q, want the user's block only", echoed)
	}
	if p := promptTexts(t, a, 0); !slices.Equal(p, []string{"earlier", "hi"}) {
		t.Fatalf("first prompt = %q", p)
	}
	var appended [][]string
	for _, op := range f.chat.ops() {
		if op.op == "append" {
			appended = append(appended, blockTexts(op.msg.Prompt))
		}
	}
	if len(appended) != 1 || !slices.Equal(appended[0], []string{"hi"}) {
		t.Fatalf("chat appends = %q, want the user's block only", appended)
	}

	if err := f.hub.Prompt(f.ctx, got.ID, fe1.ID(), textBlocks("again")); err != nil {
		t.Fatal(err)
	}
	fe1.next(t, kind(EventTurnEnd))
	if p := promptTexts(t, a, 1); !slices.Equal(p, []string{"again"}) {
		t.Fatalf("second prompt = %q, want no transcript", p)
	}
}

// TestResumeAreaLeasedRetries: the previous run's lease not released yet refuses the
// state resume's dial; the start retries with the recovery backoff and, once the lease
// is free, loads the thread.
func TestResumeAreaLeasedRetries(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	f.relay.leasedDials = 2
	_, wait, err := f.hub.Launch(f.ctx, f.resumeReq(stateResume("acp-old", "")))
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []time.Duration{2 * time.Second, 4 * time.Second} {
		f.clock.WaitWaiter(t, step)
		f.clock.Advance(step)
	}
	got, err := wait(f.ctx)
	if err != nil || got.State != routing.AgentStateReady || got.ACPSessionID != "acp-old" || got.ResumeMode != routing.AgentResumeState {
		t.Fatalf("start = %+v, %v", got, err)
	}
	if n := len(f.relay.dialTries); n != 3 {
		t.Fatalf("%d dials, want 3", n)
	}
}

// TestResumeChainLoadsSameThread: s2 resumes s1 from its state and ends idle with its
// instance removed (clean); s3 resumes s2 and loads the same agent session again.
func TestResumeChainLoadsSameThread(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) {
		tpl.StateDir = testStateDir
		tpl.IdleTimeoutSeconds = 600
	})
	f.run()
	s1, _ := f.start()
	if err := f.hub.Stop(f.ctx, s1.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	s2, err := f.hub.Start(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: s1.ID, ACPSessionID: f.row(s1.ID).ACPSessionID}))
	if err != nil || s2.ACPSessionID != s1.ACPSessionID || s2.ResumeMode != routing.AgentResumeState {
		t.Fatalf("s2 = %+v, %v", s2, err)
	}
	a2 := recv(t, f.relay.dialed, "s2 dial")
	if a2.count(acp.MethodSessionNew) != 0 || a2.count(acp.MethodSessionLoad) != 1 {
		t.Fatal("s2 did not load s1's thread")
	}
	f.clock.WaitWaiter(t, time.Minute)
	f.clock.Advance(11 * time.Minute)
	f.waitState(s2.ID, routing.AgentStateEnded)
	ended := f.row(s2.ID)
	if ended.EndReason != routing.AgentEndIdle || !ended.StateClean || ended.ACPSessionID != s1.ACPSessionID {
		t.Fatalf("s2 row %+v, want ended idle and clean with s1's thread", ended)
	}
	s3, err := f.hub.Start(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeState, ResumedFrom: s2.ID, ACPSessionID: ended.ACPSessionID}))
	if err != nil || s3.ACPSessionID != s1.ACPSessionID || s3.ResumeMode != routing.AgentResumeState {
		t.Fatalf("s3 = %+v, %v", s3, err)
	}
	a3 := recv(t, f.relay.dialed, "s3 dial")
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a3.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != s1.ACPSessionID {
		t.Fatalf("s3 load %+v %v", load, err)
	}
}

// TestRecoverStartingResume: a gateway restart during a state resume's start finds a
// starting row that already names the thread (from the launch on) and recovers it through
// session/load like any session with an agent session id.
func TestRecoverStartingResume(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	now := f.clock.Now()
	row := routing.AgentSession{
		ID: "ags_" + strings.Repeat("8", 32), ChatID: "chat_8", UserID: "usr_1", TemplateID: f.tpl.ID, ParentTokenID: "tok_1",
		Origin: routing.AgentOriginPortal, ACPSessionID: "acp-old", InstanceKey: "key-new", State: routing.AgentStateStarting,
		CreatedAt: now, LastActivityAt: now, ResumedFrom: "ags_old", ResumeMode: routing.AgentResumeState, StateDir: testStateDir,
	}
	if _, err := f.store.CreateAgentSession(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	f.tokens.minted[row.ID] = "opagt_new"
	f.run()
	a := recv(t, f.relay.dialed, "dial")
	f.waitState(row.ID, routing.AgentStateReady)
	var load acp.LoadSessionRequest
	if err := json.Unmarshal(a.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-old" {
		t.Fatalf("load %+v %v", load, err)
	}
	if a.count(acp.MethodSessionNew) != 0 {
		t.Fatal("recovery created a new agent session")
	}
	if got := f.row(row.ID); got.State != routing.AgentStateReady || got.ACPSessionID != "acp-old" || got.ResumeMode != routing.AgentResumeState || got.StartedAt == nil {
		t.Fatalf("row %+v", got)
	}
}

// TestResumeFallbackFailureKeepsFallbackMode: when the load was refused and the fallback
// session/new fails too, the failed row already says transcript, so the next resume does
// not retry a load the agent refuses.
func TestResumeFallbackFailureKeepsFallbackMode(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	f.relay.script = func(int) agentScript { return agentScript{refuseLoad: true, badNewResult: true} }
	row, wait, err := f.hub.Launch(f.ctx, f.resumeReq(stateResume("acp-old", "earlier")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wait(f.ctx); err == nil {
		t.Fatal("start succeeded with an invalid session/new")
	}
	if got := f.row(row.ID); got.State != routing.AgentStateFailed || got.ResumeMode != routing.AgentResumeTranscript {
		t.Fatalf("row %+v, want failed with resume_mode transcript", got)
	}
}

// TestTranscriptKeptAfterRefusedTurn: a first turn the agent refused did not take the
// chat text, so the next prompt carries it again; after a turn that succeeded it is gone.
func TestTranscriptKeptAfterRefusedTurn(t *testing.T) {
	f := newFixture(t, nil)
	var n atomic.Int32
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(context.Context, *fakeAgent, acp.PromptRequest) (any, *acp.RPCError) {
			if n.Add(1) == 1 {
				return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "upstream down"}
			}
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}}
	}
	got, err := f.hub.Start(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeTranscript, ResumedFrom: "ags_old", Transcript: "earlier"}))
	if err != nil {
		t.Fatal(err)
	}
	a := recv(t, f.relay.dialed, "dial")
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(got.ID, fe)
	t.Cleanup(detach)
	for i, want := range [][]string{{"earlier", "hi"}, {"earlier", "again"}, {"more"}} {
		if err := f.hub.Prompt(f.ctx, got.ID, fe.ID(), textBlocks(want[len(want)-1])); err != nil {
			t.Fatal(err)
		}
		fe.next(t, kind(EventTurnEnd))
		if p := promptTexts(t, a, i); !slices.Equal(p, want) {
			t.Fatalf("prompt %d = %q, want %q", i+1, p, want)
		}
	}
}

// TestStopDuringLeaseRetry: a stop while the start waits for a leased state area ends the
// session at once; the retry dials no more.
func TestStopDuringLeaseRetry(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.StateDir = testStateDir })
	f.relay.dialErr = fmt.Errorf("%w: area_leased", ErrStateAreaLeased)
	f.relay.setStopResult(StopNotFound)
	row, wait, err := f.hub.Launch(f.ctx, f.resumeReq(stateResume("acp-old", "")))
	if err != nil {
		t.Fatal(err)
	}
	recv(t, f.relay.dialTries, "the first dial")
	f.clock.WaitWaiter(t, recoverBackoffFirst)
	if err := f.hub.Stop(f.ctx, row.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	var se *StartError
	if _, err := wait(f.ctx); !errors.As(err, &se) || se.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("start = %v, want ended user_stopped", err)
	}
	got := f.row(row.ID)
	if got.State != routing.AgentStateFailed || got.EndReason != routing.AgentEndUserStopped || !got.StateClean {
		t.Fatalf("row %+v, want failed user_stopped and clean (never dialed)", got)
	}
	f.clock.Advance(time.Minute)
	select {
	case <-f.relay.dialTries:
		t.Fatal("the retry dialed after the stop")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestTranscriptDroppedAfterFailedTurnWithUpdates: a turn that failed after the agent
// sent updates for it had taken the prompt, chat text included, into its thread; the next
// prompt does not send the text again.
func TestTranscriptDroppedAfterFailedTurnWithUpdates(t *testing.T) {
	f := newFixture(t, nil)
	var n atomic.Int32
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
			if n.Add(1) == 1 {
				a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}`)
				return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "upstream down"}
			}
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}}
	}
	got, err := f.hub.Start(f.ctx, f.resumeReq(ResumeSpec{Mode: routing.AgentResumeTranscript, ResumedFrom: "ags_old", Transcript: "earlier"}))
	if err != nil {
		t.Fatal(err)
	}
	a := recv(t, f.relay.dialed, "dial")
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(got.ID, fe)
	t.Cleanup(detach)
	for i, want := range [][]string{{"earlier", "hi"}, {"again"}} {
		if err := f.hub.Prompt(f.ctx, got.ID, fe.ID(), textBlocks(want[len(want)-1])); err != nil {
			t.Fatal(err)
		}
		fe.next(t, kind(EventTurnEnd))
		if p := promptTexts(t, a, i); !slices.Equal(p, want) {
			t.Fatalf("prompt %d = %q, want %q", i+1, p, want)
		}
	}
}
