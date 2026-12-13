// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	copilotDispatchAccountID = "acc_cp_dispatch"
	copilotDispatchBearer    = "tid=copilot-dispatch-bearer-DO-NOT-ECHO"
	// copilotDispatchHost is a real Copilot API host: the production host check
	// stays on, only the transport redirects the dial to the stub.
	copilotDispatchHost = "https://api.business.githubcopilot.com"

	copilotModelClaude = "claude-sonnet-4.5"
	copilotModelCodex  = "gpt-5-codex"
	copilotModelGemini = "gemini-2.5-pro"

	// The operator's editor/plugin version pair (vendor_copilot_editor_version).
	copilotDispatchVersions = "1.107.0/0.33.0"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// copilotUpstreamRequest is one request the Copilot stand-in received, with the
// scheme and host the gateway dialed (before the transport redirected it).
type copilotUpstreamRequest struct {
	dialed string
	path   string
	header http.Header
	body   []byte
}

// copilotUpstream is a stand-in for a Copilot API host that answers each of the
// three chat wires with a minimal valid reply, and a transport that sends every
// request to it whatever host it was addressed to.
type copilotUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []copilotUpstreamRequest
	// reply, when set (setReply), answers in place of the minimal replies below.
	reply http.HandlerFunc
}

func newCopilotUpstream(t *testing.T) *copilotUpstream {
	t.Helper()
	u := &copilotUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, copilotUpstreamRequest{dialed: r.Header.Get("X-Test-Dialed"), path: r.URL.Path, header: r.Header.Clone(), body: body})
		reply := u.reply
		u.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case routing.CopilotEndpointMessages:
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		case routing.CopilotEndpointResponses:
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
		case routing.CopilotEndpointChat:
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// setReply makes reply answer every later request.
func (u *copilotUpstream) setReply(reply http.HandlerFunc) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reply = reply
}

func (u *copilotUpstream) requests() []copilotUpstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]copilotUpstreamRequest(nil), u.reqs...)
}

// dialRecordingTransport redirects every request to the stub and stamps the
// scheme and host the gateway addressed onto a test header the stub records.
type dialRecordingTransport struct{ stub *url.URL }

func (rt dialRecordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("X-Test-Dialed", r.URL.Scheme+"://"+r.URL.Host)
	r2.URL.Scheme, r2.URL.Host = rt.stub.Scheme, rt.stub.Host
	return http.DefaultTransport.RoundTrip(r2)
}

// copilotDispatchE2E is a real *Server whose resolver finds the owner's Copilot
// account and whose provider clients reach the Copilot stand-in through the
// redirecting transport: only the destination is faked.
type copilotDispatchE2E struct {
	srv    *Server
	routes *routing.MemoryStore
	up     *copilotUpstream
}

func newCopilotDispatchE2E(t *testing.T, ts vendorauth.TokenSet, exchange vendorauth.CopilotEndpoints) *copilotDispatchE2E {
	t.Helper()
	up := newCopilotUpstream(t)
	stubURL, err := url.Parse(up.srv.URL)
	if err != nil {
		t.Fatalf("parse stub URL: %v", err)
	}
	client := &http.Client{Transport: dialRecordingTransport{stub: stubURL}}

	srv, routes, _ := newVendorAccountSettingsTestServer(t, true)
	cipher := newDispatchCipher(t)
	srv.Cipher = cipher
	srv.vendorCopilotEndpoints = exchange
	srv.Provider = provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderVendorAnthropic:          provider.NewAnthropicClient(client),
		routing.ProviderVendorOpenAISubscription: provider.NewOpenAIResponsesClient(client),
		routing.ProviderVendorOpenAI:             provider.NewOpenAICompatibleClient(client),
	}, provider.NewMock())

	sealed, err := vendorauth.SealTokenSet(cipher, false, ts)
	if err != nil {
		t.Fatalf("SealTokenSet: %v", err)
	}
	now := time.Now().UTC()
	ctx := context.Background()
	if err := routes.CreateVendorAccount(ctx, routing.VendorAccount{
		ID: copilotDispatchAccountID, OwnerUserID: "usr_va_a", Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "Copilot", Status: routing.VendorAccountStatusActive, OAuthTokens: sealed, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateVendorAccount: %v", err)
	}
	if err := routes.SetVendorAccountModels(ctx, copilotDispatchAccountID, []routing.VendorAccountModel{
		{AccountID: copilotDispatchAccountID, GatewayModel: copilotModelClaude, UpstreamModel: copilotModelClaude, APIFlavor: routing.APIFlavorAnthropic, Endpoints: []string{routing.CopilotEndpointMessages, routing.CopilotEndpointChat}},
		{AccountID: copilotDispatchAccountID, GatewayModel: copilotModelCodex, UpstreamModel: copilotModelCodex, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
		{AccountID: copilotDispatchAccountID, GatewayModel: copilotModelGemini, UpstreamModel: copilotModelGemini, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointChat}},
	}); err != nil {
		t.Fatalf("SetVendorAccountModels: %v", err)
	}
	enableVendorAccountsFlag(t, srv)
	if rec := vaDo(t, srv, http.MethodPut, "/api/system/settings", vaSystemSecret, `{"vendor_copilot_editor_version":"`+copilotDispatchVersions+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("set copilot versions = %d: %s", rec.Code, rec.Body.String())
	}
	return &copilotDispatchE2E{srv: srv, routes: routes, up: up}
}

