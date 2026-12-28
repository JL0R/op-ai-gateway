// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

type gwResult struct {
	d   Decision
	err error
}

// requestGateway starts RequestGatewayPermission in the background.
func (f *fixture) requestGateway(ctx context.Context, sessionID string, req GatewayPermission) <-chan gwResult {
	out := make(chan gwResult, 1)
	go func() {
		d, err := f.hub.RequestGatewayPermission(ctx, sessionID, req)
		out <- gwResult{d, err}
	}()
	return out
}

var gwReq = GatewayPermission{ServerSlug: "search", Tool: "web_search", Arguments: []byte(`{"q":"x"}`)}

func TestGatewayPermissionCardAndAnswers(t *testing.T) {
	for _, tc := range []struct {
		option string
		want   Decision
	}{{"allow_once", DecisionAllow}, {"allow_always", DecisionAllow}, {"reject_once", DecisionDeny}} {
		t.Run(tc.option, func(t *testing.T) {
			f := newFixture(t, nil)
			s, _ := f.start()
			fa, fb := newFrontend("portal"), newFrontend("acp-ext")
			for _, fe := range []*testFrontend{fa, fb} {
				_, detach, err := f.hub.Attach(s.ID, fe)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(detach)
			}
			res := f.requestGateway(f.ctx, s.ID, gwReq)
			ev := fa.next(t, kind(EventPermission))
			fb.next(t, kind(EventPermission))
			raw := string(ev.Raw)
			for _, want := range []string{`"title":"search: web_search"`, `"allow_once"`, `"allow_always"`, `"reject_once"`, `"source":"mcp"`, `"rawInput":{"q":"x"}`} {
				if !strings.Contains(raw, want) {
					t.Fatalf("card %s lacks %s", raw, want)
				}
			}
			f.waitState(s.ID, routing.AgentStateAwaitingPermission)
			if err := f.hub.AnswerPermission(s.ID, ev.RequestID, tc.option, fa.ID()); err != nil {
				t.Fatal(err)
			}
			if r := recv(t, res, "decision"); r.err != nil || r.d != tc.want {
				t.Fatalf("decision %+v, want %v", r, tc.want)
			}
			fb.next(t, kind(EventPermissionResolved))
			if err := f.hub.AnswerPermission(s.ID, ev.RequestID, "allow_once", fb.ID()); !errors.Is(err, ErrPermissionResolved) {
				t.Fatalf("second answer: %v", err)
			}
			// allow_always: the same server and tool needs no card, another tool does.
			again := f.requestGateway(f.ctx, s.ID, gwReq)
			if tc.option == "allow_always" {
				if r := recv(t, again, "again"); r.d != DecisionAllow {
					t.Fatalf("remembered call: %+v", r)
				}
				other := f.requestGateway(f.ctx, s.ID, GatewayPermission{ServerSlug: "search", Tool: "other"})
				ev2 := fa.next(t, kind(EventPermission))
				if err := f.hub.AnswerPermission(s.ID, ev2.RequestID, "reject_once", fa.ID()); err != nil {
					t.Fatal(err)
				}
				if r := recv(t, other, "other"); r.d != DecisionDeny {
					t.Fatalf("other tool: %+v", r)
				}
				return
			}
			fa.next(t, kind(EventPermission))
		})
	}
}

func TestGatewayPermissionAutoRejectNeverAsks(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.Approval = routing.AgentApprovalAutoReject })
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if r := recv(t, f.requestGateway(f.ctx, s.ID, gwReq), "decision"); r.err != nil || r.d != DecisionDeny {
		t.Fatalf("decision %+v", r)
	}
	for len(fe.events) > 0 {
		if e := <-fe.events; e.Kind == EventPermission {
			t.Fatalf("auto_reject raised a card: %+v", e)
		}
	}
}

func TestGatewayPermissionEndedSessionIsCanceled(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	res := f.requestGateway(f.ctx, s.ID, gwReq)
	fe.next(t, kind(EventPermission))
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if r := recv(t, res, "decision"); r.err != nil || r.d != DecisionCanceled {
		t.Fatalf("pending request at the end: %+v", r)
	}
	if d, err := f.hub.RequestGatewayPermission(f.ctx, s.ID, gwReq); err != nil || d != DecisionCanceled {
		t.Fatalf("request after the end: %v %v", d, err)
	}
}

