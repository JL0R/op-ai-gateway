// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const modelOptions = `[{"id":"model","name":"Model","type":"select","currentValue":"gpt-x","options":[{"value":"gpt-x","name":"X"},{"value":"gw-model","name":"GW"}]}]`

func TestStartSendsGatewayAuthAndMCPServer(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.DefaultModel = "gw-model" })
	f.relay.script = func(int) agentScript { return agentScript{configOptions: modelOptions} }
	s, a := f.start()
	tok := "opagt_test_" + s.ID

	var initReq struct {
		ProtocolVersion    int                        `json:"protocolVersion"`
		ClientCapabilities map[string]json.RawMessage `json:"clientCapabilities"`
	}
	if err := json.Unmarshal(a.call(t, acp.MethodInitialize), &initReq); err != nil {
		t.Fatal(err)
	}
	if initReq.ProtocolVersion != 1 {
		t.Fatalf("protocol version %d", initReq.ProtocolVersion)
	}
	if _, ok := initReq.ClientCapabilities["fs"]; ok {
		t.Fatal("initialize offers fs")
	}
	if _, ok := initReq.ClientCapabilities["terminal"]; ok {
		t.Fatal("initialize offers terminal")
	}
	if got := string(initReq.ClientCapabilities["auth"]); got != `{"_meta":{"gateway":true}}` {
		t.Fatalf("auth caps %s", got)
	}

	var auth struct {
		MethodID string `json:"methodId"`
		Meta     struct {
			Gateway struct {
				BaseURL      string            `json:"baseUrl"`
				Headers      map[string]string `json:"headers"`
				ProviderName string            `json:"providerName"`
			} `json:"gateway"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(a.call(t, acp.MethodAuthenticate), &auth); err != nil {
		t.Fatal(err)
	}
	g := auth.Meta.Gateway
	if auth.MethodID != "gateway" || g.BaseURL != "https://gw.example.test/v1" || g.ProviderName != "op-ai-gateway" ||
		len(g.Headers) != 1 || g.Headers["Authorization"] != "Bearer "+tok {
		t.Fatalf("authenticate %+v", auth)
	}

	var newReq acp.NewSessionRequest
	if err := json.Unmarshal(a.call(t, acp.MethodSessionNew), &newReq); err != nil {
		t.Fatal(err)
	}
	if newReq.CWD != "/workspace/repo" || len(newReq.MCPServers) != 1 {
		t.Fatalf("session/new %+v", newReq)
	}
	m := newReq.MCPServers[0]
	if m.Type != "http" || m.Name != "gateway" || m.URL != "https://gw.example.test/mcp" ||
		len(m.Headers) != 1 || m.Headers[0].Name != "Authorization" || m.Headers[0].Value != "Bearer "+tok {
		t.Fatalf("mcp server %+v", m)
	}

	var set struct {
		SessionID string `json:"sessionId"`
		ConfigID  string `json:"configId"`
		Value     string `json:"value"`
	}
	if err := json.Unmarshal(a.call(t, acp.MethodSessionSetConfig), &set); err != nil {
		t.Fatal(err)
	}
	if set.SessionID != "acp-1" || set.ConfigID != "model" || set.Value != "gw-model" {
		t.Fatalf("set_config_option %+v", set)
	}

	row := f.row(s.ID)
	if row.State != routing.AgentStateReady || row.ACPSessionID != "acp-1" || row.StartedAt == nil ||
		row.InstanceKey != "key-"+s.ID || row.ChatID != "chat_1" || row.RepoURL != "https://git.example.test/org/repo" {
		t.Fatalf("row %+v", row)
	}
	f.relay.mu.Lock()
	env, key := f.relay.envs[0], f.relay.keys[0]
	f.relay.mu.Unlock()
	if env["OP_RUN_TOKEN"] != tok || key != "wc_1/key-"+s.ID {
		t.Fatalf("dial env %v key %s", sortedKeys(env), key)
	}

	t.Run("no MCP access sends no server", func(t *testing.T) {
		f := newFixture(t, nil)
		f.mcp.Store(false)
		_, a := f.start()
		var newReq acp.NewSessionRequest
		if err := json.Unmarshal(a.call(t, acp.MethodSessionNew), &newReq); err != nil {
			t.Fatal(err)
		}
		if newReq.MCPServers == nil || len(newReq.MCPServers) != 0 {
			t.Fatalf("mcpServers %+v", newReq.MCPServers)
		}
		if a.count(acp.MethodSessionSetConfig) != 0 {
			t.Fatal("set_config_option without a default model")
		}
	})
	t.Run("agent without http MCP gets no server", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{noMCPHTTP: true} }
		_, a := f.start()
		if !strings.Contains(string(a.call(t, acp.MethodSessionNew)), `"mcpServers":[]`) {
			t.Fatal("mcp server sent to an agent without http MCP")
		}
	})
}

func TestStartCloneFailed(t *testing.T) {
	f := newFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{startupFail: "auth failed"} }
	s, err := f.hub.Start(f.ctx, f.startReq())
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndCloneFailed || se.Detail != "auth failed" {
		t.Fatalf("err %v", err)
	}
	if s.State != routing.AgentStateFailed || s.EndReason != routing.AgentEndCloneFailed {
		t.Fatalf("session %+v", s)
	}
	row := f.row(s.ID)
	if row.State != routing.AgentStateFailed || row.EndReason != routing.AgentEndCloneFailed || row.EndedAt == nil {
		t.Fatalf("row %+v", row)
	}
	if !f.tokens.isRevoked(s.ID) || !slices.Contains(f.relay.stopped(), "wc_1/key-"+s.ID) {
		t.Fatal("instance not stopped or token not revoked")
	}
	snap, err := f.hub.Snapshot(s.ID)
	if !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("snapshot after end: %+v %v", snap, err)
	}
}

func TestStartAgentRefusesAuthentication(t *testing.T) {
	f := newFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{refuseAuth: true} }
	s, err := f.hub.Start(f.ctx, f.startReq())
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError || se.Detail != "authenticate refused (-32000)" {
		t.Fatalf("err %v", err)
	}
	if row := f.row(s.ID); row.State != routing.AgentStateFailed || !f.tokens.isRevoked(s.ID) {
		t.Fatalf("row %+v", row)
	}
}

// chunks sends n agent_message_chunk updates and ends the turn.
func chunks(n int) func(context.Context, *fakeAgent, acp.PromptRequest) (any, *acp.RPCError) {
	return func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		for i := range n {
			a.update(ctx, fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"c%d"}}`, i))
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
}

