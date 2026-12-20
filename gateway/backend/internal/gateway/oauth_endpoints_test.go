// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/account"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	oauthGWBase     = "https://gw.example"
	oauthGWRedirect = "http://127.0.0.1:1234/cb"
	oauthGWVerifier = "verifier-0123456789-0123456789-0123456789-abc"
)

// recordingMCPBuiltin is fakeMCPBuiltin that remembers the principal of every
// tool call.
type recordingMCPBuiltin struct {
	fakeMCPBuiltin
	mu   sync.Mutex
	seen []mcpgw.Principal
}

func (b *recordingMCPBuiltin) Call(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	b.mu.Lock()
	b.seen = append(b.seen, p)
	b.mu.Unlock()
	return b.fakeMCPBuiltin.Call(ctx, p, srv, tool, args)
}

func (b *recordingMCPBuiltin) principals() []mcpgw.Principal {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]mcpgw.Principal(nil), b.seen...)
}

// oauthGWEnv is a gateway with a real portal (memory stores), sessions, the
// public base URL publicURL and an MCP core over a fake directory keyed by
// token id. usr_1 (password pw-1) owns tok_p (mcp all, secret parent-secret);
// usr_2 (pw-2) owns tok_q.
type oauthGWEnv struct {
	srv      *Server
	ts       *httptest.Server
	dir      *portal.MemoryDirectory
	routes   *routing.MemoryStore
	calls    *routing.MemoryStore
	mcpDir   *fakeMCPDirectory
	builtin  *recordingMCPBuiltin
	clientID string
}

