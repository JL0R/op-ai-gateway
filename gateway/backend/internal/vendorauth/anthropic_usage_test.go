// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vendorauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const anthropicUsageBody = `{
  "five_hour":  {"utilization": 37.5, "resets_at": "2026-11-24T15:00:00.123456+00:00"},
  "seven_day":  {"utilization": 81,   "resets_at": "2026-11-28T09:30:00Z"},
  "seven_day_opus": null,
  "extra_usage": {"is_enabled": false}
}`

func TestFetchAnthropicSubscriptionUsageParsesBothWindows(t *testing.T) {
	client, rec := newProbeClient(t, respondWith(http.StatusOK, anthropicUsageBody))

	got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if err != nil {
		t.Fatalf("FetchAnthropicSubscriptionUsage: %v", err)
	}
	if got.FiveHourPct != 37.5 || got.WeeklyPct != 81 {
		t.Fatalf("pcts = %v / %v, want 37.5 / 81", got.FiveHourPct, got.WeeklyPct)
	}
	wantFive := time.Date(2026, 11, 24, 15, 0, 0, 123456000, time.UTC)
	if got.FiveHourResetAt == nil || !got.FiveHourResetAt.Equal(wantFive) {
		t.Fatalf("five-hour reset = %v, want %v", got.FiveHourResetAt, wantFive)
	}
	wantWeek := time.Date(2026, 11, 28, 9, 30, 0, 0, time.UTC)
	if got.WeeklyResetAt == nil || !got.WeeklyResetAt.Equal(wantWeek) {
		t.Fatalf("weekly reset = %v, want %v", got.WeeklyResetAt, wantWeek)
	}
	if got.SpendUsedPct != -1 {
		t.Fatalf("SpendUsedPct = %v, want unknown", got.SpendUsedPct)
	}

	reqs := rec.all()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	r := reqs[0]
	if r.Method != http.MethodGet || r.Host != "api.anthropic.com" || r.Path != "/api/oauth/usage" || len(r.Query) != 0 {
		t.Fatalf("request = %s %s%s ?%v, want GET api.anthropic.com/api/oauth/usage", r.Method, r.Host, r.Path, r.Query)
	}
	if h := r.Header.Get("Authorization"); h != "Bearer "+probeSecret {
		t.Fatalf("Authorization = %q", h)
	}
	if h := r.Header.Get("anthropic-beta"); h != AnthropicBeta {
		t.Fatalf("anthropic-beta = %q, want %q", h, AnthropicBeta)
	}
	if h := r.Header.Get("User-Agent"); h != AnthropicUsageUserAgent {
		t.Fatalf("User-Agent = %q, want %q", h, AnthropicUsageUserAgent)
	}
}

func TestFetchAnthropicSubscriptionUsageNullFiveHourStaysUnknown(t *testing.T) {
	client, _ := newProbeClient(t, respondWith(http.StatusOK, `{"five_hour": null, "seven_day": {"utilization": 12, "resets_at": "2026-11-28T09:30:00Z"}}`))

	got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if err != nil {
		t.Fatalf("FetchAnthropicSubscriptionUsage: %v", err)
	}
	if got.FiveHourPct != -1 || got.FiveHourResetAt != nil {
		t.Fatalf("five-hour = %v / %v, want unknown (-1, nil)", got.FiveHourPct, got.FiveHourResetAt)
	}
	if got.WeeklyPct != 12 || got.WeeklyResetAt == nil {
		t.Fatalf("weekly = %v / %v, want 12 and a reset", got.WeeklyPct, got.WeeklyResetAt)
	}
}

func TestFetchAnthropicSubscriptionUsageRateLimited(t *testing.T) {
	client, _ := newProbeClient(t, respondWith(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_error"}}`))

	_, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if !errors.Is(err, ErrUsageRateLimited) {
		t.Fatalf("err = %v, want ErrUsageRateLimited", err)
	}
}

