// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// capturedQuotaAnswer reads the redacted capture of GitHub Copilot's real
// "allowance exhausted" answer (#482): status line, headers, blank line, body.
func capturedQuotaAnswer(t *testing.T) (status int, header http.Header, body string) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "copilot_quota_exceeded", "answer.http"))
	if err != nil {
		t.Fatalf("open capture: %v", err)
	}
	defer func() { _ = f.Close() }()
	resp, err := http.ReadResponse(bufio.NewReader(f), nil)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	// The capture's Content-Length (15) counts a newline an editor may have
	// trimmed from the file end: a short body is the body.
	raw, err := io.ReadAll(resp.Body)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read capture body: %v", err)
	}
	return resp.StatusCode, resp.Header, strings.TrimSpace(string(raw))
}

// writeQuotaAnswer replays the capture: its status, headers and body.
func writeQuotaAnswer(t *testing.T) http.HandlerFunc {
	status, header, body := capturedQuotaAnswer(t)
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			if k == "Content-Length" {
				continue
			}
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const capturedQuotaRetryAfter = 715816 * time.Second

func TestCopilotQuotaExceededRecognisesCapturedAnswer(t *testing.T) {
	status, h, body := capturedQuotaAnswer(t)
	if status != http.StatusTooManyRequests || body != "quota exceeded" {
		t.Fatalf("capture = %d %q", status, body)
	}
	if !copilotQuotaExceeded(h) {
		t.Fatal("the captured answer is not recognised")
	}
	without := h.Clone()
	without.Del("X-Ratelimit-Exceeded")
	if copilotQuotaExceeded(without) {
		t.Fatal("recognised without the marker header")
	}
	loud := h.Clone()
	loud.Set("X-Ratelimit-Exceeded", "QUOTA_EXCEEDED ")
	if !copilotQuotaExceeded(loud) {
		t.Fatal("marker not matched case-insensitively and trimmed")
	}
	other := h.Clone()
	other.Set("X-Ratelimit-Exceeded", "rate_limited")
	if copilotQuotaExceeded(other) {
		t.Fatal("another marker value was recognised")
	}
	if copilotQuotaExceeded(nil) {
		t.Fatal("nil header recognised")
	}
}

func TestCopilotQuotaExceededUsage(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC)
	_, h, _ := capturedQuotaAnswer(t)

	u := copilotQuotaExceededUsage("va_c", h, now)
	if u.AccountID != "va_c" || u.SpendUsedPct != 100 || u.SpendRemaining != "0" || u.CreditStatus != "none" ||
		u.Overage != routing.VendorOverageNotPermitted || u.SpendUnit != "credits" || !u.UpdatedAt.Equal(now) {
		t.Fatalf("usage = %+v", u)
	}
	if u.FiveHourPct != -1 || u.WeeklyPct != -1 || u.SpendLimit != "" || u.SpendUsed != "" || u.CreditBalance != "" || u.OverageUsed != "" {
		t.Fatalf("unknown fields not left unknown: %+v", u)
	}
	if u.SpendResetAt == nil || !u.SpendResetAt.Equal(now.Add(capturedQuotaRetryAfter)) {
		t.Fatalf("SpendResetAt = %v, want now+715816s", u.SpendResetAt)
	}

	onlyRetryAfter := http.Header{"X-Ratelimit-Exceeded": {"quota_exceeded"}, "Retry-After": {"30"}}
	if u := copilotQuotaExceededUsage("va_c", onlyRetryAfter, now); u.SpendResetAt == nil || !u.SpendResetAt.Equal(now.Add(30*time.Second)) {
		t.Fatalf("Retry-After fallback: SpendResetAt = %v", u.SpendResetAt)
	}
	for name, hh := range map[string]http.Header{
		"no retry-after": {"X-Ratelimit-Exceeded": {"quota_exceeded"}},
		"garbage":        {"X-Ratelimit-Exceeded": {"quota_exceeded"}, "X-Ratelimit-Quota-Exceeded-Retry-After": {"soon"}, "Retry-After": {"0"}},
	} {
		u := copilotQuotaExceededUsage("va_c", hh, now)
		if u.SpendResetAt != nil || u.SpendUsedPct != 100 || u.CreditStatus != "none" {
			t.Fatalf("%s: usage = %+v, want exhausted with no reset", name, u)
		}
	}
}

