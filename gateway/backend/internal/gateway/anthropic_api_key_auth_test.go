// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// anthropicRoute is one of the five Anthropic-protocol routes that accept the
// gateway token as x-api-key, with a request body its handler answers 200 for on
// newServiceScopeTestServer.
type anthropicRoute struct {
	method, path, body string
}

var anthropicXAPIKeyRoutes = []anthropicRoute{
	{http.MethodPost, "/v1/messages", `{"model":"qwen-coder","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`},
	{http.MethodPost, "/anthropic/v1/messages", `{"model":"qwen-coder","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`},
	{http.MethodPost, "/v1/messages/count_tokens", `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`},
	{http.MethodPost, "/anthropic/v1/messages/count_tokens", `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`},
	{http.MethodGet, "/anthropic/v1/models", ""},
}

// anthropicCredentialRequest builds a request for route carrying the given
// credential headers; a nil pointer leaves that header off entirely, so "absent"
// and "present but empty" stay distinguishable.
func anthropicCredentialRequest(route anthropicRoute, authorization, apiKey *string) *http.Request {
	req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
	req.Header.Set("Content-Type", "application/json")
	if authorization != nil {
		req.Header["Authorization"] = []string{*authorization}
	}
	if apiKey != nil {
		req.Header["X-Api-Key"] = []string{*apiKey}
	}
	return req
}

// TestAnthropicRoutesAcceptTheGatewayTokenAsXAPIKey pins the credential rule of the
// five Anthropic-protocol routes (VS Code's Copilot Chat BYOK sends a Messages-wire
// model's key as x-api-key, never as Authorization): x-api-key authenticates exactly
// as a bearer does when the request has no Authorization header; an Authorization
// header, whatever its value, is the only credential read when present.
func TestAnthropicRoutesAcceptTheGatewayTokenAsXAPIKey(t *testing.T) {
	cases := []struct {
		name          string
		authorization *string
		apiKey        *string
		wantStatus    int
		wantCode      string
	}{
		{name: "valid x-api-key alone", apiKey: strPtr("dev-secret"), wantStatus: http.StatusOK},
		{name: "valid bearer alone (unchanged)", authorization: strPtr("Bearer dev-secret"), wantStatus: http.StatusOK},
		{name: "unknown x-api-key", apiKey: strPtr("not-a-token"), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "valid bearer wins over a garbage x-api-key", authorization: strPtr("Bearer dev-secret"), apiKey: strPtr("garbage"), wantStatus: http.StatusOK},
		{name: "garbage bearer is not rescued by a valid x-api-key", authorization: strPtr("Bearer garbage"), apiKey: strPtr("dev-secret"), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "a non-bearer Authorization is not rescued by a valid x-api-key", authorization: strPtr("Basic Zm9vOmJhcg=="), apiKey: strPtr("dev-secret"), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "an empty Authorization header still counts as present", authorization: strPtr(""), apiKey: strPtr("dev-secret"), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "a Bearer prefix inside x-api-key is not special-cased", apiKey: strPtr("Bearer dev-secret"), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "empty x-api-key", apiKey: strPtr(""), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "whitespace x-api-key", apiKey: strPtr("   "), wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
		{name: "no credential at all", wantStatus: http.StatusUnauthorized, wantCode: "auth.invalid_token"},
	}
	for _, route := range anthropicXAPIKeyRoutes {
		for _, tc := range cases {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				srv, _, _ := newServiceScopeTestServer(t)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, anthropicCredentialRequest(route, tc.authorization, tc.apiKey))

				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if tc.wantCode != "" {
					if got := decodeErrorCode(t, rec.Body.Bytes()); got != tc.wantCode {
						t.Fatalf("error code = %q, want %q", got, tc.wantCode)
					}
				}
			})
		}
	}
}

