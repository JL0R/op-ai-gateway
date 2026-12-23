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

// completionsUpstream is a stub FIM upstream: it records every call's path and
// body and answers each with status and body.
type completionsUpstream struct {
	mu     sync.Mutex
	paths  []string
	bodies []string
}

func (u *completionsUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.paths)
}

func (u *completionsUpstream) last(t *testing.T) (path string, body map[string]any, raw string) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.paths) == 0 {
		t.Fatal("the upstream was never called")
	}
	raw = u.bodies[len(u.bodies)-1]
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("upstream body %s does not parse: %v", raw, err)
	}
	return u.paths[len(u.paths)-1], body, raw
}

func newCompletionsUpstream(t *testing.T, status int, answer string) (*httptest.Server, *completionsUpstream) {
	t.Helper()
	rec := &completionsUpstream{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.Method+" "+r.URL.Path)
		rec.bodies = append(rec.bodies, string(b))
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(up.Close)
	return up, rec
}

// completionsFixture describes the one application and mapping
// newCompletionsTestServer seeds: the application type, the runtime spec type
// of a server_agent application ("" for none), and the mapping's capability
// rows; specFlavors are the spec's stored flavors (nil: none stored, which
// the chat route serves).
type completionsFixture struct {
	appType     string
	specType    string
	specFlavors []string
	caps        []routing.CapabilityRow
}

// fimYes is a manual fim:yes verdict row.
func fimYes() []routing.CapabilityRow {
	return []routing.CapabilityRow{{Capability: routing.CapabilityFIM, Verdict: routing.CapabilityYes, Source: "manual", CheckedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}}
}

// newCompletionsTestServer seeds one application of f.appType at upstreamURL
// with the mapping coder -> qwen-coder-upstream and f.caps, and wires the
// production provider set (Ollama's own client for ollama, the
// OpenAI-compatible one for the rest), so the relay makes a real HTTP call.
func newCompletionsTestServer(t *testing.T, upstreamURL string, f completionsFixture) *Server {
	t.Helper()
	srv, _ := newCompletionsTestServerWithDirectory(t, upstreamURL, f)
	return srv
}

// newCompletionsTestServerWithDirectory is newCompletionsTestServer that also
// returns the memory directory behind its token store and portal, for a test
// that seeds users or tokens of its own.
func newCompletionsTestServerWithDirectory(t *testing.T, upstreamURL string, f completionsFixture) (*Server, *portal.MemoryDirectory) {
	t.Helper()
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Status: store.TokenStatusActive, Scopes: `["gateway:use","admin"]`, CreatedAt: now, UpdatedAt: now}, "dev-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	ctx := context.Background()
	up, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", upstreamURL, err)
	}
	port, err := strconv.Atoi(up.Port())
	if err != nil {
		t.Fatalf("upstream port %q: %v", up.Port(), err)
	}
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-fim", Name: "FIM Upstream", Domain: up.Hostname(), Provider: f.appType, Endpoint: upstreamURL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-fim", ServerID: "srv-fim", Type: f.appType, Port: port, Scheme: up.Scheme, APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: "route-fim", ApplicationID: "app-fim", GatewayModelName: "coder", AppModelName: "qwen-coder-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if len(f.caps) > 0 {
		if err := routeStore.UpsertMappingCapabilities(ctx, "route-fim", f.caps); err != nil {
			t.Fatalf("UpsertMappingCapabilities: %v", err)
		}
	}
	if f.specType != "" {
		if err := routeStore.UpsertRuntimeSpec(ctx, routing.RuntimeSpec{ID: "spec-fim", MappingID: "route-fim", Type: f.specType, APIFlavors: f.specFlavors, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("UpsertRuntimeSpec: %v", err)
		}
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-fim", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	openAICompatible := provider.NewOpenAICompatibleClient(http.DefaultClient)
	prov := provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderOllama:      provider.NewOllamaClient(http.DefaultClient),
		routing.ProviderLlamaCPP:    openAICompatible,
		routing.ProviderLlamaSwap:   openAICompatible,
		routing.ProviderVLLM:        openAICompatible,
		routing.ProviderServerAgent: openAICompatible,
	}, openAICompatible)
	return New(ServerDeps{
		Tokens:   tokens,
		Usage:    recorder,
		Provider: prov,
		Routes:   routeStore,
		Portal:   portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	}), directory
}

