// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"reflect"
	"strings"
	"testing"
)

// The two Copilot decision models of the 2026-12-13 live catalog: one answers
// OpenAI Decisions (/v1/decisions), one System One (/v1/systemone).
const (
	copilotModelDecisions = "gpt-6-luna-decisions"
	copilotModelSystemOne = "microsoft-decision-1-1"
)

// Requests and answers in the shapes the live probe saw. Every OpenAI
// Decisions question carries a name (Copilot answers 400 without one).
const (
	copilotDecisionsRequest = `{"model":"m","input":"I am calm today.","questions":[{"type":"predicate","name":"t","instructions":"Is the speaker calm?"}]}`
	copilotDecisionsAnswer  = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"t","probability":0.99}],` +
		`"usage":{"input_tokens":158,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":158}}`
	copilotSystemOneRequest = `{"model":"m","state":"I am calm today.","questions":{"ok":{"type":"noul","instructions":"Is it ok?"},` +
		`"q1":{"type":"choice","instructions":"Mood?","criteria":{"calm":null,"angry":"upset"}}}}`
	copilotSystemOneAnswer = `{"model":"microsoft-decision-1.1","answers":{"ok":{"type":"noul","noul":0.39},` +
		`"q1":{"type":"choice","choice":"calm","confidence":0.74,"probabilities":{"angry":0.13,"calm":0.87}}},"usage":{"input_tokens":49,"output_tokens":2}}`
	// copilotSystemOneAnswerForT answers the System One body the gateway
	// translates copilotDecisionsRequest into (its one question keyed "t").
	copilotSystemOneAnswerForT = `{"model":"microsoft-decision-1.1","answers":{"t":{"type":"noul","noul":0.9}},"usage":{"input_tokens":49,"output_tokens":2}}`
	// copilotDecisionsAnswerForS1 answers the OpenAI Decisions body the gateway
	// translates copilotSystemOneRequest into (questions named ok and q1).
	copilotDecisionsAnswerForS1 = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"ok","probability":0.8},` +
		`{"type":"choice","name":"q1","choice":"calm","probabilities":[{"value":"calm","probability":0.9},{"value":"angry","probability":0.1}],"confidence":0.9}],` +
		`"usage":{"input_tokens":120,"output_tokens":0,"total_tokens":120}}`
)

// withCopilotUsage returns the JSON object answer with Copilot's copilot_usage
// appended as its last member, where Copilot puts it.
func withCopilotUsage(answer string) string {
	return strings.TrimSuffix(answer, "}") + `,"copilot_usage":` + copilotUsageSample + `}`
}

// newCopilotDecisionsE2E is newCopilotDispatchE2E with the two decision rows
// beside the chat rows.
func newCopilotDecisionsE2E(t *testing.T) *copilotDispatchE2E {
	t.Helper()
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	ctx := context.Background()
	rows, err := e.routes.VendorAccountModels(ctx, copilotDispatchAccountID)
	if err != nil {
		t.Fatal(err)
	}
	rows = append(rows,
		routing.VendorAccountModel{AccountID: copilotDispatchAccountID, GatewayModel: copilotModelDecisions, UpstreamModel: copilotModelDecisions, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointDecisions}},
		routing.VendorAccountModel{AccountID: copilotDispatchAccountID, GatewayModel: copilotModelSystemOne, UpstreamModel: copilotModelSystemOne, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointSystemOne}},
	)
	if err := e.routes.SetVendorAccountModels(ctx, copilotDispatchAccountID, rows); err != nil {
		t.Fatal(err)
	}
	return e
}

// replyByPath answers each upstream path with its body as JSON; any other path
// is a 404.
func replyByPath(bodies map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

// onlyCall returns the one upstream request of the run.
func onlyCall(t *testing.T, e *copilotDispatchE2E) copilotUpstreamRequest {
	t.Helper()
	reqs := e.up.requests()
	if len(reqs) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(reqs))
	}
	return reqs[0]
}

// lastCopilotRow returns the last usage row and checks it is a success on the
// Copilot account with the provider path the route took.
func lastCopilotRow(t *testing.T, e *copilotDispatchE2E, wantReqPath, wantProviderPath string) usage.Event {
	t.Helper()
	ev := lastUsageEvent(t, e.srv)
	if ev.AccountID != copilotDispatchAccountID || ev.Status != "success" || ev.ReqPath != wantReqPath || ev.ProviderPath != wantProviderPath {
		t.Fatalf("usage row = %+v, want a success on %s for %s via %s", ev, copilotDispatchAccountID, wantReqPath, wantProviderPath)
	}
	return ev
}

// TestCopilotDecisionRelay drives each Copilot decision route through the whole
// gateway: both native passthroughs reach the account's host on the row's own
// path with the Copilot bearer and headers, and both translations reach the
// other row's wire and come back in the client's dialect.
func TestCopilotDecisionRelay(t *testing.T) {
	t.Run("decisions passthrough", func(t *testing.T) {
		e := newCopilotDecisionsE2E(t)
		e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointDecisions: copilotDecisionsAnswer}))
		body := withModel(t, copilotDecisionsRequest, copilotModelDecisions)
		rec := e.post(t, "/v1/decisions", body, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != copilotDecisionsAnswer {
			t.Fatalf("status = %d body = %s, want 200 and the upstream's bytes", rec.Code, rec.Body.String())
		}
		call := onlyCall(t, e)
		assertCopilotWire(t, call, routing.CopilotEndpointDecisions, copilotInitiatorUser)
		requireJSONEqual(t, "upstream body", call.body, body)
		ev := lastCopilotRow(t, e, "/v1/decisions", routing.CopilotEndpointDecisions)
		if ev.InputTokens != 158 {
			t.Fatalf("row input tokens = %d, want 158", ev.InputTokens)
		}
	})
	t.Run("systemone passthrough", func(t *testing.T) {
		e := newCopilotDecisionsE2E(t)
		e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointSystemOne: copilotSystemOneAnswer}))
		body := withModel(t, copilotSystemOneRequest, copilotModelSystemOne)
		rec := e.post(t, "/v1/systemone", body, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != copilotSystemOneAnswer {
			t.Fatalf("status = %d body = %s, want 200 and the upstream's bytes", rec.Code, rec.Body.String())
		}
		call := onlyCall(t, e)
		assertCopilotWire(t, call, routing.CopilotEndpointSystemOne, copilotInitiatorUser)
		requireJSONEqual(t, "upstream body", call.body, body)
		lastCopilotRow(t, e, "/v1/systemone", routing.CopilotEndpointSystemOne)
	})
	t.Run("systemone translated to the decisions row", func(t *testing.T) {
		e := newCopilotDecisionsE2E(t)
		e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointDecisions: copilotDecisionsAnswerForS1}))
		rec := e.post(t, "/v1/systemone", withModel(t, copilotSystemOneRequest, copilotModelDecisions), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
		}
		call := onlyCall(t, e)
		assertCopilotWire(t, call, routing.CopilotEndpointDecisions, copilotInitiatorUser)
		// Copilot refuses an unnamed question (400 Bad Request): every
		// translated question is named by its System One key.
		var sent struct {
			Model     string `json:"model"`
			Questions []struct {
				Name string `json:"name"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(call.body, &sent); err != nil {
			t.Fatalf("upstream body not JSON: %s", call.body)
		}
		if sent.Model != copilotModelDecisions || len(sent.Questions) != 2 || sent.Questions[0].Name != "ok" || sent.Questions[1].Name != "q1" {
			t.Fatalf("upstream body = %s, want the decisions row's model and questions named ok, q1", call.body)
		}
		var answer struct {
			Model   string                    `json:"model"`
			Answers map[string]map[string]any `json:"answers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("client body not JSON: %s", rec.Body.String())
		}
		if answer.Model != copilotModelDecisions || answer.Answers["ok"]["type"] != "noul" || answer.Answers["q1"]["choice"] != "calm" {
			t.Fatalf("client body = %s, want the System One answer keyed ok, q1", rec.Body.String())
		}
		lastCopilotRow(t, e, "/v1/systemone", routing.CopilotEndpointDecisions)
	})
	t.Run("decisions translated to the systemone row", func(t *testing.T) {
		e := newCopilotDecisionsE2E(t)
		e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointSystemOne: copilotSystemOneAnswerForT}))
		rec := e.post(t, "/v1/decisions", withModel(t, copilotDecisionsRequest, copilotModelSystemOne), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
		}
		call := onlyCall(t, e)
		assertCopilotWire(t, call, routing.CopilotEndpointSystemOne, copilotInitiatorUser)
		var sent struct {
			Model     string                    `json:"model"`
			Questions map[string]map[string]any `json:"questions"`
		}
		if err := json.Unmarshal(call.body, &sent); err != nil {
			t.Fatalf("upstream body not JSON: %s", call.body)
		}
		if sent.Model != copilotModelSystemOne || len(sent.Questions) != 1 || sent.Questions["t"]["type"] != "noul" {
			t.Fatalf("upstream body = %s, want the System One shape keyed t", call.body)
		}
		var answer struct {
			Model   string           `json:"model"`
			Answers []map[string]any `json:"answers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("client body not JSON: %s", rec.Body.String())
		}
		if answer.Model != copilotModelSystemOne || len(answer.Answers) != 1 || answer.Answers[0]["name"] != "t" || answer.Answers[0]["type"] != "predicate" {
			t.Fatalf("client body = %s, want an OpenAI Decisions answer for t", rec.Body.String())
		}
		lastCopilotRow(t, e, "/v1/decisions", routing.CopilotEndpointSystemOne)
	})
}