// newQuotaHookServer is a Server with a store holding one Copilot account.
func newQuotaHookServer(t *testing.T, stored *routing.VendorAccountUsage) (*Server, routing.Target) {
	t.Helper()
	routes := routing.NewMemoryStore()
	now := time.Now().UTC()
	if err := routes.CreateVendorAccount(context.Background(), routing.VendorAccount{
		ID: "va_c", OwnerUserID: "usr_q", Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
		Name: "Copilot", Status: routing.VendorAccountStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	if stored != nil {
		if err := routes.UpsertVendorAccountUsage(context.Background(), *stored); err != nil {
			t.Fatalf("seed usage: %v", err)
		}
	}
	return &Server{Routes: routes, Portal: &pullSpyPortal{}, vendorCooldowns: routing.NewVendorLimitCooldowns()},
		routing.Target{Vendor: routing.VendorGitHubCopilot, VendorAccountID: "va_c", ProviderModel: "m"}
}

func storedQuotaUsage(t *testing.T, s *Server) (routing.VendorAccountUsage, bool) {
	t.Helper()
	u, found, err := s.Routes.VendorAccountUsageByID(context.Background(), "va_c")
	if err != nil {
		t.Fatalf("read usage: %v", err)
	}
	return u, found
}

func TestNoteVendorLimitAnswerStoresTheQuotaSnapshotAndKeepsTheLimit(t *testing.T) {
	_, h, _ := capturedQuotaAnswer(t)
	s, target := newQuotaHookServer(t, &routing.VendorAccountUsage{
		AccountID: "va_c", FiveHourPct: -1, WeeklyPct: -1, SpendLimit: "1900", SpendUsed: "1400", SpendRemaining: "500",
		SpendUsedPct: 73.6, CreditStatus: "has_credits", Overage: routing.VendorOverageUnknown, UpdatedAt: time.Now().Add(-time.Hour),
	})
	s.noteVendorLimitAnswer(target, http.StatusTooManyRequests, "", "", h)
	u, _ := storedQuotaUsage(t, s)
	if u.SpendLimit != "1900" || u.SpendUsed != "1400" {
		t.Fatalf("merge lost the stored limit/used: %+v", u)
	}
	if u.SpendUsedPct != 100 || u.SpendRemaining != "0" || u.CreditStatus != "none" || u.Overage != routing.VendorOverageNotPermitted || u.SpendResetAt == nil {
		t.Fatalf("usage not marked exhausted: %+v", u)
	}
	acc := routing.VendorAccount{Vendor: routing.VendorGitHubCopilot}
	if !routing.CopilotCreditsExhausted(acc, u, true, time.Now()) {
		t.Fatal("the stored snapshot does not read as exhausted")
	}
	if got := s.Portal.(*pullSpyPortal).requested(); len(got) != 1 {
		t.Fatalf("pulls = %v, want one (the pull stays as confirmation)", got)
	}
}

// A marker with no parseable retry-after still marks exhausted and keeps the
// stored reset; with none stored the reset stays nil.
func TestNoteVendorLimitAnswerQuotaWithoutRetryAfterKeepsStoredReset(t *testing.T) {
	stored := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	marker := http.Header{"X-Ratelimit-Exceeded": {"quota_exceeded"}}
	s, target := newQuotaHookServer(t, &routing.VendorAccountUsage{AccountID: "va_c", FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: 10, SpendResetAt: &stored, CreditStatus: "has_credits"})
	s.noteVendorLimitAnswer(target, http.StatusTooManyRequests, "", "", marker)
	u, _ := storedQuotaUsage(t, s)
	if u.SpendUsedPct != 100 || u.CreditStatus != "none" || u.SpendResetAt == nil || !u.SpendResetAt.Equal(stored) {
		t.Fatalf("usage = %+v, want exhausted with the stored reset", u)
	}

	s, target = newQuotaHookServer(t, nil)
	s.noteVendorLimitAnswer(target, http.StatusPaymentRequired, "", "", marker)
	u, found := storedQuotaUsage(t, s)
	if !found || u.SpendUsedPct != 100 || u.SpendResetAt != nil {
		t.Fatalf("usage = %+v found=%v, want an exhausted snapshot with no reset", u, found)
	}
}

func TestNoteVendorLimitAnswerLeavesAnUnmarkedOrForeignAnswerAlone(t *testing.T) {
	_, h, _ := capturedQuotaAnswer(t)
	seed := &routing.VendorAccountUsage{AccountID: "va_c", FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: 10, CreditStatus: "has_credits"}

	s, target := newQuotaHookServer(t, seed)
	plain := http.Header{"Retry-After": {"30"}}
	s.noteVendorLimitAnswer(target, http.StatusTooManyRequests, "", "", plain)
	other := http.Header{"X-Ratelimit-Exceeded": {"rate_limited"}}
	s.noteVendorLimitAnswer(target, http.StatusTooManyRequests, "", "", other)
	if u, _ := storedQuotaUsage(t, s); u.SpendUsedPct != 10 || u.CreditStatus != "has_credits" {
		t.Fatalf("an unmarked answer changed the snapshot: %+v", u)
	}

	s, _ = newQuotaHookServer(t, seed)
	s.noteVendorLimitAnswer(routing.Target{Vendor: routing.VendorOpenAI, VendorAccountID: "va_c"}, http.StatusTooManyRequests, "", "", h)
	if u, _ := storedQuotaUsage(t, s); u.SpendUsedPct != 10 {
		t.Fatalf("a non-Copilot answer changed the snapshot: %+v", u)
	}
}

// The group cooldown of a recognised quota answer is the default 60 s for both
// ends; an unmarked answer keeps Retry-After.
func TestNoteVendorGroupLimitQuotaCooldownIsTheDefault(t *testing.T) {
	_, h, _ := capturedQuotaAnswer(t)
	s, target := newQuotaHookServer(t, nil)
	target.VendorGroupID = "vag"
	before := time.Now()
	until := s.noteVendorGroupLimit(target, h, capturedQuotaRetryAfter)
	if until.Before(before.Add(routing.DefaultVendorLimitCooldown)) || until.After(time.Now().Add(routing.DefaultVendorLimitCooldown)) {
		t.Fatalf("cooldown until %s, want about now+%s", until, routing.DefaultVendorLimitCooldown)
	}
	cds := s.vendorCooldowns.ActivePublic("va_c", time.Now())
	if len(cds) != 1 || cds[0].Until.After(time.Now().Add(routing.DefaultVendorLimitCooldown)) {
		t.Fatalf("public cooldown = %+v, want one of about the default", cds)
	}

	s, target = newQuotaHookServer(t, nil)
	target.VendorGroupID = "vag"
	before = time.Now()
	until = s.noteVendorGroupLimit(target, http.Header{"Retry-After": {"1800"}}, 1800*time.Second)
	if until.Before(before.Add(1800 * time.Second)) {
		t.Fatalf("unmarked cooldown until %s, want now+1800s", until)
	}
	if _, found := storedQuotaUsage(t, s); found {
		t.Fatal("an unmarked answer stored a snapshot")
	}
}

// TestCopilotQuotaAnswerSkipsAccountOnNextResolve (#482 done criterion): the first
// exhausted answer on a single account is relayed as today, stores the exhausted
// snapshot (keeping the limit), and the next request is refused 429 credits_exhausted
// without reaching the upstream.
func TestCopilotQuotaAnswerSkipsAccountOnNextResolve(t *testing.T) {
	cases := []struct{ name, path, body, model string }{
		{"chat", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini},
		{"chat stream", "/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini},
		{"messages passthrough", "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude},
		{"messages stream", "/v1/messages", `{"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude},
		{"responses", "/v1/responses", `{"input":"hi"}`, copilotModelCodex},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			if err := e.routes.UpsertVendorAccountUsage(context.Background(), routing.VendorAccountUsage{
				AccountID: copilotDispatchAccountID, FiveHourPct: -1, WeeklyPct: -1, SpendLimit: "1900", SpendRemaining: "500",
				SpendUsedPct: 73, CreditStatus: "has_credits", UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("seed usage: %v", err)
			}
			e.srv.Portal = &pullSpyPortal{API: e.srv.Portal}
			e.up.setReply(writeQuotaAnswer(t))

			first := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			// A streamed answer is a 200 with an error frame; the others relay the 429.
			if (first.Code == http.StatusOK && !strings.Contains(tc.body, `"stream":true`)) || len(e.up.requests()) != 1 {
				t.Fatalf("first: status %d, upstream calls %d, want the answer relayed once", first.Code, len(e.up.requests()))
			}
			u, found, err := e.routes.VendorAccountUsageByID(context.Background(), copilotDispatchAccountID)
			if err != nil || !found {
				t.Fatalf("usage: %v found=%v", err, found)
			}
			if u.SpendLimit != "1900" || u.SpendUsedPct != 100 || u.CreditStatus != "none" || u.SpendResetAt == nil {
				t.Fatalf("snapshot after the answer = %+v", u)
			}

			second := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			if second.Code != http.StatusTooManyRequests || !strings.Contains(second.Body.String(), routing.CodeVendorCreditsExhausted) {
				t.Fatalf("second: status %d body %s, want 429 credits_exhausted", second.Code, second.Body.String())
			}
			if n := len(e.up.requests()); n != 1 {
				t.Fatalf("upstream saw %d requests, want 1 (the second must not reach it)", n)
			}
		})
	}
}

// TestCopilotQuotaAnswerFailsOverInAGroupAndBlocksTheAccount: member 1 answers the
// captured answer, member 2 serves; member 1's cooldown for the model is the
// default 60 s (not the 8 days of Retry-After) and its snapshot blocks it for
// another model too. An unmarked 429 keeps Retry-After and the snapshot.
func TestCopilotQuotaAnswerFailsOverInAGroupAndBlocksTheAccount(t *testing.T) {
	const second = "acc_cp_second"
	for _, marked := range []bool{true, false} {
		name := "quota answer"
		if !marked {
			name = "unmarked 429"
		}
		t.Run(name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			srv := e.srv
			srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
				ID: "tok_cp_group", UserID: vgOwner, Name: "Group Token", Active: true, Scopes: []string{"gateway:use"},
				VendorAccess: auth.VendorAccess{All: true, IncludeGroups: true},
			}, vgSecret)
			ts := freshCopilotTokens()
			ts.AccessToken = "tid=second-member-bearer"
			sealed, err := vendorauth.SealTokenSet(srv.Cipher, false, ts)
			if err != nil {
				t.Fatalf("seal: %v", err)
			}
			now := time.Now().UTC()
			ctx := context.Background()
			if err := e.routes.CreateVendorAccount(ctx, routing.VendorAccount{
				ID: second, OwnerUserID: vgOwner, Vendor: routing.VendorGitHubCopilot, AuthType: routing.VendorAuthSubscription,
				Name: "Copilot 2", Status: routing.VendorAccountStatusActive, OAuthTokens: sealed, ModelPrefix: "two/", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create second: %v", err)
			}
			models := []routing.VendorAccountModel{
				{AccountID: second, GatewayModel: "two/" + copilotModelGemini, UpstreamModel: copilotModelGemini, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointChat}},
				{AccountID: second, GatewayModel: "two/" + copilotModelCodex, UpstreamModel: copilotModelCodex, APIFlavor: routing.APIFlavorOpenAI, Endpoints: []string{routing.CopilotEndpointResponses}},
			}
			if err := e.routes.SetVendorAccountModels(ctx, second, models); err != nil {
				t.Fatalf("models: %v", err)
			}
			seedVendorGroup(t, e.routes, vgGroupID, routing.VendorGitHubCopilot, "grp/", copilotDispatchAccountID, second)
			if err := e.routes.UpsertVendorAccountUsage(ctx, routing.VendorAccountUsage{
				AccountID: copilotDispatchAccountID, FiveHourPct: -1, WeeklyPct: -1, SpendLimit: "1900", SpendRemaining: "500",
				SpendUsedPct: 5, CreditStatus: "has_credits", UpdatedAt: now,
			}); err != nil {
				t.Fatalf("seed usage: %v", err)
			}

			quota := writeQuotaAnswer(t)
			e.up.setReply(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.Header.Get("Authorization"), "second-member-bearer") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"from second"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
					return
				}
				if marked {
					quota(w, r)
					return
				}
				w.Header().Set("Retry-After", "1800")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			})

			rec := vgPost(t, srv, "/v1/chat/completions", `{"model":"grp/`+copilotModelGemini+`","messages":[{"role":"user","content":"hi"}]}`)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from second") {
				t.Fatalf("status %d body %s, want the second member's answer", rec.Code, rec.Body.String())
			}
			until, ok := srv.VendorLimitCooldowns().Until(copilotDispatchAccountID, copilotModelGemini, time.Now())
			if !ok {
				t.Fatal("member 1 has no cooldown")
			}
			u, _, _ := e.routes.VendorAccountUsageByID(ctx, copilotDispatchAccountID)
			if marked {
				if until.After(time.Now().Add(routing.DefaultVendorLimitCooldown + time.Second)) {
					t.Fatalf("cooldown until %s, want about the default 60 s", until)
				}
				if u.SpendUsedPct != 100 || u.CreditStatus != "none" || u.SpendLimit != "1900" {
					t.Fatalf("snapshot = %+v, want exhausted keeping the limit", u)
				}
				// Another model the group serves skips the exhausted member at once.
				before := len(e.up.requests())
				rec = vgPost(t, srv, "/v1/responses", `{"model":"grp/`+copilotModelCodex+`","input":"hi"}`)
				for _, r := range e.up.requests()[before:] {
					if !strings.Contains(r.header.Get("Authorization"), "second-member-bearer") {
						t.Fatalf("the exhausted member was asked again for another model (status %d)", rec.Code)
					}
				}
			} else {
				if until.Before(time.Now().Add(1700 * time.Second)) {
					t.Fatalf("cooldown until %s, want about Retry-After 1800 s", until)
				}
				if u.SpendUsedPct != 5 || u.CreditStatus != "has_credits" {
					t.Fatalf("an unmarked 429 changed the snapshot: %+v", u)
				}
			}
		})
	}
}
