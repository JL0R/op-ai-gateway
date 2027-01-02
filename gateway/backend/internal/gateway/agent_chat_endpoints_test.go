// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const agentTestWait = 5 * time.Second

// ---- a fake ACP agent behind a fake relay ----

type chatFakeAgent struct {
	conn     *acp.Conn
	prompts  chan acp.PromptRequest
	prompt   func(ctx context.Context, a *chatFakeAgent, req acp.PromptRequest) (any, *acp.RPCError)
	canceled chan struct{}
	// mcpHTTP makes the agent advertise mcpCapabilities.http; newReqs receives every
	// session/new request it gets.
	mcpHTTP bool
	newReqs chan acp.NewSessionRequest
	// modes receives the modeId of every session/set_mode; promptCaps are the prompt
	// capabilities it reports in initialize.
	modes      chan string
	promptCaps acp.PromptCapabilities
	// configs receives every session/set_config_option; only the option "model" exists.
	configs chan acp.SetConfigOptionRequest
	// modelOptions, when set, is the config-options document session/new returns.
	modelOptions string
}

func (a *chatFakeAgent) HandleNotification(_ context.Context, method string, _ json.RawMessage) {
	if method == acp.MethodSessionCancel {
		select {
		case a.canceled <- struct{}{}:
		default:
		}
	}
}

func (a *chatFakeAgent) HandleRequest(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	switch method {
	case acp.MethodInitialize:
		return acp.InitializeResponse{
			ProtocolVersion: acp.ProtocolVersion, AgentCapabilities: acp.AgentCapabilities{LoadSession: true, MCPCapabilities: acp.MCPCapabilities{HTTP: a.mcpHTTP}, PromptCapabilities: a.promptCaps},
			AuthMethods: []acp.AuthMethod{{ID: "gateway", Name: "Gateway"}},
		}, nil
	case acp.MethodAuthenticate:
		return struct{}{}, nil
	case acp.MethodSessionLoad:
		return struct{}{}, nil
	case acp.MethodSessionSetMode:
		var req acp.SetModeRequest
		_ = json.Unmarshal(params, &req)
		if a.modes != nil {
			a.modes <- req.ModeID
		}
		return struct{}{}, nil
	case acp.MethodSessionSetConfig:
		var req acp.SetConfigOptionRequest
		_ = json.Unmarshal(params, &req)
		if req.ConfigID != "model" {
			return nil, &acp.RPCError{Code: -32602, Message: "unknown option"}
		}
		if a.configs != nil {
			a.configs <- req
		}
		return map[string]any{"configOptions": []any{}}, nil
	case acp.MethodSessionNew:
		if a.newReqs != nil {
			var req acp.NewSessionRequest
			_ = json.Unmarshal(params, &req)
			a.newReqs <- req
		}
		res := acp.NewSessionResponse{SessionID: "acp-1"}
		if a.modelOptions != "" {
			res.ConfigOptions = json.RawMessage(a.modelOptions)
		}
		return res, nil
	case acp.MethodSessionPrompt:
		var req acp.PromptRequest
		_ = json.Unmarshal(params, &req)
		a.prompts <- req
		if a.prompt != nil {
			return a.prompt(ctx, a, req)
		}
		a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done: `+promptText(req)+`"}}`)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
	return nil, &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "method not found"}
}

func promptText(req acp.PromptRequest) string {
	var parts []string
	for _, b := range req.Prompt {
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, " ")
}

func (a *chatFakeAgent) update(ctx context.Context, upd string) {
	_ = a.conn.Notify(ctx, acp.MethodSessionUpdate, acp.SessionNotification{SessionID: "acp-1", Update: json.RawMessage(upd)})
}

// askPermission sends a permission request and returns the outcome.
func (a *chatFakeAgent) askPermission(ctx context.Context) acp.PermissionOutcome {
	var res acp.RequestPermissionResponse
	if err := a.conn.Call(ctx, acp.MethodRequestPermission, acp.RequestPermissionRequest{
		SessionID: "acp-1", ToolCall: json.RawMessage(`{"toolCallId":"t1"}`),
		Options: []acp.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: acp.OptionAllowOnce}, {OptionID: "reject", Name: "Reject", Kind: acp.OptionRejectOnce}},
	}, &res); err != nil {
		return acp.PermissionOutcome{Outcome: "error"}
	}
	return res.Outcome
}

type chatFakeRelay struct {
	mu       sync.Mutex
	envs     []map[string]string
	areas    []string // the X-OP-Instance-Areas value of every Dial
	agents   []*chatFakeAgent
	prompt   func(ctx context.Context, a *chatFakeAgent, req acp.PromptRequest) (any, *acp.RPCError)
	prompts  chan acp.PromptRequest
	canceled chan struct{}
	// dialHook runs at the start of every Dial; an error fails the dial.
	dialHook func() error
	mcpHTTP  bool
	newReqs  chan acp.NewSessionRequest
	modes    chan string
	configs  chan acp.SetConfigOptionRequest
	caps     acp.PromptCapabilities
	// modelOptions is handed to every agent as its session/new config options.
	modelOptions string
}

func newChatFakeRelay() *chatFakeRelay {
	return &chatFakeRelay{prompts: make(chan acp.PromptRequest, 16), canceled: make(chan struct{}, 1)}
}

func (r *chatFakeRelay) Dial(_ context.Context, _, _ string, spec acphub.InstanceSpec) (io.ReadWriteCloser, string, error) {
	env := spec.Env
	r.mu.Lock()
	hook := r.dialHook
	r.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return nil, "", err
		}
	}
	hubSide, agentSide := net.Pipe()
	r.mu.Lock()
	a := &chatFakeAgent{prompts: r.prompts, canceled: r.canceled, mcpHTTP: r.mcpHTTP, newReqs: r.newReqs, modes: r.modes, promptCaps: r.caps, configs: r.configs, modelOptions: r.modelOptions}
	r.mu.Unlock()
	r.mu.Lock()
	a.prompt = r.prompt
	r.envs = append(r.envs, env)
	r.areas = append(r.areas, spec.Areas)
	r.agents = append(r.agents, a)
	r.mu.Unlock()
	a.conn = acp.NewConn(agentSide, a, acp.Options{})
	return hubSide, "", nil
}