func TestFetchAnthropicSubscriptionUsageUnusableAnswers(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"401":            respondWith(http.StatusUnauthorized, `{}`),
		"500":            respondWith(http.StatusInternalServerError, `{}`),
		"not json":       respondWith(http.StatusOK, `<html>`),
		"no windows":     respondWith(http.StatusOK, `{"five_hour": null, "seven_day": null}`),
		"wrong typed":    respondWith(http.StatusOK, `{"five_hour": {"utilization": "high", "resets_at": 5}}`),
		"bad reset time": respondWith(http.StatusOK, `{"five_hour": {"resets_at": "tomorrow"}}`),
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newProbeClient(t, h)
			_, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
			if err == nil || errors.Is(err, ErrUsageRateLimited) {
				t.Fatalf("err = %v, want a non-rate-limit error", err)
			}
		})
	}
}

// TestFetchAnthropicSubscriptionUsageNoWindowDescribesTheShape: an answer without
// a readable window (a budget-billed account's, whose shape this project has not
// seen) describes its SHAPE in the error so the Debug log tells what the vendor
// sent: every field name with its JSON type, objects and arrays (by their first
// element) opened up to three levels, sorted -- never a value, and no name that is
// not a plain snake_case identifier (it could otherwise smuggle vendor text into
// the log).
func TestFetchAnthropicSubscriptionUsageNoWindowDescribesTheShape(t *testing.T) {
	body := `{
	  "seven_day": null,
	  "five_hour": null,
	  "extra_usage": {"is_enabled": true, "monthly_limit": 123456, "currency": "EUR"},
	  "limits": [{"kind": "spend", "window": {"resets_at": "2027-01-01T00:00:00Z", "deep": {"deeper": 1}}}, {"other": 2}],
	  "indicator": false,
	  "empty": [],
	  "Not A Name!": "secret-value"
	}`
	client, _ := newProbeClient(t, respondWith(http.StatusOK, body))

	_, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if err == nil {
		t.Fatal("err = nil, want a no-readable-window error")
	}
	const want = "vendorauth: usage answer carried no readable window (shape: " +
		"empty[0], " +
		"extra_usage{currency:string, is_enabled:bool, monthly_limit:number}, " +
		"five_hour:null, " +
		"indicator:bool, " +
		"limits[2]{kind:string, window{deep:object, resets_at:string}}, " +
		"seven_day:null)"
	if err.Error() != want {
		t.Fatalf("err = %q\nwant  %q", err.Error(), want)
	}
	for _, leak := range []string{"123456", "EUR", "secret-value", "2027", "Not A Name"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("err %q carries the value %q", err.Error(), leak)
		}
	}
}

