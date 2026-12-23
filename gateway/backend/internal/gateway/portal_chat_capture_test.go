// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strings"
	"testing"
	"time"
)

func TestCapturingEnabledNeverForPortalChat(t *testing.T) {
	cipher, err := capture.New(testCaptureKey)
	if err != nil {
		t.Fatalf("capture.New: %v", err)
	}
	srv := &Server{Captures: &fakeCaptureStore{}, Cipher: cipher, CaptureOverride: func() bool { return true }}
	if srv.capturingEnabled(auth.Token{PortalChat: true, LogCommunication: true}) {
		t.Fatal("a portal chat principal must never be captured, even with the override on and LogCommunication set")
	}
	if !srv.capturingEnabled(auth.Token{ID: "tok_api", LogCommunication: true}) {
		t.Fatal("an API token with LogCommunication must still be captured")
	}
	if !srv.capturingEnabled(auth.Token{ID: "tok_api"}) {
		t.Fatal("the override must still capture an API token")
	}
}

func TestLoopbackPortalChatHeaderNeedsSecret(t *testing.T) {
	s := newInternalAuthServer("s3cret", fakeUserLookup{"usr_1": {ID: "usr_1", DisplayName: "Ann", Role: "user"}})
	req := func(secret, user, portalChat string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if secret != "" {
			r.Header.Set(internalAuthHeaderName, secret)
		}
		if user != "" {
			r.Header.Set(internalUserHeaderName, user)
		}
		if portalChat != "" {
			r.Header.Set(portalChatHeaderName, portalChat)
		}
		return r
	}
	if _, ok := s.loopbackPrincipal(req("", "usr_1", "1")); ok {
		t.Fatal("the header without the internal secret must yield no principal")
	}
	if _, ok := s.loopbackPrincipal(req("wrong", "usr_1", "1")); ok {
		t.Fatal("the header with a wrong secret must yield no principal")
	}
	if tok, ok := s.loopbackPrincipal(req("s3cret", "usr_1", "")); !ok || tok.PortalChat {
		t.Fatalf("secret without the header: ok=%v PortalChat=%v, want ok and not portal chat", ok, tok.PortalChat)
	}
	if tok, ok := s.loopbackPrincipal(req("s3cret", "usr_1", "true")); !ok || tok.PortalChat {
		t.Fatalf("a header value other than 1: ok=%v PortalChat=%v, want not portal chat", ok, tok.PortalChat)
	}
	tok, ok := s.loopbackPrincipal(req("s3cret", "usr_1", "1"))
	if !ok || !tok.PortalChat {
		t.Fatalf("secret and header: ok=%v PortalChat=%v, want portal chat", ok, tok.PortalChat)
	}
	if tok.LogCommunication {
		t.Fatal("the session principal no longer inherits the profile's log_communication")
	}
}

// An external request that carries the header is neither refused nor marked:
// the marker is the gateway's own and means nothing without the internal secret.
func TestExternalPortalChatHeaderIsIgnored(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_ext", "ext@example.test", "password-1", "user")
	login := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"email":"ext@example.test","password":"password-1"}`))
	login.Header.Set(csrfHeaderName, "1")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, login)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", loginRec.Code, loginRec.Body.String())
	}
	cookie := sessionCookie(t, loginRec.Result())

	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(cookie)
	r.Header.Set(portalChatHeaderName, "1")
	tok, ok := srv.authenticateWeb(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("a cookie request carrying the header must still authenticate")
	}
	if tok.PortalChat {
		t.Fatal("an external request must never gain PortalChat from the header")
	}

	// With a loopback pair whose secret is wrong the request falls to the
	// cookie leg and is still not marked.
	r = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(cookie)
	r.Header.Set(portalChatHeaderName, "1")
	r.Header.Set(internalAuthHeaderName, "guess")
	r.Header.Set(internalUserHeaderName, "usr_ext")
	if tok, ok = srv.authenticateWeb(httptest.NewRecorder(), r); !ok || tok.PortalChat {
		t.Fatalf("wrong secret: ok=%v PortalChat=%v", ok, tok.PortalChat)
	}
}

func TestRunAsKeepsPortalChat(t *testing.T) {
	srv, owner, _ := newRunTestServer(t)
	dir := srv.users.(*portal.MemoryDirectory)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_runas", UserID: "usr_dev", Name: "runas", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`,
		LogCommunication: true, CreatedAt: now, UpdatedAt: now,
	}, "runas-secret"); err != nil {
		t.Fatal(err)
	}
	for _, portalChat := range []bool{true, false} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set(runAsHeaderName, "tok_runas")
		base := owner
		base.PortalChat = portalChat
		got, ok := srv.runAsPrincipal(httptest.NewRecorder(), r, base)
		if !ok || got.ID != "tok_runas" {
			t.Fatalf("runAsPrincipal ok=%v token=%q", ok, got.ID)
		}
		if got.PortalChat != portalChat {
			t.Fatalf("run-as PortalChat = %v, want %v", got.PortalChat, portalChat)
		}
		if !got.LogCommunication {
			t.Fatal("the run-as token keeps its own LogCommunication")
		}
	}
}