func chunkText(t *testing.T, e Event) string {
	t.Helper()
	var u struct {
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(e.Raw, &u); err != nil {
		t.Fatal(err)
	}
	return u.Content.Text
}

func TestPromptFanOutToAllFrontends(t *testing.T) {
	f := newFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{prompt: chunks(50)} }
	s, _ := f.start()
	fa, fb := newFrontend("portal"), newFrontend("acp-ext")
	for _, fe := range []*testFrontend{fa, fb} {
		snap, detach, err := f.hub.Attach(s.ID, fe)
		if err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("attach: %+v %v", snap, err)
		}
		t.Cleanup(detach)
	}
	prompt := []acp.ContentBlock{{Type: "text", Text: "hello"}}
	if err := f.hub.Prompt(f.ctx, s.ID, fa.ID(), prompt); err != nil {
		t.Fatal(err)
	}
	isChunk := func(e Event) bool {
		return e.Kind == EventAgentUpdate && acp.UpdateKind(e.Raw) == "agent_message_chunk"
	}
	for _, fe := range []*testFrontend{fa, fb} {
		for i := range 50 {
			if got := chunkText(t, fe.next(t, isChunk)); got != fmt.Sprintf("c%d", i) {
				t.Fatalf("frontend %s: chunk %d is %q", fe.id, i, got)
			}
		}
		end := fe.next(t, kind(EventTurnEnd))
		if !strings.Contains(string(end.Raw), `"end_turn"`) {
			t.Fatalf("turn_end %s", end.Raw)
		}
	}
	commit := recv(t, f.chat.commits, "commit")
	if commit.StopReason != acp.StopEndTurn || len(commit.Updates) != 50 {
		t.Fatalf("commit %+v", commit)
	}
	ops := f.chat.ops()
	if ops[0].op != "append" || ops[0].chatID != "chat_1" || ops[0].msg.Role != "user" || ops[0].msg.From != "portal" ||
		len(ops[0].msg.Prompt) != 1 || ops[0].msg.Prompt[0].Text != "hello" {
		t.Fatalf("first chat op %+v", ops[0])
	}
	f.waitState(s.ID, routing.AgentStateReady)
}

func TestPromptEchoedToOtherFrontends(t *testing.T) {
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
	if err := f.hub.Prompt(f.ctx, s.ID, fa.ID(), []acp.ContentBlock{{Type: "text", Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	e := fb.next(t, kind(EventAgentUpdate))
	if acp.UpdateKind(e.Raw) != "user_message_chunk" || chunkText(t, e) != "hi" {
		t.Fatalf("echo %s", e.Raw)
	}
	// The echo is marked as one, with the frontend that sent the prompt, so a frontend
	// that shows the stored prompt anyway (a portal stream) can drop it.
	if !e.Echo || e.From != fa.ID() {
		t.Fatalf("echo not marked: Echo=%v From=%q", e.Echo, e.From)
	}
	fb.next(t, kind(EventTurnEnd))
	for {
		e := fa.next(t, func(Event) bool { return true })
		if e.Kind == EventAgentUpdate && acp.UpdateKind(e.Raw) == "user_message_chunk" {
			t.Fatalf("sender got its own prompt echoed: %s", e.Raw)
		}
		if e.Kind == EventTurnEnd {
			break
		}
	}
}

// blockingPrompt holds the turn until release is closed.
func blockingPrompt(entered chan<- struct{}, release <-chan struct{}) func(context.Context, *fakeAgent, acp.PromptRequest) (any, *acp.RPCError) {
	return func(ctx context.Context, _ *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
}

func TestPromptWhileBusyRefused(t *testing.T) {
	f := newFixture(t, nil)
	entered, release := make(chan struct{}, 4), make(chan struct{})
	f.relay.script = func(int) agentScript { return agentScript{prompt: blockingPrompt(entered, release)} }
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	recv(t, entered, "prompt")
	if err := f.hub.Prompt(f.ctx, s.ID, "other", nil); !errors.Is(err, ErrBusy) {
		t.Fatalf("second prompt: %v", err)
	}
	close(release)
	fe.next(t, kind(EventTurnEnd))
	f.waitState(s.ID, routing.AgentStateReady)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatalf("prompt after the turn: %v", err)
	}
}

// permissionPrompt asks for permission once and reports the outcome.
func permissionPrompt(options []acp.PermissionOption, outcome chan<- acp.PermissionOutcome) func(context.Context, *fakeAgent, acp.PromptRequest) (any, *acp.RPCError) {
	return func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		a.update(ctx, `{"sessionUpdate":"tool_call","toolCallId":"t1","title":"edit","status":"pending"}`)
		var res acp.RequestPermissionResponse
		err := a.conn.Call(ctx, acp.MethodRequestPermission, acp.RequestPermissionRequest{
			SessionID: "acp-1", ToolCall: json.RawMessage(`{"toolCallId":"t1"}`), Options: options,
		}, &res)
		if err != nil {
			outcome <- acp.PermissionOutcome{Outcome: "error: " + err.Error()}
			return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "permission failed"}
		}
		outcome <- res.Outcome
		stop := acp.StopEndTurn
		if res.Outcome.Outcome == acp.OutcomeCancelled {
			stop = acp.StopCancelled
		}
		return acp.PromptResponse{StopReason: stop}, nil
	}
}

var allowReject = []acp.PermissionOption{
	{OptionID: "allow", Name: "Allow once", Kind: acp.OptionAllowOnce},
	{OptionID: "reject", Name: "Reject once", Kind: acp.OptionRejectOnce},
}

func TestPermissionFirstAnswerWins(t *testing.T) {
	f := newFixture(t, nil)
	outcome := make(chan acp.PermissionOutcome, 2)
	f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
	s, a := f.start()
	fa, fb := newFrontend("portal"), newFrontend("acp-ext")
	for _, fe := range []*testFrontend{fa, fb} {
		_, detach, err := f.hub.Attach(s.ID, fe)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fa.ID(), nil); err != nil {
		t.Fatal(err)
	}
	reqA := fa.next(t, kind(EventPermission))
	reqB := fb.next(t, kind(EventPermission))
	if reqA.RequestID == "" || reqA.RequestID != reqB.RequestID || !strings.Contains(string(reqA.Raw), `"allow_once"`) {
		t.Fatalf("permission events %+v %+v", reqA, reqB)
	}
	f.waitState(s.ID, routing.AgentStateAwaitingPermission)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	opts := []string{"allow", "reject"}
	fronts := []FrontendID{fa.ID(), fb.ID()}
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			errs[i] = f.hub.AnswerPermission(s.ID, reqA.RequestID, opts[i], fronts[i])
		})
	}
	close(start)
	wg.Wait()
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner == -1:
			winner = i
		case errors.Is(err, ErrPermissionResolved):
		default:
			t.Fatalf("answers %v", errs)
		}
	}
	if winner == -1 {
		t.Fatalf("no answer won: %v", errs)
	}
	got := recv(t, outcome, "outcome")
	if got.Outcome != acp.OutcomeSelected || got.OptionID != opts[winner] {
		t.Fatalf("agent got %+v, winner chose %s", got, opts[winner])
	}
	for _, fe := range []*testFrontend{fa, fb} {
		r := fe.next(t, kind(EventPermissionResolved))
		if r.RequestID != reqA.RequestID {
			t.Fatalf("resolved %+v", r)
		}
	}
	fa.next(t, kind(EventTurnEnd))
	responses := 0
	for _, line := range a.raw.lines() {
		if strings.Contains(line, `"outcome":{"outcome"`) {
			responses++
		}
	}
	if responses != 1 {
		t.Fatalf("the agent received %d permission responses", responses)
	}
	if err := f.hub.AnswerPermission(s.ID, reqA.RequestID, "allow", fa.ID()); !errors.Is(err, ErrPermissionResolved) {
		t.Fatalf("late answer: %v", err)
	}
}

