// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"strconv"
	"strings"
	"testing"
	"time"
)

// exhaustCopilotDispatchAccount writes a usage snapshot that puts the dispatch
// account's included credits at 100 % with billed overage not allowed (the
// account's default), resetting at resetAt (nil: unknown).
func exhaustCopilotDispatchAccount(t *testing.T, e *copilotDispatchE2E, resetAt *time.Time) {
	t.Helper()
	if err := e.routes.UpsertVendorAccountUsage(context.Background(), routing.VendorAccountUsage{
		AccountID: copilotDispatchAccountID, FiveHourPct: -1, WeeklyPct: -1, SpendUsedPct: 100, SpendRemaining: "0",
		CreditStatus: "none", SpendResetAt: resetAt, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertVendorAccountUsage: %v", err)
	}
}

// creditsRefusalBody reads every shape a credits refusal takes: the error
// envelope (error.type empty), the Claude Code billing_error block and the Codex
// usage_limit_reached block (with resets_at).
type creditsRefusalBody struct {
	Error struct {
		Type     string `json:"type"`
		Code     string `json:"code"`
		Message  string `json:"message"`
		ResetsAt int64  `json:"resets_at"`
	} `json:"error"`
}

// assertCreditsRefusal checks rec is the credits refusal (#481): 429 with the
// vendor_account.credits_exhausted code in the body shape wantType names ("" for
// the error envelope), X-Should-Retry false, and, for a known reset, a Retry-After
// of the seconds until it and the reset in RFC 3339 in the message (for the Codex
// block also as resets_at and in the promo header). Nothing may have reached the
// Copilot host.
func assertCreditsRefusal(t *testing.T, e *copilotDispatchE2E, rec *httptest.ResponseRecorder, reset *time.Time, wantType string) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	var got creditsRefusalBody
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v; body = %s", err, rec.Body.String())
	}
	if got.Error.Code != routing.CodeVendorCreditsExhausted || got.Error.Type != wantType {
		t.Fatalf("error = %+v, want code %q type %q", got.Error, routing.CodeVendorCreditsExhausted, wantType)
	}
	if h := rec.Header().Get("X-Should-Retry"); h != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", h)
	}
	if reset == nil {
		if h := rec.Header().Get("Retry-After"); h != "" {
			t.Fatalf("Retry-After = %q, want none for an unknown reset", h)
		}
		if strings.Contains(got.Error.Message, "reset at") {
			t.Fatalf("message = %q names a reset", got.Error.Message)
		}
	} else {
		secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		want := time.Until(*reset).Seconds()
		if err != nil || float64(secs) < want-60 || float64(secs) > want+60 {
			t.Fatalf("Retry-After = %q, want about %.0f seconds", rec.Header().Get("Retry-After"), want)
		}
		stamp := reset.UTC().Format(time.RFC3339)
		if !strings.Contains(got.Error.Message, stamp) {
			t.Fatalf("message = %q, want the reset %s", got.Error.Message, stamp)
		}
		if wantType == "usage_limit_reached" {
			if got.Error.ResetsAt != reset.Unix() {
				t.Fatalf("resets_at = %d, want %d", got.Error.ResetsAt, reset.Unix())
			}
			if promo := rec.Header().Get("X-Codex-Promo-Message"); !strings.HasPrefix(promo, "OP AI Gateway: ") || !strings.Contains(promo, stamp) {
				t.Fatalf("X-Codex-Promo-Message = %q, want the gateway's sentence with the reset", promo)
			}
		}
	}
	if n := len(e.up.requests()); n != 0 {
		t.Fatalf("Copilot host saw %d requests, want 0", n)
	}
}

