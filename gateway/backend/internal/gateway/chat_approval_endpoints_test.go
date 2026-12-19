// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"testing"
)

func (e *chatToolEnv) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.postAs(t, toolsSecret, path, body)
}

// postAs posts with the bearer secret (dev-secret is tok_dev, mcp_access none).
func (e *chatToolEnv) postAs(t *testing.T, secret, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *chatToolEnv) approve(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.post(t, "/api/portal/chats/"+e.chatID+"/approvals", body)
}

// awaitRunID waits for the run named in a 201 body to end and returns it.
func (e *chatToolEnv) awaitRunID(t *testing.T, rec *httptest.ResponseRecorder) *ChatRun {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.RunID == "" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	run := e.srv.ChatRuns.GetByID("usr_dev", body.RunID)
	if run == nil {
		t.Fatalf("run %s not registered", body.RunID)
	}
	waitFor(t, func() bool { return run.statusValue() != "running" })
	return run
}

func decision(id string, allow bool) string {
	return fmt.Sprintf(`{"decisions":[{"call_id":%q,"allow":%v}]}`, id, allow)
}

func TestChatApprovalContinuation(t *testing.T) {
	t.Run("allow", func(t *testing.T) {
		e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
			if n == 0 {
				return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "box_run")}
			}
			return provider.Response{Text: "after approval"}
		})
		awaitingRun(t, e)
		_, msgs := e.doc(t, e.chatID)
		run := e.awaitRunID(t, e.approve(t, decision(pendingIDs(t, msgs)[0], true)))
		if run.statusValue() != "completed" || e.builtin.callsTo("box") != 1 {
			t.Fatalf("status %q (%q), box calls %d", run.statusValue(), runError(t, run), e.builtin.callsTo("box"))
		}
		reqs := e.stub.requests()
		results := 0
		for _, m := range reqs[1].Messages {
			if m.Role == inference.RoleTool {
				results++
			}
		}
		if len(reqs) != 2 || results != 2 {
			t.Fatalf("requests %d, tool results in the continuation %d", len(reqs), results)
		}
		_, msgs = e.doc(t, e.chatID)
		if !slices.Equal(roles(msgs), []string{"user", "assistant", "tool", "tool", "assistant"}) || msgs[4].str("content") != "after approval" {
			t.Fatalf("stored = %v", roles(msgs))
		}
		if _, has := msgs[1]["pending_approval"]; has || msgs[1].str("status") != "complete" || msgs[3].str("outcome") != "ok" {
			t.Fatalf("round = %v, box result = %v", msgs[1], msgs[3])
		}
	})
	t.Run("deny", func(t *testing.T) {
		e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
			if n == 0 {
				return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "box_run")}
			}
			return provider.Response{Text: "ok, not then"}
		})
		awaitingRun(t, e)
		_, msgs := e.doc(t, e.chatID)
		run := e.awaitRunID(t, e.approve(t, decision(pendingIDs(t, msgs)[0], false)))
		if run.statusValue() != "completed" || e.builtin.callsTo("box") != 0 {
			t.Fatalf("status %q, box calls %d", run.statusValue(), e.builtin.callsTo("box"))
		}
		var denied bool
		for _, m := range e.stub.requests()[1].Messages {
			if m.Role == inference.RoleTool && strings.Contains(m.Text(), "denied_by_user") {
				denied = true
			}
		}
		_, msgs = e.doc(t, e.chatID)
		if !denied || !strings.Contains(string(msgs[3]["content"]), "denied_by_user") || msgs[3].str("outcome") != "tool_error" {
			t.Fatalf("denied result missing: %v", msgs[3])
		}
	})
	t.Run("always allow", func(t *testing.T) {
		e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
			switch n {
			case 0, 1:
				return provider.Response{ToolCalls: toolCallsOf("box_run")}
			}
			return provider.Response{Text: "all done"}
		})
		run, _ := e.runCollecting(t, toolRunPrep(e.box.ID))
		if run.statusValue() != runStatusAwaitingApproval {
			t.Fatalf("status = %q", run.statusValue())
		}
		_, msgs := e.doc(t, e.chatID)
		body := fmt.Sprintf(`{"decisions":[{"call_id":%q,"allow":true}],"always_allow_chat":true}`, pendingIDs(t, msgs)[0])
		run = e.awaitRunID(t, e.approve(t, body))
		// The continuation's own next box call ran without asking.
		if run.statusValue() != "completed" || e.builtin.callsTo("box") != 2 {
			t.Fatalf("status %q (%q), box calls %d", run.statusValue(), runError(t, run), e.builtin.callsTo("box"))
		}
		settings, _ := e.doc(t, e.chatID)
		if string(settings["tools_always_allow"]) != "true" {
			t.Fatalf("settings = %v", settings)
		}
	})
}