func TestPermissionWaitsWithoutFrontend(t *testing.T) {
	f := newFixture(t, nil)
	outcome := make(chan acp.PermissionOutcome, 1)
	f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
	s, _ := f.start()
	if err := f.hub.Prompt(f.ctx, s.ID, "portal", nil); err != nil {
		t.Fatal(err)
	}
	f.waitState(s.ID, routing.AgentStateAwaitingPermission)
	if row := f.row(s.ID); row.State != routing.AgentStateAwaitingPermission {
		t.Fatalf("row state %q", row.State)
	}
	fe := newFrontend("portal")
	snap, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	if snap.State != routing.AgentStateAwaitingPermission || len(snap.Pending) != 1 || snap.Pending[0].Kind != PendingPermission ||
		snap.Live == nil || len(snap.Live.Updates) != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
	if err := f.hub.AnswerPermission(s.ID, snap.Pending[0].RequestID, "nope", fe.ID()); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("unknown option: %v", err)
	}
	if err := f.hub.AnswerPermission(s.ID, snap.Pending[0].RequestID, "allow", fe.ID()); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, outcome, "outcome"); got.OptionID != "allow" {
		t.Fatalf("outcome %+v", got)
	}
	f.waitState(s.ID, routing.AgentStatePrompting)
}

func TestAutoRejectAnswersRejectOnce(t *testing.T) {
	cases := []struct {
		name    string
		options []acp.PermissionOption
		want    acp.PermissionOutcome
	}{
		{"reject_once offered", allowReject, acp.PermissionOutcome{Outcome: acp.OutcomeSelected, OptionID: "reject"}},
		{
			"no reject_once",
			[]acp.PermissionOption{{OptionID: "allow", Kind: acp.OptionAllowOnce}, {OptionID: "never", Kind: acp.OptionRejectAlways}},
			acp.PermissionOutcome{Outcome: acp.OutcomeCancelled},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.Approval = routing.AgentApprovalAutoReject })
			outcome := make(chan acp.PermissionOutcome, 1)
			f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(tc.options, outcome)} }
			s, _ := f.start()
			fe := newFrontend("portal")
			_, detach, _ := f.hub.Attach(s.ID, fe)
			t.Cleanup(detach)
			if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
				t.Fatal(err)
			}
			if got := recv(t, outcome, "outcome"); got != tc.want {
				t.Fatalf("outcome %+v, want %+v", got, tc.want)
			}
			for {
				e := fe.next(t, func(Event) bool { return true })
				if e.Kind == EventPermission {
					t.Fatal("auto_reject forwarded the permission request")
				}
				if e.Kind == EventTurnEnd {
					break
				}
			}
		})
	}
}

