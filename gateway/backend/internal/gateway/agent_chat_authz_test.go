// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Tests of the agent chat authorization and stream fixes: a chat can only steer
// the caller's own session bound to it, the parent check tells a failed
// settings read from a module that is off, admins see and stop every session,
// and the chat's own stream watches a session without a portal run.

// flakySettings fails every settings read while fail is set.
type flakySettings struct {
	portal.SystemSettingsStore
	fail atomic.Bool
}

func (f *flakySettings) SystemSettings(ctx context.Context) (map[string]string, error) {
	if f.fail.Load() {
		return nil, errors.New("settings read failed")
	}
	return f.SystemSettingsStore.SystemSettings(ctx)
}

func newFlakyAgentChatEnv(t *testing.T) (*agentChatEnv, *flakySettings) {
	t.Helper()
	var flaky *flakySettings
	x := newAgentChatEnvWith(t, func(d *portal.ServiceDeps) {
		flaky = &flakySettings{SystemSettingsStore: d.SystemSettings}
		d.SystemSettings = flaky
	})
	return x, flaky
}

func userToken(userID string) auth.Token {
	return auth.Token{UserID: userID, Scopes: []string{"gateway:use"}}
}

func (x *agentChatEnv) sysadmin(t *testing.T) *http.Cookie {
	t.Helper()
	c := loginSession(t, x.srv, "sysadmin@example.test", "password-1")
	elevateSystemAdmin(t, x.srv, c, "password-1")
	return c
}

// pendingPermission waits until the chat's session has a pending permission and
// returns the session and request ids.
func (x *agentChatEnv) pendingPermission(t *testing.T, chatID string) (sessID, reqID string) {
	t.Helper()
	waitAgent(t, "pending permission", func() bool {
		sessID = x.chatSettings(t, chatID).AgentSessionID
		snap, err := x.srv.AgentHub.Snapshot(sessID)
		if err != nil || len(snap.Pending) == 0 {
			return false
		}
		reqID = snap.Pending[0].RequestID
		return true
	})
	return sessID, reqID
}

func approvalBody(reqID, option string) string {
	body, _ := json.Marshal(map[string]any{"decisions": []map[string]string{{"call_id": reqID, "option_id": option}}})
	return string(body)
}

// openSSE opens an event stream over a real server and returns its frames; the
// channel closes when the stream ends.
func openSSE(t *testing.T, ts *httptest.Server, cookie *http.Cookie, path string) (<-chan agentSSEFrame, *http.Response) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	frames := make(chan agentSSEFrame, 256)
	if resp.StatusCode != http.StatusOK {
		close(frames)
		return frames, resp
	}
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
	return frames, resp
}

// nextFrame returns the next frame named name, skipping others.
func nextFrame(t *testing.T, frames <-chan agentSSEFrame, name string, wait time.Duration) agentSSEFrame {
	t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before %s", name)
			}
			if f.name == name {
				return f
			}
		case <-timeout:
			t.Fatalf("no %s event", name)
		}
	}
}

