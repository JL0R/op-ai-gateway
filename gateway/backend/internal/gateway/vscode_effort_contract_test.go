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
	"slices"
	"strconv"
	"testing"
	"time"
)

// The VS Code (GitHub Copilot Chat) reasoning-effort contract, end to end.
// VS Code shows its effort picker only for a /v1/models?flavors=all row with
// non-empty reasoning.levels, and calls the model on the row's native_api, or,
// without one, on chat_completions when api lists it, else on the first api
// entry. It sends the effort in that wire's own field: Messages
// output_config.effort, Responses reasoning.effort, Chat Completions
// reasoning_effort. These tests read the row from the real listing, pick the
// wire the way VS Code does, send the effort on it and assert what the
// upstream received, so a row that advertises levels can never lose the
// effort on the wire it steers the client to.

// vscodeEffortUpstream records one request the fake upstream received.
type vscodeEffortUpstream struct {
	path string
	body map[string]any
}

// vscodeEffortSeed is one application + mapping (gateway model "gw-model" ->
// upstream "upstream-model") of a VS Code contract server.
type vscodeEffortSeed struct {
	// appType is the application's kind (routing.Provider*).
	appType string
	// specType, when set, makes appType server_agent's runtime spec kind: the
	// spec is upserted with the same flavors and modes as the application.
	specType routing.RuntimeSpecType
	// flavors are the application's (and spec's) API flavors.
	flavors []string
	// responsesMode / messagesMode are the endpoint modes, on the application
	// and on the spec alike.
	responsesMode, messagesMode routing.EndpointMode
	// reasoning, when non-nil, is the mapping's stored reasoning row.
	reasoning *routing.ReasoningSetting
}