// TestCopilotCreditsExhaustedAnswers429 drives the whole gateway with the owner's
// Copilot account as the only one serving the model and its included credits used
// up: every inference dialect answers 429 with the reset instead of 404
// routing.no_model_route -- Claude Code's billing_error block on /v1/messages, the
// Codex usage_limit_reached block on /v1/responses, the error envelope elsewhere --
// and records the refusal; a model no account serves still answers 404.
func TestCopilotCreditsExhaustedAnswers429(t *testing.T) {
	reset := time.Now().Add(36 * time.Hour).UTC().Truncate(time.Second)
	cases := []struct {
		name, path, body, model, wantType string
	}{
		{"openai chat", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, ""},
		{"openai chat stream", "/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini, ""},
		{"anthropic messages", "/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude, "billing_error"},
		{"anthropic messages stream", "/v1/messages", `{"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude, "billing_error"},
		{"openai responses", "/v1/responses", `{"input":"hi"}`, copilotModelCodex, "usage_limit_reached"},
		// Bodies the translate path cannot parse: the refusal must come from the
		// native-passthrough resolve, before that parse would turn it into a 400.
		{"anthropic messages unparsable for translate", "/v1/messages", `{"max_tokens":16,"messages":"not-a-list"}`, copilotModelClaude, "billing_error"},
		{"openai responses unparsable for translate", "/v1/responses", `{"input":42}`, copilotModelCodex, "usage_limit_reached"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
			exhaustCopilotDispatchAccount(t, e, &reset)
			rec := e.post(t, tc.path, withModel(t, tc.body, tc.model), nil)
			assertCreditsRefusal(t, e, rec, &reset, tc.wantType)
			ev := lastUsageEvent(t, e.srv)
			if ev.ErrorCode != routing.CodeVendorCreditsExhausted || ev.HTTPStatus != http.StatusTooManyRequests || ev.ReqPath != tc.path {
				t.Fatalf("usage row = %+v, want the credits refusal on %s", ev, tc.path)
			}
		})
	}

	t.Run("images generation", func(t *testing.T) {
		e := newCopilotImagesE2E(t)
		exhaustCopilotDispatchAccount(t, e, &reset)
		rec := e.post(t, "/v1/images/generations", `{"model":"`+copilotModelImage+`","prompt":"a lighthouse","n":1}`, nil)
		assertCreditsRefusal(t, e, rec, &reset, "")
	})

	t.Run("an unknown reset has no Retry-After", func(t *testing.T) {
		e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
		exhaustCopilotDispatchAccount(t, e, nil)
		for _, c := range []struct{ path, body, model string }{
			{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, copilotModelGemini},
			{"/v1/messages", `{"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, copilotModelClaude},
			{"/v1/responses", `{"input":"hi"}`, copilotModelCodex},
		} {
			// Without a reset the client blocks have nothing to state: every
			// dialect gets the error envelope.
			rec := e.post(t, c.path, withModel(t, c.body, c.model), nil)
			assertCreditsRefusal(t, e, rec, nil, "")
		}
	})

	t.Run("an unknown model stays 404", func(t *testing.T) {
		e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
		exhaustCopilotDispatchAccount(t, e, &reset)
		rec := e.post(t, "/v1/chat/completions", withModel(t, `{"messages":[{"role":"user","content":"hi"}]}`, "no-such-model"), nil)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), routing.ErrNoModelRoute.Error()) {
			t.Fatalf("status = %d body = %s, want 404 %s", rec.Code, rec.Body.String(), routing.ErrNoModelRoute.Error())
		}
		if h := rec.Header().Get("Retry-After"); h != "" {
			t.Fatalf("Retry-After = %q on a 404", h)
		}
	})
}

// TestCompletionErrorMapsCreditsRefusal pins the one mapping every resolve-error
// writer shares: status, code and message of a VendorCreditsExhaustedError, with
// and without a known reset, wrapped or not.
func TestCompletionErrorMapsCreditsRefusal(t *testing.T) {
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	known := error(&routing.VendorCreditsExhaustedError{ResetAt: &reset})
	for _, err := range []error{known, errors.Join(errors.New("wrapped"), known)} {
		if got := completionHTTPStatus(err); got != http.StatusTooManyRequests {
			t.Fatalf("completionHTTPStatus = %d, want 429", got)
		}
		if got := completionErrorCode(err); got != routing.CodeVendorCreditsExhausted {
			t.Fatalf("completionErrorCode = %q", got)
		}
		if msg := completionErrorResponse(err).Error.Message; !strings.Contains(msg, "2027-01-01T00:00:00Z") {
			t.Fatalf("message = %q, want the RFC 3339 reset", msg)
		}
	}
	unknown := &routing.VendorCreditsExhaustedError{}
	if msg := completionErrorResponse(unknown).Error.Message; !strings.Contains(msg, "not known") {
		t.Fatalf("message = %q, want the unknown-reset wording", msg)
	}
	// A reset already past by the time the answer is written still asks for at
	// least one second, never zero or a negative wait.
	rec := httptest.NewRecorder()
	past := time.Now().Add(-time.Hour)
	writeCompletionErrorCaptured(rec, &routing.VendorCreditsExhaustedError{ResetAt: &past})
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After for a past reset = %q, want 1", got)
	}
}