func (x *agentChatEnv) startTask(t *testing.T) (sessionID, chatID string) {
	t.Helper()
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents/codex/tasks", `{"prompt":"task","parent_token_id":"tok_agent_owner"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("task = %d %s", rec.Code, rec.Body.String())
	}
	var dto struct {
		SessionID string `json:"session_id"`
		ChatID    string `json:"chat_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	return dto.SessionID, dto.ChatID
}

// C1: a chat document can never point an agent operation at a session the
// caller does not own or that is bound to another chat.
func TestAgentChatForgedSessionBindingIsRefused(t *testing.T) {
	x := newAgentChatEnv(t)
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	// aiMgr co-manages the workload server the template runs on.
	doGroupReq(t, x.srv, x.owner, http.MethodPost, "/api/portal/groups/"+x.adminGroupID+"/managers",
		groupManagerRequest{UserID: "usr_aimgr", CanManageServers: true, CanManageWorkloadServers: true}, http.StatusOK, nil)
	victimChat := x.newChat(t, x.owner)
	run := x.startRun(t, victimChat, "edit", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	sessID, reqID := x.pendingPermission(t, victimChat)
	ctx := context.Background()

	attackers := map[string]struct {
		cookie *http.Cookie
		userID string
	}{
		"template manager": {x.aiMgr, "usr_aimgr"},
		"system admin":     {x.sysadmin(t), "usr_sysadmin"},
		"stranger":         {x.stranger, "usr_stranger"},
	}
	forged := fmt.Sprintf(`{"settings":{"agent_template_id":%q,"agent_session_id":%q},"messages":[]}`, x.template.ID, sessID)
	for name, a := range attackers {
		t.Run(name, func(t *testing.T) {
			// (a) The binding is server-owned: neither POST nor PUT sets it.
			rec := doJSON(t, x.srv, a.cookie, http.MethodPost, "/api/portal/chats", `{"title":"","content":`+forged+`}`)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
			}
			var dto struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &dto)
			chatID := dto.ID
			if st, err := x.svc.AgentChatSettings(ctx, userToken(a.userID), chatID); err != nil || st.AgentSessionID != "" {
				t.Fatalf("POST kept a forged session id: %+v %v", st, err)
			}
			if rec := doJSON(t, x.srv, a.cookie, http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x","content":`+forged+`}`); rec.Code != http.StatusOK {
				t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
			}
			if st, _ := x.svc.AgentChatSettings(ctx, userToken(a.userID), chatID); st.AgentSessionID != "" {
				t.Fatalf("PUT kept a forged session id: %+v", st)
			}
			// (b) Even a chat that names the session (written past the client
			// path) steers nothing.
			if err := x.svc.BindAgentChat(ctx, userToken(a.userID), chatID, portal.ChatRunSettings{
				AgentTemplateID: x.template.ID, AgentSessionID: sessID,
			}); err != nil {
				t.Fatal(err)
			}
			rec = doJSON(t, x.srv, a.cookie, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", approvalBody(reqID, "allow"))
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "chat.no_pending_approval" {
				t.Fatalf("forged approval = %d %s", rec.Code, rec.Body.String())
			}
			elicit, _ := json.Marshal(map[string]any{"decisions": []map[string]any{{"call_id": reqID, "response": map[string]any{"action": "accept"}}}})
			rec = doJSON(t, x.srv, a.cookie, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", string(elicit))
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "chat.no_pending_approval" {
				t.Fatalf("forged elicitation answer = %d %s", rec.Code, rec.Body.String())
			}
			rec = doJSON(t, x.srv, a.cookie, http.MethodPost, "/api/portal/chats/"+chatID+"/runs", x.runBody("hijack", map[string]any{}))
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_session_ended" {
				t.Fatalf("forged prompt = %d %s", rec.Code, rec.Body.String())
			}
			if rec := doJSON(t, x.srv, a.cookie, http.MethodGet, "/api/portal/chats/"+chatID+"/events", ""); rec.Code != http.StatusNotFound {
				t.Fatalf("forged attach = %d %s", rec.Code, rec.Body.String())
			}
			// The victim's run is not theirs: cancel and attach are 404.
			for _, p := range []string{"/runs/" + run.RunID + "/cancel", "/runs/" + run.RunID + "/events"} {
				method := http.MethodPost
				if strings.HasSuffix(p, "events") {
					method = http.MethodGet
				}
				for _, chat := range []string{chatID, victimChat} {
					if rec := doJSON(t, x.srv, a.cookie, method, "/api/portal/chats/"+chat+p, ""); rec.Code != http.StatusNotFound {
						t.Fatalf("%s %s on %s = %d %s", method, p, chat, rec.Code, rec.Body.String())
					}
				}
			}
			// Deleting the forged chat leaves the victim's session alone.
			if rec := doJSON(t, x.srv, a.cookie, http.MethodDelete, "/api/portal/chats/"+chatID, ""); rec.Code != http.StatusOK {
				t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
			}
			if s := x.session(t, sessID); s.State != routing.AgentStateAwaitingPermission {
				t.Fatalf("victim session after the attack %+v", s)
			}
		})
	}
	// The owner's own session bound to another of the owner's chats is refused
	// too: a session answers only through the chat it belongs to.
	other := x.newChat(t, x.owner)
	if err := x.svc.BindAgentChat(ctx, x.ownerToken(), other, portal.ChatRunSettings{AgentTemplateID: x.template.ID, AgentSessionID: sessID}); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+other+"/approvals", approvalBody(reqID, "allow")); rec.Code != http.StatusConflict {
		t.Fatalf("approval through another chat = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-outcome:
		t.Fatalf("the agent got an outcome from a forged chat: %+v", got)
	default:
	}
	select {
	case p := <-x.relay.prompts:
		t.Fatalf("the agent got a forged prompt: %+v", p)
	default:
	}
	// The owner answers through the bound chat.
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+victimChat+"/approvals", approvalBody(reqID, "allow")); rec.Code != http.StatusOK {
		t.Fatalf("owner approval = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-outcome:
		if got.OptionID != "allow" {
			t.Fatalf("outcome %+v", got)
		}
	case <-time.After(agentTestWait):
		t.Fatal("no outcome")
	}
}