// newVSCodeEffortServer builds a gateway over seed with the real
// OpenAI-compatible provider client (it serves the translate path and the
// native relay alike) against an httptest upstream, and returns the server and
// a reader of the requests the upstream received.
func newVSCodeEffortServer(t *testing.T, seed vscodeEffortSeed) (*Server, func() []vscodeEffortUpstream) {
	t.Helper()
	got := make(chan vscodeEffortUpstream, 16)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		got <- vscodeEffortUpstream{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		case "/v1/responses":
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
		default:
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("upstream port: %v", err)
	}

	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(ctx, store.TokenRecord{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Status: store.TokenStatusActive, Scopes: `["gateway:use","admin"]`, CreatedAt: now, UpdatedAt: now}, "dev-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	routeStore := routing.NewMemoryStore()
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-vs", Name: "VS Code Upstream", Domain: u.Hostname(), Provider: seed.appType, Endpoint: up.URL, Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-vs", ServerID: "srv-vs", Type: seed.appType, Port: port, Scheme: u.Scheme, APIFlavors: seed.flavors, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, ResponsesMode: seed.responsesMode, MessagesMode: seed.messagesMode, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: "route-vs", ApplicationID: "app-vs", GatewayModelName: "gw-model", AppModelName: "upstream-model", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if seed.specType != "" {
		if err := routeStore.UpsertRuntimeSpec(ctx, routing.RuntimeSpec{
			ID: "spec-vs", MappingID: "route-vs", Enabled: true, Type: string(seed.specType),
			APIFlavors: seed.flavors, ResponsesMode: seed.responsesMode, MessagesMode: seed.messagesMode,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("UpsertRuntimeSpec: %v", err)
		}
	}
	if seed.reasoning != nil {
		rs := *seed.reasoning
		rs.CheckedAt = now
		if err := routeStore.UpsertMappingReasoning(ctx, "route-vs", rs); err != nil {
			t.Fatalf("UpsertMappingReasoning: %v", err)
		}
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-vs", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	recorder := usage.NewRecorder()
	srv := New(ServerDeps{
		Tokens:   tokens,
		Usage:    recorder,
		Provider: provider.NewOpenAICompatibleClient(http.DefaultClient),
		Routes:   routeStore,
		Portal:   portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	})
	return srv, func() []vscodeEffortUpstream {
		var out []vscodeEffortUpstream
		for {
			select {
			case r := <-got:
				out = append(out, r)
			default:
				return out
			}
		}
	}
}

// vscodeRow is the part of a /v1/models?flavors=all row VS Code reads to show
// the picker and pick the wire.
type vscodeRow struct {
	API       []string `json:"api"`
	NativeAPI string   `json:"native_api"`
	Reasoning *struct {
		Levels []string `json:"levels"`
	} `json:"reasoning"`
}

// vscodeListedRow reads gw-model's row from /v1/models?flavors=all.
func vscodeListedRow(t *testing.T, srv *Server) vscodeRow {
	t.Helper()
	entry, ok := openAIModelEntryByID(t, openAIModelEntries(t, srv, "dev-secret", "/v1/models?flavors=all"))["gw-model"]
	if !ok {
		t.Fatalf("gw-model is not listed on /v1/models?flavors=all")
	}
	raw, _ := json.Marshal(entry)
	var row vscodeRow
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatalf("decode row %s: %v", raw, err)
	}
	return row
}

// vscodeWire is the wire VS Code calls a row on: native_api, else
// chat_completions when api lists it, else the first api entry.
func vscodeWire(t *testing.T, row vscodeRow) string {
	t.Helper()
	switch {
	case row.NativeAPI != "":
		return row.NativeAPI
	case slices.Contains(row.API, portal.WireChatCompletions):
		return portal.WireChatCompletions
	case len(row.API) > 0:
		return row.API[0]
	}
	t.Fatalf("row offers no api: %+v", row)
	return ""
}

// vscodeEffortRequest is the path and body VS Code sends level on wire with.
func vscodeEffortRequest(t *testing.T, wire, level string) (path, body string) {
	t.Helper()
	switch wire {
	case portal.WireMessages:
		return "/v1/messages", `{"model":"gw-model","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"` + level + `"}}`
	case portal.WireResponses:
		return "/v1/responses", `{"model":"gw-model","stream":false,"input":"hi","reasoning":{"effort":"` + level + `"}}`
	case portal.WireChatCompletions:
		return "/v1/chat/completions", `{"model":"gw-model","stream":false,"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"` + level + `"}`
	}
	t.Fatalf("unknown wire %q", wire)
	return "", ""
}

// vscodeEffortFields is the reasoning part of an upstream body: every field an
// effort can be delivered in, each only when present.
func vscodeEffortFields(body map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"reasoning_effort", "chat_template_kwargs", "output_config", "reasoning", "thinking"} {
		if v, ok := body[k]; ok {
			out[k] = v
		}
	}
	return out
}

// TestVSCodeEffortReachesUpstreamOnTheAdvertisedWire walks every kind of row
// that advertises reasoning levels -- each covered kind (llama.cpp, vLLM,
// llama-swap, Strata; direct and agent-managed) under each wire configuration
// a row can advertise -- and asserts that the effort VS Code sends on the wire
// the row steers it to reaches the upstream, mapped onto the mapping's levels:
//
//   - native_api chat_completions (Responses and Messages on translate): the
//     translate path sends the top-level reasoning_effort plus
//     chat_template_kwargs.reasoning_effort;
//   - native_api messages or responses (that endpoint on passthrough): the
//     native relay moves the effort into chat_template_kwargs for a
//     chat-template kind and back into the client's own field for Strata;
//   - an anthropic-only row on translate has no native_api in api, so VS Code
//     uses the first api entry (messages) and the translate path delivers it.
//
// The request names xhigh: Qwen 4's levels (off, low, high, xhigh) keep it,
// Strata's built-in levels (off, low, medium, high) map it to high, so a
// Strata relay that forwarded the client's field unmapped would fail too.
func TestVSCodeEffortReachesUpstreamOnTheAdvertisedWire(t *testing.T) {
	type kind struct {
		name      string
		appType   string
		specType  routing.RuntimeSpecType
		reasoning *routing.ReasoningSetting
		applied   string
		inPlace   bool // Strata: the native relay writes the client's own field
	}
	kinds := []kind{
		{"direct llama.cpp", routing.ProviderLlamaCPP, "", &qwen4Levels, "xhigh", false},
		{"direct vLLM", routing.ProviderVLLM, "", &qwen4Levels, "xhigh", false},
		{"direct llama-swap", routing.ProviderLlamaSwap, "", &qwen4Levels, "xhigh", false},
		{"direct Strata (built-in levels)", routing.ProviderStrata, "", nil, "high", true},
		{"agent-managed llama.cpp", routing.ProviderServerAgent, routing.RuntimeSpecTypeLlamaCpp, &qwen4Levels, "xhigh", false},
		{"agent-managed vLLM", routing.ProviderServerAgent, routing.RuntimeSpecTypeVLLM, &qwen4Levels, "xhigh", false},
		{"agent-managed Strata (built-in levels)", routing.ProviderServerAgent, routing.RuntimeSpecTypeStrata, nil, "high", true},
	}
	both := []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}
	wires := []struct {
		name          string
		flavors       []string
		responsesMode routing.EndpointMode
		messagesMode  routing.EndpointMode
		wantWire      string
		native        bool
	}{
		{"translate only", both, routing.EndpointModeTranslate, routing.EndpointModeTranslate, portal.WireChatCompletions, false},
		{"messages passthrough", both, routing.EndpointModeTranslate, routing.EndpointModePassthrough, portal.WireMessages, true},
		{"responses passthrough", both, routing.EndpointModePassthrough, routing.EndpointModeTranslate, portal.WireResponses, true},
		{"anthropic-only translate", []string{routing.APIFlavorAnthropic}, routing.EndpointModeTranslate, routing.EndpointModeTranslate, portal.WireMessages, false},
	}
	for _, k := range kinds {
		for _, w := range wires {
			t.Run(k.name+"/"+w.name, func(t *testing.T) {
				srv, upstream := newVSCodeEffortServer(t, vscodeEffortSeed{
					appType: k.appType, specType: k.specType, flavors: w.flavors,
					responsesMode: w.responsesMode, messagesMode: w.messagesMode, reasoning: k.reasoning,
				})
				row := vscodeListedRow(t, srv)
				if row.Reasoning == nil || len(row.Reasoning.Levels) == 0 {
					t.Fatalf("row advertises no reasoning levels: %+v", row)
				}
				wire := vscodeWire(t, row)
				if wire != w.wantWire {
					t.Fatalf("VS Code would call the row on %q (api %v, native_api %q), want %q", wire, row.API, row.NativeAPI, w.wantWire)
				}
				path, body := vscodeEffortRequest(t, wire, "xhigh")
				rec := postTo(srv, path, body)
				if rec.Code != http.StatusOK {
					t.Fatalf("POST %s: status = %d, body = %s", path, rec.Code, rec.Body.String())
				}
				got := upstream()
				if len(got) != 1 {
					t.Fatalf("upstream received %d requests, want exactly 1", len(got))
				}
				wantPath, want := "/v1/chat/completions", `{"reasoning_effort":"`+k.applied+`","chat_template_kwargs":{"reasoning_effort":"`+k.applied+`"}}`
				if w.native {
					wantPath = path
					switch {
					case !k.inPlace:
						want = `{"chat_template_kwargs":{"reasoning_effort":"` + k.applied + `"}}`
					case wire == portal.WireMessages:
						want = `{"output_config":{"effort":"` + k.applied + `"}}`
					default:
						want = `{"reasoning":{"effort":"` + k.applied + `"}}`
					}
				}
				if got[0].path != wantPath {
					t.Fatalf("upstream path = %q, want %q", got[0].path, wantPath)
				}
				fields, _ := json.Marshal(vscodeEffortFields(got[0].body))
				requireJSONEqual(t, "upstream reasoning fields", fields, want)
			})
		}
	}
}
