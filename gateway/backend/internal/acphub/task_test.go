// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

func (f *fixture) startTask() (routing.AgentSession, *fakeAgent) {
	f.t.Helper()
	req := f.startReq()
	req.Origin = routing.AgentOriginTask
	s, err := f.hub.Start(f.ctx, req)
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}
	return s, recv(f.t, f.relay.dialed, "dial")
}

func TestTaskRunEndsAfterTurn(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.startTask()
	if err := f.hub.Prompt(f.ctx, s.ID, "task:"+FrontendID(s.ID), []acp.ContentBlock{{Type: "text", Text: "fix it"}}); err != nil {
		t.Fatal(err)
	}
	f.waitState(s.ID, routing.AgentStateEnded)
	if row := f.row(s.ID); row.EndReason != routing.AgentEndTaskDone {
		t.Fatalf("end reason %q, want task_done", row.EndReason)
	}
	// The turn was committed before the end.
	if c := recv(t, f.chat.commits, "commit"); c.StopReason != acp.StopEndTurn {
		t.Fatalf("commit %+v", c)
	}
	if !f.tokens.isRevoked(s.ID) {
		t.Fatal("run token not revoked")
	}
}

func TestTaskRunPermissionTimeout(t *testing.T) {
	t.Run("no frontend: rejected after the wait, session ends", func(t *testing.T) {
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.TaskPermissionWaitSeconds = 120 })
		outcome := make(chan acp.PermissionOutcome, 1)
		f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
		s, _ := f.startTask()
		if err := f.hub.Prompt(f.ctx, s.ID, "task:x", nil); err != nil {
			t.Fatal(err)
		}
		f.waitState(s.ID, routing.AgentStateAwaitingPermission)
		f.clock.WaitWaiter(t, 120*time.Second)
		f.clock.Advance(120 * time.Second)
		if got := recv(t, outcome, "outcome"); got.Outcome != acp.OutcomeSelected || got.OptionID != "reject" {
			t.Fatalf("outcome %+v, want reject_once", got)
		}
		f.waitState(s.ID, routing.AgentStateEnded)
		if row := f.row(s.ID); row.EndReason != routing.AgentEndTaskDone {
			t.Fatalf("end reason %q", row.EndReason)
		}
	})
	t.Run("an agent that keeps going after the rejection is ended", func(t *testing.T) {
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.TaskPermissionWaitSeconds = 120 })
		outcome := make(chan acp.PermissionOutcome, 1)
		f.relay.script = func(int) agentScript {
			return agentScript{prompt: func(ctx context.Context, a *fakeAgent, req acp.PromptRequest) (any, *acp.RPCError) {
				var res acp.RequestPermissionResponse
				_ = a.conn.Call(ctx, acp.MethodRequestPermission, acp.RequestPermissionRequest{
					SessionID: "acp-1", ToolCall: json.RawMessage(`{"toolCallId":"t1"}`), Options: allowReject,
				}, &res)
				outcome <- res.Outcome
				<-ctx.Done()
				return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "gone"}
			}}
		}
		s, _ := f.startTask()
		if err := f.hub.Prompt(f.ctx, s.ID, "task:x", nil); err != nil {
			t.Fatal(err)
		}
		f.waitState(s.ID, routing.AgentStateAwaitingPermission)
		f.clock.WaitWaiter(t, 120*time.Second)
		f.clock.Advance(120 * time.Second)
		if got := recv(t, outcome, "outcome"); got.OptionID != "reject" {
			t.Fatalf("outcome %+v", got)
		}
		f.clock.WaitWaiter(t, connEndGrace)
		f.clock.Advance(connEndGrace)
		f.waitState(s.ID, routing.AgentStateEnded)
		if row := f.row(s.ID); row.EndReason != routing.AgentEndTaskDone {
			t.Fatalf("end reason %q", row.EndReason)
		}
	})
	t.Run("default wait is 600 s", func(t *testing.T) {
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.TaskPermissionWaitSeconds = 0 })
		outcome := make(chan acp.PermissionOutcome, 1)
		f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
		s, _ := f.startTask()
		if err := f.hub.Prompt(f.ctx, s.ID, "task:x", nil); err != nil {
			t.Fatal(err)
		}
		f.waitState(s.ID, routing.AgentStateAwaitingPermission)
		f.clock.WaitWaiter(t, 600*time.Second)
	})
	t.Run("an attached frontend keeps the request waiting", func(t *testing.T) {
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.TaskPermissionWaitSeconds = 120 })
		outcome := make(chan acp.PermissionOutcome, 1)
		f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
		s, _ := f.startTask()
		if err := f.hub.Prompt(f.ctx, s.ID, "task:x", nil); err != nil {
			t.Fatal(err)
		}
		f.waitState(s.ID, routing.AgentStateAwaitingPermission)
		f.clock.WaitWaiter(t, 120*time.Second)
		fe := newFrontend("portal:watch")
		snap, detach, err := f.hub.Attach(s.ID, fe)
		if err != nil {
			t.Fatal(err)
		}
		f.clock.Advance(120 * time.Second)
		if row := f.row(s.ID); row.State != routing.AgentStateAwaitingPermission {
			t.Fatalf("state %q while a frontend is attached", row.State)
		}
		// Detaching re-arms the wait.
		detach()
		f.clock.WaitWaiters(t, 120*time.Second, 1)
		f.clock.Advance(120 * time.Second)
		if got := recv(t, outcome, "outcome"); got.OptionID != "reject" {
			t.Fatalf("outcome %+v", got)
		}
		f.waitState(s.ID, routing.AgentStateEnded)
		_ = snap
	})
}

func TestCheckpointCarriesPendingPermissions(t *testing.T) {
	f := newFixture(t, nil)
	outcome := make(chan acp.PermissionOutcome, 1)
	f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
	s, _ := f.start()
	if err := f.hub.Prompt(f.ctx, s.ID, "portal:x", nil); err != nil {
		t.Fatal(err)
	}
	f.waitState(s.ID, routing.AgentStateAwaitingPermission)
	f.clock.WaitWaiter(t, 3*time.Second)
	f.clock.Advance(3 * time.Second)
	cp := recv(t, f.chat.checkpoints, "checkpoint")
	if len(cp.Pending) != 1 || cp.Pending[0] == "" {
		t.Fatalf("checkpoint pending = %v", cp.Pending)
	}
	if err := f.hub.AnswerPermission(s.ID, cp.Pending[0], "allow", "portal:x"); err != nil {
		t.Fatal(err)
	}
	if c := recv(t, f.chat.commits, "commit"); len(c.Pending) != 0 {
		t.Fatalf("commit pending = %v", c.Pending)
	}
}

func TestLaunchReturnsTheRowBeforeReady(t *testing.T) {
	f := newFixture(t, nil)
	row, wait, err := f.hub.Launch(f.ctx, f.startReq())
	if err != nil {
		t.Fatal(err)
	}
	if row.ID == "" || row.State != routing.AgentStateStarting {
		t.Fatalf("launched row %+v", row)
	}
	ready, err := wait(f.ctx)
	if err != nil || ready.ID != row.ID || ready.State != routing.AgentStateReady {
		t.Fatalf("wait = %+v, %v", ready, err)
	}
	recv(t, f.relay.dialed, "dial")
}