func TestChatApprovalErrors(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response {
		return provider.Response{ToolCalls: toolCallsOf("box_run")}
	})
	if rec := e.approve(t, `{"decisions":[]}`); rec.Code != http.StatusConflict || errorCode(t, rec) != "chat.no_pending_approval" {
		t.Fatalf("nothing pending: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.approve(t, `{`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: %d", rec.Code)
	}
	if rec := e.post(t, "/api/portal/chats/chat_nope/approvals", `{"decisions":[]}`); rec.Code != http.StatusNotFound {
		t.Fatalf("missing chat: %d", rec.Code)
	}
	run, _ := e.runCollecting(t, toolRunPrep(e.box.ID))
	if run.statusValue() != runStatusAwaitingApproval {
		t.Fatalf("status = %q", run.statusValue())
	}
	if rec := e.approve(t, decision("call_unknown", true)); rec.Code != http.StatusConflict || errorCode(t, rec) != "chat.no_pending_approval" {
		t.Fatalf("unknown id: %d %s", rec.Code, rec.Body.String())
	}
	// A run holding the chat's slot answers 409 portal.chat_run_active.
	holder, err := e.srv.ChatRuns.start("usr_dev", e.chatID)
	if err != nil {
		t.Fatal(err)
	}
	_, msgs := e.doc(t, e.chatID)
	if rec := e.approve(t, decision(pendingIDs(t, msgs)[0], true)); rec.Code != http.StatusConflict || errorCode(t, rec) != "portal.chat_run_active" {
		t.Fatalf("active run: %d %s", rec.Code, rec.Body.String())
	}
	e.srv.ChatRuns.remove(holder)
	// The per-user cap answers 429 with the existing code.
	for i := range 5 {
		if _, err := e.srv.ChatRuns.start("usr_dev", fmt.Sprintf("chat_other_%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if rec := e.approve(t, decision(pendingIDs(t, msgs)[0], true)); rec.Code != http.StatusTooManyRequests || errorCode(t, rec) != "portal.chat_run_limit" {
		t.Fatalf("cap: %d %s", rec.Code, rec.Body.String())
	}
}

func TestApprovalRaces(t *testing.T) {
	t.Run("two answers", func(t *testing.T) {
		e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
			if n == 0 {
				return provider.Response{ToolCalls: toolCallsOf("box_run")}
			}
			return provider.Response{Text: "done"}
		})
		run, _ := e.runCollecting(t, toolRunPrep(e.box.ID))
		if run.statusValue() != runStatusAwaitingApproval {
			t.Fatalf("status = %q", run.statusValue())
		}
		_, msgs := e.doc(t, e.chatID)
		body := decision(pendingIDs(t, msgs)[0], true)
		var wg sync.WaitGroup
		recs := make([]*httptest.ResponseRecorder, 2)
		for i := range recs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				recs[i] = e.approve(t, body)
			}()
		}
		wg.Wait()
		var created *httptest.ResponseRecorder
		conflicts := 0
		for _, rec := range recs {
			switch {
			case rec.Code == http.StatusCreated:
				created = rec
			case rec.Code == http.StatusConflict && errorCode(t, rec) == "chat.no_pending_approval":
				conflicts++
			default:
				t.Fatalf("unexpected answer %d %s", rec.Code, rec.Body.String())
			}
		}
		if created == nil || conflicts != 1 {
			t.Fatalf("answers = %d / %d", recs[0].Code, recs[1].Code)
		}
		if run := e.awaitRunID(t, created); run.statusValue() != "completed" || e.builtin.callsTo("box") != 1 {
			t.Fatalf("continuation %q, box calls %d", run.statusValue(), e.builtin.callsTo("box"))
		}
	})
	t.Run("chat deleted mid-round", func(t *testing.T) {
		e := newChatToolEnv(t, func(int, inference.Request) provider.Response {
			return provider.Response{ToolCalls: toolCallsOf("ws_web_search")}
		})
		e.builtin.onCall = func(ctx context.Context, _, _ string) {
			req := httptest.NewRequest(http.MethodDelete, "/api/portal/chats/"+e.chatID, nil)
			req.Header.Set("Authorization", "Bearer dev-secret")
			rec := httptest.NewRecorder()
			e.srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("delete: %d %s", rec.Code, rec.Body.String())
			}
			<-ctx.Done() // the delete cancelled the run
		}
		run, _ := e.runCollecting(t, toolRunPrep(e.ws.ID))
		if got := run.statusValue(); got != "canceled" {
			t.Fatalf("status = %q (%q), want canceled", got, runError(t, run))
		}
		if _, err := e.srv.Portal.GetChat(context.Background(), e.owner, e.chatID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("chat after the run: %v, want not found", err)
		}
		if len(e.stub.requests()) != 1 {
			t.Fatalf("the loop went on after the cancel: %d requests", len(e.stub.requests()))
		}
	})
}