func TestGatewayPermissionTimesOutAndWithdraws(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.ApprovalWaitSeconds = 90 })
	s, _ := f.start()
	fa, fb := newFrontend("portal"), newFrontend("acp-ext")
	for _, fe := range []*testFrontend{fa, fb} {
		_, detach, _ := f.hub.Attach(s.ID, fe)
		t.Cleanup(detach)
	}
	res := f.requestGateway(f.ctx, s.ID, gwReq)
	ev := fa.next(t, kind(EventPermission))
	fb.next(t, kind(EventPermission))
	f.clock.WaitWaiter(t, 90*time.Second)
	f.clock.Advance(90 * time.Second)
	if r := recv(t, res, "decision"); r.err != nil || r.d != DecisionTimedOut {
		t.Fatalf("decision %+v", r)
	}
	for _, fe := range []*testFrontend{fa, fb} {
		if got := fe.next(t, kind(EventPermissionResolved)); got.RequestID != ev.RequestID {
			t.Fatalf("resolved %+v", got)
		}
	}
	if err := f.hub.AnswerPermission(s.ID, ev.RequestID, "allow_once", fa.ID()); !errors.Is(err, ErrPermissionResolved) {
		t.Fatalf("answer after the timeout: %v", err)
	}
}

func TestGatewayPermissionWithdrawnWhenTheCallerIsGone(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	ctx, cancel := context.WithCancel(f.ctx)
	res := f.requestGateway(ctx, s.ID, gwReq)
	ev := fe.next(t, kind(EventPermission))
	cancel()
	if r := recv(t, res, "decision"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("decision %+v", r)
	}
	if got := fe.next(t, kind(EventPermissionResolved)); got.RequestID != ev.RequestID {
		t.Fatalf("resolved %+v", got)
	}
}

func TestGatewayPermissionTaskWithoutFrontendIsDenied(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.TaskPermissionWaitSeconds = 120 })
	s, _ := f.startTask()
	res := f.requestGateway(f.ctx, s.ID, gwReq)
	f.waitState(s.ID, routing.AgentStateAwaitingPermission)
	f.clock.WaitWaiter(t, 120*time.Second)
	f.clock.Advance(120 * time.Second)
	if r := recv(t, res, "decision"); r.err != nil || r.d != DecisionDeny {
		t.Fatalf("decision %+v", r)
	}
}

func TestGatewayPermissionCallerGoneBeforeTheRaise(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	sess, err := f.hub.lookup(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Hold the session goroutine so the raise cannot run yet.
	hold, held := make(chan struct{}), make(chan struct{})
	sess.post(func() { close(held); <-hold })
	<-held
	ctx, cancel := context.WithCancel(f.ctx)
	res := f.requestGateway(ctx, s.ID, gwReq)
	cancel()
	if r := recv(t, res, "decision"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("decision %+v", r)
	}
	close(hold)
	snap, detach2, err := f.hub.Attach(s.ID, newFrontend("probe"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach2)
	if len(snap.Pending) != 0 || snap.State != routing.AgentStateReady {
		t.Fatalf("snapshot after the withdrawn raise: state %q pending %+v", snap.State, snap.Pending)
	}
	for len(fe.events) > 0 {
		if e := <-fe.events; e.Kind == EventPermission {
			t.Fatalf("a card was raised for a gone caller: %+v", e)
		}
	}
	// And the session still takes a prompt.
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatalf("prompt after the withdrawn raise: %v", err)
	}
}

func TestGatewayAllowAlwaysKeepsSavesApart(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	saving := GatewayPermission{ServerSlug: "search", Tool: "web_search", Arguments: []byte(`{"save_to":"/me/x"}`), Saves: true}
	answer := func(req GatewayPermission, option, title string) Decision {
		t.Helper()
		res := f.requestGateway(f.ctx, s.ID, req)
		ev := fe.next(t, kind(EventPermission))
		if !strings.Contains(string(ev.Raw), `"title":"`+title+`"`) {
			t.Fatalf("card %s lacks the title %q", ev.Raw, title)
		}
		if err := f.hub.AnswerPermission(s.ID, ev.RequestID, option, fe.ID()); err != nil {
			t.Fatal(err)
		}
		return recv(t, res, "decision").d
	}
	// Always allowing the plain calls leaves a save asking.
	answer(gwReq, "allow_always", "search: web_search")
	if d := answer(saving, "reject_once", "search: web_search (save_to)"); d != DecisionDeny {
		t.Fatalf("save after a plain allow_always = %v, want it asked and denied", d)
	}
	// Always allowing a save covers later saves of the tool, and plain calls stay allowed.
	answer(saving, "allow_always", "search: web_search (save_to)")
	for _, req := range []GatewayPermission{saving, gwReq} {
		if r := recv(t, f.requestGateway(f.ctx, s.ID, req), "remembered"); r.d != DecisionAllow {
			t.Fatalf("remembered %+v = %+v", req, r)
		}
	}
	// Another tool's saves still ask.
	other := saving
	other.Tool = "web_fetch"
	if d := answer(other, "reject_once", "search: web_fetch (save_to)"); d != DecisionDeny {
		t.Fatalf("another tool's save = %v", d)
	}
}