// C1 (a): a PUT keeps the stored binding, whatever it sends.
func TestAgentChatPutKeepsSessionBinding(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	bound := x.chatSettings(t, chatID)
	for _, body := range []string{
		`{"title":"x","content":{"settings":{"agent_template_id":"agt_other","agent_session_id":"ags_other"},"messages":[]}}`,
		`{"title":"x","content":{"messages":[]}}`,
		`{"title":"x","content":{"settings":"not an object","messages":[]}}`,
	} {
		waitAgent(t, "session ready", func() bool { return x.session(t, bound.AgentSessionID).State == routing.AgentStateReady })
		if rec := doJSON(t, x.srv, x.owner, http.MethodPut, "/api/portal/chats/"+chatID, body); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, rec.Code, rec.Body.String())
		}
		if got := x.chatSettings(t, chatID); got.AgentSessionID != bound.AgentSessionID || got.AgentTemplateID != bound.AgentTemplateID {
			t.Fatalf("PUT %s changed the binding: %+v", body, got)
		}
	}
	// The chat still prompts its session.
	x.startRun(t, chatID, "again", map[string]any{})
	recvPrompt(t, x.relay.prompts)
}

// I1: a failed settings read only skips the parent check; a module that is
// definitely off ends the session module_disabled.
func TestAgentParentCheckSettingsErrorKeepsSession(t *testing.T) {
	x, flaky := newFlakyAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	sessID := x.chatSettings(t, chatID).AgentSessionID
	sess := x.session(t, sessID)
	tokens := agentHubTokens{s: x.srv}

	flaky.fail.Store(true)
	ok, err := tokens.ParentUsable(context.Background(), sess)
	flaky.fail.Store(false)
	if err == nil || errors.Is(err, portal.ErrAgentsModuleDisabled) || ok {
		t.Fatalf("ParentUsable on a failed read = %v, %v; want a plain error", ok, err)
	}
	time.Sleep(200 * time.Millisecond)
	if s := x.session(t, sessID); s.State == routing.AgentStateEnded {
		t.Fatalf("a failed settings read ended the session: %+v", s)
	}
	// Through the hub: a prompt meets the failed read as ErrParentUnknown.
	flaky.fail.Store(true)
	err = x.srv.AgentHub.Prompt(context.Background(), sessID, "test", []acp.ContentBlock{{Type: "text", Text: "x"}})
	flaky.fail.Store(false)
	if !errors.Is(err, acphub.ErrParentUnknown) {
		t.Fatalf("prompt on a failed read = %v", err)
	}
	if s := x.session(t, sessID); s.State == routing.AgentStateEnded {
		t.Fatalf("a failed settings read ended the session: %+v", s)
	}

	setAgentsSwitch(t, x.settings, false)
	if _, err := tokens.ParentUsable(context.Background(), sess); !errors.Is(err, portal.ErrAgentsModuleDisabled) {
		t.Fatalf("ParentUsable with the module off = %v", err)
	}
	waitAgent(t, "module_disabled end", func() bool {
		s := x.session(t, sessID)
		return s.State == routing.AgentStateEnded && s.EndReason == routing.AgentEndModuleDisabled
	})
}