func TestUnsupportedAgentRequestsAnswered(t *testing.T) {
	f := newFixture(t, nil)
	codes := make(chan string, 8)
	survived := make(chan struct{})
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
			for _, m := range []struct {
				method string
				params any
			}{
				{"fs/read_text_file", map[string]string{"sessionId": "acp-1", "path": "/etc/passwd"}},
				{"terminal/create", map[string]string{"sessionId": "acp-1", "command": "ls"}},
				{"elicitation/create", map[string]any{"sessionId": "acp-1", "mode": "url", "url": "https://x.example.test"}},
				{"x/unknown", nil},
			} {
				err := a.conn.Call(ctx, m.method, m.params, nil)
				var re *acp.RPCError
				if errors.As(err, &re) {
					codes <- fmt.Sprintf("%s %d", m.method, re.Code)
				} else {
					codes <- fmt.Sprintf("%s %v", m.method, err)
				}
			}
			for _, line := range []string{
				"not json at all",
				`{"jsonrpc":"2.0","id":4242,"result":{}}`,
				`{"jsonrpc":"2.0","method":"x/unknown_notification","params":{}}`,
				`{"jsonrpc":"2.0"}`,
			} {
				_, _ = io.WriteString(a.raw.Conn, line+"\n")
			}
			a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"still here"}}`)
			<-survived
			big := make([]byte, 16<<20+16)
			for i := range big {
				big[i] = 'x'
			}
			big[len(big)-1] = '\n'
			_, _ = a.raw.Conn.Write(big)
			<-ctx.Done()
			return nil, nil
		}}
	}
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"fs/read_text_file -32601", "terminal/create -32601", "elicitation/create -32601", "x/unknown -32601"} {
		if got := recv(t, codes, "answer"); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	e := fe.next(t, kind(EventAgentUpdate))
	if chunkText(t, e) != "still here" {
		t.Fatalf("update %s", e.Raw)
	}
	snap, err := f.hub.Snapshot(s.ID)
	if err != nil || snap.State != routing.AgentStatePrompting {
		t.Fatalf("after garbage: %+v %v", snap, err)
	}
	close(survived)
	end := fe.next(t, endedEvent)
	if end.State != routing.AgentStateEnded || end.EndReason != routing.AgentEndAgentError {
		t.Fatalf("end %+v", end)
	}
	if row := f.row(s.ID); row.EndReason != routing.AgentEndAgentError {
		t.Fatalf("row %+v", row)
	}
}

func TestFormElicitationForwarded(t *testing.T) {
	f := newFixture(t, nil)
	answer := make(chan string, 1)
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
			var res json.RawMessage
			err := a.conn.Call(ctx, "elicitation/create", map[string]any{
				"sessionId": "acp-1", "mode": "form", "message": "Name?",
				"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]string{"type": "string"}}},
			}, &res)
			if err != nil {
				answer <- err.Error()
			} else {
				answer <- string(res)
			}
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}}
	}
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	e := fe.next(t, kind(EventElicitation))
	if e.RequestID == "" || !strings.Contains(string(e.Raw), `"Name?"`) {
		t.Fatalf("elicitation %+v", e)
	}
	res := json.RawMessage(`{"action":"accept","content":{"name":"Ada"}}`)
	if err := f.hub.AnswerElicitation(s.ID, e.RequestID, res, fe.ID()); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, answer, "answer"); got != string(res) {
		t.Fatalf("agent got %s", got)
	}
	if err := f.hub.AnswerElicitation(s.ID, e.RequestID, res, fe.ID()); !errors.Is(err, ErrPermissionResolved) {
		t.Fatalf("second answer: %v", err)
	}
}

func TestRelayEOFMidTurnEndsSession(t *testing.T) {
	f := newFixture(t, nil)
	outcome := make(chan acp.PermissionOutcome, 1)
	f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
	s, a := f.start()
	fa, fb := newFrontend("portal"), newFrontend("acp-ext")
	for _, fe := range []*testFrontend{fa, fb} {
		_, detach, err := f.hub.Attach(s.ID, fe)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fa.ID(), nil); err != nil {
		t.Fatal(err)
	}
	req := fa.next(t, kind(EventPermission))
	a.kill()
	for _, fe := range []*testFrontend{fa, fb} {
		e := fe.next(t, endedEvent)
		if e.State != routing.AgentStateEnded || e.EndReason != routing.AgentEndInstanceCrashed {
			t.Fatalf("frontend %s: %+v", fe.id, e)
		}
	}
	if err := f.hub.AnswerPermission(s.ID, req.RequestID, "allow", fa.ID()); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("answer after end: %v", err)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fa.ID(), nil); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("prompt after end: %v", err)
	}
	if _, _, err := f.hub.Attach(s.ID, newFrontend("late")); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("attach after end: %v", err)
	}
	row := f.row(s.ID)
	if row.State != routing.AgentStateEnded || row.EndReason != routing.AgentEndInstanceCrashed || row.EndedAt == nil {
		t.Fatalf("row %+v", row)
	}
	if !f.tokens.isRevoked(s.ID) || !slices.Contains(f.relay.stopped(), "wc_1/key-"+s.ID) {
		t.Fatal("instance not stopped or token not revoked")
	}
	// The live turn was committed.
	if c := recv(t, f.chat.commits, "commit"); len(c.Updates) != 1 {
		t.Fatalf("commit %+v", c)
	}
}

func TestParentLockedEndsSession(t *testing.T) {
	f := newFixture(t, nil)
	f.run()
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	f.clock.WaitWaiter(t, time.Minute)
	f.tokens.usable.Store(false)
	f.clock.Advance(time.Minute)
	e := fe.next(t, endedEvent)
	if e.EndReason != routing.AgentEndParentLocked {
		t.Fatalf("end %+v", e)
	}
	if !f.tokens.isRevoked(s.ID) || !slices.Contains(f.relay.stopped(), "wc_1/key-"+s.ID) {
		t.Fatal("instance not stopped or token not revoked")
	}
	if row := f.row(s.ID); row.EndReason != routing.AgentEndParentLocked {
		t.Fatalf("row %+v", row)
	}

	t.Run("checked at every prompt", func(t *testing.T) {
		f := newFixture(t, nil)
		s, a := f.start()
		f.tokens.usable.Store(false)
		if err := f.hub.Prompt(f.ctx, s.ID, "portal", nil); !errors.Is(err, ErrSessionEnded) {
			t.Fatalf("prompt: %v", err)
		}
		if row := f.row(s.ID); row.EndReason != routing.AgentEndParentLocked {
			t.Fatalf("row %+v", row)
		}
		if a.count(acp.MethodSessionPrompt) != 0 {
			t.Fatal("the prompt reached the agent")
		}
	})
}

func TestIdleAndMaxDurationTimers(t *testing.T) {
	edit := func(tpl *routing.AgentTemplate) { tpl.IdleTimeoutSeconds, tpl.MaxSessionSeconds = 600, 3600 }
	t.Run("idle without frontend", func(t *testing.T) {
		f := newFixture(t, edit)
		f.run()
		s, _ := f.start()
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(599 * time.Second)
		f.clock.WaitWaiter(t, time.Minute)
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("ended early: %+v %v", snap, err)
		}
		f.clock.Advance(time.Minute)
		f.waitState(s.ID, routing.AgentStateEnded)
		if row := f.row(s.ID); row.EndReason != routing.AgentEndIdle {
			t.Fatalf("row %+v", row)
		}
	})
	t.Run("a running turn is not idle", func(t *testing.T) {
		// A task, or a portal tab that was closed, runs one long tool without any session
		// update: no frontend, no activity, but the turn runs. It is not ended idle; the
		// idle clock starts again at the turn's end.
		f := newFixture(t, edit)
		entered, release := make(chan struct{}, 1), make(chan struct{})
		f.relay.script = func(int) agentScript { return agentScript{prompt: blockingPrompt(entered, release)} }
		f.run()
		s, _ := f.start()
		if err := f.hub.Prompt(f.ctx, s.ID, "task", nil); err != nil {
			t.Fatal(err)
		}
		f.waitState(s.ID, routing.AgentStatePrompting)
		recv(t, entered, "prompt")
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(700 * time.Second)
		f.clock.WaitWaiter(t, time.Minute)
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStatePrompting {
			t.Fatalf("a running turn was ended idle: %+v %v", snap, err)
		}
		close(release)
		f.waitState(s.ID, routing.AgentStateReady)
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(599 * time.Second)
		f.clock.WaitWaiter(t, time.Minute)
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("idle counted from before the turn's end: %+v %v", snap, err)
		}
		f.clock.Advance(time.Minute)
		f.waitState(s.ID, routing.AgentStateEnded)
		if row := f.row(s.ID); row.EndReason != routing.AgentEndIdle {
			t.Fatalf("row %+v", row)
		}
	})
	t.Run("an attached frontend keeps it, max duration ends it", func(t *testing.T) {
		f := newFixture(t, edit)
		f.run()
		s, _ := f.start()
		fe := newFrontend("portal")
		_, detach, _ := f.hub.Attach(s.ID, fe)
		t.Cleanup(detach)
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(700 * time.Second)
		f.clock.WaitWaiter(t, time.Minute)
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("idle with a frontend attached: %+v %v", snap, err)
		}
		f.clock.Advance(2900 * time.Second)
		e := fe.next(t, endedEvent)
		if e.EndReason != routing.AgentEndMaxDuration {
			t.Fatalf("end %+v", e)
		}
	})
}

func TestStopStopsInstanceAndRevokes(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Stop(f.ctx, s.ID, "bogus"); !errors.Is(err, ErrInvalidEndReason) {
		t.Fatalf("bogus reason: %v", err)
	}
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	if !f.tokens.isRevoked(s.ID) || !slices.Contains(f.relay.stopped(), "wc_1/key-"+s.ID) {
		t.Fatal("instance not stopped or token not revoked")
	}
	row := f.row(s.ID)
	if row.State != routing.AgentStateEnded || row.EndReason != routing.AgentEndUserStopped || row.EndedAt == nil {
		t.Fatalf("row %+v", row)
	}
	if e := fe.next(t, endedEvent); e.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("end %+v", e)
	}
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("second stop: %v", err)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("prompt: %v", err)
	}
	if err := f.hub.Prompt(f.ctx, "ags_unknown", fe.ID(), nil); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}

// TestStopRevokesAreasAfterInstanceStop pins the end-of-session hook of the area working
// copies: it runs once per ended session, after the instance stop returned (the instance's
// final push happens inside that stop), with the session's id.
func TestStopRevokesAreasAfterInstanceStop(t *testing.T) {
	f := newFixture(t, nil)
	var mu sync.Mutex
	var calls []string
	f.hub.d.RevokeAreas = func(_ context.Context, sessionID string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, sessionID+" after "+strings.Join(f.relay.stopped(), ","))
		return nil
	}
	s, _ := f.start()
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{s.ID + " after wc_1/key-" + s.ID}; !slices.Equal(calls, want) {
		t.Fatalf("RevokeAreas calls %v, want %v", calls, want)
	}
}

func TestCancelAnswersPendingCancelled(t *testing.T) {
	f := newFixture(t, nil)
	outcome := make(chan acp.PermissionOutcome, 1)
	f.relay.script = func(int) agentScript { return agentScript{prompt: permissionPrompt(allowReject, outcome)} }
	s, a := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	req := fe.next(t, kind(EventPermission))
	if err := f.hub.Cancel(s.ID); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, outcome, "outcome"); got.Outcome != acp.OutcomeCancelled {
		t.Fatalf("outcome %+v", got)
	}
	if r := fe.next(t, kind(EventPermissionResolved)); r.RequestID != req.RequestID {
		t.Fatalf("resolved %+v", r)
	}
	var cancel acp.CancelNotification
	if err := json.Unmarshal(a.waitFor(t, acp.MethodSessionCancel), &cancel); err != nil || cancel.SessionID != "acp-1" {
		t.Fatalf("cancel %s %v", a.call(t, acp.MethodSessionCancel), err)
	}
	if e := fe.next(t, kind(EventTurnEnd)); !strings.Contains(string(e.Raw), acp.StopCancelled) {
		t.Fatalf("turn_end %s", e.Raw)
	}
}

func TestSetConfigOptionForwarded(t *testing.T) {
	f := newFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{configOptions: modelOptions} }
	s, a := f.start()
	if err := f.hub.SetConfigOption(f.ctx, s.ID, "model", "gw-model"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(a.call(t, acp.MethodSessionSetConfig)), `"value":"gw-model"`) {
		t.Fatalf("set %s", a.call(t, acp.MethodSessionSetConfig))
	}
}

// countingFrontend counts the events delivered to a testFrontend.
type countingFrontend struct {
	*testFrontend
	delivered atomic.Int64
}

func (c *countingFrontend) Deliver(e Event) {
	c.testFrontend.Deliver(e)
	c.delivered.Add(1)
}

func TestSlowFrontendDropped(t *testing.T) {
	slow, fast := newFrontend("slow"), &countingFrontend{testFrontend: newFrontend("fast")}
	slow.block = make(chan struct{})
	t.Cleanup(func() { close(slow.block) })
	// The agent sends 600 chunks in batches well below fanoutBuffer and waits after each
	// batch until the fast frontend has had it delivered. Sent in one burst, the chunks
	// can outpace the fast frontend's delivery goroutine on a loaded machine, and it is
	// dropped as well; paced, only the blocked frontend falls behind.
	const batch, batches = 100, 6
	prompt := func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		for b := range batches {
			for i := range batch {
				a.update(ctx, fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"c%d"}}`, b*batch+i))
			}
			for fast.delivered.Load() < int64((b+1)*batch) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
	f := newFixture(t, nil)
	f.relay.script = func(int) agentScript { return agentScript{prompt: prompt} }
	s, _ := f.start()
	for _, fe := range []Frontend{slow, fast} {
		_, detach, err := f.hub.Attach(s.ID, fe)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
	}
	if err := f.hub.Prompt(f.ctx, s.ID, fast.ID(), nil); err != nil {
		t.Fatal(err)
	}
	fast.next(t, kind(EventTurnEnd))
	recv(t, slow.dropped, "slow frontend dropped")
}

