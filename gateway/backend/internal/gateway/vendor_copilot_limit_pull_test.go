// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"strings"
	"sync"
	"testing"
	"time"
)

// pullSpyPortal records the on-demand usage pulls the gateway asks the portal for.
type pullSpyPortal struct {
	portal.API
	mu    sync.Mutex
	pulls []string
}

func (p *pullSpyPortal) RequestVendorUsagePull(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pulls = append(p.pulls, accountID)
}

func (p *pullSpyPortal) requested() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.pulls...)
}

// TestCopilotLimitAnswerRequestsAnImmediateUsagePull (#482): whatever shape
// GitHub's answer has, a Copilot upstream 429 or 402 asks the portal for one
// usage pull of that account, on every dispatch path; a non-limit error asks for
// none.
func TestCopilotLimitAnswerRequestsAnImmediateUsagePull(t *testing.T) {
	cases := []struct {
		name, path, body, model string
		status                  int
		want                    int
	}{
		{"chat 429", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, http.StatusTooManyRequests, 1},
		{"chat 402", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, http.StatusPaymentRequired, 1},
		{"chat stream 429", "/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, http.StatusTooManyRequests, 1},
		{"messages 429", "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude, http.StatusTooManyRequests, 1},
		{"messages stream 429", "/v1/messages", `{"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude, http.StatusTooManyRequests, 1},
		{"responses 429", "/v1/responses", `{"input":"hi"}`, copilotModelCodex, http.StatusTooManyRequests, 1},
		{"chat 500", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, http.StatusInternalServerError, 0},
		{"messages 500", "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude, http.StatusInternalServerError, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			spy := &pullSpyPortal{API: e.srv.Portal}
			e.srv.Portal = spy
			status := tc.status
			e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"quota_exceeded","message":"nope"}}`))
			})
			e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			got := spy.requested()
			if len(got) != tc.want {
				t.Fatalf("pulls = %v, want %d", got, tc.want)
			}
			for _, id := range got {
				if id != copilotDispatchAccountID {
					t.Fatalf("pull for %q, want %q", id, copilotDispatchAccountID)
				}
			}
		})
	}
}

// TestNoteVendorLimitAnswerOnlyPullsForCopilot: other vendors' limit answers do
// not request a pull from this path (their usage comes from response headers),
// and a nil portal is tolerated.
func TestNoteVendorLimitAnswerOnlyPullsForCopilot(t *testing.T) {
	spy := &pullSpyPortal{}
	s := &Server{Portal: spy}
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorOpenAI, VendorAccountID: "va_o"}, http.StatusTooManyRequests, "", "", nil)
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot}, http.StatusTooManyRequests, "", "", nil)
	if got := spy.requested(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none", got)
	}
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c"}, http.StatusPaymentRequired, "", "", nil)
	if got := spy.requested(); len(got) != 1 || got[0] != "va_c" {
		t.Fatalf("pulls = %v, want [va_c]", got)
	}
	(&Server{}).noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c"}, http.StatusTooManyRequests, "", "", nil)
}

const limitPullBody = `{"error":{"code":"quota_exceeded","type":"billing","message":"secret text"}}`

// TestCopilotNativeLimitPullFiresForASingleAccountAndRelaysTheBody: on the native
// passthrough (/v1/messages, /v1/responses) a single, ungrouped account's 429 asks
// for the pull -- the hook must not live in the group-only failover branch -- and
// the client still receives the whole upstream body after the log peek.
func TestCopilotNativeLimitPullFiresForASingleAccountAndRelaysTheBody(t *testing.T) {
	for _, tc := range []struct{ path, body, model string }{
		{"/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude},
		{"/v1/responses", `{"input":"hi"}`, copilotModelCodex},
	} {
		t.Run(tc.path, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			spy := &pullSpyPortal{API: e.srv.Portal}
			e.srv.Portal = spy
			e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, limitPullBody)
			})
			rec := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			if rec.Code != http.StatusTooManyRequests || rec.Body.String() != limitPullBody {
				t.Fatalf("client got %d %q, want the upstream 429 body verbatim", rec.Code, rec.Body.String())
			}
			if got := spy.requested(); len(got) != 1 || got[0] != copilotDispatchAccountID {
				t.Fatalf("pulls = %v, want one for %s", got, copilotDispatchAccountID)
			}
		})
	}
}