// I2: owners stop their own sessions, template managers force-stop their
// templates' sessions, system admins see (metadata only) and stop every
// session, personal templates included; anyone else gets 404.
func TestAgentSessionStopAndListAuthority(t *testing.T) {
	x := newAgentChatEnv(t)
	admin := x.sysadmin(t)
	// aiMgr co-manages the workload server the template runs on.
	doGroupReq(t, x.srv, x.owner, http.MethodPost, "/api/portal/groups/"+x.adminGroupID+"/managers",
		groupManagerRequest{UserID: "usr_aimgr", CanManageServers: true, CanManageWorkloadServers: true}, http.StatusOK, nil)
	start := func() string {
		chatID := x.newChat(t, x.owner)
		x.startRun(t, chatID, "hi", x.firstSettings())
		recvPrompt(t, x.relay.prompts)
		x.waitTurnDone(t, chatID, `"end_turn"`)
		return x.chatSettings(t, chatID).AgentSessionID
	}
	stop := func(cookie *http.Cookie, id string) *httptest.ResponseRecorder {
		return doJSON(t, x.srv, cookie, http.MethodPost, "/api/portal/agents/sessions/"+id+"/stop", "")
	}

	managed := start()
	if rec := stop(x.stranger, managed); rec.Code != http.StatusNotFound || errorCode(t, rec) != "agents.session_not_found" {
		t.Fatalf("stranger stop = %d %s", rec.Code, rec.Body.String())
	}
	if rec := stop(x.aiMgr, managed); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"chat_id"`) {
		t.Fatalf("manager force stop = %d %s", rec.Code, rec.Body.String())
	}
	if s := x.session(t, managed); s.State != routing.AgentStateEnded || s.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("after the manager's stop %+v", s)
	}

	// The template turns personal (the owner's): its manager loses it, the
	// system admin keeps seeing and stopping it.
	personal := start()
	tpl, err := x.srv.Routes.AgentTemplateByID(context.Background(), x.template.ID)
	if err != nil {
		t.Fatal(err)
	}
	owner := "usr_owner"
	tpl.OwnerUserID = &owner
	if _, err := x.srv.Routes.UpdateAgentTemplate(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
	if rec := stop(x.aiMgr, personal); rec.Code != http.StatusNotFound {
		t.Fatalf("manager stop of a personal-template session = %d %s", rec.Code, rec.Body.String())
	}
	rec := doJSON(t, x.srv, admin, http.MethodGet, "/api/portal/agents/sessions?all=1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), personal) || strings.Contains(rec.Body.String(), `"chat_id"`) {
		t.Fatalf("admin all list = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, x.srv, admin, http.MethodGet, "/api/portal/agents/sessions/"+personal, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"chat_id"`) || strings.Contains(rec.Body.String(), `"stop_reason"`) {
		t.Fatalf("admin GET = %d %s", rec.Code, rec.Body.String())
	}
	if rec := stop(admin, personal); rec.Code != http.StatusOK {
		t.Fatalf("admin stop = %d %s", rec.Code, rec.Body.String())
	}
	if s := x.session(t, personal); s.State != routing.AgentStateEnded {
		t.Fatalf("after the admin's stop %+v", s)
	}
	// The owner stops their own (already ended here: 409).
	if rec := stop(x.owner, personal); rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_session_ended" {
		t.Fatalf("owner stop of an ended session = %d %s", rec.Code, rec.Body.String())
	}
}