func TestChatMcpServersEndpoint(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response { return provider.Response{Text: "ok"} })
	req := httptest.NewRequest(http.MethodGet, "/api/portal/chats/"+e.chatID+"/mcp-servers", nil)
	req.Header.Set("Authorization", "Bearer dev-secret")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	// tok_dev has mcp_access none: a bearer caller gets its own set, an empty
	// list under data (the picker's semantics are pinned by the portal tests).
	if got := strings.TrimSpace(rec.Body.String()); got != `{"data":[]}` {
		t.Fatalf("body = %s", got)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/portal/chats/chat_nope/mcp-servers", nil)
	req.Header.Set("Authorization", "Bearer dev-secret")
	rec = httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing chat: %d", rec.Code)
	}
}

// An approval by a bearer token allows only calls on servers in that token's
// own MCP set: an allowed call outside it is refused (with a call record),
// whatever the session that started the run could reach.
func TestChatApprovalByBearerIsBoundBySet(t *testing.T) {
	for _, tc := range []struct {
		name, secret string
	}{
		{"mcp_access none", "dev-secret"},
		{"selected without box", "wsonly-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
				if n == 0 {
					return provider.Response{ToolCalls: toolCallsOf("ws_web_search", "box_run")}
				}
				return provider.Response{Text: "done"}
			})
			e.srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
				ID: "tok_wsonly", UserID: "usr_dev", Name: "ws only", Active: true,
				Scopes: []string{"gateway:use"}, McpAccess: auth.McpAccessSelected,
			}, "wsonly-secret")
			e.dir.selected["tok_wsonly"] = []string{e.ws.ID}
			awaitingRun(t, e)
			_, msgs := e.doc(t, e.chatID)
			run := e.awaitRunID(t, e.postAs(t, tc.secret, "/api/portal/chats/"+e.chatID+"/approvals", decision(pendingIDs(t, msgs)[0], true)))
			if run.statusValue() != "completed" || e.builtin.callsTo("box") != 0 {
				t.Fatalf("status %q (%q), box calls %d", run.statusValue(), runError(t, run), e.builtin.callsTo("box"))
			}
			_, msgs = e.doc(t, e.chatID)
			if msgs[3].str("outcome") != "refused" || !strings.Contains(string(msgs[3]["content"]), "unknown_tool") {
				t.Fatalf("box result = %v", msgs[3])
			}
			rows := e.calls.all()
			last := rows[len(rows)-1]
			if last.Outcome != "refused" || last.Tool != "run" || last.TokenID == "" {
				t.Fatalf("call record = %+v", last)
			}
		})
	}
}