func TestChatRunLoopbackIsNotCaptured(t *testing.T) {
	srv, owner, chatID := newRunTestServer(t)
	srv.CaptureOverride = func() bool { return true }
	caps := srv.Captures.(*fakeCaptureStore)
	run, err := srv.startChatRun(owner, chatID, PrepareRunResult{
		History:  []portal.ChatAPIMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Settings: portal.ChatRunSettings{Model: "qwen-coder"},
	})
	if err != nil {
		t.Fatalf("startChatRun: %v", err)
	}
	waitFor(t, func() bool { return run.statusValue() != "running" })
	if got := run.statusValue(); got != "completed" {
		t.Fatalf("run status = %q, want completed", got)
	}
	rec := srv.Usage.(*usage.Recorder)
	waitFor(t, func() bool { return len(rec.ByUser("usr_dev")) > 0 })
	time.Sleep(100 * time.Millisecond) // a capture, if any, is written right after the usage event
	caps.mu.Lock()
	n := len(caps.saved)
	caps.mu.Unlock()
	if n != 0 {
		t.Fatalf("a portal chat run produced %d captures, want 0", n)
	}
}

func TestMcpImageRelayMarksOnlyPortalChat(t *testing.T) {
	cases := map[string]struct {
		p    mcpgw.Principal
		want string
	}{
		"portal chat user (token)": {mcpgw.Principal{Token: auth.Token{ID: "tok_1", UserID: "usr_1", PortalChat: true}, Bearer: "Bearer x"}, "1"},
		"portal chat full grant":   {mcpgw.Principal{Token: auth.Token{UserID: "usr_1", PortalChat: true}, FullGrant: true}, "1"},
		"api token user":           {mcpgw.Principal{Token: auth.Token{ID: "tok_1", UserID: "usr_1"}, Bearer: "Bearer x"}, ""},
		"service":                  {mcpgw.Principal{Token: auth.Token{ID: "tok_s", ServiceID: "svc_1", Kind: "service"}, Bearer: "Bearer svc"}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv, seen := relayProbe(t)
			if _, _, err := (mcpImageRelay{s: srv}).Generate(context.Background(), tc.p, "images", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if got := (<-seen).Get(portalChatHeaderName); got != tc.want {
				t.Fatalf("%s = %q, want %q", portalChatHeaderName, got, tc.want)
			}
		})
	}
}

// A chat run's MCP principal is portal chat for a session caller (full grant or
// run-as), never for a bearer caller, so the in-process image tools relay it.
func TestChatPrincipalIsPortalChatForSessionCaller(t *testing.T) {
	e := newChatToolEnv(t, nil)
	dir := e.srv.users.(*portal.MemoryDirectory)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_runas", UserID: "usr_dev", Name: "runas", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`,
		McpAccess: auth.McpAccessAll, CreatedAt: now, UpdatedAt: now,
	}, "runas-secret"); err != nil {
		t.Fatal(err)
	}
	p, _, err := e.srv.chatPrincipal(context.Background(), e.owner, portal.ChatRunSettings{})
	if err != nil || !p.Token.PortalChat {
		t.Fatalf("session full grant: err=%v PortalChat=%v", err, p.Token.PortalChat)
	}
	p, _, err = e.srv.chatPrincipal(context.Background(), e.owner, portal.ChatRunSettings{RunAsTokenID: "tok_runas"})
	if err != nil || !p.Token.PortalChat {
		t.Fatalf("session run-as: err=%v PortalChat=%v", err, p.Token.PortalChat)
	}
	bearer := auth.Token{ID: "tok_dev", UserID: "usr_dev", Active: true, Scopes: []string{"gateway:use"}, McpAccess: auth.McpAccessAll}
	p, _, err = e.srv.chatPrincipal(context.Background(), bearer, portal.ChatRunSettings{})
	if err != nil || p.Token.PortalChat {
		t.Fatalf("bearer caller: err=%v PortalChat=%v", err, p.Token.PortalChat)
	}
}

func TestChatSettingsIgnoresLogCommunication(t *testing.T) {
	srv, dir := newAuthTestServer(t)
	seedLoginUser(t, dir, "usr_ign", "ign@example.test", "password-1", "user")
	login := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"email":"ign@example.test","password":"password-1"}`))
	login.Header.Set(csrfHeaderName, "1")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, login)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", loginRec.Code, loginRec.Body.String())
	}
	cookie := sessionCookie(t, loginRec.Result())
	put := httptest.NewRequest(http.MethodPut, "/api/portal/chat-settings", strings.NewReader(`{"log_communication":true,"secret":true}`))
	put.Header.Set(csrfHeaderName, "1")
	put.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat-settings = %d %s", rec.Code, rec.Body.String())
	}
	user, err := dir.UserByID(context.Background(), "usr_ign")
	if err != nil {
		t.Fatal(err)
	}
	if user.ChatLogCommunication {
		t.Fatal("log_communication must be accepted but ignored")
	}
	if !user.ChatSecret {
		t.Fatal("secret must still be stored")
	}
	if p := sessionPrincipal(store.User{ID: "u", ChatLogCommunication: true}, false); p.LogCommunication {
		t.Fatal("sessionPrincipal must not read ChatLogCommunication")
	}
}

// The relay paths that proxy a client request onward drop every X-OP-* header, so a
// client-supplied portal chat marker never travels with them.
func TestBrokerStripsClientPortalChatHeader(t *testing.T) {
	h := http.Header{}
	h.Set(portalChatHeaderName, "1")
	h.Set("Accept", "text/plain")
	stripBrokerRequestHeaders(h)
	if h.Get(portalChatHeaderName) != "" || h.Get("Accept") == "" {
		t.Fatalf("headers after strip = %v", h)
	}
}