// F4: the chat's stream attaches to a task run's session (no portal run); while
// it is open the task's permission request is not rejected.
func TestAgentChatEventsAttachToTaskRun(t *testing.T) {
	x := newAgentChatEnv(t)
	if rec := doJSON(t, x.srv, x.owner, http.MethodPatch, "/api/portal/agents/"+x.template.ID, `{"task_permission_wait_seconds":1}`); rec.Code != http.StatusOK {
		t.Fatalf("patch template = %d %s", rec.Code, rec.Body.String())
	}
	gate := make(chan struct{})
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		<-gate
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	sessID, chatID := x.startTask(t)
	recvPrompt(t, x.relay.prompts)

	ts := httptest.NewServer(x.srv)
	defer ts.Close()
	frames, resp := openSSE(t, ts, x.owner, "/api/portal/chats/"+chatID+"/events")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat events = %d", resp.StatusCode)
	}
	snap := nextFrame(t, frames, "snapshot", agentTestWait)
	if !strings.Contains(snap.data, sessID) || !strings.Contains(snap.data, `"status":"running"`) {
		t.Fatalf("snapshot %s", snap.data)
	}
	close(gate)
	perm := nextFrame(t, frames, "agent_permission", agentTestWait)
	var p struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal([]byte(perm.data), &p)
	// Well past the 1 s wait: still pending while the portal watches.
	time.Sleep(2500 * time.Millisecond)
	select {
	case got := <-outcome:
		t.Fatalf("the task's request was answered while a portal stream was attached: %+v", got)
	default:
	}
	if snap, err := x.srv.AgentHub.Snapshot(sessID); err != nil || len(snap.Pending) != 1 {
		t.Fatalf("pending after the wait: %+v %v", snap.Pending, err)
	}
	if rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", approvalBody(p.RequestID, "allow")); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if got := <-outcome; got.OptionID != "allow" {
		t.Fatalf("outcome %+v", got)
	}
	// The turn ends (the stream goes on), then the task session ends: done.
	if te := nextFrame(t, frames, "agent_turn_end", agentTestWait); !strings.Contains(te.data, `"stop_reason":"end_turn"`) {
		t.Fatalf("turn end %s", te.data)
	}
	if done := nextFrame(t, frames, "done", agentTestWait); !strings.Contains(done.data, `"end_reason":"task_done"`) {
		t.Fatalf("done %s", done.data)
	}
	// A chat whose session ended answers the snapshot and done at once.
	late := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodGet, "/api/portal/chats/"+chatID+"/events", nil)
	lr.AddCookie(x.owner)
	x.srv.ServeHTTP(late, lr)
	if !strings.Contains(late.Body.String(), "event: snapshot") || !strings.Contains(late.Body.String(), "event: done") {
		t.Fatalf("late chat stream %s", late.Body.String())
	}
}

// M4: a chat whose session runs a turn refuses a whole-document PUT, also
// without a portal run (a task).
func TestAgentChatPutRefusedWhileTaskPrompts(t *testing.T) {
	x := newAgentChatEnv(t)
	release := make(chan struct{})
	x.relay.setPrompt(func(ctx context.Context, _ *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	sessID, chatID := x.startTask(t)
	recvPrompt(t, x.relay.prompts)
	waitAgent(t, "prompting", func() bool { return x.session(t, sessID).State == routing.AgentStatePrompting })
	rec := doJSON(t, x.srv, x.owner, http.MethodPut, "/api/portal/chats/"+chatID, `{"title":"x"}`)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.chat_run_active" {
		t.Fatalf("PUT during a task turn = %d %s", rec.Code, rec.Body.String())
	}
	close(release)
}

// M1: a first run whose prompt the ready session refuses still ends its stream.
func TestAgentRunStreamEndsWhenThePromptIsRefused(t *testing.T) {
	x, flaky := newFlakyAgentChatEnv(t)
	gate := make(chan struct{})
	x.relay.mu.Lock()
	x.relay.dialHook = func() error { <-gate; return nil }
	x.relay.mu.Unlock()
	chatID := x.newChat(t, x.owner)
	run := x.startRun(t, chatID, "hi", x.firstSettings())
	ts := httptest.NewServer(x.srv)
	defer ts.Close()
	frames, resp := openSSE(t, ts, x.owner, "/api/portal/chats/"+chatID+"/runs/"+run.RunID+"/events")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events = %d", resp.StatusCode)
	}
	nextFrame(t, frames, "snapshot", agentTestWait)
	// The parent check fails at the prompt: the hub refuses it (ErrParentUnknown).
	flaky.fail.Store(true)
	close(gate)
	done := nextFrame(t, frames, "done", agentTestWait)
	flaky.fail.Store(false)
	if !strings.Contains(done.data, `"status":"error"`) || !strings.Contains(done.data, "did not take the prompt") {
		t.Fatalf("done %s", done.data)
	}
}