// TestAnthropicRoutesApplyTheScopeGateToAnXAPIKeyToken: a token presented as
// x-api-key carries exactly the scopes it carries as a bearer. A token with
// neither gateway:use nor llm:invoke is refused with 403 auth.insufficient_scope on
// all five routes, and a service token (llm:invoke only) reaches the Messages and
// count_tokens routes but not /anthropic/v1/models (gateway:use only), exactly as
// with a bearer.
func TestAnthropicRoutesApplyTheScopeGateToAnXAPIKeyToken(t *testing.T) {
	for _, route := range anthropicXAPIKeyRoutes {
		t.Run(route.path+"/no inference scope", func(t *testing.T) {
			srv, tokens, _ := newServiceScopeTestServer(t)
			tokens.AddPlainToken(auth.Token{ID: "tok_admin_only", UserID: "usr_dev", Active: true, Scopes: []string{"admin"}}, "admin-only-secret")

			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, anthropicCredentialRequest(route, nil, strPtr("admin-only-secret")))

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403, body = %s", rec.Code, rec.Body.String())
			}
			if got := decodeErrorCode(t, rec.Body.Bytes()); got != "auth.insufficient_scope" {
				t.Fatalf("error code = %q, want auth.insufficient_scope", got)
			}
		})
		t.Run(route.path+"/service token", func(t *testing.T) {
			srv, tokens, _ := newServiceScopeTestServer(t)
			addServiceToken(tokens, "svc-secret", auth.Token{ID: "tok_svc", ServiceID: "svc_1", ServiceName: "Svc"})

			viaKey := httptest.NewRecorder()
			srv.ServeHTTP(viaKey, anthropicCredentialRequest(route, nil, strPtr("svc-secret")))
			viaBearer := httptest.NewRecorder()
			srv.ServeHTTP(viaBearer, anthropicCredentialRequest(route, strPtr("Bearer svc-secret"), nil))

			if viaKey.Code != viaBearer.Code {
				t.Fatalf("x-api-key status = %d, bearer status = %d: one token must get one answer (x-api-key body = %s)", viaKey.Code, viaBearer.Code, viaKey.Body.String())
			}
			want := http.StatusOK
			if route.path == "/anthropic/v1/models" {
				want = http.StatusForbidden
			}
			if viaKey.Code != want {
				t.Fatalf("status = %d, want %d, body = %s", viaKey.Code, want, viaKey.Body.String())
			}
		})
	}
}