func TestRecoverReloadsSession(t *testing.T) {
	seed := func(f *fixture, acpID string) routing.AgentSession {
		f.t.Helper()
		now := f.clock.Now()
		started := now.Add(-time.Hour)
		row := routing.AgentSession{
			ID: "ags_" + strings.Repeat("9", 32), ChatID: "chat_9", UserID: "usr_1", TemplateID: f.tpl.ID, ParentTokenID: "tok_1",
			Origin: routing.AgentOriginPortal, ACPSessionID: acpID, InstanceKey: "key-old", State: routing.AgentStatePrompting,
			CreatedAt: started, StartedAt: &started, LastActivityAt: now,
		}
		if _, err := f.store.CreateAgentSession(context.Background(), row); err != nil {
			f.t.Fatal(err)
		}
		f.tokens.minted[row.ID] = "opagt_old"
		return row
	}

	t.Run("load with the stored id and the same token", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{replay: 3} }
		row := seed(f, "acp-old")
		f.run()
		a := recv(t, f.relay.dialed, "dial")
		f.waitState(row.ID, routing.AgentStateReady)
		var auth struct {
			Meta struct {
				Gateway struct {
					Headers      map[string]string `json:"headers"`
					ProviderName string            `json:"providerName"`
				} `json:"gateway"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(a.call(t, acp.MethodAuthenticate), &auth)
		if auth.Meta.Gateway.Headers["Authorization"] != "Bearer opagt_old" || auth.Meta.Gateway.ProviderName != "op-ai-gateway" {
			t.Fatalf("authenticate %+v", auth)
		}
		var load acp.LoadSessionRequest
		if err := json.Unmarshal(a.call(t, acp.MethodSessionLoad), &load); err != nil || load.SessionID != "acp-old" || load.CWD != "/workspace/repo" {
			t.Fatalf("load %+v %v", load, err)
		}
		if got := f.row(row.ID); got.State != routing.AgentStateReady || got.ACPSessionID != "acp-old" {
			t.Fatalf("row %+v", got)
		}
		f.relay.mu.Lock()
		key := f.relay.keys[0]
		f.relay.mu.Unlock()
		if key != "wc_1/key-old" {
			t.Fatalf("dialed %s", key)
		}
		if ops := f.chat.ops(); len(ops) != 0 {
			t.Fatalf("the replay reached the chat: %+v", ops)
		}
		// The session works after recovery.
		fe := newFrontend("portal")
		_, detach, _ := f.hub.Attach(row.ID, fe)
		t.Cleanup(detach)
		if err := f.hub.Prompt(f.ctx, row.ID, fe.ID(), nil); err != nil {
			t.Fatal(err)
		}
		fe.next(t, kind(EventTurnEnd))
	})
	t.Run("resume when only resume is advertised", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{noLoad: true, resume: true} }
		row := seed(f, "acp-old")
		f.run()
		a := recv(t, f.relay.dialed, "dial")
		f.waitState(row.ID, routing.AgentStateReady)
		if a.count(acp.MethodSessionResume) != 1 || a.count(acp.MethodSessionLoad) != 0 {
			t.Fatal("resume not used")
		}
	})
	t.Run("refused load ends the session", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{refuseLoad: true} }
		row := seed(f, "acp-old")
		f.run()
		f.waitState(row.ID, routing.AgentStateEnded)
		got := f.row(row.ID)
		if got.EndReason != routing.AgentEndGatewayRestartUnrecoverable || got.EndedAt == nil {
			t.Fatalf("row %+v", got)
		}
		if !f.tokens.isRevoked(row.ID) || !slices.Contains(f.relay.stopped(), "wc_1/key-old") {
			t.Fatal("instance not stopped or token not revoked")
		}
	})
	t.Run("agent without load or resume", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{noLoad: true} }
		row := seed(f, "acp-old")
		f.run()
		f.waitState(row.ID, routing.AgentStateEnded)
		if got := f.row(row.ID); got.EndReason != routing.AgentEndGatewayRestartUnrecoverable {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("dial fails twice then succeeds", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.failDials = 2
		row := seed(f, "acp-old")
		f.run()
		recv(t, f.relay.dialTries, "dial 1")
		f.clock.WaitWaiter(t, 2*time.Second)
		f.clock.Advance(2 * time.Second)
		recv(t, f.relay.dialTries, "dial 2")
		f.clock.WaitWaiter(t, 4*time.Second)
		f.clock.Advance(4 * time.Second)
		f.waitState(row.ID, routing.AgentStateReady)
		if got := f.row(row.ID); got.State != routing.AgentStateReady {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("gives up after the idle window", func(t *testing.T) {
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.IdleTimeoutSeconds = 10 })
		f.relay.failDials = 100
		row := seed(f, "acp-old")
		f.run()
		// Tries at 0, 2 and 6 s fail; the next wait is cut to the 4 s left, so the last
		// try runs at the deadline (10 s) before the session is given up.
		for _, step := range []time.Duration{2 * time.Second, 4 * time.Second, 4 * time.Second} {
			recv(t, f.relay.dialTries, "dial try")
			f.clock.WaitWaiter(t, step)
			f.clock.Advance(step)
		}
		recv(t, f.relay.dialTries, "dial try at the deadline")
		f.waitState(row.ID, routing.AgentStateEnded)
		if got := f.row(row.ID); got.EndReason != routing.AgentEndGatewayRestartUnrecoverable {
			t.Fatalf("row %+v", got)
		}
		if got := f.clock.Now().Sub(newFakeClock().Now()); got != 10*time.Second {
			t.Fatalf("gave up after %v, want 10s", got)
		}
	})
	t.Run("undecodable load result ends the session", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{badLoadResult: true} }
		row := seed(f, "acp-old")
		f.run()
		f.waitState(row.ID, routing.AgentStateEnded)
		if got := f.row(row.ID); got.EndReason != routing.AgentEndGatewayRestartUnrecoverable {
			t.Fatalf("row %+v", got)
		}
	})
	t.Run("a session that never got an agent id", func(t *testing.T) {
		f := newFixture(t, nil)
		row := seed(f, "")
		f.run()
		f.waitState(row.ID, routing.AgentStateEnded)
		if got := f.row(row.ID); got.EndReason != routing.AgentEndGatewayRestartUnrecoverable {
			t.Fatalf("row %+v", got)
		}
	})
}

func TestMaxSessionsPerTemplate(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.MaxSessions = 2 })
	a, _ := f.start()
	f.start()
	if _, err := f.hub.Start(f.ctx, f.startReq()); !errors.Is(err, ErrMaxSessions) {
		t.Fatalf("third start: %v", err)
	}
	if err := f.hub.Stop(f.ctx, a.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.start()
}

func TestCheckpointEveryThreeSeconds(t *testing.T) {
	f := newFixture(t, nil)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, req acp.PromptRequest) (any, *acp.RPCError) {
			a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"a"}}`)
			return blockingPrompt(entered, release)(ctx, a, req)
		}}
	}
	s, _ := f.start()
	fe := newFrontend("portal")
	_, detach, _ := f.hub.Attach(s.ID, fe)
	t.Cleanup(detach)
	if err := f.hub.Prompt(f.ctx, s.ID, fe.ID(), nil); err != nil {
		t.Fatal(err)
	}
	recv(t, entered, "prompt")
	fe.next(t, kind(EventAgentUpdate))
	f.clock.WaitWaiter(t, 3*time.Second)
	f.clock.Advance(3 * time.Second)
	if cp := recv(t, f.chat.checkpoints, "checkpoint"); len(cp.Updates) != 1 || cp.Role != "assistant" {
		t.Fatalf("checkpoint %+v", cp)
	}
	close(release)
	recv(t, f.chat.commits, "commit")
}