// TestCopilotGroupMemberLimitRequestsAPullForTheLostMember: a group member's 429
// asks for a pull of that member, on the buffered, streamed and native paths, and
// the request still fails over to the other member.
func TestCopilotGroupMemberLimitRequestsAPullForTheLostMember(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`},
		{"chat stream", "/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"messages", "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{"responses", "/v1/responses", `{"input":"hi"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			spy := &pullSpyPortal{API: e.srv.Portal}
			e.srv.Portal = spy
			sealed, err := vendorauth.SealTokenSet(e.srv.Cipher, false, freshCopilotTokens())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			ctx := context.Background()
			ids := []string{"acc_cp_g1", "acc_cp_g2"}
			for _, id := range ids {
				if err := e.routes.CreateVendorAccount(ctx, routing.VendorAccount{
					ID: id, OwnerUserID: vgOwner, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
					Name: id, Status: routing.VendorAccountStatusActive, OAuthTokens: sealed, ModelPrefix: id + "/", CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
				var rows []routing.VendorAccountModel
				for _, m := range []struct{ name, flavor, ep string }{
					{copilotModelClaude, routing.APIFlavorAnthropic, routing.CopilotEndpointMessages},
					{copilotModelCodex, routing.APIFlavorOpenAI, routing.CopilotEndpointResponses},
					{copilotModelGemini, routing.APIFlavorOpenAI, routing.CopilotEndpointChat},
				} {
					eps := []string{m.ep}
					if m.ep == routing.CopilotEndpointMessages {
						eps = append(eps, routing.CopilotEndpointChat)
					}
					rows = append(rows, routing.VendorAccountModel{AccountID: id, GatewayModel: id + "/" + m.name, UpstreamModel: m.name, APIFlavor: m.flavor, Endpoints: eps})
				}
				if err := e.routes.SetVendorAccountModels(ctx, id, rows); err != nil {
					t.Fatal(err)
				}
			}
			seedVendorGroup(t, e.routes, "vag_cp", routing.VendorGitHubCopilot, "grp/", ids...)
			e.srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
				ID: "tok_cp_group", UserID: vgOwner, Name: "G", Active: true, Scopes: []string{"gateway:use"},
				VendorAccess: auth.VendorAccess{All: true, IncludeGroups: true},
			}, vgSecret)
			var calls int
			e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, limitPullBody)
			})
			model := copilotModelGemini
			switch tc.path {
			case "/v1/messages":
				model = copilotModelClaude
			case "/v1/responses":
				model = copilotModelCodex
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(withModel(t, tc.body, "grp/"+model)))
			req.Header.Set("Authorization", "Bearer "+vgSecret)
			req.Header.Set("Content-Type", "application/json")
			e.srv.ServeHTTP(httptest.NewRecorder(), req)
			got := spy.requested()
			if len(got) == 0 || got[0] != "acc_cp_g1" {
				t.Fatalf("pulls = %v (upstream calls %d), want the first member pulled", got, calls)
			}
			for _, id := range got {
				if id != "acc_cp_g1" && id != "acc_cp_g2" {
					t.Fatalf("pull for %q, not a member", id)
				}
			}
		})
	}
}

// TestOtherVendorLimitAnswerRequestsNoPull: an OpenAI-compatible group member's
// 429 (through the real gateway; the OpenAI subscription is the same non-Copilot
// branch) does not ask for a usage pull from this path.
func TestOtherVendorLimitAnswerRequestsNoPull(t *testing.T) {
	a := newChatVendorStub(t, "A", http.StatusTooManyRequests, "")
	b := newChatVendorStub(t, "B", 0, "")
	srv := newCompatGroupServer(t, a, b)
	spy := &pullSpyPortal{API: srv.Portal}
	srv.Portal = spy
	rec := vgPost(t, srv, "/v1/chat/completions", vgChatBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want the failover to answer", rec.Code)
	}
	if a.calls.Load() != 1 {
		t.Fatalf("limit member calls = %d, want 1", a.calls.Load())
	}
	if got := spy.requested(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none for a non-Copilot vendor", got)
	}
}

// TestDecisionsEmulationLimitRequestsAPull: the emulated decision route's provider
// failure with a Copilot limit answer asks for the pull too.
func TestDecisionsEmulationLimitRequestsAPull(t *testing.T) {
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	spy := &pullSpyPortal{API: e.srv.Portal}
	e.srv.Portal = spy
	s := e.srv
	target := routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c"}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/decisions", nil)
	s.failDecisionEmulationProvider(rec, r, emulationExchange{target: target}, compat.DialectOpenAI, &provider.LimitError{Status: http.StatusTooManyRequests})
	if got := spy.requested(); len(got) != 1 || got[0] != "va_c" {
		t.Fatalf("pulls = %v, want [va_c]", got)
	}
}

func TestClaimVendorLimitLogThrottlesPerAccount(t *testing.T) {
	s := &Server{}
	now := time.Now()
	if !s.claimVendorLimitLog("va_log", now) || s.claimVendorLimitLog("va_log", now.Add(time.Second)) {
		t.Fatal("want the first line logged and the repeat within a minute suppressed")
	}
	if !s.claimVendorLimitLog("va_other", now) || !s.claimVendorLimitLog("va_log", now.Add(2*time.Minute)) {
		t.Fatal("want another account and a later minute logged")
	}
}
