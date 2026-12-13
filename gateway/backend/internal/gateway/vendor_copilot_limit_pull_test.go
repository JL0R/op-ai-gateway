// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"sync"
	"testing"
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
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorOpenAI, VendorAccountID: "va_o"}, http.StatusTooManyRequests)
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot}, http.StatusTooManyRequests)
	if got := spy.requested(); len(got) != 0 {
		t.Fatalf("pulls = %v, want none", got)
	}
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c"}, http.StatusPaymentRequired)
	if got := spy.requested(); len(got) != 1 || got[0] != "va_c" {
		t.Fatalf("pulls = %v, want [va_c]", got)
	}
	(&Server{}).noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c"}, http.StatusTooManyRequests)
}