func TestStartUndecodableResultFails(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.MaxSessions = 1 })
	f.relay.script = func(n int) agentScript { return agentScript{badNewResult: n == 1} }
	s, err := f.hub.Start(f.ctx, f.startReq())
	var se *StartError
	if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError || se.Detail != "session/new returned an invalid result" {
		t.Fatalf("err %v", err)
	}
	if row := f.row(s.ID); row.State != routing.AgentStateFailed || !f.tokens.isRevoked(s.ID) {
		t.Fatalf("row %+v", row)
	}
	// The slot is free again.
	f.start()
}

func TestParentCheckErrorsKeepSession(t *testing.T) {
	t.Run("Run cancelled during the sweep", func(t *testing.T) {
		f := newFixture(t, nil)
		cancel, done := f.runCancelable()
		s, _ := f.start()
		f.clock.WaitWaiter(t, time.Minute)
		gate := make(chan struct{})
		f.tokens.set(nil, gate)
		f.clock.Advance(time.Minute)
		recv(t, f.tokens.calls, "parent check")
		cancel()
		recv(t, done, "Run returned")
		close(gate)
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("session after shutdown: %+v %v", snap, err)
		}
	})
	t.Run("a lookup error skips the tick", func(t *testing.T) {
		f := newFixture(t, nil)
		f.run()
		s, a := f.start()
		f.tokens.set(errors.New("store down"), nil)
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(time.Minute)
		recv(t, f.tokens.calls, "parent check")
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("session after a failed check: %+v %v", snap, err)
		}
		if err := f.hub.Prompt(f.ctx, s.ID, "portal", nil); !errors.Is(err, ErrParentUnknown) {
			t.Fatalf("prompt: %v", err)
		}
		if a.count(acp.MethodSessionPrompt) != 0 {
			t.Fatal("the prompt reached the agent")
		}
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("session after a refused prompt: %+v %v", snap, err)
		}
		// A definite false ends it within one tick.
		f.tokens.set(nil, nil)
		f.tokens.usable.Store(false)
		f.clock.WaitWaiter(t, time.Minute)
		f.clock.Advance(time.Minute)
		f.waitState(s.ID, routing.AgentStateEnded)
		if row := f.row(s.ID); row.EndReason != routing.AgentEndParentLocked {
			t.Fatalf("row %+v", row)
		}
	})
	t.Run("a prompt whose caller is gone does nothing", func(t *testing.T) {
		f := newFixture(t, nil)
		s, a := f.start()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := f.hub.Prompt(ctx, s.ID, "portal", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("prompt: %v", err)
		}
		if snap, err := f.hub.Snapshot(s.ID); err != nil || snap.State != routing.AgentStateReady {
			t.Fatalf("session: %+v %v", snap, err)
		}
		if a.count(acp.MethodSessionPrompt) != 0 || len(f.chat.ops()) != 0 {
			t.Fatal("a cancelled prompt started a turn")
		}
	})
}