// M2: a start that fails ends the run's stream as an error with the detail,
// not as canceled.
func TestAgentRunStreamReportsAFailedStart(t *testing.T) {
	x := newAgentChatEnv(t)
	gate := make(chan struct{})
	x.relay.mu.Lock()
	x.relay.dialHook = func() error { <-gate; return errors.New("router unreachable") }
	x.relay.mu.Unlock()
	chatID := x.newChat(t, x.owner)
	run := x.startRun(t, chatID, "hi", x.firstSettings())
	ts := httptest.NewServer(x.srv)
	defer ts.Close()
	frames, _ := openSSE(t, ts, x.owner, "/api/portal/chats/"+chatID+"/runs/"+run.RunID+"/events")
	nextFrame(t, frames, "snapshot", agentTestWait)
	close(gate)
	done := nextFrame(t, frames, "done", agentTestWait)
	if !strings.Contains(done.data, `"status":"error"`) || !strings.Contains(done.data, `"error":"`) {
		t.Fatalf("done %s", done.data)
	}
}

// M10: a stream the hub drops for falling behind is closed, without done,
// while the session goes on.
func TestAgentRunStreamDroppedClosesWithoutDone(t *testing.T) {
	x := newAgentChatEnv(t)
	release := make(chan struct{})
	flood := make(chan struct{})
	pad := strings.Repeat("x", 32<<10)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		<-flood
		for i := 0; i < 1200; i++ {
			a.update(ctx, `{"sessionUpdate":"usage_update","used":`+fmt.Sprint(i)+`,"size":1,"pad":"`+pad+`"}`)
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	defer close(release)
	chatID := x.newChat(t, x.owner)
	run := x.startRun(t, chatID, "flood", x.firstSettings())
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
	// The client reads nothing while the agent floods the session.
	close(flood)
	waitAgent(t, "the hub dropping the stream", func() bool {
		return strings.Contains(x.logs.String(), "frontend dropped for falling behind")
	})
	body := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(resp.Body)
		body <- string(b)
	}()
	select {
	case b := <-body:
		if strings.Contains(b, "event: done") {
			t.Fatal("a dropped stream wrote done")
		}
	case <-time.After(agentTestWait):
		t.Fatal("the dropped stream stayed open")
	}
	if s := x.session(t, x.chatSettings(t, chatID).AgentSessionID); s.State != routing.AgentStatePrompting {
		t.Fatalf("session after the drop %+v", s)
	}
}

// M3: the slug "sessions" is reserved (it would shadow the session API).
func TestAgentTemplateSlugSessionsIsReserved(t *testing.T) {
	x := newAgentChatEnv(t)
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/agents", agentBody(func(m map[string]any) { m["slug"] = "sessions" }))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "agents.slug_invalid" {
		t.Fatalf("slug sessions = %d %s", rec.Code, rec.Body.String())
	}
}

// M5: a full chat document at a session start is a 409, not a 500.
func TestAgentDocumentFullIsAConflict(t *testing.T) {
	rec := httptest.NewRecorder()
	writeAgentSessionError(rec, fmt.Errorf("bind: %w", acphub.ErrDocumentFull))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.agent_document_full" {
		t.Fatalf("document full = %d %s", rec.Code, rec.Body.String())
	}
}

// M7: agent approvals answer the module guard like the other agent endpoints.
func TestAgentApprovalsHaveTheModuleGuard(t *testing.T) {
	x := newAgentChatEnv(t)
	outcome := make(chan acp.PermissionOutcome, 1)
	x.relay.setPrompt(func(ctx context.Context, a *chatFakeAgent, _ acp.PromptRequest) (any, *acp.RPCError) {
		outcome <- a.askPermission(ctx)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	})
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "edit", x.firstSettings())
	_, reqID := x.pendingPermission(t, chatID)
	setAgentsSwitch(t, x.settings, false)
	rec := doJSON(t, x.srv, x.owner, http.MethodPost, "/api/portal/chats/"+chatID+"/approvals", approvalBody(reqID, "allow"))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != codeAgentsModuleDisabled {
		t.Fatalf("approval with the module off = %d %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-outcome:
		t.Fatalf("answered with the module off: %+v", got)
	default:
	}
}