func newOAuthGWEnv(t *testing.T, publicURL string) *oauthGWEnv {
	t.Helper()
	ctx := context.Background()
	tokens := auth.NewTokenStore()
	e := &oauthGWEnv{
		dir:     portal.NewMemoryDirectory(tokens),
		routes:  routing.NewMemoryStore(),
		calls:   routing.NewMemoryStore(),
		mcpDir:  &fakeMCPDirectory{servers: map[string][]routing.McpServer{}},
		builtin: &recordingMCPBuiltin{},
	}
	now := time.Now().UTC()
	for _, slug := range []string{"ws", "img"} {
		if _, err := e.routes.CreateMcpServer(ctx, routing.McpServer{ID: "mcp_" + slug, Slug: slug, Name: slug, Kind: mcpTestKind, Enabled: true, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	acct := account.NewService(account.Deps{Users: e.dir, Sessions: e.dir, SetPasswordTokens: e.dir, SettingsVolatile: true}, account.Config{
		IdleTTL: time.Hour, MaxTTL: 24 * time.Hour, InviteTTL: 72 * time.Hour, DefaultLanguage: "de",
	})
	recorder := usage.NewRecorder()
	svc := portal.NewService(portal.ServiceDeps{
		Users: e.dir, Tokens: e.dir, Usage: recorder, Routes: e.routes, Groups: e.dir, Projects: e.dir,
		SystemSettings: portal.NewMemorySystemSettings(), UIPrefs: portal.NewMemoryUIPreferences(),
	})
	svc.SetMcpPublicURL(publicURL)
	e.srv = New(ServerDeps{
		Tokens: tokens, Usage: recorder, Portal: svc, Account: acct, Routes: e.routes,
		SessionMaxAge: 24 * time.Hour, PublicURL: publicURL,
	})
	g, err := mcpgw.New(mcpgw.Options{
		Directory: e.mcpDir, Calls: e.calls, Builtins: map[string]mcpgw.Builtin{mcpTestKind: e.builtin},
		MaxRequestBodyBytes: e.srv.imageEditBodyLimit(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.mcp, e.srv.mcpDirectory = g, e.mcpDir
	seedLoginUser(t, e.dir, "usr_1", "u1@example.test", "pw-1", "user")
	seedLoginUser(t, e.dir, "usr_2", "u2@example.test", "pw-2", "user")
	for _, rec := range []store.TokenRecord{
		{ID: "tok_p", UserID: "usr_1", Name: "Parent", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll},
		{ID: "tok_q", UserID: "usr_2", Name: "Q", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll},
	} {
		if err := e.dir.CreatePlainToken(ctx, rec, rec.ID+"-secret"); err != nil {
			t.Fatal(err)
		}
	}
	e.mcpDir.set("tok_p", mcpTestServer("mcp_ws", "ws", true), mcpTestServer("mcp_img", "img", true))
	e.ts = httptest.NewServer(e.srv)
	t.Cleanup(e.ts.Close)
	return e
}

// serve runs one request through the server's handler.
func (e *oauthGWEnv) serve(t *testing.T, method, target, body string, hdr map[string]string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "203.0.113.50:4000"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *oauthGWEnv) login(t *testing.T, email, password string) *http.Cookie {
	t.Helper()
	rec := e.serve(t, http.MethodPost, "/api/auth/login", `{"email":"`+email+`","password":"`+password+`"}`, map[string]string{csrfHeaderName: "1", "Content-Type": "application/json"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	return sessionCookie(t, rec.Result())
}

func (e *oauthGWEnv) register(t *testing.T) string {
	t.Helper()
	if e.clientID != "" {
		return e.clientID
	}
	rec := e.serve(t, http.MethodPost, "/oauth/register", `{"client_name":"Cli","redirect_uris":["`+oauthGWRedirect+`"]}`, map[string]string{"Content-Type": "application/json"}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d %s", rec.Code, rec.Body.String())
	}
	var c struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	e.clientID = c.ClientID
	return c.ClientID
}

func oauthGWChallenge() string {
	sum := sha256.Sum256([]byte(oauthGWVerifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *oauthGWEnv) authorizeURL(t *testing.T, resource string, mutate func(url.Values)) string {
	t.Helper()
	q := url.Values{
		"client_id": {e.register(t)}, "redirect_uri": {oauthGWRedirect}, "response_type": {"code"}, "scope": {"mcp"},
		"state": {"st-1"}, "code_challenge": {oauthGWChallenge()}, "code_challenge_method": {"S256"}, "resource": {resource},
	}
	if mutate != nil {
		mutate(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

// requestID runs GET /oauth/authorize and returns the consent request id.
func (e *oauthGWEnv) requestID(t *testing.T, resource string) string {
	t.Helper()
	rec := e.serve(t, http.MethodGet, e.authorizeURL(t, resource, nil), "", nil, nil)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.HasPrefix(loc, "/portal/oauth/consent?request=") {
		t.Fatalf("authorize = %d %q %s", rec.Code, loc, rec.Body.String())
	}
	u, _ := url.Parse(loc)
	return u.Query().Get("request")
}

func (e *oauthGWEnv) decide(t *testing.T, cookie *http.Cookie, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.serve(t, http.MethodPost, "/api/portal/oauth/requests/"+id+"/decision", body, map[string]string{csrfHeaderName: "1", "Content-Type": "application/json"}, cookie)
}

func (e *oauthGWEnv) token(t *testing.T, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return e.serve(t, http.MethodPost, "/oauth/token", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, nil)
}

type oauthGWTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// connect runs the whole browser login for resource as usr_1 with tok_p.
func (e *oauthGWEnv) connect(t *testing.T, resource string) oauthGWTokens {
	t.Helper()
	cookie := e.login(t, "u1@example.test", "pw-1")
	id := e.requestID(t, resource)
	if rec := e.serve(t, http.MethodGet, "/api/portal/oauth/requests/"+id, "", nil, cookie); rec.Code != http.StatusOK {
		t.Fatalf("consent request = %d %s", rec.Code, rec.Body.String())
	}
	rec := e.decide(t, cookie, id, `{"allow":true,"parent_token_id":"tok_p"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("decision = %d %s", rec.Code, rec.Body.String())
	}
	var d struct {
		RedirectURL string `json:"redirect_url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	u, err := url.Parse(d.RedirectURL)
	if err != nil {
		t.Fatal(err)
	}
	rec = e.token(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {u.Query().Get("code")}, "redirect_uri": {oauthGWRedirect},
		"client_id": {e.clientID}, "code_verifier": {oauthGWVerifier}, "resource": {resource},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d %s", rec.Code, rec.Body.String())
	}
	var tr oauthGWTokens
	if err := json.Unmarshal(rec.Body.Bytes(), &tr); err != nil {
		t.Fatal(err)
	}
	return tr
}

// mcp posts one JSON-RPC request to path on the live server.
func (e *oauthGWEnv) mcp(t *testing.T, path, bearer, method, name, params string) (*http.Response, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{` + params + mcpRawMeta + `}}`
	if method == "initialize" {
		body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}}`
	}
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method != "initialize" {
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		if name != "" {
			req.Header.Set("Mcp-Name", name)
		}
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func (e *oauthGWEnv) mcpStatus(t *testing.T, path, bearer string) int {
	t.Helper()
	resp, _ := e.mcp(t, path, bearer, "initialize", "", "")
	return resp.StatusCode
}

func (e *oauthGWEnv) setParentStatus(t *testing.T, status string) {
	t.Helper()
	rec, err := e.dir.TokenByID(context.Background(), "tok_p")
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = status
	if err := e.dir.UpdateTokenMetadata(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorizeEndpoint(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	if id := e.requestID(t, oauthGWBase+"/mcp"); len(id) < 32 {
		t.Fatalf("request id %q", id)
	}
	// An unknown redirect_uri is answered to the browser, never redirected.
	rec := e.serve(t, http.MethodGet, e.authorizeURL(t, oauthGWBase+"/mcp", func(q url.Values) { q.Set("redirect_uri", "https://evil.example/cb") }), "", nil, nil)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rec.Body.String(), "evil.example") {
		t.Fatalf("unknown redirect_uri = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	// A duplicated parameter is refused without a redirect.
	rec = e.serve(t, http.MethodGet, e.authorizeURL(t, oauthGWBase+"/mcp", func(q url.Values) { q.Add("state", "two") }), "", nil, nil)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("duplicate parameter = %d %v", rec.Code, rec.Header())
	}
	for name, c := range map[string]struct {
		mutate func(url.Values)
		code   string
	}{
		"plain PKCE":         {func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request"},
		"scope openid":       {func(q url.Values) { q.Set("scope", "openid") }, "invalid_scope"},
		"resource elsewhere": {func(q url.Values) { q.Set("resource", "https://other.example/mcp") }, "invalid_target"},
	} {
		// Refused before consent: a page with a link back, never a redirect
		// (RFC 9700 4.11.2).
		rec := e.serve(t, http.MethodGet, e.authorizeURL(t, oauthGWBase+"/mcp", c.mutate), "", nil, nil)
		href := oauthReturnLink(rec.Body.String())
		loc, _ := url.Parse(href)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || !strings.HasPrefix(href, oauthGWRedirect+"?") ||
			loc.Query().Get("error") != c.code || loc.Query().Get("state") != "st-1" || loc.Query().Get("iss") != oauthGWBase ||
			!strings.Contains(rec.Body.String(), "Return to the application") {
			t.Errorf("%s = %d %q %s", name, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}
	if rec := e.serve(t, http.MethodPost, "/oauth/authorize", "", nil, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", rec.Code)
	}
	// HEAD has no side effects: it neither holds a request nor counts the
	// limit nor fetches a client document, so it is not served at all.
	if rec := e.serve(t, http.MethodHead, e.authorizeURL(t, oauthGWBase+"/mcp", nil), "", nil, nil); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Location") != "" || rec.Header().Get("Allow") != "GET" {
		t.Fatalf("HEAD = %d %v", rec.Code, rec.Header())
	}

	bare := newOAuthGWEnv(t, "http://localhost:8080")
	bare.clientID = "oc_x"
	rec = bare.serve(t, http.MethodGet, bare.authorizeURL(t, "http://localhost:8080/mcp", nil), "", nil, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "mcp.public_url_required") {
		t.Fatalf("no public URL = %d %s", rec.Code, rec.Body.String())
	}
}

// oauthReturnLink is the unescaped href of the "Return to the application"
// link on an authorization error page, or "".
func oauthReturnLink(body string) string {
	m := regexp.MustCompile(`<a href="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

func TestAuthorizeEndpointRateLimit(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	for i := range 120 {
		if rec := e.serve(t, http.MethodGet, e.authorizeURL(t, oauthGWBase+"/mcp", nil), "", nil, nil); rec.Code != http.StatusFound {
			t.Fatalf("request %d = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := e.serve(t, http.MethodGet, e.authorizeURL(t, oauthGWBase+"/mcp", nil), "", nil, nil)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Location") != "" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("121st request = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
}

func TestTokenEndpoint(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	if !strings.HasPrefix(tr.AccessToken, "opmcp_at_") || !strings.HasPrefix(tr.RefreshToken, "opmcp_rt_") || tr.TokenType != "Bearer" || tr.ExpiresIn != 3600 || tr.Scope != "mcp" {
		t.Fatalf("tokens = %+v", tr)
	}
	rec := e.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}, "client_id": {e.clientID}})
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("refresh = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	for name, c := range map[string]struct {
		form   url.Values
		status int
		code   string
	}{
		"unknown grant type": {url.Values{"grant_type": {"password"}}, 400, "unsupported_grant_type"},
		"no grant type":      {url.Values{}, 400, "invalid_request"},
		"bad code":           {url.Values{"grant_type": {"authorization_code"}, "code": {"x"}, "redirect_uri": {oauthGWRedirect}, "client_id": {e.clientID}, "code_verifier": {oauthGWVerifier}}, 400, "invalid_grant"},
		"reused refresh":     {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}, "client_id": {e.clientID}}, 400, "invalid_grant"},
		"duplicate param":    {url.Values{"grant_type": {"refresh_token", "refresh_token"}}, 400, "invalid_request"},
	} {
		rec := e.token(t, c.form)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.status || body["error"] != c.code || body["error_description"] == "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	rec = e.serve(t, http.MethodPost, "/oauth/token", `{"grant_type":"refresh_token"}`, map[string]string{"Content-Type": "application/json"}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
		t.Fatalf("JSON body = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/oauth/token", "", nil, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	if rec := e.serve(t, http.MethodOptions, "/oauth/token", "", nil, nil); rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}
}

func TestRevokeEndpoint(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	revoke := func(form url.Values) *httptest.ResponseRecorder {
		return e.serve(t, http.MethodPost, "/oauth/revoke", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, nil)
	}
	if rec := revoke(url.Values{"token": {"opmcp_at_unknown"}}); rec.Code != http.StatusOK {
		t.Fatalf("unknown token = %d", rec.Code)
	}
	if rec := revoke(url.Values{}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
		t.Fatalf("no token = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("before revoke = %d", got)
	}
	// Another client's revocation is answered 200 and changes nothing (RFC 7009 2.1).
	if rec := revoke(url.Values{"token": {tr.AccessToken}, "client_id": {"oc_someone_else"}}); rec.Code != http.StatusOK {
		t.Fatalf("foreign revoke = %d", rec.Code)
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("after foreign revoke = %d", got)
	}
	if rec := revoke(url.Values{"token": {tr.AccessToken}, "token_type_hint": {"access_token"}, "client_id": {e.clientID}}); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("after revoke = %d", got)
	}
}

func TestParentTokenLockingOnMcp(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("connected = %d", got)
	}
	e.setParentStatus(t, store.TokenStatusDisabled)
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("parent disabled = %d", got)
	}
	e.setParentStatus(t, store.TokenStatusActive)
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("parent re-enabled = %d", got)
	}
	cookie := e.login(t, "u1@example.test", "pw-1")
	if rec := e.serve(t, http.MethodDelete, "/api/portal/tokens/tok_p", "", map[string]string{csrfHeaderName: "1"}, cookie); rec.Code != http.StatusOK {
		t.Fatalf("delete parent = %d %s", rec.Code, rec.Body.String())
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("parent deleted = %d", got)
	}
	rec := e.serve(t, http.MethodGet, "/api/portal/me/oauth-grants", "", nil, cookie)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "oag_") {
		t.Fatalf("grants after the parent was deleted = %d %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthTokenOnlyOnMcp(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/responses", `{"model":"m","input":"hi"}`},
		{http.MethodPost, "/v1/messages", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodGet, "/v1/models", ""},
		{http.MethodGet, "/api/portal/me", ""},
		{http.MethodGet, "/api/portal/tokens", ""},
	} {
		rec := e.serve(t, c.method, c.path, c.body, map[string]string{"Authorization": "Bearer " + tr.AccessToken, "Content-Type": "application/json"}, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with an OAuth token = %d %s; want 401", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	rec := e.serve(t, http.MethodPost, "/v1/messages", `{}`, map[string]string{"x-api-key": tr.AccessToken, "Content-Type": "application/json"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("x-api-key OAuth token on /v1/messages = %d", rec.Code)
	}
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusOK {
		t.Fatalf("/mcp = %d", got)
	}
}

func TestResourceBindingOnMcp(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	slugTok := e.connect(t, oauthGWBase+"/mcp/ws").AccessToken
	allTok := e.connect(t, oauthGWBase+"/mcp").AccessToken
	for _, c := range []struct {
		tok, path string
		want      int
	}{
		{slugTok, "/mcp/ws", http.StatusOK},
		{slugTok, "/mcp", http.StatusUnauthorized},
		{slugTok, "/mcp/img", http.StatusUnauthorized},
		{allTok, "/mcp", http.StatusOK},
		{allTok, "/mcp/ws", http.StatusOK},
	} {
		if got := e.mcpStatus(t, c.path, c.tok); got != c.want {
			t.Errorf("%s with the %s token = %d; want %d", c.path, map[bool]string{true: "/mcp/ws", false: "/mcp"}[c.tok == slugTok], got, c.want)
		}
	}
}

func TestOAuthInheritsParentSettings(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	// The parent's selection is ws only; img exists for another token.
	e.mcpDir.set("tok_p", mcpTestServer("mcp_ws", "ws", true))
	e.mcpDir.set("tok_q", mcpTestServer("mcp_img", "img", true))
	tr := e.connect(t, oauthGWBase+"/mcp")
	resp, body := e.mcp(t, "/mcp", tr.AccessToken, "tools/list", "", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "ws_x") || strings.Contains(body, "img_") {
		t.Fatalf("tools/list = %d %s; want only the parent's ws tools", resp.StatusCode, body)
	}
	resp, body = e.mcp(t, "/mcp", tr.AccessToken, "tools/call", "ws_x", `"name":"ws_x","arguments":{},`)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "ws/x") {
		t.Fatalf("tools/call = %d %s", resp.StatusCode, body)
	}
	seen := e.builtin.principals()
	if len(seen) != 1 {
		t.Fatalf("principals = %+v", seen)
	}
	p := seen[0]
	if p.Token.ID != "tok_p" || p.Token.UserID != "usr_1" || p.OAuthClientID != e.clientID || !strings.HasPrefix(p.OAuthGrantID, "oag_") || p.Bearer != "" || p.FullGrant {
		t.Fatalf("principal = %+v; want the parent token with the OAuth client and grant, no bearer", p)
	}
	var calls []routing.McpToolCall
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls, _ = e.calls.McpToolCallsByToken(context.Background(), "tok_p", 10)
		if len(calls) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(calls) != 1 || calls[0].OAuthClientID != e.clientID || calls[0].UserID != "usr_1" {
		t.Fatalf("call records = %+v; want oauth_client_id set", calls)
	}
	m := newMintEnv(t)
	jwt, err := m.m.MintMcpJWT(context.Background(), p, routing.McpServer{ID: "mcp_ws", Slug: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	if c := m.verify(t, jwt, "ws"); c.ClientID != e.clientID || c.TokenID != "tok_p" || c.Sub != "usr_1" {
		t.Fatalf("JWT claims = %+v; want client_id of the OAuth client", c)
	}
}

func TestMcp401CarriesResourceMetadata(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase+"/ignored")
	for path, want := range map[string]string{
		"/mcp":    `Bearer resource_metadata="https://gw.example/.well-known/oauth-protected-resource", scope="mcp"`,
		"/mcp/ws": `Bearer resource_metadata="https://gw.example/.well-known/oauth-protected-resource/mcp/ws", scope="mcp"`,
		// A path that is no slug falls back to the /mcp document.
		`/mcp/a"b`: `Bearer resource_metadata="https://gw.example/.well-known/oauth-protected-resource", scope="mcp"`,
	} {
		for _, bearer := range []string{"", "opmcp_at_unknown", "wrong-secret"} {
			resp, _ := e.mcp(t, path, bearer, "initialize", "", "")
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != want {
				t.Errorf("%s bearer %q = %d %q; want 401 %q", path, bearer, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), want)
			}
		}
	}
}

func TestMcp401KeepsRealmWithoutPublicURL(t *testing.T) {
	for _, publicURL := range []string{"", "http://localhost:8080"} {
		e := newOAuthGWEnv(t, publicURL)
		for _, bearer := range []string{"", "opmcp_at_unknown"} {
			resp, _ := e.mcp(t, "/mcp/ws", bearer, "initialize", "", "")
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Bearer realm="op-ai-gateway"` {
				t.Errorf("public URL %q, bearer %q = %d %q; want the realm form", publicURL, bearer, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
			}
		}
	}
}

// resolveCountingPortal counts the OAuth access token resolutions (the
// admission and every re-check of a stream).
type resolveCountingPortal struct {
	portal.API
	calls atomic.Int64
}

func (p *resolveCountingPortal) ResolveOAuthAccessToken(ctx context.Context, raw, resource string) (auth.Token, portal.OAuthContext, error) {
	p.calls.Add(1)
	return p.API.ResolveOAuthAccessToken(ctx, raw, resource)
}

func TestMCPOAuthStreamEndsOnParentDisable(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	e.srv.mcpRecheckInterval = 20 * time.Millisecond
	counting := &resolveCountingPortal{API: e.srv.Portal}
	e.srv.Portal = counting
	tr := e.connect(t, oauthGWBase+"/mcp")
	me := &mcpEnv{srv: e.srv, ts: e.ts}
	st := me.listen(t, tr.AccessToken, "/mcp")
	// Wait for a re-check past the admission: the stream must survive it.
	admitted := counting.calls.Load()
	deadline := time.Now().Add(2 * time.Second)
	for counting.calls.Load() <= admitted {
		if time.Now().After(deadline) {
			t.Fatal("no re-check of the OAuth token ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	st.assertOpen(t, "after a re-check, before the parent was disabled")
	e.setParentStatus(t, store.TokenStatusDisabled)
	st.awaitEnd(t, 2*time.Second, "after the parent was disabled")
}

func (e *oauthGWEnv) setModule(on bool, err error) {
	e.mcpDir.mu.Lock()
	defer e.mcpDir.mu.Unlock()
	e.mcpDir.off, e.mcpDir.err = !on, err
}

// With the MCP module off the authorization server is gone like /mcp itself:
// discovery, registration, the authorization request, the consent routes and
// both token grants answer 404 (the consent routes 409 mcp.module_disabled,
// as every portal MCP route), while revocation, the connected applications
// and Disconnect keep working so a user can still cut a connection. The
// grants survive and work again once the module is back on.
func TestOAuthModuleOff(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	cookie := e.login(t, "u1@example.test", "pw-1")
	pending := e.requestID(t, oauthGWBase+"/mcp/ws")
	authorize := e.authorizeURL(t, oauthGWBase+"/mcp", nil)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	jsonHdr := map[string]string{"Content-Type": "application/json"}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tr.RefreshToken}, "client_id": {e.clientID}}.Encode()
	code := url.Values{"grant_type": {"authorization_code"}, "code": {"x"}, "redirect_uri": {oauthGWRedirect}, "client_id": {e.clientID}, "code_verifier": {oauthGWVerifier}}.Encode()

	e.setModule(false, nil)
	gone := []struct {
		name, method, target, body string
		hdr                        map[string]string
		cookie                     *http.Cookie
		status                     int
	}{
		{"protected resource", http.MethodGet, "/.well-known/oauth-protected-resource", "", nil, nil, http.StatusNotFound},
		{"protected resource path-inserted", http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", nil, nil, http.StatusNotFound},
		{"protected resource of a server", http.MethodGet, "/.well-known/oauth-protected-resource/mcp/ws", "", nil, nil, http.StatusNotFound},
		{"protected resource preflight", http.MethodOptions, "/.well-known/oauth-protected-resource", "", nil, nil, http.StatusNotFound},
		{"authorization server", http.MethodGet, "/.well-known/oauth-authorization-server", "", nil, nil, http.StatusNotFound},
		{"register", http.MethodPost, "/oauth/register", `{"client_name":"Cli","redirect_uris":["` + oauthGWRedirect + `"]}`, jsonHdr, nil, http.StatusNotFound},
		{"authorize", http.MethodGet, authorize, "", nil, nil, http.StatusNotFound},
		{"authorize with a metadata document", http.MethodGet, "/oauth/authorize?client_id=" + url.QueryEscape("https://client.example/cimd.json"), "", nil, nil, http.StatusNotFound},
		{"token: authorization_code", http.MethodPost, "/oauth/token", code, form, nil, http.StatusNotFound},
		{"token: refresh_token", http.MethodPost, "/oauth/token", refresh, form, nil, http.StatusNotFound},
		{"consent request", http.MethodGet, "/api/portal/oauth/requests/" + pending, "", nil, cookie, http.StatusConflict},
		{"consent decision", http.MethodPost, "/api/portal/oauth/requests/" + pending + "/decision", `{"allow":true,"parent_token_id":"tok_p"}`, map[string]string{csrfHeaderName: "1", "Content-Type": "application/json"}, cookie, http.StatusConflict},
	}
	for _, tc := range gone {
		rec := e.serve(t, tc.method, tc.target, tc.body, tc.hdr, tc.cookie)
		if rec.Code != tc.status {
			t.Errorf("%s with the module off = %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.status)
		}
		if tc.status == http.StatusConflict && !strings.Contains(rec.Body.String(), "mcp.module_disabled") {
			t.Errorf("%s with the module off = %s, want mcp.module_disabled", tc.name, rec.Body.String())
		}
	}

	// A failed read of the switch fails closed.
	e.setModule(false, errors.New("settings down"))
	if rec := e.serve(t, http.MethodGet, "/.well-known/oauth-authorization-server", "", nil, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("metadata with an unreadable switch = %d", rec.Code)
	}
	if rec := e.serve(t, http.MethodPost, "/oauth/token", refresh, form, nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("token with an unreadable switch = %d", rec.Code)
	}
	e.setModule(false, nil)

	// The user still sees and can cut the connection.
	rec := e.serve(t, http.MethodGet, "/api/portal/me/oauth-grants", "", nil, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"client_name":"Cli"`) {
		t.Fatalf("my grants with the module off = %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.serve(t, http.MethodGet, "/api/portal/tokens/tok_p/oauth-grants", "", nil, cookie); rec.Code != http.StatusOK {
		t.Fatalf("token grants with the module off = %d %s", rec.Code, rec.Body.String())
	}

	// Back on, the grant still refreshes: switching off revoked nothing.
	e.setModule(true, nil)
	rec = e.serve(t, http.MethodPost, "/oauth/token", refresh, form, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh with the module back on = %d %s", rec.Code, rec.Body.String())
	}
	var rotated oauthGWTokens
	_ = json.Unmarshal(rec.Body.Bytes(), &rotated)

	// Revocation works with the module off.
	e.setModule(false, nil)
	if rec := e.serve(t, http.MethodPost, "/oauth/revoke", url.Values{"token": {rotated.RefreshToken}, "client_id": {e.clientID}}.Encode(), form, nil); rec.Code != http.StatusOK {
		t.Fatalf("revoke with the module off = %d %s", rec.Code, rec.Body.String())
	}
	e.setModule(true, nil)
	if got := e.mcpStatus(t, "/mcp", rotated.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("after a revoke with the module off = %d", got)
	}
}

// Disconnect works with the module off.
func TestOAuthDisconnectWithModuleOff(t *testing.T) {
	e := newOAuthGWEnv(t, oauthGWBase)
	tr := e.connect(t, oauthGWBase+"/mcp")
	cookie := e.login(t, "u1@example.test", "pw-1")
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	rec := e.serve(t, http.MethodGet, "/api/portal/me/oauth-grants", "", nil, cookie)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Data) != 1 {
		t.Fatalf("my grants = %d %s", rec.Code, rec.Body.String())
	}
	e.setModule(false, nil)
	if rec := e.serve(t, http.MethodDelete, "/api/portal/me/oauth-grants/"+list.Data[0].ID, "", map[string]string{csrfHeaderName: "1"}, cookie); rec.Code != http.StatusNoContent {
		t.Fatalf("disconnect with the module off = %d %s", rec.Code, rec.Body.String())
	}
	e.setModule(true, nil)
	if got := e.mcpStatus(t, "/mcp", tr.AccessToken); got != http.StatusUnauthorized {
		t.Fatalf("after a disconnect with the module off = %d", got)
	}
}