func (r *chatFakeRelay) LastStderr(context.Context, string, string) (acphub.Tail, error) {
	return acphub.Tail{}, acphub.ErrRelayUnsupported
}

func (r *chatFakeRelay) StopInstance(context.Context, string, string) (acphub.StopResult, error) {
	r.mu.Lock()
	agents := append([]*chatFakeAgent(nil), r.agents...)
	r.mu.Unlock()
	for _, a := range agents {
		_ = a.conn.Close()
	}
	return acphub.StopRemoved, nil
}

func (r *chatFakeRelay) setPrompt(f func(ctx context.Context, a *chatFakeAgent, req acp.PromptRequest) (any, *acp.RPCError)) {
	r.mu.Lock()
	r.prompt = f
	r.mu.Unlock()
}

func (r *chatFakeRelay) env(i int) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.envs[i]
}

// syncBuffer is a log sink safe for the hub's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ---- the environment ----

type agentChatEnv struct {
	agentEndpointEnv
	svc      *portal.Service
	template portal.AgentTemplateDTO
	relay    *chatFakeRelay
	logs     *syncBuffer
}

func newAgentChatEnv(t *testing.T) *agentChatEnv {
	t.Helper()
	return newAgentChatEnvWith(t, nil)
}

// newAgentChatEnvWith is newAgentChatEnv with extra service deps.
func newAgentChatEnvWith(t *testing.T, adjust func(*portal.ServiceDeps)) *agentChatEnv {
	t.Helper()
	cipher, err := capture.New(captureDetailKey)
	if err != nil {
		t.Fatal(err)
	}
	env := newAgentEndpointEnvWith(t, func(d *portal.ServiceDeps) {
		d.Chats = store.NewMemoryChatStore(0)
		d.Cipher = cipher
		if adjust != nil {
			adjust(d)
		}
	})
	x := &agentChatEnv{agentEndpointEnv: env, relay: newChatFakeRelay(), logs: &syncBuffer{}}
	x.svc = x.srv.Portal.(*portal.Service)
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents", agentBody(func(m map[string]any) {
		m["repo_url"] = "https://git.example.test/org/repo"
		m["repo_ref"] = "main"
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create template = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &x.template); err != nil {
		t.Fatal(err)
	}
	d := x.srv.newAgentHubDeps()
	d.Relay = x.relay
	d.Logger = slog.New(slog.NewTextHandler(x.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	x.srv.AgentHub = acphub.New(d)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), agentTestWait)
		defer cancel()
		rows, _ := x.srv.Routes.ActiveAgentSessions(ctx)
		for _, r := range rows {
			_ = x.srv.AgentHub.Stop(ctx, r.ID, routing.AgentEndUserStopped)
		}
	})
	return x
}