// Task 16: GET /api/portal/tokens/{id}/agent-sessions lists the token's
// sessions with their usage for the owner only; a foreign token, an admin on
// another user's token and an unknown id are the same 404.
func TestTokenAgentSessionsRoute(t *testing.T) {
	x := newAgentChatEnv(t)
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	sessID := x.chatSettings(t, chatID).AgentSessionID

	path := "/api/portal/tokens/tok_agent_owner/agent-sessions"
	var got struct {
		Data []portal.AgentSessionDTO `json:"data"`
	}
	doGroupReq(t, x.srv, x.owner, http.MethodGet, path, nil, http.StatusOK, &got)
	if len(got.Data) != 1 || got.Data[0].ID != sessID || got.Data[0].Usage == nil || got.Data[0].ChatID != chatID {
		t.Fatalf("owner list = %+v, want the one session with a usage summary", got.Data)
	}
	doGroupReq(t, x.srv, x.owner, http.MethodPost, path, map[string]any{}, http.StatusMethodNotAllowed, nil)
	doGroupReq(t, x.srv, x.stranger, http.MethodGet, path, nil, http.StatusNotFound, nil)
	doGroupReq(t, x.srv, x.sysadmin(t), http.MethodGet, path, nil, http.StatusNotFound, nil)
	doGroupReq(t, x.srv, x.owner, http.MethodGet, "/api/portal/tokens/tok_missing/agent-sessions", nil, http.StatusNotFound, nil)
	setAgentsSwitch(t, x.settings, false)
	if rec := doJSON(t, x.srv, x.owner, http.MethodGet, path, ""); rec.Code != http.StatusConflict {
		t.Fatalf("module off = %d %s", rec.Code, rec.Body.String())
	}
}

// M9: a plain API bearer on the portal session API sees all of its user's
// sessions, like chats, but stops only the sessions it is the parent of; any
// other session of its user needs a management principal (a cookie session or
// an admin-scope bearer), the rule of the vault writes.
func TestAgentSessionStopByBearerNeedsParentOrManagement(t *testing.T) {
	x := newAgentChatEnv(t)
	now := time.Now().UTC()
	if err := x.dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_sibling", UserID: "usr_owner", Name: "sibling", Status: store.TokenStatusActive,
		Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now, AgentAccess: "all",
	}, "sibling-secret"); err != nil {
		t.Fatal(err)
	}
	chatID := x.newChat(t, x.owner)
	x.startRun(t, chatID, "hi", x.firstSettings())
	recvPrompt(t, x.relay.prompts)
	x.waitTurnDone(t, chatID, `"end_turn"`)
	sessID := x.chatSettings(t, chatID).AgentSessionID
	stop := func(secret string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		x.srv.ServeHTTP(rec, bearerRequest(http.MethodPost, "/api/portal/agents/sessions/"+sessID+"/stop", "", secret))
		return rec
	}
	// The sibling bearer sees the session but may not stop it.
	get := httptest.NewRecorder()
	x.srv.ServeHTTP(get, bearerRequest(http.MethodGet, "/api/portal/agents/sessions/"+sessID, "", "sibling-secret"))
	if get.Code != http.StatusOK {
		t.Fatalf("sibling GET = %d %s", get.Code, get.Body.String())
	}
	if rec := stop("sibling-secret"); rec.Code != http.StatusForbidden || errorCode(t, rec) != portal.CodePrincipalForbidden {
		t.Fatalf("sibling bearer stop = %d %s", rec.Code, rec.Body.String())
	}
	if s := x.session(t, sessID); s.State == routing.AgentStateEnded {
		t.Fatalf("the refused stop ended the session: %+v", s)
	}
	// The parent bearer stops it.
	if rec := stop("own-secret"); rec.Code != http.StatusOK {
		t.Fatalf("parent bearer stop = %d %s", rec.Code, rec.Body.String())
	}
	if s := x.session(t, sessID); s.State != routing.AgentStateEnded || s.EndReason != routing.AgentEndUserStopped {
		t.Fatalf("after the parent's stop %+v", s)
	}
}