func freshCopilotTokens() vendorauth.TokenSet {
	return vendorauth.TokenSet{
		GitHubToken: copilotRefreshGitHubToken, AccessToken: copilotDispatchBearer, APIHost: copilotDispatchHost,
		ExpiresAt: time.Now().Add(25 * time.Minute), PlanType: "copilot_for_business_seat",
	}
}

// post drives the whole gateway with the owner's bearer, plus whatever headers
// the client adds.
func (e *copilotDispatchE2E) post(t *testing.T, path, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+vaOwnerSecret)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

// withModel returns the JSON object body with its model set to model.
func withModel(t *testing.T, body, model string) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatalf("fixture not JSON: %v", err)
	}
	obj["model"] = model
	out, _ := json.Marshal(obj)
	return string(out)
}

// assertCopilotWire checks the one upstream request a Copilot dispatch sent: the
// account's host and the wire's path, the Copilot bearer as the only credential,
// the static headers at the operator's versions, a UUID request id, the
// initiator, and no ChatGPT account header.
func assertCopilotWire(t *testing.T, got copilotUpstreamRequest, wantPath, wantInitiator string) {
	t.Helper()
	if got.dialed != copilotDispatchHost {
		t.Fatalf("dialed %q, want the account's host %q", got.dialed, copilotDispatchHost)
	}
	if got.path != wantPath {
		t.Fatalf("upstream path = %q, want %q", got.path, wantPath)
	}
	want := map[string]string{
		"Authorization":          "Bearer " + copilotDispatchBearer,
		"Copilot-Integration-Id": "vscode-chat",
		"Editor-Version":         "vscode/1.107.0",
		"Editor-Plugin-Version":  "copilot-chat/0.33.0",
		"User-Agent":             "GitHubCopilotChat/0.33.0",
		"Openai-Intent":          "conversation-panel",
		"X-Initiator":            wantInitiator,
	}
	for name, value := range want {
		if vals := got.header.Values(name); len(vals) != 1 || vals[0] != value {
			t.Fatalf("%s = %q, want exactly [%q]", name, vals, value)
		}
	}
	if vals := got.header.Values("X-Request-Id"); len(vals) != 1 || !uuidV4.MatchString(vals[0]) {
		t.Fatalf("X-Request-Id = %q, want one UUID", vals)
	}
	if vals := got.header.Values("Chatgpt-Account-Id"); len(vals) != 0 {
		t.Fatalf("Chatgpt-Account-Id = %q, want none on a Copilot request", vals)
	}
	for name, vals := range got.header {
		for _, v := range vals {
			if strings.Contains(v, copilotRefreshGitHubToken) || strings.Contains(v, vaOwnerSecret) {
				t.Fatalf("header %s carries the GitHub token or the client's gateway bearer", name)
			}
		}
	}
}

// TestCopilotDispatchHeadersAndHost: a Messages passthrough of a tool-result
// turn reaches POST {host}/v1/messages with the Copilot bearer and headers and
// X-Initiator agent; the client's anthropic-beta is forwarded, its own
// X-Initiator and Copilot-Integration-Id are not. Each upstream request gets a
// fresh X-Request-Id.
func TestCopilotDispatchHeadersAndHost(t *testing.T) {
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	clientHeaders := map[string]string{
		"anthropic-beta":         "client-beta-1",
		"X-Initiator":            "user",
		"Copilot-Integration-Id": "client-forged",
		"X-Request-Id":           "client-request-id",
	}
	body := withModel(t, initMessagesToolResult, copilotModelClaude)
	for i := 0; i < 2; i++ {
		rec := e.post(t, "/v1/messages", body, clientHeaders)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), copilotDispatchBearer) {
			t.Fatal("the Copilot bearer leaked into the response")
		}
	}
	reqs := e.up.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(reqs))
	}
	for _, r := range reqs {
		assertCopilotWire(t, r, "/v1/messages", copilotInitiatorAgent)
		if got := r.header.Values("anthropic-beta"); len(got) != 1 || got[0] != "client-beta-1" {
			t.Fatalf("anthropic-beta = %q, want the client's [client-beta-1]", got)
		}
		var sent map[string]any
		if err := json.Unmarshal(r.body, &sent); err != nil || sent["model"] != copilotModelClaude {
			t.Fatalf("upstream body = %s, want the client's with the upstream model", r.body)
		}
	}
	if reqs[0].header.Get("X-Request-Id") == reqs[1].header.Get("X-Request-Id") {
		t.Fatal("two upstream requests share one X-Request-Id")
	}

	// A plain user turn is initiated by the user.
	rec := e.post(t, "/v1/messages", withModel(t, initMessagesUserText, copilotModelClaude), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	reqs = e.up.requests()
	assertCopilotWire(t, reqs[len(reqs)-1], "/v1/messages", copilotInitiatorUser)
}