func (x *agentChatEnv) newChat(t *testing.T, cookie *http.Cookie) string {
	t.Helper()
	rec := doJSON(t, x.srv, cookie, http.MethodPost, "/api/portal/chats", `{"title":"","content":{"messages":[]}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create chat = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	return dto.ID
}

func (x *agentChatEnv) runBody(text string, settings map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"user_message": text, "settings": settings})
	return string(raw)
}

func (x *agentChatEnv) firstSettings() map[string]any {
	return map[string]any{"agent_template_id": x.template.ID, "run_as_token_id": "tok_agent_owner"}
}

type agentRunDTO struct {
	RunID  string `json:"run_id"`
	ChatID string `json:"chat_id"`
	Status string `json:"status"`
	Kind   string `json:"kind"`
}

func (x *agentChatEnv) startRun(t *testing.T, chatID, text string, settings map[string]any) agentRunDTO {
	t.Helper()
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody(text, settings))
	if rec.Code != http.StatusCreated {
		t.Fatalf("start run = %d %s", rec.Code, rec.Body.String())
	}
	var dto agentRunDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Status != "running" || dto.Kind != "agent" || dto.ChatID != chatID || dto.RunID == "" {
		t.Fatalf("run dto %+v", dto)
	}
	return dto
}

func (x *agentChatEnv) chatSettings(t *testing.T, chatID string) portal.ChatRunSettings {
	t.Helper()
	st, err := x.svc.AgentChatSettings(context.Background(), x.ownerToken(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (x *agentChatEnv) ownerToken() auth.Token {
	return auth.Token{UserID: "usr_owner", Scopes: []string{"gateway:use"}}
}

func (x *agentChatEnv) chatContent(t *testing.T, chatID string) string {
	t.Helper()
	dto, err := x.svc.GetChat(context.Background(), x.ownerToken(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	return string(dto.Content)
}

// waitFor polls cond until it holds.
func waitAgent(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(agentTestWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (x *agentChatEnv) session(t *testing.T, id string) routing.AgentSession {
	t.Helper()
	s, err := x.srv.Routes.AgentSessionByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// waitTurnDone waits until the chat's newest turn is committed.
func (x *agentChatEnv) waitTurnDone(t *testing.T, chatID, want string) {
	t.Helper()
	waitAgent(t, "committed turn with "+want, func() bool {
		c := x.chatContent(t, chatID)
		return strings.Contains(c, want) && strings.Contains(c, `"stop_reason"`) && !strings.Contains(c, `"status":"pending"`)
	})
}

func recvPrompt(t *testing.T, ch <-chan acp.PromptRequest) acp.PromptRequest {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(agentTestWait):
		t.Fatal("the agent got no prompt")
		return acp.PromptRequest{}
	}
}

// ---- tests ----

func TestAgentChatFirstRunStartsSession(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)

	// A missing parent, and a parent without agent access, are refused before anything starts.
	noParent := map[string]any{"agent_template_id": x.template.ID}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("hi", noParent)); rec.Code != http.StatusBadRequest ||
		errorCode(t, rec) != "portal.run_as_token_required" {
		t.Fatalf("no parent = %d %s", rec.Code, rec.Body.String())
	}
	now := time.Now().UTC()
	if err := x.dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_no_agents", UserID: "usr_owner", Name: "no agents", Status: store.TokenStatusActive,
		Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now, AgentAccess: "none",
	}, "no-agents-secret"); err != nil {
		t.Fatal(err)
	}
	noAccess := map[string]any{"agent_template_id": x.template.ID, "run_as_token_id": "tok_no_agents"}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("hi", noAccess)); rec.Code != http.StatusForbidden ||
		errorCode(t, rec) != "agents.access_none" {
		t.Fatalf("parent without agent access = %d %s", rec.Code, rec.Body.String())
	}
	if rows, _ := x.srv.Routes.AgentSessionsByUser(context.Background(), "usr_owner"); len(rows) != 0 {
		t.Fatalf("refused starts created sessions: %+v", rows)
	}

	x.startRun(t, chatID, "hello agent", x.firstSettings())
	if p := recvPrompt(t, x.relay.prompts); promptText(p) != "hello agent" {
		t.Fatalf("prompt %+v", p)
	}
	x.waitTurnDone(t, chatID, "done: hello agent")
	st := x.chatSettings(t, chatID)
	if st.AgentTemplateID != x.template.ID || !strings.HasPrefix(st.AgentSessionID, "ags_") || st.RunAsTokenID != "tok_agent_owner" ||
		st.Repo == nil || st.Repo.URL != "https://git.example.test/org/repo" || st.Repo.Ref != "main" {
		t.Fatalf("chat settings %+v", st)
	}
	sess := x.session(t, st.AgentSessionID)
	if sess.ParentTokenID != "tok_agent_owner" || sess.ChatID != chatID || sess.Origin != routing.AgentOriginPortal ||
		sess.RepoURL != "https://git.example.test/org/repo" {
		t.Fatalf("session %+v", sess)
	}
	env := x.relay.env(0)
	if !strings.HasPrefix(env[portal.EnvRunToken], portal.RunTokenPrefix) || env[portal.EnvSessionID] != sess.ID ||
		env[portal.EnvGitURL] != "http://localhost:8080/git/git.example.test/org/repo" || env[portal.EnvGitRef] != "main" ||
		env[portal.EnvGatewayURL] != "http://localhost:8080" || env[portal.EnvInitialAgentMode] != "agent" {
		t.Fatalf("instance env %v", env)
	}
	// Without area_sync on the workload server's agent the session runs as before: no
	// areas header, no workspace.
	x.relay.mu.Lock()
	areas := x.relay.areas[0]
	x.relay.mu.Unlock()
	if _, ok := env[portal.EnvWorkspaceDir]; ok || areas != "" {
		t.Fatalf("an instance without area_sync got a workspace (%q) or areas (%q)", env[portal.EnvWorkspaceDir], areas)
	}
	c := x.chatContent(t, chatID)
	for _, want := range []string{`"content":"hello agent"`, `"stop_reason":"end_turn"`, `"status":"complete"`} {
		if !strings.Contains(c, want) {
			t.Fatalf("chat lacks %s: %s", want, c)
		}
	}
}

func TestAgentChatSecondRunPrompts(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "one", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, "done: one")
	first := x.chatSettings(t, chatID).AgentSessionID

	// Later runs need no start settings: the chat names its session.
	x.startRun(t, chatID, "two", map[string]any{})
	if p := recvPrompt(t, x.relay.prompts); promptText(p) != "two" {
		t.Fatalf("second prompt %+v", p)
	}
	x.waitTurnDone(t, chatID, "done: two")
	if got := x.chatSettings(t, chatID).AgentSessionID; got != first {
		t.Fatalf("session changed: %s -> %s", first, got)
	}
	if rows, _ := x.srv.Routes.AgentSessionsByUser(context.Background(), "usr_owner"); len(rows) != 1 {
		t.Fatalf("%d sessions, want 1", len(rows))
	}
	c := x.chatContent(t, chatID)
	if strings.Count(c, `"stop_reason":"end_turn"`) != 2 || !strings.Contains(c, "done: one") || !strings.Contains(c, "done: two") {
		t.Fatalf("chat = %s", c)
	}
}

func TestAgentChatBusy409(t *testing.T) {
	x := newAgentChatEnv(t)
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "long", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	waitAgent(t, "prompting", func() bool {
		return x.session(t, x.chatSettings(t, chatID).AgentSessionID).State == routing.AgentStatePrompting
	})
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("again", map[string]any{}))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_session_busy" {
		t.Fatalf("busy = %d %s", rec.Code, rec.Body.String())
	}
	// A chat PUT while the turn runs is refused like for a text run.
	if rec := doJSON(t, x.srv, x.owner, http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x"}`); rec.Code != http.StatusConflict {
		t.Fatalf("PUT during an agent turn = %d", rec.Code)
	}
	close(release)
	x.waitTurnDone(t, chatID, `"end_turn"`)

	// An ended session refuses prompts.
	sessID := x.chatSettings(t, chatID).AgentSessionID
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", ""); rec.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("after", map[string]any{}))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_session_ended" {
		t.Fatalf("ended = %d %s", rec.Code, rec.Body.String())
	}
	if got := x.session(t, sessID); got.State != routing.AgentStateEnded || got.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("session after stop %+v", got)
	}
	// "Start a new session" in the same chat.
	// new_session without it is refused above; with it a fresh session starts.
	fresh, _ := json.Marshal(map[string]any{"user_message": "fresh", "settings": map[string]any{}, "new_session": true})
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", string(fresh)); rec.Code != http.StatusCreated {
		t.Fatalf("new session run = %d %s", rec.Code, rec.Body.String())
	}
	recvPrompt(t, x.relay.prompts)
	if got := x.chatSettings(t, chatID).AgentSessionID; got == sessID || got == "" {
		t.Fatalf("new session id %q", got)
	}
	if c := x.chatContent(t, chatID); !strings.Contains(c, `"agent_session_divider"`) {
		t.Fatalf("no divider: %s", c)
	}
}