// A waiting call the answer does not decide is denied.
func TestChatApprovalOmittedDecisionDenies(t *testing.T) {
	e := newChatToolEnv(t, func(n int, _ inference.Request) provider.Response {
		if n == 0 {
			return provider.Response{ToolCalls: toolCallsOf("box_run", "box_run")}
		}
		return provider.Response{Text: "done"}
	})
	run, _ := e.runCollecting(t, toolRunPrep(e.box.ID))
	if run.statusValue() != runStatusAwaitingApproval {
		t.Fatalf("status = %q", run.statusValue())
	}
	_, msgs := e.doc(t, e.chatID)
	ids := pendingIDs(t, msgs)
	if len(ids) != 2 {
		t.Fatalf("pending = %v", ids)
	}
	run = e.awaitRunID(t, e.approve(t, decision(ids[0], true)))
	if run.statusValue() != "completed" || e.builtin.callsTo("box") != 1 {
		t.Fatalf("status %q, box calls %d", run.statusValue(), e.builtin.callsTo("box"))
	}
	_, msgs = e.doc(t, e.chatID)
	if msgs[2].str("tool_call_id") != ids[0] || msgs[2].str("outcome") != "ok" ||
		msgs[3].str("tool_call_id") != ids[1] || !strings.Contains(string(msgs[3]["content"]), "denied_by_user") {
		t.Fatalf("results = %v / %v", msgs[2], msgs[3])
	}
}

// A continuation cancelled after the claim answers the calls it did not run
// canceled: nothing waits again, nothing is left without a result.
func TestChatApprovalCanceledContinuation(t *testing.T) {
	e := newChatToolEnv(t, func(int, inference.Request) provider.Response {
		return provider.Response{ToolCalls: toolCallsOf("box_run", "box_run")}
	})
	run, _ := e.runCollecting(t, toolRunPrep(e.box.ID))
	if run.statusValue() != runStatusAwaitingApproval {
		t.Fatalf("status = %q", run.statusValue())
	}
	_, msgs := e.doc(t, e.chatID)
	ids := pendingIDs(t, msgs)
	e.builtin.onCall = func(ctx context.Context, _, _ string) {
		e.srv.ChatRuns.Get("usr_dev", e.chatID).cancelContext()
		<-ctx.Done()
	}
	body := fmt.Sprintf(`{"decisions":[{"call_id":%q,"allow":true},{"call_id":%q,"allow":true}]}`, ids[0], ids[1])
	run = e.awaitRunID(t, e.approve(t, body))
	if run.statusValue() != "canceled" || e.builtin.callsTo("box") != 1 {
		t.Fatalf("status %q, box calls %d", run.statusValue(), e.builtin.callsTo("box"))
	}
	_, msgs = e.doc(t, e.chatID)
	if p := pendingIDs(t, msgs); len(p) != 0 {
		t.Fatalf("pending again = %v", p)
	}
	for i, id := range ids {
		m := msgs[2+i]
		if m.str("tool_call_id") != id || m.str("outcome") != "canceled" {
			t.Fatalf("result %d = %v", i, m)
		}
	}
	list, err := e.srv.Portal.ListChats(context.Background(), e.owner)
	if err != nil || len(list) != 1 || list[0].PendingApproval {
		t.Fatalf("chat list = %+v, %v", list, err)
	}
}