// TestUsageBodyShapeIsBounded: a body with very many fields is cut off with a
// marker instead of growing the log line without bound.
func TestUsageBodyShapeIsBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := range 500 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"f%03d": 1`, i)
	}
	b.WriteString("}")
	got := usageBodyShape([]byte(b.String()))
	if !strings.HasSuffix(got, ", ...") {
		t.Fatalf("shape does not end in the cut-off marker: %q", got[len(got)-40:])
	}
	if n := strings.Count(got, ":number"); n != maxUsageShapeEntries {
		t.Fatalf("listed %d entries, want %d", n, maxUsageShapeEntries)
	}
}

// anthropicBudgetBody has the shape a budget-billed (Enterprise, API-billed)
// account's /api/oauth/usage answered with in 2026-12 (trimmed to the fields that
// matter): every window null, the budget in "spend" as money -- an integer
// amount in the currency's minor unit with its decimal exponent. The amounts are
// made up.
const anthropicBudgetBody = `{
  "five_hour": null, "seven_day": null, "seven_day_opus": null, "limits": [],
  "extra_usage": {"is_enabled": true, "monthly_limit": 500000, "used_credits": 305012, "utilization": 61.0, "currency": "EUR", "decimal_places": 2},
  "spend": {
    "enabled": true, "percent": 61, "severity": "normal", "disclaimer": "x",
    "limit": {"amount_minor": 500000, "currency": "EUR", "exponent": 2},
    "used":  {"amount_minor": 305012, "currency": "EUR", "exponent": 2},
    "cap": {"credits": {}, "money": null}, "spent": {"credits": {}, "money": null}
  }
}`

func TestFetchAnthropicSubscriptionUsageReadsTheBudget(t *testing.T) {
	client, _ := newProbeClient(t, respondWith(http.StatusOK, anthropicBudgetBody))

	got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if err != nil {
		t.Fatalf("FetchAnthropicSubscriptionUsage: %v", err)
	}
	if got.SpendUnit != "EUR" || got.SpendLimit != "5000.00" || got.SpendUsed != "3050.12" || got.SpendRemaining != "1949.88" {
		t.Fatalf("spend = %q %q used / %q limit / %q remaining, want EUR 3050.12 / 5000.00 / 1949.88",
			got.SpendUnit, got.SpendUsed, got.SpendLimit, got.SpendRemaining)
	}
	// The share is computed from the amounts, not taken from "percent", whose
	// scale no live sample has pinned.
	if want := 305012.0 / 500000 * 100; got.SpendUsedPct != want {
		t.Fatalf("SpendUsedPct = %v, want %v", got.SpendUsedPct, want)
	}
	if got.SpendResetAt != nil {
		t.Fatalf("SpendResetAt = %v, want nil (the body names no reset; the headers do)", got.SpendResetAt)
	}
	if got.FiveHourPct != -1 || got.WeeklyPct != -1 || got.FiveHourResetAt != nil || got.WeeklyResetAt != nil {
		t.Fatalf("windows = %v/%v, want unknown", got.FiveHourPct, got.WeeklyPct)
	}
}

func TestFetchAnthropicSubscriptionUsageBudgetEdgeCases(t *testing.T) {
	spend := func(s string) string {
		return `{"five_hour": null, "seven_day": null, "spend": ` + s + `}`
	}
	money := func(amount, currency string, exp int) string {
		return fmt.Sprintf(`{"amount_minor": %s, "currency": %q, "exponent": %d}`, amount, currency, exp)
	}
	t.Run("overspent budget leaves nothing remaining and caps the share at 100", func(t *testing.T) {
		body := spend(`{"enabled": true, "limit": ` + money("1000", "USD", 2) + `, "used": ` + money("1250", "USD", 2) + `}`)
		client, _ := newProbeClient(t, respondWith(http.StatusOK, body))
		got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
		if err != nil {
			t.Fatal(err)
		}
		if got.SpendRemaining != "0.00" || got.SpendUsedPct != 100 || got.SpendUsed != "12.50" {
			t.Fatalf("got %q remaining, %v %%, %q used; want 0.00, 100, 12.50", got.SpendRemaining, got.SpendUsedPct, got.SpendUsed)
		}
	})
	t.Run("a lower-case currency code is upper-cased", func(t *testing.T) {
		body := spend(`{"enabled": true, "limit": ` + money("1000", "eur", 2) + `, "used": ` + money("10", "eur", 2) + `}`)
		client, _ := newProbeClient(t, respondWith(http.StatusOK, body))
		got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
		if err != nil {
			t.Fatal(err)
		}
		if got.SpendUnit != "EUR" {
			t.Fatalf("SpendUnit = %q, want EUR", got.SpendUnit)
		}
	})
	t.Run("exponent zero", func(t *testing.T) {
		body := spend(`{"enabled": true, "limit": ` + money("5000", "JPY", 0) + `, "used": ` + money("0", "JPY", 0) + `}`)
		client, _ := newProbeClient(t, respondWith(http.StatusOK, body))
		got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
		if err != nil {
			t.Fatal(err)
		}
		if got.SpendLimit != "5000" || got.SpendUsed != "0" || got.SpendUsedPct != 0 {
			t.Fatalf("got %q / %q at %v %%, want 0 / 5000 at 0", got.SpendUsed, got.SpendLimit, got.SpendUsedPct)
		}
	})
	// Each of these is no usable budget: with no window either, the answer stays
	// the no-readable-window error.
	for name, body := range map[string]string{
		"disabled":            spend(`{"enabled": false, "limit": ` + money("1000", "EUR", 2) + `, "used": ` + money("10", "EUR", 2) + `}`),
		"no limit":            spend(`{"enabled": true, "limit": null, "used": ` + money("10", "EUR", 2) + `}`),
		"zero limit":          spend(`{"enabled": true, "limit": ` + money("0", "EUR", 2) + `, "used": ` + money("0", "EUR", 2) + `}`),
		"currency mismatch":   spend(`{"enabled": true, "limit": ` + money("1000", "EUR", 2) + `, "used": ` + money("10", "USD", 2) + `}`),
		"exponent mismatch":   spend(`{"enabled": true, "limit": ` + money("1000", "EUR", 2) + `, "used": ` + money("10", "EUR", 3) + `}`),
		"exponent too large":  spend(`{"enabled": true, "limit": ` + money("1000", "EUR", 9) + `, "used": ` + money("10", "EUR", 9) + `}`),
		"fractional amount":   spend(`{"enabled": true, "limit": ` + money("1000.5", "EUR", 2) + `, "used": ` + money("10", "EUR", 2) + `}`),
		"negative amount":     spend(`{"enabled": true, "limit": ` + money("1000", "EUR", 2) + `, "used": ` + money("-10", "EUR", 2) + `}`),
		"odd currency":        spend(`{"enabled": true, "limit": ` + money("1000", "<b>", 2) + `, "used": ` + money("10", "<b>", 2) + `}`),
		"exponent missing":    spend(`{"enabled": true, "limit": {"amount_minor": 1000, "currency": "EUR"}, "used": {"amount_minor": 10, "currency": "EUR"}}`),
		"exponent a string":   spend(`{"enabled": true, "limit": {"amount_minor": 1000, "currency": "EUR", "exponent": "2"}, "used": {"amount_minor": 10, "currency": "EUR", "exponent": "2"}}`),
		"exponent fractional": spend(`{"enabled": true, "limit": {"amount_minor": 1000, "currency": "EUR", "exponent": 2.5}, "used": {"amount_minor": 10, "currency": "EUR", "exponent": 2.5}}`),
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newProbeClient(t, respondWith(http.StatusOK, body))
			got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
			if err == nil {
				t.Fatalf("err = nil (spend %q / %q), want the no-readable-window error", got.SpendUsed, got.SpendLimit)
			}
		})
	}
}

// TestFetchAnthropicSubscriptionUsageWindowPlanIgnoresSpend: beside a readable
// window (a Pro / Max plan) "spend" is the optional extra usage, not a budget,
// and is left out -- the same rule as the overage headers' scrape.
func TestFetchAnthropicSubscriptionUsageWindowPlanIgnoresSpend(t *testing.T) {
	body := `{"five_hour": {"utilization": 20, "resets_at": "2026-11-24T15:00:00Z"}, "seven_day": null,
	  "spend": {"enabled": true, "limit": {"amount_minor": 1000, "currency": "USD", "exponent": 2}, "used": {"amount_minor": 990, "currency": "USD", "exponent": 2}}}`
	client, _ := newProbeClient(t, respondWith(http.StatusOK, body))
	got, err := FetchAnthropicSubscriptionUsage(context.Background(), client, probeSecret)
	if err != nil {
		t.Fatal(err)
	}
	if got.FiveHourPct != 20 {
		t.Fatalf("FiveHourPct = %v, want 20", got.FiveHourPct)
	}
	if got.SpendUsedPct != -1 || got.SpendLimit != "" || got.SpendUsed != "" || got.SpendUnit != "" {
		t.Fatalf("spend = %v %% %q / %q %q, want unknown", got.SpendUsedPct, got.SpendUsed, got.SpendLimit, got.SpendUnit)
	}
}