func TestAgentApprovalWithOptionID(t *testing.T) {
	x := newAgentChatEnv(t)
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "edit", x.firstSettings())
	sessID := ""
	var reqID string
	waitAgent(t, "pending permission", func() bool {
		sessID = x.chatSettings(t, chatID).AgentSessionID
		snap, err := x.srv.AgentHub.Snapshot(sessID)
		if err != nil || len(snap.Pending) == 0 {
			return false
		}
		reqID = snap.Pending[0].RequestID
		return true
	})
	// The chat carries the pending_approval flag at the next checkpoint (3 s cadence): not
	// asserted here to keep the test fast.
	approve := func(option string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"decisions": []map[string]string{{"call_id": reqID, "option_id": option}}})
		return doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", string(body))
	}
	if rec := approve("bogus"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown option = %d %s", rec.Code, rec.Body.String())
	}
	if rec := approve("allow"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-outcome:
		if got.Outcome != acp.OutcomeSelected || got.OptionID != "allow" {
			t.Fatalf("outcome %+v", got)
		}
	case <-time.After(agentTestWait):
		t.Fatal("no outcome")
	}
	if rec := approve("reject"); rec.Code != http.StatusConflict || errorCode(t, rec) != "chat.no_pending_approval" {
		t.Fatalf("second answer = %d %s", rec.Code, rec.Body.String())
	}
}

// agentSSEFrame is one server-sent event.
type agentSSEFrame struct {
	name string
	data string
}

func TestAgentChatSSEEvents(t *testing.T) {
	x := newAgentChatEnv(t)
	gate := make(chan struct{})
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		<-gate
		a.update(ctx, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}`)
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	chatID := x.newChat(t, x.owner)
	run := x.startRun(t, chatID, "go", x.firstSettings())
	recvPrompt(t, x.relay.prompts)

	ts := httptest.NewServer(x.srv)
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/portal/chats/"+chatID+"/runs/"+run.RunID+"/events", nil)
	req.AddCookie(x.owner)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events = %d", resp.StatusCode)
	}
	frames := make(chan agentSSEFrame, 64)
	go func() {
		defer close(frames)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var f agentSSEFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				f.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			case line == "" && f.name != "":
				frames <- f
				f = agentSSEFrame{}
			}
		}
	}()
	next := func(name string) agentSSEFrame {
		t.Helper()
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatalf("stream closed before %s", name)
				}
				if f.name == name {
					return f
				}
			case <-time.After(agentTestWait):
				t.Fatalf("no %s event", name)
			}
		}
	}
	snap := next("snapshot")
	if !strings.Contains(snap.data, `"kind":"agent"`) || !strings.Contains(snap.data, `"state":"prompting"`) {
		t.Fatalf("snapshot %s", snap.data)
	}
	close(gate)
	if upd := next("agent_update"); !strings.Contains(upd.data, `"working"`) {
		t.Fatalf("update %s", upd.data)
	}
	// The state moves first, then the request follows.
	if st := next("agent_state"); !strings.Contains(st.data, `"awaiting_permission"`) {
		t.Fatalf("state %s", st.data)
	}
	perm := next("agent_permission")
	var p struct {
		RequestID string          `json:"request_id"`
		Params    json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal([]byte(perm.data), &p); err != nil || p.RequestID == "" || !strings.Contains(string(p.Params), `"allow_once"`) {
		t.Fatalf("permission %s", perm.data)
	}
	body, _ := json.Marshal(map[string]any{"decisions": []map[string]string{{"call_id": p.RequestID, "option_id": "allow"}}})
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if res := next("agent_permission_resolved"); !strings.Contains(res.data, p.RequestID) || !strings.Contains(res.data, `"allow"`) {
		t.Fatalf("resolved %s", res.data)
	}
	done := next("done")
	if !strings.Contains(done.data, `"stop_reason":"end_turn"`) || !strings.Contains(done.data, `"status":"completed"`) {
		t.Fatalf("done %s", done.data)
	}
	// The stream ends after done.
	select {
	case _, ok := <-frames:
		for ok {
			_, ok = <-frames
		}
	case <-time.After(agentTestWait):
		t.Fatal("stream not closed after done")
	}
	// A late subscriber gets the snapshot and the run's done at once.
	late := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodGet, "/api/portal/chats/"+chatID+"/runs/"+run.RunID+"/events", nil)
	lr.AddCookie(x.owner)
	x.srv.ServeHTTP(late, lr)
	if !strings.Contains(late.Body.String(), "event: snapshot") || !strings.Contains(late.Body.String(), "event: done") {
		t.Fatalf("late subscriber %s", late.Body.String())
	}
	// The active-runs list names no finished agent run.
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/chats/runs/active", ""); strings.Contains(rec.Body.String(), run.RunID) {
		t.Fatalf("finished run listed active: %s", rec.Body.String())
	}
}

func TestAgentTaskRunEndsAfterTurn(t *testing.T) {
	x := newAgentChatEnv(t)
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/codex/tasks", `{"prompt":"fix the tests","parent_token_id":"tok_agent_owner"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("task = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		SessionID string `json:"session_id"`
		ChatID    string `json:"chat_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || !strings.HasPrefix(dto.SessionID, "ags_") || dto.ChatID == "" {
		t.Fatalf("task dto %s", rec.Body.String())
	}
	if p := recvPrompt(t, x.relay.prompts); promptText(p) != "fix the tests" {
		t.Fatalf("prompt %+v", p)
	}
	waitAgent(t, "task ended", func() bool { return x.session(t, dto.SessionID).State == routing.AgentStateEnded })
	if s := x.session(t, dto.SessionID); s.EndReason != routing.AgentEndTaskDone || s.Origin != routing.AgentOriginTask || s.ChatID != dto.ChatID {
		t.Fatalf("task session %+v", s)
	}
	if c := x.chatContent(t, dto.ChatID); !strings.Contains(c, "done: fix the tests") || !strings.Contains(c, `"end_turn"`) {
		t.Fatalf("task chat %s", c)
	}
	rec = doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/agents/sessions/"+dto.SessionID, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"end_reason":"task_done"`) ||
		!strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) || !strings.Contains(rec.Body.String(), `"usage":{"requests":0,`) {
		t.Fatalf("session GET = %d %s", rec.Code, rec.Body.String())
	}
	// An unknown template slug and an empty prompt are refused.
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/nope/tasks", `{"prompt":"x","parent_token_id":"tok_agent_owner"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown slug = %d", rec.Code)
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/codex/tasks", `{"prompt":" ","parent_token_id":"tok_agent_owner"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty prompt = %d", rec.Code)
	}
}