// postCompletions posts body to /v1/completions with the fixture's bearer.
func postCompletions(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	return postImagesWithHeaders(t, srv, "/v1/completions", body, map[string]string{"Authorization": "Bearer dev-secret"})
}

const (
	completionsRequestBody = `{"model":"coder","prompt":"func add(a, b int) int {\n\treturn","suffix":"\n}","max_tokens":64,"temperature":0.2,"stop":["\n\n"],"n":3}`
	infillAnswerBody       = `{"content":" a + b","stop_type":"eos","stopped_eos":true,"tokens_evaluated":12,"tokens_predicted":4}`
	ollamaGenerateAnswer   = `{"model":"qwen-coder-upstream","created_at":"2026-12-14T12:00:00Z","response":" a + b","done":true,"done_reason":"stop","prompt_eval_count":12,"eval_count":4}`
)

// requireTextCompletion fails unless rec is a 200 OpenAI text_completion for
// the client's model coder with text " a + b" and the gateway's cmpl- id.
func requireTextCompletion(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != jsonContentType {
		t.Fatalf("Content-Type = %q, want %q", ct, jsonContentType)
	}
	var got struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		Model   string `json:"model"`
		Choices []struct {
			Text         string `json:"text"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer %s does not parse: %v", rec.Body.String(), err)
	}
	if !strings.HasPrefix(got.ID, "cmpl-req_") || got.Object != "text_completion" || got.Model != "coder" || got.Created < time.Now().Add(-time.Minute).Unix() {
		t.Fatalf("answer = %s, want a text_completion with a cmpl-req_ id, model coder and a current created", rec.Body.String())
	}
	if len(got.Choices) != 1 || got.Choices[0].Text != " a + b" || got.Choices[0].FinishReason != "stop" {
		t.Fatalf("choices = %+v", got.Choices)
	}
	if got.Usage.PromptTokens != 12 || got.Usage.CompletionTokens != 4 || got.Usage.TotalTokens != 16 {
		t.Fatalf("usage = %+v, want 12/4/16", got.Usage)
	}
}

// requireCompletionsRow fails unless the last usage row is a successful
// /v1/completions call to providerPath with 12/4 tokens.
func requireCompletionsRow(t *testing.T, srv *Server, providerPath string) {
	t.Helper()
	got := lastUsageEvent(t, srv)
	if got.ReqPath != "/v1/completions" || got.ProviderPath != providerPath || got.APIFlavor != apiFlavorOpenAICompletions || got.Status != "success" || got.HTTPStatus != http.StatusOK {
		t.Fatalf("row = %+v, want a success row of /v1/completions with provider_path %s", got, providerPath)
	}
	if got.InputTokens != 12 || got.OutputTokens != 4 || got.TotalTokens != 16 || got.BillingUnit != usage.BillingUnitTokens {
		t.Fatalf("row tokens = %d/%d/%d unit %q, want 12/4/16 tokens", got.InputTokens, got.OutputTokens, got.TotalTokens, got.BillingUnit)
	}
	if got.Host != "srv-fim" || got.RouteID != "route-fim" || got.ProviderModel != "qwen-coder-upstream" {
		t.Fatalf("row host/route/provider model = %q/%q/%q", got.Host, got.RouteID, got.ProviderModel)
	}
}

func TestCompletionsInferenceShape(t *testing.T) {
	got := completionsInferenceShape("coder")
	if got.apiFlavor != apiFlavorOpenAICompletions || got.endpoint != endpointCompletions || got.model != "coder" || got.stream ||
		len(got.requiredCapabilities) != 1 || got.requiredCapabilities[0] != routing.CapabilityFIM {
		t.Fatalf("shape = %+v", got)
	}
	if routing.NormalizeAPIFlavor(apiFlavorOpenAICompletions) != routing.APIFlavorOpenAI {
		t.Fatalf("%s folds to %q, want the coarse openai flavor", apiFlavorOpenAICompletions, routing.NormalizeAPIFlavor(apiFlavorOpenAICompletions))
	}
}

// Every kind routing admits for fim has a wire, and no other kind has one: the
// gate and the dispatch cannot drift.
func TestCompletionsWireCoversExactlyTheFIMKinds(t *testing.T) {
	for _, kind := range []string{routing.ProviderLlamaCPP, routing.ProviderLlamaSwap, routing.ProviderOllama, routing.ProviderVLLM, routing.ProviderLiteLLM, routing.ProviderStrata, "custom", routing.ProviderServerAgent} {
		_, ok := completionsWireFor(routing.Target{Provider: kind})
		if ok != routing.KindServesFIM(kind) {
			t.Fatalf("kind %s: wire = %v, KindServesFIM = %v", kind, ok, routing.KindServesFIM(kind))
		}
	}
	for kind := range routing.FIMKinds {
		if _, ok := completionsWireFor(routing.Target{Provider: kind}); !ok {
			t.Fatalf("fim kind %s has no completions wire", kind)
		}
	}
}

func TestCompletionsRelaysToInfill(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	requireTextCompletion(t, rec)
	path, _, raw := calls.last(t)
	if path != "POST /infill" {
		t.Fatalf("upstream call = %s, want POST /infill", path)
	}
	want := `{"input_prefix":"func add(a, b int) int {\n\treturn","input_suffix":"\n}","n_predict":64,"temperature":0.2,"stop":["\n\n"],"stream":false,"model":"qwen-coder-upstream"}`
	if raw != want {
		t.Fatalf("upstream body = %s\nwant            %s", raw, want)
	}
	requireCompletionsRow(t, srv, "/infill")
}

func TestCompletionsRelaysToLlamaSwapInfillWithModel(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaSwap, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	requireTextCompletion(t, rec)
	path, body, _ := calls.last(t)
	if path != "POST /infill" || body["model"] != "qwen-coder-upstream" || body["input_prefix"] != "func add(a, b int) int {\n\treturn" {
		t.Fatalf("upstream call = %s %v, want POST /infill naming the provider model", path, body)
	}
	requireCompletionsRow(t, srv, "/infill")
}

func TestCompletionsRelaysToOllamaGenerate(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, ollamaGenerateAnswer)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderOllama, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	requireTextCompletion(t, rec)
	path, _, raw := calls.last(t)
	if path != "POST /api/generate" {
		t.Fatalf("upstream call = %s, want POST /api/generate", path)
	}
	want := `{"model":"qwen-coder-upstream","prompt":"func add(a, b int) int {\n\treturn","suffix":"\n}","stream":false,"options":{"num_predict":64,"temperature":0.2,"stop":["\n\n"]}}`
	if raw != want {
		t.Fatalf("upstream body = %s\nwant            %s", raw, want)
	}
	requireCompletionsRow(t, srv, "/api/generate")
}

// An agent-launched Ollama child whose /api/show probe reported insert is
// served without a manual verdict (routing.SatisfiesFIM's derivation).
func TestCompletionsRelaysToAgentOllamaChildWithDerivedFIM(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, ollamaGenerateAnswer)
	insert := []routing.CapabilityRow{{Capability: routing.CapabilityOllamaInsert, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceOllamaAPIShow, CheckedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}}
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderServerAgent, specType: string(routing.RuntimeSpecTypeOllama), caps: insert})

	rec := postCompletions(t, srv, completionsRequestBody)

	requireTextCompletion(t, rec)
	if path, body, _ := calls.last(t); path != "POST /api/generate" || body["stream"] != false {
		t.Fatalf("upstream call = %s %v, want POST /api/generate with stream false", path, body)
	}
	requireCompletionsRow(t, srv, "/api/generate")
}

func TestCompletionsRelaysThroughServerAgent(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderServerAgent, specType: string(routing.RuntimeSpecTypeLlamaCpp), caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	requireTextCompletion(t, rec)
	if path, _, _ := calls.last(t); path != "POST /infill" {
		t.Fatalf("upstream call = %s, want POST /infill", path)
	}
	requireCompletionsRow(t, srv, "/infill")
}

// A child whose spec narrows it to images serves no text, so no FIM either:
// the text dispatch's own refusal.
func TestCompletionsRefusesAnAgentChildWhoseSpecServesNoText(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderServerAgent, specType: string(routing.RuntimeSpecTypeLlamaCpp), specFlavors: []string{routing.APIFlavorOpenAIImages}, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "routing.no_model_route")
	if calls.calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls.calls())
	}
	requireRefusalAttributedTo(t, lastUsageEvent(t, srv), "srv-fim", "route-fim")
}

func TestCompletionsRefusesIncapableModel(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "routing.model_not_capable")
	if calls.calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls.calls())
	}
	got := lastUsageEvent(t, srv)
	if got.ErrorCode != "routing.model_not_capable" || got.Status != "error" || got.HTTPStatus != http.StatusNotFound || got.ReqPath != "/v1/completions" || got.APIFlavor != apiFlavorOpenAICompletions {
		t.Fatalf("row = %+v, want a model_not_capable 404 row", got)
	}
	requireRefusalUnattributed(t, got)
}

func TestCompletionsRefusesAnUnknownModel(t *testing.T) {
	up, _ := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, `{"model":"nope","prompt":"x"}`)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "routing.no_model_route")
}

// A fim:yes row on a kind with no FIM wire (written before the mapping write
// check, or straight into the store) is refused after the resolve rather than
// sent an /infill it cannot serve; the row names the refusing target.
func TestCompletionsRefusesFIMVerdictOnAnUnservedKind(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderVLLM, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "routing.model_not_capable")
	if calls.calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls.calls())
	}
	got := lastUsageEvent(t, srv)
	if got.ErrorCode != "routing.model_not_capable" || got.HTTPStatus != http.StatusNotFound || got.ProviderPath != "" {
		t.Fatalf("row = %+v, want a model_not_capable 404 row without a provider path", got)
	}
	requireRefusalAttributedTo(t, got, "srv-fim", "route-fim")
}

func TestCompletionsUpstreamErrorKeepsStatus(t *testing.T) {
	up, _ := newCompletionsUpstream(t, http.StatusNotImplemented, `{"error":{"code":501,"message":"Infill is not supported by this model","type":"not_supported_error"}}`)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), codeCompletionsUpstreamError)
	if !strings.Contains(rec.Body.String(), "Infill is not supported by this model") {
		t.Fatalf("body = %s, want the upstream's message", rec.Body.String())
	}
	got := lastUsageEvent(t, srv)
	if got.HTTPStatus != http.StatusNotImplemented || got.Status != "error" || got.ErrorCode != "upstream.501" || got.ProviderPath != "/infill" {
		t.Fatalf("row = %+v, want an upstream.501 error row on /infill", got)
	}
}

// Ollama states its errors as a plain string; the envelope carries it too.
func TestCompletionsOllamaUpstreamErrorKeepsItsMessage(t *testing.T) {
	up, _ := newCompletionsUpstream(t, http.StatusBadRequest, `{"error":"model does not support insert"}`)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderOllama, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), codeCompletionsUpstreamError)
	if !strings.Contains(rec.Body.String(), "model does not support insert") {
		t.Fatalf("body = %s, want the upstream's message", rec.Body.String())
	}
}

// A 2xx the translator cannot read is the gateway's 502, never relayed raw.
func TestCompletionsUnreadableAnswerIs502(t *testing.T) {
	up, _ := newCompletionsUpstream(t, http.StatusOK, `{"unexpected":true}`)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, completionsRequestBody)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), codeCompletionsUpstreamError)
	if got := lastUsageEvent(t, srv); got.HTTPStatus != http.StatusBadGateway || got.Status != "error" || got.ProviderPath != "/infill" {
		t.Fatalf("row = %+v, want a 502 error row on /infill", got)
	}
}

func TestCompletionsRejectsStreamTrue(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, `{"model":"coder","prompt":"x","stream":true}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "completions.stream_unsupported")
	if calls.calls() != 0 || len(srv.Usage.All()) != 0 {
		t.Fatalf("upstream calls = %d, rows = %d, want none", calls.calls(), len(srv.Usage.All()))
	}
}