// TestCopilotDecisionRelayStripsCopilotUsage: an answer that carries
// Copilot's copilot_usage reaches the client without it on every decision
// route -- the streaming relay of a plain passthrough, the buffered relay of a
// translation and of a token's confidence normalization -- and the usage row
// records the cost Copilot stated.
func TestCopilotDecisionRelayStripsCopilotUsage(t *testing.T) {
	cases := []struct {
		name, path, model, request string
		replies                    map[string]string
		providerPath               string
		normalize                  bool
	}{
		{"decisions passthrough", "/v1/decisions", copilotModelDecisions, copilotDecisionsRequest, map[string]string{routing.CopilotEndpointDecisions: withCopilotUsage(copilotDecisionsAnswer)}, routing.CopilotEndpointDecisions, false},
		{"decisions passthrough normalized", "/v1/decisions", copilotModelDecisions, copilotDecisionsRequest, map[string]string{routing.CopilotEndpointDecisions: withCopilotUsage(copilotDecisionsAnswer)}, routing.CopilotEndpointDecisions, true},
		{"systemone passthrough normalized", "/v1/systemone", copilotModelSystemOne, copilotSystemOneRequest, map[string]string{routing.CopilotEndpointSystemOne: withCopilotUsage(copilotSystemOneAnswer)}, routing.CopilotEndpointSystemOne, true},
		{"systemone translated", "/v1/systemone", copilotModelDecisions, copilotSystemOneRequest, map[string]string{routing.CopilotEndpointDecisions: withCopilotUsage(copilotDecisionsAnswerForS1)}, routing.CopilotEndpointDecisions, false},
		{"decisions translated", "/v1/decisions", copilotModelSystemOne, copilotDecisionsRequest, map[string]string{routing.CopilotEndpointSystemOne: withCopilotUsage(copilotSystemOneAnswerForT)}, routing.CopilotEndpointSystemOne, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDecisionsE2E(t)
			if tc.normalize {
				store := e.srv.Tokens.(*auth.TokenStore)
				tok, _ := store.LookupBearer("Bearer " + vaOwnerSecret)
				tok.DecisionsConfidenceNormalize = true
				store.UpdateToken(tok)
			}
			e.up.setReply(replyByPath(tc.replies))
			rec := e.post(t, tc.path, withModel(t, tc.request, tc.model), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "copilot_usage") || strings.Contains(rec.Body.String(), "nano_aiu") {
				t.Fatalf("client body carries Copilot's usage: %s", rec.Body.String())
			}
			if !json.Valid(rec.Body.Bytes()) {
				t.Fatalf("client body is not JSON: %s", rec.Body.String())
			}
			ev := lastCopilotRow(t, e, tc.path, tc.providerPath)
			if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotUsageSampleCost {
				t.Fatalf("recorded VendorCostUSD = %v, want Copilot's stated %v", ev.VendorCostUSD, copilotUsageSampleCost)
			}
			if ev.InputTokens == 0 {
				t.Fatalf("row tokens = %+v, want the wire's own usage kept", ev)
			}
		})
	}
	// Without copilot_usage (what the live probe saw) no cost is stated.
	e := newCopilotDecisionsE2E(t)
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointDecisions: copilotDecisionsAnswerForS1}))
	if rec := e.post(t, "/v1/systemone", withModel(t, copilotSystemOneRequest, copilotModelDecisions), nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", rec.Code, rec.Body.String())
	}
	if ev := lastUsageEvent(t, e.srv); ev.VendorCostUSD != nil {
		t.Fatalf("recorded VendorCostUSD = %v, want none without copilot_usage", *ev.VendorCostUSD)
	}
}