func TestSlowChatSinkKeepsSessionAlive(t *testing.T) {
	const n = 2000 // more than the acp queue (1024) and the old session inbox (256) together
	f := newFixture(t, nil)
	proceed, sent := make(chan struct{}), make(chan struct{})
	f.relay.script = func(int) agentScript {
		return agentScript{prompt: func(ctx context.Context, a *fakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
			a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first"}}`)
			<-proceed
			chunks(n)(ctx, a, acp.PromptRequest{})
			close(sent)
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}}
	}
	s, _ := f.start()
	f.chat.block("checkpoint", "")
	t.Cleanup(func() {
		select {
		case <-f.chat.gate:
		default:
			close(f.chat.gate)
		}
	})
	if err := f.hub.Prompt(f.ctx, s.ID, "portal", nil); err != nil {
		t.Fatal(err)
	}
	f.clock.WaitWaiter(t, 3*time.Second)
	f.clock.Advance(3 * time.Second)
	recv(t, f.chat.blocked, "checkpoint blocked")
	close(proceed)
	recv(t, sent, "all updates sent")
	close(f.chat.gate)
	commit := recv(t, f.chat.commits, "commit")
	if len(commit.Updates) != n+1 {
		t.Fatalf("committed %d updates, want %d", len(commit.Updates), n+1)
	}
	for i, u := range commit.Updates[1:] {
		if got := chunkText(t, Event{Raw: u}); got != fmt.Sprintf("c%d", i) {
			t.Fatalf("update %d is %q", i, got)
		}
	}
	f.waitState(s.ID, routing.AgentStateReady)
}

func TestHungSessionDoesNotStallSweep(t *testing.T) {
	f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.IdleTimeoutSeconds = 600 })
	f.run()
	hung, _ := f.start()
	req := f.startReq()
	req.ChatID = "chat_2"
	idle, err := f.hub.Start(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	f.chat.block("append", "chat_1")
	t.Cleanup(func() { close(f.chat.gate) })
	go func() { _ = f.hub.Prompt(f.ctx, hung.ID, "portal", nil) }()
	recv(t, f.chat.blocked, "append blocked")

	f.clock.WaitWaiter(t, time.Minute)
	f.clock.Advance(time.Minute) // this sweep waits on the hung session
	f.clock.WaitWaiters(t, sweepCallTimeout, 2)
	f.clock.Advance(sweepCallTimeout) // ... until its per-session timeout
	f.clock.WaitWaiter(t, time.Minute)
	f.clock.Advance(600 * time.Second)
	f.waitState(idle.ID, routing.AgentStateEnded)
	if row := f.row(idle.ID); row.EndReason != routing.AgentEndIdle {
		t.Fatalf("row %+v", row)
	}
}