// TestXAPIKeyIsNotAcceptedOutsideTheAnthropicRoutes: every other route stays
// bearer-only, so the gateway token as x-api-key is a 401 there even when it is
// valid.
func TestXAPIKeyIsNotAcceptedOutsideTheAnthropicRoutes(t *testing.T) {
	for _, route := range []anthropicRoute{
		{http.MethodPost, "/v1/chat/completions", `{"model":"qwen-coder","messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/responses", `{"model":"qwen-coder","input":"hi"}`},
		{http.MethodGet, "/v1/models", ""},
	} {
		t.Run(route.path, func(t *testing.T) {
			srv, _, _ := newServiceScopeTestServer(t)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, anthropicCredentialRequest(route, nil, strPtr("dev-secret")))

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (x-api-key is not a credential on %s), body = %s", rec.Code, route.path, rec.Body.String())
			}
			if got := decodeErrorCode(t, rec.Body.Bytes()); got != "auth.invalid_token" {
				t.Fatalf("error code = %q, want auth.invalid_token", got)
			}
		})
	}
}

// TestXAPIKeyResolvesThroughTheSQLStore: the x-api-key credential takes the same
// token-resolution path as a bearer, so the persistent store (the SQLStore that
// backs both SQLite and PostgreSQL) resolves it too, active and expiry checks
// included.
func TestXAPIKeyResolvesThroughTheSQLStore(t *testing.T) {
	ctx := context.Background()
	sqlStore := newLeaseSQLite(t)
	now := time.Now().UTC()
	if err := sqlStore.CreateUser(ctx, store.User{ID: "usr_sql", Email: "sql@example.test", DisplayName: "SQL", Role: "user", Status: store.UserStatusActive, PreferredLanguage: "en", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := sqlStore.CreatePlainToken(ctx, store.TokenRecord{ID: "tok_sql", UserID: "usr_sql", Name: "SQL", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now}, "sql-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	expired := now.Add(-time.Hour)
	if err := sqlStore.CreatePlainToken(ctx, store.TokenRecord{ID: "tok_sql_expired", UserID: "usr_sql", Name: "Expired", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, ExpiresAt: &expired, CreatedAt: now, UpdatedAt: now}, "expired-secret"); err != nil {
		t.Fatalf("CreatePlainToken(expired): %v", err)
	}
	srv := New(ServerDeps{Tokens: sqlStore})
	route := anthropicRoute{http.MethodPost, "/v1/messages/count_tokens", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`}

	for _, tc := range []struct {
		name string
		key  string
		want int
	}{
		{"active token", "sql-secret", http.StatusOK},
		{"expired token", "expired-secret", http.StatusUnauthorized},
		{"unknown token", "unknown-secret", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, anthropicCredentialRequest(route, nil, strPtr(tc.key)))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// headerRecordingUpstream is a stub upstream that records the header set of every
// request it receives and answers /v1/messages with a Messages SSE stream and
// /v1/chat/completions with a chat completion.
type headerRecordingUpstream struct {
	srv   *httptest.Server
	mu    sync.Mutex
	seen  []http.Header
	paths []string
}

func newHeaderRecordingUpstream(t *testing.T) *headerRecordingUpstream {
	t.Helper()
	up := &headerRecordingUpstream{}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		up.mu.Lock()
		up.seen = append(up.seen, r.Header.Clone())
		up.paths = append(up.paths, r.URL.Path)
		up.mu.Unlock()
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"up-model","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(up.srv.Close)
	return up
}

func (u *headerRecordingUpstream) headers() ([]http.Header, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]http.Header(nil), u.seen...), append([]string(nil), u.paths...)
}

// assertNoHeaderCarries fails when any header of any recorded upstream request
// carries secret, in any header and in any position of the value.
func assertNoHeaderCarries(t *testing.T, seen []http.Header, secret string) {
	t.Helper()
	if len(seen) == 0 {
		t.Fatal("the upstream saw no request")
	}
	for i, h := range seen {
		for name, vals := range h {
			for _, v := range vals {
				if strings.Contains(v, secret) {
					t.Fatalf("upstream request %d carries the inbound gateway token in header %s", i, name)
				}
			}
		}
	}
}

// newSelfHostedXAPIKeyServer seeds one self-hosted (vLLM) application at
// upstreamURL serving "up-model" on the Anthropic flavor in messagesMode, with its
// own upstream credential (appUpstreamToken, default Authorization: Bearer), served
// by the real OpenAI-compatible client.
func newSelfHostedXAPIKeyServer(t *testing.T, upstreamURL string, messagesMode routing.EndpointMode) *Server {
	t.Helper()
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now}, "dev-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	up, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", upstreamURL, err)
	}
	port, err := strconv.Atoi(up.Port())
	if err != nil {
		t.Fatalf("upstream port %q: %v", up.Port(), err)
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	ctx := context.Background()
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-up", Name: "Upstream", Domain: up.Hostname(), Provider: routing.ProviderVLLM, Endpoint: upstreamURL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-up", ServerID: "srv-up", Type: routing.ProviderVLLM, Port: port, Scheme: up.Scheme, APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, MessagesMode: messagesMode, APIToken: "plain:" + appUpstreamToken, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: "route-up", ApplicationID: "app-up", GatewayModelName: "up-model", AppModelName: "up-model", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-up", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	return New(ServerDeps{
		Tokens:   tokens,
		Usage:    recorder,
		Provider: provider.NewOpenAICompatibleClient(http.DefaultClient),
		Routes:   routeStore,
		Portal:   portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	})
}

const appUpstreamToken = "app-upstream-token"