// TestCopilotDecisionModelsListing: GET /v1/systemone/models names both
// Copilot decision models (each has a System One route), and
// /api/portal/models flags decision on both and decision_openai only on the
// row that answers /v1/decisions natively.
func TestCopilotDecisionModelsListing(t *testing.T) {
	e := newCopilotDecisionsE2E(t)
	rec := getSystemOneModels(t, e.srv, map[string]string{"Authorization": "Bearer " + vaOwnerSecret})
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/systemone/models status = %d body = %s", rec.Code, rec.Body.String())
	}
	var s1 struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &s1); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := make([]string, 0, len(s1.Data))
	for _, m := range s1.Data {
		ids = append(ids, m["id"])
	}
	if want := []string{copilotModelDecisions, copilotModelSystemOne}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("/v1/systemone/models = %v, want %v", ids, want)
	}

	rec = vaDo(t, e.srv, http.MethodGet, "/api/portal/models", vaOwnerSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/portal/models status = %d body = %s", rec.Code, rec.Body.String())
	}
	var listing portal.ModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string][2]bool{
		copilotModelDecisions: {true, true},
		copilotModelSystemOne: {true, false},
		copilotModelCodex:     {false, false},
	}
	for _, m := range listing.Data {
		flags, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Decision != flags[0] || m.DecisionOpenAI != flags[1] {
			t.Errorf("%s decision/decision_openai = %v/%v, want %v/%v", m.ID, m.Decision, m.DecisionOpenAI, flags[0], flags[1])
		}
	}
	if len(want) != 0 {
		t.Fatalf("/api/portal/models misses %v", want)
	}
}

// TestCopilotDecisionPassthroughKeepsUnnamedQuestions: the /v1/decisions
// passthrough relays the client's body value for value -- an unnamed question
// is not named for it -- and Copilot's own refusal of it reaches the client.
func TestCopilotDecisionPassthroughKeepsUnnamedQuestions(t *testing.T) {
	e := newCopilotDecisionsE2E(t)
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "Bad Request\n")
	})
	body := withModel(t, `{"model":"m","input":"x","questions":[{"type":"predicate","instructions":"i"}]}`, copilotModelDecisions)
	rec := e.post(t, "/v1/decisions", body, nil)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != "Bad Request\n" {
		t.Fatalf("status = %d body = %q, want Copilot's 400 relayed", rec.Code, rec.Body.String())
	}
	requireJSONEqual(t, "upstream body", onlyCall(t, e).body, body)
}