func TestAgentTaskRunBearerIsItsOwnParent(t *testing.T) {
	x := newAgentChatEnv(t)
	r := httptest.NewRequest(http.MethodPost, "/api/portal/agents/codex/tasks", strings.NewReader(`{"prompt":"as bearer"}`))
	r.Header.Set("Authorization", "Bearer own-secret")
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("bearer task = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	recvPrompt(t, x.relay.prompts)
	if s := x.session(t, dto.SessionID); s.ParentTokenID != "tok_agent_owner" {
		t.Fatalf("parent %q", s.ParentTokenID)
	}
}

func TestSessionsListOwnOnly(t *testing.T) {
	x := newAgentChatEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	mk := func(id, user, chat string, at time.Duration) {
		if _, err := x.srv.Routes.CreateAgentSession(ctx, routing.AgentSession{
			ID: id, ChatID: chat, UserID: user, TemplateID: x.template.ID, ParentTokenID: "tok_agent_owner",
			Origin: routing.AgentOriginPortal, State: routing.AgentStateEnded, EndReason: routing.AgentEndIdle,
			CreatedAt: now.Add(at), LastActivityAt: now.Add(at),
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk("ags_"+strings.Repeat("a", 32), "usr_owner", "chat_own", 0)
	mk("ags_"+strings.Repeat("b", 32), "usr_stranger", "chat_foreign", time.Minute)

	list := func(cookie *http.Cookie, path string) []portal.AgentSessionDTO {
		t.Helper()
		rec := doJSON(t, x.srv, cookie, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		var out []portal.AgentSessionDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("GET %s: %v (%s)", path, err, rec.Body.String())
		}
		return out
	}
	own := list(x.owner, "/api/portal/agents/sessions")
	if len(own) != 1 || own[0].UserID != "usr_owner" || own[0].ChatID != "chat_own" || own[0].ParentTokenName != "owner" ||
		own[0].TemplateSlug != "codex" {
		t.Fatalf("own list %+v", own)
	}
	if got := list(x.stranger, "/api/portal/agents/sessions"); len(got) != 1 || got[0].UserID != "usr_stranger" {
		t.Fatalf("stranger list %+v", got)
	}
	// The template's manager sees every session of it, as metadata only.
	all := list(x.owner, "/api/portal/agents/sessions?all=1")
	if len(all) != 2 || all[0].UserID != "usr_stranger" {
		t.Fatalf("all %+v", all)
	}
	for _, s := range all {
		if s.ChatID != "" {
			t.Fatalf("admin list carries a chat id: %+v", s)
		}
	}
	if got := list(x.stranger, "/api/portal/agents/sessions?all=1"); len(got) != 0 {
		t.Fatalf("a non-manager's all list %+v", got)
	}
	// One session: the owner whole, the manager metadata, anyone else 404.
	foreign := "/api/portal/agents/sessions/ags_" + strings.Repeat("b", 32)
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, foreign, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "chat_foreign") {
		t.Fatalf("manager GET = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, x.srv, x.stranger, http.MethodGet, "/api/portal/agents/sessions/ags_"+strings.Repeat("a", 32), ""); rec.Code != http.StatusNotFound ||
		errorCode(t, rec) != "agents.session_not_found" {
		t.Fatalf("foreign GET = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAgentSessionRoutesWinOverTemplateID(t *testing.T) {
	x := newAgentChatEnv(t)
	rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/agents/sessions", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), x.template.ID) || !strings.HasPrefix(strings.TrimSpace(rec.Body.String()), "[") {
		t.Fatalf("GET sessions = %d %s (the template handler answered?)", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/agents/sessions/ags_missing", ""); rec.Code != http.StatusNotFound ||
		errorCode(t, rec) != "agents.session_not_found" {
		t.Fatalf("unknown session = %d %s", rec.Code, rec.Body.String())
	}
	// The module guard answers first, as for the template routes.
	setAgentsSwitch(t, x.settings, false)
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/agents/sessions", ""); rec.Code != http.StatusConflict {
		t.Fatalf("module off = %d", rec.Code)
	}
}

func TestChatDocNeverHoldsRunTokenOrVaultValue(t *testing.T) {
	x := newAgentChatEnv(t)
	const secret = "vault-value-4b1d-never-in-chat"
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/me/vault",
		`{"name":"api-key","kind":"secret","value":"`+secret+`","release_allowed":true,"release_env":"MY_API_KEY"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("vault entry = %d %s", rec.Code, rec.Body.String())
	}
	var entry portal.VaultEntryDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &entry)
	if rec := doJSON(t, x.srv, x.owner, http.MethodPut, "/api/portal/me/vault/"+entry.ID+"/agents",
		`{"agent_template_ids":["`+x.template.ID+`"]}`); rec.Code != http.StatusOK {
		t.Fatalf("grant = %d %s", rec.Code, rec.Body.String())
	}
	// The agent echoes nothing of its environment; the gateway must not write it either.
	chatID := x.newChat(t, x.owner)
	settings := x.firstSettings()
	settings["vault_entry_ids"] = []string{entry.ID}
	x.startRun(t, chatID, "use the key", settings)
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, "done: use the key")
	env := x.relay.env(0)
	token := env[portal.EnvRunToken]
	if !strings.HasPrefix(token, portal.RunTokenPrefix) || env["MY_API_KEY"] != secret {
		t.Fatalf("instance env lacks the token or the released value: %v", sortedEnvKeys(env))
	}
	content := x.chatContent(t, chatID)
	for what, v := range map[string]string{"run token": token, "vault value": secret} {
		if strings.Contains(content, v) {
			t.Fatalf("the chat document holds the %s", what)
		}
		if strings.Contains(x.logs.String(), v) {
			t.Fatalf("a hub log line holds the %s", what)
		}
	}
}

func sortedEnvKeys(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k := range env {
		out = append(out, k)
	}
	return out
}

func TestAgentChatCancelEndsTheTurn(t *testing.T) {
	x := newAgentChatEnv(t)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-a.canceled:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopCancelled}, nil
	})
	chatID := x.newChat(t, x.owner)
	run := x.startRun(t, chatID, "long", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	waitAgent(t, "prompting", func() bool {
		return x.session(t, x.chatSettings(t, chatID).AgentSessionID).State == routing.AgentStatePrompting
	})
	path := "/api/portal/chats/" + chatID + "/runs/" + run.RunID + "/cancel"
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, path, ""); rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
	}
	x.waitTurnDone(t, chatID, `"cancelled"`)
	// The session lives on; a finished run cannot be cancelled again.
	waitAgent(t, "ready after cancel", func() bool {
		return x.session(t, x.chatSettings(t, chatID).AgentSessionID).State == routing.AgentStateReady
	})
	waitAgent(t, "run finished", func() bool {
		rec := doJSON(t, x.srv, x.owner, http.MethodPost, path, "")
		return rec.Code == http.StatusNotFound
	})
}

// The config route sets an option of the caller's own session; a stranger's session is as
// unknown, an ended one is 409 and an option the agent refuses is 400.
func TestAgentSessionConfigRoute(t *testing.T) {
	x := newAgentChatEnv(t)
	x.relay.configs = make(chan acp.SetConfigOptionRequest, 4)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	sessID := x.chatSettings(t, chatID).AgentSessionID
	path := "/api/portal/agents/sessions/" + sessID + "/config"
	set := func(cookie *http.Cookie, body string) *httptest.ResponseRecorder {
		return doJSON(t, x.srv, cookie, http.MethodPost, path, body)
	}

	if rec := set(x.owner, `{"config_id":"model","value":"gw-model"}`); rec.Code != http.StatusOK {
		t.Fatalf("owner set = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-x.relay.configs:
		if got.ConfigID != "model" || string(got.Value) != `"gw-model"` {
			t.Fatalf("forwarded %+v", got)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the option was not forwarded")
	}
	if rec := set(x.owner, `{"config_id":"nope","value":"x"}`); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "agents.config_option_invalid" {
		t.Fatalf("unknown option = %d %s", rec.Code, rec.Body.String())
	}
	if rec := set(x.owner, `{"value":"x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no config_id = %d", rec.Code)
	}
	if rec := set(x.stranger, `{"config_id":"model","value":"gw-model"}`); rec.Code != http.StatusNotFound || errorCode(t, rec) != "agents.session_not_found" {
		t.Fatalf("stranger = %d %s", rec.Code, rec.Body.String())
	}

	// The module off: 409 before anything else.
	setAgentsSwitch(t, x.settings, false)
	if rec := set(x.owner, `{"config_id":"model","value":"gw-model"}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "agents.module_disabled" {
		t.Fatalf("module off = %d %s", rec.Code, rec.Body.String())
	}
	setAgentsSwitch(t, x.settings, true)

	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", ""); rec.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	if rec := set(x.owner, `{"config_id":"model","value":"gw-model"}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_session_ended" {
		t.Fatalf("ended = %d %s", rec.Code, rec.Body.String())
	}
}

// TestChatSyncStateForReaders: GET /api/portal/chats/{id}/sync returns one
// entry per file root of the chat's live agent instance -- the hidden state
// area only while it has a problem -- to the chat's readers only; a chat
// without a session has none. A reader who is not the session owner does not
// see the owner's personal roots.
func TestChatSyncStateForReaders(t *testing.T) {
	x := newAgentChatEnv(t)
	pushed := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var asked []string
	var mu sync.Mutex
	stateErr := "lease_lost"
	x.srv.agentSyncStates = func(_ context.Context, containerID, key string) ([]mcpgw.AreaSyncState, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, containerID+" "+key)
		return []mcpgw.AreaSyncState{
			{Root: "/me", Mode: "live", Path: "direct", RTTMillis: 3, LastPush: &pushed},
			{Root: "/me/groups/ops", Mode: "live", Path: "direct"},
			{Root: "/chat", Mode: "interval", Path: "relay", Paused: true, PendingLocal: 2, Conflicts: 1, Error: "sync.storage_unavailable"},
			{Root: "/state-should-not-show", Kind: "state", Mode: "interval", Path: "direct", PendingLocal: 4, Error: stateErr},
		}, nil
	}
	setStateErr := func(code string) {
		mu.Lock()
		stateErr = code
		mu.Unlock()
	}
	readSync := func(cookie *http.Cookie, chatID string) (int, []chatSyncState) {
		t.Helper()
		rec := doJSON(t, x.srv, cookie, http.MethodGet, "/api/portal/chats/"+chatID+"/sync", "")
		var body struct {
			Data []chatSyncState `json:"data"`
		}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Data == nil {
				t.Fatalf("data is null: %s", rec.Body.String())
			}
		}
		return rec.Code, body.Data
	}
	roots := func(data []chatSyncState) []string {
		var out []string
		for _, d := range data {
			out = append(out, d.Root+"|"+d.Kind)
		}
		return out
	}

	idle := x.newChat(t, x.owner)
	if code, data := readSync(x.owner, idle); code != http.StatusOK || len(data) != 0 {
		t.Fatalf("chat without a session = %d %+v", code, data)
	}

	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, "done: hi")
	sess := x.session(t, x.chatSettings(t, chatID).AgentSessionID)

	code, data := readSync(x.owner, chatID)
	if code != http.StatusOK || !slices.Equal(roots(data), []string{"/me|", "/me/groups/ops|", "/chat|", "|state"}) {
		t.Fatalf("sync = %d %v", code, roots(data))
	}
	if me := data[0]; me.Mode != "live" || me.Path != "direct" || me.RTTMillis != 3 ||
		me.LastPush == nil || !me.LastPush.Equal(pushed) || me.LastPull != nil || me.Paused {
		t.Fatalf("/me = %+v", me)
	}
	if ch := data[2]; ch.Path != "relay" || !ch.Paused || ch.PendingLocal != 2 || ch.Conflicts != 1 || ch.Error != "sync.storage_unavailable" {
		t.Fatalf("/chat = %+v", ch)
	}
	if st := data[3]; st.Error != "lease_lost" || st.PendingLocal != 4 {
		t.Fatalf("state area = %+v", st)
	}
	mu.Lock()
	got := append([]string(nil), asked...)
	mu.Unlock()
	if len(got) != 1 || got[0] != x.template.ContainerID+" "+sess.InstanceKey {
		t.Fatalf("asked the router for %v, want the session's instance %s/%s", got, x.template.ContainerID, sess.InstanceKey)
	}

	// A healthy state area stays hidden.
	setStateErr("")
	if _, data := readSync(x.owner, chatID); !slices.Equal(roots(data), []string{"/me|", "/me/groups/ops|", "/chat|"}) {
		t.Fatalf("healthy state area listed: %v", roots(data))
	}
	// Another reader of the chat (a shared project chat's member) sees neither
	// the owner's /me nor the areas under it.
	other, err := x.srv.chatSyncStates(context.Background(), "usr_reader", chatID, sess.ID)
	if err != nil || !slices.Equal(roots(other), []string{"/chat|"}) {
		t.Fatalf("another reader sees %v (%v)", roots(other), err)
	}

	if code, _ := readSync(x.stranger, chatID); code != http.StatusNotFound {
		t.Fatalf("a stranger reads the sync state: %d", code)
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/sync", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST sync = %d", rec.Code)
	}

	// A router failure is no error for the chat: the sync state is just unknown.
	x.srv.agentSyncStates = func(context.Context, string, string) ([]mcpgw.AreaSyncState, error) {
		return nil, acphub.ErrRouterUnreachable
	}
	if code, data := readSync(x.owner, chatID); code != http.StatusOK || len(data) != 0 {
		t.Fatalf("unreachable router = %d %+v", code, data)
	}
}

// ---- the start model ----

const chatModelOptions = `[{"id":"model","name":"Model","type":"select","currentValue":"gpt-x","options":[{"value":"gpt-x","name":"X"},{"value":"gw-chat","name":"GW"}]}]`

// seedAgentModels offers an openai model (gw-chat) and an anthropic-only model
// (claude-only) to every token of the environment.
func (x *agentChatEnv) seedAgentModels(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	rs := x.srv.Routes
	for i, m := range []struct {
		name, flavor string
	}{{"gw-chat", routing.APIFlavorOpenAI}, {"claude-only", routing.APIFlavorAnthropic}} {
		id := "agmodel" + string(rune('a'+i))
		if err := rs.CreateAIServer(ctx, routing.AIServer{ID: "srv_" + id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := rs.CreateApplication(ctx, routing.Application{ID: "app_" + id, ServerID: "srv_" + id, Type: routing.ProviderVLLM, Port: 8000, Scheme: "http", APIFlavors: []string{m.flavor}, MessagesMode: routing.EndpointModeTranslate, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := rs.CreateMapping(ctx, routing.ModelMapping{ID: "map_" + id, ApplicationID: "app_" + id, GatewayModelName: m.name, AppModelName: m.name, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
}

func (x *agentChatEnv) agentModelList(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/portal/models"+query, nil)
	req.AddCookie(x.owner)
	req.Header.Set(runAsHeaderName, "tok_agent_owner")
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, req)
	return rec
}

func TestPortalModelsAgentList(t *testing.T) {
	x := newAgentChatEnv(t)
	x.seedAgentModels(t)
	ids := func(rec *httptest.ResponseRecorder) []string {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Data []portal.ModelDTO `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range out.Data {
			got = append(got, m.ID)
		}
		return got
	}
	if got := ids(x.agentModelList(t, "")); !slices.Contains(got, "claude-only") || !slices.Contains(got, "gw-chat") {
		t.Fatalf("the full list = %v, want both models", got)
	}
	if got := ids(x.agentModelList(t, "?agent=1")); !slices.Contains(got, "gw-chat") || slices.Contains(got, "claude-only") {
		t.Fatalf("agent list = %v, want gw-chat and no anthropic-only model", got)
	}
	// Without the run-as header there is no token to narrow by.
	req := httptest.NewRequest(http.MethodGet, "/api/portal/models?agent=1", nil)
	req.AddCookie(x.owner)
	rec := httptest.NewRecorder()
	x.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "portal.models_agent_requires_run_as" {
		t.Fatalf("agent=1 without run-as = %d %s", rec.Code, rec.Body.String())
	}
	// With manage it is the existing conflict.
	if rec := x.agentModelList(t, "?agent=1&manage=1"); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "portal.models_run_as_conflict" {
		t.Fatalf("agent=1 with manage = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAgentChatStartModel(t *testing.T) {
	x := newAgentChatEnv(t)
	x.seedAgentModels(t)
	x.relay.configs = make(chan acp.SetConfigOptionRequest, 4)
	x.relay.modelOptions = chatModelOptions
	chatID := x.newChat(t, x.owner)
	gwLogs := &syncBuffer{}
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(gwLogs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	// A stale form names a model the token does not reach: refused before any container starts.
	stale := x.firstSettings()
	stale["model"] = "claude-only"
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("hi", stale))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "agents.model_not_allowed" {
		t.Fatalf("unreachable model = %d %s", rec.Code, rec.Body.String())
	}
	if rows, _ := x.srv.Routes.AgentSessionsByUser(context.Background(), "usr_owner"); len(rows) != 0 {
		t.Fatalf("a refused start created sessions: %+v", rows)
	}
	x.relay.mu.Lock()
	dialed := len(x.relay.envs)
	x.relay.mu.Unlock()
	if dialed != 0 {
		t.Fatalf("a refused start dialed %d instances", dialed)
	}

	ok := x.firstSettings()
	ok["model"] = "gw-chat"
	x.startRun(t, chatID, "hi", ok)
	recvPrompt(t, x.relay.prompts)
	select {
	case got := <-x.relay.configs:
		if got.ConfigID != "model" || string(got.Value) != `"gw-chat"` {
			t.Fatalf("set_config_option %+v", got)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the chosen model was not set on the session")
	}
	x.waitTurnDone(t, chatID, `"end_turn"`)
	// The model survives BindAgentChat.
	if got := x.chatSettings(t, chatID).Model; got != "gw-chat" {
		t.Fatalf("stored model %q, want gw-chat", got)
	}

	// A new session without settings reuses it while the token still reaches it.
	newSession := func() {
		t.Helper()
		sessID := x.chatSettings(t, chatID).AgentSessionID
		if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", ""); rec.Code != http.StatusOK {
			t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
		}
		raw, _ := json.Marshal(map[string]any{"user_message": "again", "new_session": true, "settings": map[string]any{}})
		if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", string(raw)); rec.Code != http.StatusCreated {
			t.Fatalf("new_session = %d %s", rec.Code, rec.Body.String())
		}
	}
	newSession()
	select {
	case got := <-x.relay.configs:
		if string(got.Value) != `"gw-chat"` {
			t.Fatalf("new session set %+v, want the stored model", got)
		}
	case <-time.After(agentTestWait):
		t.Fatal("the new session did not reuse the stored model")
	}
	if strings.Contains(gwLogs.String(), "stored model no longer reachable") {
		t.Fatalf("a reachable stored model was dropped: %s", gwLogs.String())
	}
	// The resumed session's first prompt carries the chat text before "again",
	// so the answer is recognized by its being the second finished turn.
	waitAgent(t, "the second finished turn", func() bool {
		c := x.chatContent(t, chatID)
		return strings.Count(c, `"end_turn"`) == 2 && !strings.Contains(c, `"status":"pending"`)
	})

	// The token loses the model: the stored one is dropped for the next start (no 400),
	// logged, and kept in the chat settings.
	if err := x.srv.Routes.DeleteMapping(context.Background(), "map_agmodela"); err != nil {
		t.Fatal(err)
	}
	newSession()
	recvPrompt(t, x.relay.prompts)
	select {
	case got := <-x.relay.configs:
		t.Fatalf("an unreachable stored model was set: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	logs := gwLogs.String()
	for _, want := range []string{"agents: stored model no longer reachable; using the agent default", "template_id=" + x.template.ID, "session_id=ags_", "model=gw-chat"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q: %s", want, logs)
		}
	}
	if got := x.chatSettings(t, chatID).Model; got != "gw-chat" {
		t.Fatalf("stored model %q, want the dropped choice kept", got)
	}
}

// resumePlanPortal answers PlanAgentResume with a fixed plan and records what
// it was asked; every other call goes to the real portal service.
type resumePlanPortal struct {
	portal.API
	plan portal.AgentResumePlan
	mu   sync.Mutex
	prev []routing.AgentSession
}

func (p *resumePlanPortal) PlanAgentResume(_ context.Context, _ auth.Token, _ string, prev routing.AgentSession, _ portal.AgentStartPlan) (portal.AgentResumePlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prev = append(p.prev, prev)
	return p.plan, nil
}

// endFirstSession runs a first turn in a new chat, stops its session and
// returns the chat and the ended session's id.
func (x *agentChatEnv) endFirstSession(t *testing.T, chatID string) string {
	t.Helper()
	x.startRun(t, chatID, "first", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	sessID := x.chatSettings(t, chatID).AgentSessionID
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", ""); rec.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
	}
	return sessID
}

// resumeRun starts the new_session run of an ended chat.
func (x *agentChatEnv) resumeRun(t *testing.T, chatID, text string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"user_message": text, "settings": map[string]any{}, "new_session": true})
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", string(raw)); rec.Code != http.StatusCreated {
		t.Fatalf("new session run = %d %s", rec.Code, rec.Body.String())
	}
}

// dividerResume is the agent_resume of the divider of session id in the chat
// ("" while the divider is missing or unmarked).
func (x *agentChatEnv) dividerResume(t *testing.T, chatID, id string) string {
	t.Helper()
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(x.chatContent(t, chatID)), &doc); err != nil {
		t.Fatal(err)
	}
	for _, m := range doc.Messages {
		if m["agent_session_divider"] == id {
			got, _ := m["agent_resume"].(string)
			return got
		}
	}
	return ""
}

func TestNewSessionRunResumesState(t *testing.T) {
	x := newAgentChatEnv(t)
	planner := &resumePlanPortal{API: x.srv.Portal}
	x.srv.Portal = planner
	chatID := x.newChat(t, x.owner)
	prevID := x.endFirstSession(t, chatID)
	planner.plan = portal.AgentResumePlan{
		Mode: routing.AgentResumeState, ResumedFrom: prevID, ACPSessionID: "acp-1",
		WorktreeKey: "wt-key", Transcript: "earlier chat text",
	}

	x.resumeRun(t, chatID, "again")
	p := recvPrompt(t, x.relay.prompts)
	if !strings.Contains(promptText(p), "again") {
		t.Fatalf("prompt %q lacks the run's text", promptText(p))
	}
	newID := x.chatSettings(t, chatID).AgentSessionID
	if newID == prevID {
		t.Fatal("no new session")
	}
	got := x.session(t, newID)
	if got.ResumeMode != routing.AgentResumeState || got.ResumedFrom != prevID || got.ACPSessionID != "acp-1" || got.WorktreeKey != "wt-key" {
		t.Fatalf("new session %+v", got)
	}
	if len(planner.prev) != 1 || planner.prev[0].ID != prevID {
		t.Fatalf("PlanAgentResume saw %+v, want the ended session %s", planner.prev, prevID)
	}
	waitAgent(t, "the divider's agent_resume", func() bool { return x.dividerResume(t, chatID, newID) == routing.AgentResumeState })
}

func TestNewSessionRunResumesFromTranscript(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	prevID := x.endFirstSession(t, chatID)

	x.resumeRun(t, chatID, "again")
	p := recvPrompt(t, x.relay.prompts)
	text := promptText(p)
	if !strings.Contains(text, "first") || !strings.Contains(text, "again") {
		t.Fatalf("prompt %q carries neither the chat text nor the new text", text)
	}
	newID := x.chatSettings(t, chatID).AgentSessionID
	got := x.session(t, newID)
	if got.ResumeMode != routing.AgentResumeTranscript || got.ResumedFrom != prevID {
		t.Fatalf("new session %+v", got)
	}
	waitAgent(t, "the divider's agent_resume", func() bool { return x.dividerResume(t, chatID, newID) == routing.AgentResumeTranscript })
}

func TestFirstRunHasNoResume(t *testing.T) {
	x := newAgentChatEnv(t)
	planner := &resumePlanPortal{API: x.srv.Portal}
	x.srv.Portal = planner
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "first", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	got := x.session(t, x.chatSettings(t, chatID).AgentSessionID)
	if got.ResumeMode != "" || got.ResumedFrom != "" {
		t.Fatalf("first session %+v resumed", got)
	}
	if len(planner.prev) != 0 {
		t.Fatalf("PlanAgentResume ran for a first run: %+v", planner.prev)
	}
	if strings.Contains(x.chatContent(t, chatID), `"agent_resume"`) {
		t.Fatal("first run marked a resume")
	}
}