func TestCompletionsRejectsAPromptArray(t *testing.T) {
	up, _ := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postCompletions(t, srv, `{"model":"coder","prompt":["x"]}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "completions.prompt_required")
}

func TestCompletionsBodyLimit(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	big := `{"model":"coder","prompt":"` + strings.Repeat("a", completionsBodyLimit) + `"}`
	rec := postCompletions(t, srv, big)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	requireErrorCode(t, rec.Body.String(), "request.body_too_large")
	if calls.calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls.calls())
	}
}

func TestCompletionsRefusesSessionCookie(t *testing.T) {
	srv, dir := newChatTestServer(t)
	seedLoginUser(t, dir, "usr_fim", "fim@example.test", "password-1", "user")
	cookie := loginCookie(t, srv, "fim@example.test", "password-1")

	for _, path := range []string{"/v1/completions", "/openai/v1/completions"} {
		rec := postImagesWithHeaders(t, srv, path, completionsRequestBody,
			map[string]string{"Cookie": cookie.Name + "=" + cookie.Value, csrfHeaderName: "1"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401 from a real session cookie: %s", path, rec.Code, rec.Body.String())
		}
	}
}

// The alias route is the same handler: a bearer is served there, and neither
// route takes the internal loopback pair or no credential at all.
func TestCompletionsAliasRouteSharesTheAuth(t *testing.T) {
	up, calls := newCompletionsUpstream(t, http.StatusOK, infillAnswerBody)
	srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderLlamaCPP, caps: fimYes()})

	rec := postImagesWithHeaders(t, srv, "/openai/v1/completions", completionsRequestBody, map[string]string{"Authorization": "Bearer dev-secret"})
	requireTextCompletion(t, rec)
	if calls.calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.calls())
	}

	for _, path := range []string{"/v1/completions", "/openai/v1/completions"} {
		for name, hdr := range map[string]map[string]string{
			"no credential":     nil,
			"internal loopback": {internalAuthHeaderName: "s3cret", internalUserHeaderName: "usr_dev"},
		} {
			rec := postImagesWithHeaders(t, srv, path, completionsRequestBody, hdr)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s with %s: status = %d, want 401", path, name, rec.Code)
			}
		}
	}
	if calls.calls() != 1 {
		t.Fatalf("upstream calls = %d, want still 1", calls.calls())
	}
}

func TestCompletionsRejectsAGet(t *testing.T) {
	srv := NewTestServer()
	req := httptest.NewRequest(http.MethodGet, "/v1/completions", nil)
	req.Header.Set("Authorization", "Bearer dev-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

// An Ollama application whose /v1/responses or /v1/messages mode is
// passthrough is relayed natively to Ollama's own endpoint of the same path
// (Ollama serves both): the client's body with only the model mapped, the
// upstream's status and body back verbatim, and an ok usage row whose
// provider_path is that path. Before the Ollama client relayed these paths,
// the request was refused with 502 provider.unavailable while the listing
// advertised the native wire.
func TestOllamaCodingAgentPassthroughRelaysNatively(t *testing.T) {
	for _, tc := range []struct {
		path, body, answer string
		set                func(*routing.Application)
	}{
		{"/v1/responses", `{"model":"coder","input":"hi"}`, `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, func(app *routing.Application) { app.ResponsesMode = routing.EndpointModePassthrough }},
		{"/v1/messages", `{"model":"coder","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hey"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`, func(app *routing.Application) {
			app.APIFlavors = []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}
			app.MessagesMode = routing.EndpointModePassthrough
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			up, calls := newCompletionsUpstream(t, http.StatusOK, tc.answer)
			srv := newCompletionsTestServer(t, up.URL, completionsFixture{appType: routing.ProviderOllama, caps: fimYes()})
			ctx := context.Background()
			app, err := srv.Routes.ApplicationByID(ctx, "app-fim")
			if err != nil {
				t.Fatalf("ApplicationByID: %v", err)
			}
			tc.set(&app)
			if err := srv.Routes.UpdateApplication(ctx, app); err != nil {
				t.Fatalf("UpdateApplication: %v", err)
			}

			rec := postImagesWithHeaders(t, srv, tc.path, tc.body, map[string]string{"Authorization": "Bearer dev-secret"})

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			if rec.Body.String() != tc.answer {
				t.Fatalf("body = %s, want the upstream's own %s", rec.Body.String(), tc.answer)
			}
			if calls.calls() != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls.calls())
			}
			gotPath, gotBody, _ := calls.last(t)
			if gotPath != "POST "+tc.path {
				t.Fatalf("upstream path = %q, want POST %s", gotPath, tc.path)
			}
			if gotBody["model"] != "qwen-coder-upstream" {
				t.Fatalf("upstream model = %v, want the mapped qwen-coder-upstream", gotBody["model"])
			}
			if got := lastUsageEvent(t, srv); got.ErrorCode != "" || got.HTTPStatus != http.StatusOK || got.ProviderPath != tc.path {
				t.Fatalf("row = %+v, want an ok 200 row with provider_path %s", got, tc.path)
			}
		})
	}
}