// A turn_end names its turn (the number PromptTurn returned, growing per turn) and the
// frontend that prompted it, so a frontend can tell the end of its own turn from an earlier one.
func TestTurnEndNamesItsTurnAndPrompter(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	fe := newFrontend("watcher")
	_, detach, err := f.hub.Attach(s.ID, fe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	prompt := []acp.ContentBlock{{Type: "text", Text: "hi"}}
	var last int
	for i, from := range []FrontendID{"portal", "acp:x"} {
		turn, err := f.hub.PromptTurn(f.ctx, s.ID, from, prompt)
		if err != nil || turn <= last {
			t.Fatalf("PromptTurn %d = %d, %v (previous %d)", i, turn, err, last)
		}
		end := fe.next(t, kind(EventTurnEnd))
		if end.Turn != turn || end.From != from {
			t.Fatalf("turn_end %+v, want turn %d from %s", end, turn, from)
		}
		f.waitState(s.ID, routing.AgentStateReady)
		last = turn
	}
}

const groupedModelOptions = `[{"id":"model","name":"Model","type":"select","currentValue":"gpt-x","options":[{"group":"g","name":"G","options":[{"value":"gpt-x","name":"X"},{"value":"gw-model","name":"GW"}]}]}]`

// setModel starts a session with the template default and the model of the start
// request, and returns the value session/set_config_option got ("" when none).
func setModel(t *testing.T, f *fixture, req StartRequest) string {
	t.Helper()
	if _, err := f.hub.Start(f.ctx, req); err != nil {
		t.Fatalf("start: %v", err)
	}
	a := recv(t, f.relay.dialed, "dial")
	if a.count(acp.MethodSessionSetConfig) == 0 {
		return ""
	}
	var set struct {
		ConfigID string `json:"configId"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(a.call(t, acp.MethodSessionSetConfig), &set); err != nil {
		t.Fatal(err)
	}
	if set.ConfigID != "model" {
		t.Fatalf("config id %q", set.ConfigID)
	}
	return set.Value
}

func TestStartModelSelection(t *testing.T) {
	const skipLine = "agents: default_model not offered by the agent; skipped"
	run := func(t *testing.T, def, model, options string) (string, string) {
		t.Helper()
		f := newFixture(t, func(tpl *routing.AgentTemplate) { tpl.DefaultModel = def })
		var logs syncLog
		f.hub.log = slog.New(slog.NewTextHandler(&logs, nil))
		f.relay.script = func(int) agentScript { return agentScript{configOptions: options} }
		req := f.startReq()
		req.Model = model
		return setModel(t, f, req), logs.String()
	}
	t.Run("an explicit model is set", func(t *testing.T) {
		got, logs := run(t, "gw-model", "gpt-x", modelOptions)
		if got != "gpt-x" || strings.Contains(logs, skipLine) {
			t.Fatalf("set %q, logs %s", got, logs)
		}
	})
	t.Run("the default is set when the agent offers it", func(t *testing.T) {
		if got, _ := run(t, "gw-model", "", modelOptions); got != "gw-model" {
			t.Fatalf("set %q", got)
		}
	})
	t.Run("a default the agent does not offer is skipped and logged", func(t *testing.T) {
		got, logs := run(t, "hidden-model", "", modelOptions)
		if got != "" {
			t.Fatalf("set %q, want none", got)
		}
		for _, want := range []string{skipLine, "template_id=", "session_id=ags_", "default_model=hidden-model"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("log lacks %q: %s", want, logs)
			}
		}
	})
	t.Run("grouped options are read", func(t *testing.T) {
		if got, _ := run(t, "gw-model", "", groupedModelOptions); got != "gw-model" {
			t.Fatalf("grouped default: set %q", got)
		}
		if got, logs := run(t, "missing", "", groupedModelOptions); got != "" || !strings.Contains(logs, skipLine) {
			t.Fatalf("grouped missing default: set %q, logs %s", got, logs)
		}
	})
	t.Run("a refused explicit model fails the start", func(t *testing.T) {
		f := newFixture(t, nil)
		f.relay.script = func(int) agentScript { return agentScript{configOptions: modelOptions, refuseSetConfig: true} }
		req := f.startReq()
		req.Model = "gpt-x"
		_, err := f.hub.Start(f.ctx, req)
		var se *StartError
		if !errors.As(err, &se) || se.EndReason != routing.AgentEndAgentError {
			t.Fatalf("err = %v, want a *StartError ending agent_error", err)
		}
	})
	t.Run("an explicit model missing from the options is skipped and logged", func(t *testing.T) {
		got, logs := run(t, "", "not-listed", modelOptions)
		if got != "" {
			t.Fatalf("set %q, want none", got)
		}
		for _, want := range []string{"agents: start model not offered by the agent; skipped", "level=WARN", "template_id=", "session_id=ags_", "model=not-listed"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("log lacks %q: %s", want, logs)
			}
		}
	})
	t.Run("a skipped start model does not fall back to the default", func(t *testing.T) {
		got, _ := run(t, "gw-model", "not-listed", modelOptions)
		if got != "" {
			t.Fatalf("set %q, want none (the agent's own default)", got)
		}
	})
	t.Run("a grouped start model is read", func(t *testing.T) {
		if got, _ := run(t, "", "gw-model", groupedModelOptions); got != "gw-model" {
			t.Fatalf("set %q", got)
		}
		if got, _ := run(t, "", "missing", groupedModelOptions); got != "" {
			t.Fatalf("set %q, want none", got)
		}
	})
	t.Run("an explicit model without a model option is logged as ignored", func(t *testing.T) {
		got, logs := run(t, "", "gpt-x", `[{"id":"mode","name":"Mode","type":"select","options":[]}]`)
		if got != "" {
			t.Fatalf("set %q, want none", got)
		}
		for _, want := range []string{"agents: model choice ignored; the agent has no model option", "template_id=", "session_id=ags_", "model=gpt-x"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("log lacks %q: %s", want, logs)
			}
		}
	})
}

type syncLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// createSignalStore signals every CreateAgentSession before it runs.
type createSignalStore struct {
	routing.AgentStore
	created chan struct{}
}

func (s *createSignalStore) CreateAgentSession(ctx context.Context, row routing.AgentSession) (routing.AgentSession, error) {
	s.created <- struct{}{}
	return s.AgentStore.CreateAgentSession(ctx, row)
}

func TestSwitchWhenIdleRefusesLiveSession(t *testing.T) {
	f := newFixture(t, nil)
	s, _ := f.start()
	calls := 0
	apply := func() error { calls++; return nil }
	applied, err := f.hub.SwitchWhenIdle("wc_1", apply)
	if err != nil || applied || calls != 0 {
		t.Fatalf("with a live session: applied %v, err %v, calls %d", applied, err, calls)
	}
	// Another container is idle.
	if applied, err := f.hub.SwitchWhenIdle("wc_other", apply); err != nil || !applied || calls != 1 {
		t.Fatalf("idle container: applied %v, err %v, calls %d", applied, err, calls)
	}
	if err := f.hub.Stop(f.ctx, s.ID, routing.AgentEndUserStopped); err != nil {
		t.Fatal(err)
	}
	f.waitState(s.ID, routing.AgentStateEnded)
	deadline := time.After(testWait)
	for {
		applied, err := f.hub.SwitchWhenIdle("wc_1", apply)
		if err != nil {
			t.Fatal(err)
		}
		if applied {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the ended session still holds the switch back")
		case <-time.After(time.Millisecond):
		}
	}
	// A failing apply is its error, not applied.
	boom := errors.New("boom")
	if applied, err := f.hub.SwitchWhenIdle("wc_1", func() error { return boom }); applied || !errors.Is(err, boom) {
		t.Fatalf("failing apply: applied %v, err %v", applied, err)
	}
}

// TestSwitchWhenIdleHoldsSessionStart pins the idle lock shared with the
// session start: while a switch of the container is applied, a Launch for
// it waits before it creates its session, and lands after the switch.
func TestSwitchWhenIdleHoldsSessionStart(t *testing.T) {
	f := newFixture(t, nil)
	created := make(chan struct{}, 4)
	f.hub.d.Store = &createSignalStore{AgentStore: f.store, created: created}
	waiting := make(chan string, 1)
	f.hub.reserveWaitHook = func(containerID string) { waiting <- containerID }

	entered, release := make(chan struct{}), make(chan struct{})
	switched := make(chan error, 1)
	go func() {
		applied, err := f.hub.SwitchWhenIdle("wc_1", func() error {
			close(entered)
			<-release
			return nil
		})
		if err == nil && !applied {
			err = errors.New("not applied")
		}
		switched <- err
	}()
	recv(t, entered, "apply entered")

	type launched struct {
		row  routing.AgentSession
		wait func(context.Context) (routing.AgentSession, error)
		err  error
	}
	started := make(chan launched, 1)
	go func() {
		row, wait, err := f.hub.Launch(f.ctx, f.startReq())
		started <- launched{row, wait, err}
	}()
	if id := recv(t, waiting, "reserve waits"); id != "wc_1" {
		t.Fatalf("waits on %q", id)
	}
	select {
	case <-created:
		t.Fatal("the session was created while the switch was applied")
	default:
	}
	close(release)
	if err := recv(t, switched, "switch"); err != nil {
		t.Fatal(err)
	}
	recv(t, created, "session created")
	l := recv(t, started, "launch")
	if l.err != nil {
		t.Fatal(l.err)
	}
	s, err := l.wait(f.ctx)
	if err != nil || s.State != routing.AgentStateReady {
		t.Fatalf("session after the switch: %+v, %v", s, err)
	}
	recv(t, f.relay.dialed, "dial")
}