// TestCopilotDispatchResponsesBarePath: a Codex Responses passthrough reaches
// the bare /responses on the account's host, without the ChatGPT account header
// an OpenAI subscription sends.
func TestCopilotDispatchResponsesBarePath(t *testing.T) {
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	rec := e.post(t, "/v1/responses", withModel(t, initResponsesToolOutputThenContext, copilotModelCodex), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	reqs := e.up.requests()
	if len(reqs) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(reqs))
	}
	assertCopilotWire(t, reqs[0], "/responses", copilotInitiatorAgent)
}

// TestCopilotDispatchChatNoV1: a chat-completions row is called at
// {host}/chat/completions (no /v1), by translate, with the initiator read from
// the neutral request.
func TestCopilotDispatchChatNoV1(t *testing.T) {
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	for _, tc := range []struct {
		body, want string
	}{
		{initChatToolLast, copilotInitiatorAgent},
		{initChatUserLast, copilotInitiatorUser},
	} {
		rec := e.post(t, "/v1/chat/completions", withModel(t, tc.body, copilotModelGemini), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		reqs := e.up.requests()
		assertCopilotWire(t, reqs[len(reqs)-1], "/chat/completions", tc.want)
	}
	// Streamed too: the stream session carries the initiator as well.
	rec := e.post(t, "/v1/chat/completions", withModel(t, strings.Replace(initChatToolLast, `{"model":"m",`, `{"model":"m","stream":true,`, 1), copilotModelGemini), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream status = %d, body = %s", rec.Code, rec.Body.String())
	}
	reqs := e.up.requests()
	if len(reqs) != 3 {
		t.Fatalf("upstream requests = %d, want 3", len(reqs))
	}
	assertCopilotWire(t, reqs[2], "/chat/completions", copilotInitiatorAgent)
}

// TestCopilotDispatchFailsClosedWithoutHost: when the bearer cannot be resolved
// (a rejected re-exchange, or a stored host that is not a Copilot host) nothing
// is dialed -- no request carries credentials anywhere -- and the client gets a
// deliberate provider.unavailable naming the account's credentials, on both the
// passthrough and the translate path.
func TestCopilotDispatchFailsClosedWithoutHost(t *testing.T) {
	stale := freshCopilotTokens()
	stale.ExpiresAt = time.Now().Add(time.Minute) // inside the refresh buffer: re-exchanged
	foreign := freshCopilotTokens()
	foreign.APIHost = "https://evil.test"

	for name, tc := range map[string]struct {
		ts            vendorauth.TokenSet
		exchange      int
		wantReconnect bool
	}{
		"rejected exchange": {stale, http.StatusUnauthorized, true},
		"foreign host":      {foreign, http.StatusInternalServerError, false},
	} {
		for _, call := range []struct{ path, body string }{
			{"/v1/messages", initMessagesToolResult},   // passthrough
			{"/v1/chat/completions", initChatUserLast}, // translate
		} {
			model := copilotModelClaude
			if call.path == "/v1/chat/completions" {
				model = copilotModelGemini
			}
			t.Run(name+call.path, func(t *testing.T) {
				ex := newCopilotExchangeEndpoint(t, tc.exchange, `{"message":"nope"}`)
				e := newCopilotDispatchE2E(t, tc.ts, ex.endpoints())
				rec := e.post(t, call.path, withModel(t, call.body, model), nil)
				if rec.Code != http.StatusBadGateway {
					t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
				}
				var env struct {
					Error struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("error body not JSON: %s", rec.Body.String())
				}
				if env.Error.Code != "provider.unavailable" || !strings.Contains(env.Error.Message, "credentials") {
					t.Fatalf("error = %+v, want provider.unavailable naming the account's credentials", env.Error)
				}
				if strings.Contains(rec.Body.String(), "protocol scheme") || strings.Contains(rec.Body.String(), copilotDispatchBearer) {
					t.Fatalf("error body = %s, want the deliberate refusal only", rec.Body.String())
				}
				if reqs := e.up.requests(); len(reqs) != 0 {
					t.Fatalf("the upstream received %d request(s); want none without a validated host", len(reqs))
				}
				acc, err := e.routes.VendorAccountByID(context.Background(), copilotDispatchAccountID)
				if err != nil {
					t.Fatal(err)
				}
				if gotReconnect := acc.Status == routing.VendorAccountStatusNeedsReconnect; gotReconnect != tc.wantReconnect {
					t.Fatalf("account status = %q, want needs_reconnect=%v", acc.Status, tc.wantReconnect)
				}
			})
		}
	}
}

// TestCopilotTargetCarriesNoBearerWithoutHost: at the context level, a Copilot
// target whose bearer cannot be resolved carries neither a bearer nor an
// endpoint override -- even when the incoming context already held both from an
// earlier dispatch -- and the multiplexer refuses it before any client is
// called.
func TestCopilotTargetCarriesNoBearerWithoutHost(t *testing.T) {
	foreign := freshCopilotTokens()
	foreign.APIHost = "https://evil.test"
	s, _ := newCopilotRefreshServer(t, foreign, newCopilotExchangeEndpoint(t, http.StatusInternalServerError, `{}`).endpoints())
	target := routing.Target{
		Provider: routing.ProviderVendorOpenAI, Model: "m", Subscription: true, Vendor: routing.VendorGitHubCopilot,
		VendorAccountID: "acc_cp", OpenAIPathPrefix: routing.OpenAIPathPrefixNone, Timeout: 5 * time.Second,
		ExtraHeaders: routing.CopilotStaticHeaders(),
	}
	prior := provider.WithUpstreamAuthEndpoint(provider.WithUpstreamAuth(context.Background(), "", "stale-bearer"), copilotDispatchHost)
	ctx := s.upstreamAuthCtx(prior, target)
	if auth, ok := provider.UpstreamAuthFrom(ctx); ok && (auth.Token != "" || auth.Endpoint != "") {
		t.Fatalf("an unresolved Copilot target carries credentials: token set=%v endpoint=%q", auth.Token != "", auth.Endpoint)
	}
	var called bool
	mux := provider.NewMultiplexer(map[string]provider.Client{routing.ProviderVendorOpenAI: clientFunc(func() { called = true })}, nil)
	if _, err := mux.Complete(ctx, target, dispatchReq()); err == nil || called {
		t.Fatalf("Complete = %v (client called %v), want a refusal before the client", err, called)
	}
}

// clientFunc is a provider.Client that only reports it was called.
type clientFunc func()

func (f clientFunc) Complete(context.Context, routing.Target, inference.Request) (provider.Response, error) {
	f()
	return provider.Response{}, nil
}

// TestOpenAISubscriptionStillGetsAccountHeader: an OpenAI subscription target
// keeps its chatgpt-account-id, and a Copilot target over the same Responses
// provider kind never gets one.
func TestOpenAISubscriptionStillGetsAccountHeader(t *testing.T) {
	cipher := newDispatchCipher(t)
	store := routing.NewMemoryStore()
	seedSubscriptionAccount(t, store, cipher, "acc_sub_oai", routing.VendorOpenAI, vendorauth.TokenSet{
		AccessToken: "live-access", RefreshToken: "live-refresh", ExpiresAt: time.Now().Add(time.Hour), AccountID: "acct-oai-1", PlanType: "pro",
	})
	seedSubscriptionAccount(t, store, cipher, "acc_cp", routing.VendorGitHubCopilot, freshCopilotTokens())
	s := &Server{Cipher: cipher, Routes: store}

	auth, ok := provider.UpstreamAuthFrom(s.upstreamAuthCtx(context.Background(), openAISubscriptionTarget("acc_sub_oai", "https://chatgpt.com/backend-api/codex")))
	if !ok || auth.ExtraHeaders["chatgpt-account-id"] != "acct-oai-1" || auth.Token != "live-access" {
		t.Fatalf("OpenAI subscription auth: ok=%v account header=%q", ok, auth.ExtraHeaders["chatgpt-account-id"])
	}
	if auth.Endpoint != "" {
		t.Fatalf("an OpenAI subscription target got an endpoint override %q", auth.Endpoint)
	}

	copilot := routing.Target{
		Provider: routing.ProviderVendorOpenAISubscription, Vendor: routing.VendorGitHubCopilot, Subscription: true,
		VendorAccountID: "acc_cp", ExtraHeaders: routing.CopilotStaticHeaders(),
	}
	auth, ok = provider.UpstreamAuthFrom(s.upstreamAuthCtx(context.Background(), copilot))
	if !ok || auth.Token != copilotDispatchBearer || auth.Endpoint != copilotDispatchHost {
		t.Fatalf("Copilot auth: ok=%v endpoint=%q", ok, auth.Endpoint)
	}
	for k := range auth.ExtraHeaders {
		if strings.EqualFold(k, "chatgpt-account-id") {
			t.Fatal("a Copilot target carries chatgpt-account-id")
		}
	}
}