// TestXAPIKeyGatewayTokenNeverReachesASelfHostedUpstream drives a Messages request
// authenticated by x-api-key through the real server to a self-hosted upstream, on
// the native passthrough and on the translate path. The upstream sees its own
// application credential as the bearer and nothing else: no x-api-key, and the
// inbound gateway token in no header at all.
func TestXAPIKeyGatewayTokenNeverReachesASelfHostedUpstream(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     routing.EndpointMode
		body     string
		wantPath string
	}{
		{"passthrough", routing.EndpointModePassthrough, `{"model":"up-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "/v1/messages"},
		{"translate", routing.EndpointModeTranslate, `{"model":"up-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, "/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newHeaderRecordingUpstream(t)
			srv := newSelfHostedXAPIKeyServer(t, up.srv.URL, tc.mode)

			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", "dev-secret")
			req.Header.Set("anthropic-version", "2023-06-01")
			req.Header.Set("anthropic-beta", "interleaved-thinking-2025-05-14")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
			}
			seen, paths := up.headers()
			if len(paths) != 1 || paths[0] != tc.wantPath {
				t.Fatalf("upstream paths = %v, want exactly [%s] (the %s path)", paths, tc.wantPath, tc.name)
			}
			assertNoHeaderCarries(t, seen, "dev-secret")
			for i, h := range seen {
				if got := h.Values("X-Api-Key"); len(got) != 0 {
					t.Fatalf("upstream request %d carries x-api-key %d time(s); the inbound header must not be forwarded", i, len(got))
				}
				if got := h.Get("Authorization"); got != "Bearer "+appUpstreamToken {
					t.Fatalf("upstream request %d Authorization is not the application's own credential", i)
				}
			}
		})
	}
}

// TestXAPIKeyGatewayTokenNeverReachesAnAnthropicVendorUpstream: the same through an
// Anthropic api-key vendor account on the native passthrough, whose upstream
// credential is itself an x-api-key. The upstream sees the account's opened key as
// its one x-api-key, and the inbound gateway token in no header.
func TestXAPIKeyGatewayTokenNeverReachesAnAnthropicVendorUpstream(t *testing.T) {
	stub := newAnthropicPlatformMessagesStub(t)
	stubURL, err := url.Parse(stub.srv.URL)
	if err != nil {
		t.Fatalf("parse stub URL: %v", err)
	}
	transport := &rewriteHostTransport{stub: stubURL}

	srv, routes, _ := newVendorAccountSettingsTestServer(t, true)
	cipher := newDispatchCipher(t)
	srv.Cipher = cipher
	srv.Provider = provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorAnthropic: provider.NewAnthropicClient(&http.Client{Transport: transport}),
	}, provider.NewMock())
	seedAPIKeyAnthropicAccount(t, routes, cipher, "usr_va_a", time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	enableVendorAccountsFlag(t, srv)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(apiKeyMessagesBody))
	req.Header.Set("x-api-key", vaOwnerSecret)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	assertAnthropicAPIKeyPassthroughWire(t, stub, rec.Body.Bytes(), apiKeyMessagesBody, "")
	if got := stub.gotHeader.Values("X-Api-Key"); len(got) != 1 || got[0] != apiKeyAnthropicPlainKey {
		t.Fatalf("upstream x-api-key has %d value(s); want exactly the account's opened key", len(got))
	}
	assertNoHeaderCarries(t, []http.Header{stub.gotHeader}, vaOwnerSecret)
}

// TestXAPIKeyIsRedactedInTheCapture: a capture stores the INBOUND request headers
// (buildCaptureInput), so a /v1/messages request authenticated by x-api-key must
// leave the gateway token out of the stored envelope: the header is kept with the
// redaction marker, and the secret appears nowhere in the captured request.
func TestXAPIKeyIsRedactedInTheCapture(t *testing.T) {
	cs := &fakeCaptureStore{}
	srv := newCaptureTestServer(t, provider.NewMock(), cs)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"qwen-coder","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "dev-secret")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	saved, ok := cs.last()
	if !ok {
		t.Fatal("no capture saved")
	}
	env := decryptCapture(t, saved.Blob)
	if v := env.ReqHeaders["X-Api-Key"]; len(v) != 1 || v[0] != redactedMarker {
		t.Fatalf("captured x-api-key = %v, want exactly the redaction marker", v)
	}
	assertNoHeaderCarries(t, []http.Header{env.ReqHeaders, env.TranslatedReqHeaders}, "dev-secret")
}
