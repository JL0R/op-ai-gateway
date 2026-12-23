// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vendorauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file holds the active usage fetch for a Claude (Pro / Max) subscription:
// one GET AnthropicOAuthUsageURL that asks how much of the account's five-hour and
// weekly windows is used and when each resets. It is the pull counterpart of the
// passive anthropic-ratelimit-* header scrape the gateway runs on every served
// request, and its answer is the same OpenAISubscriptionUsage snapshot the ChatGPT
// pull returns (the type is the shared usage snapshot; the credit and spend fields
// stay unknown here).
//
// Unlike the ChatGPT fetch this one has an error return: the group failover that
// calls it must tell a rate-limited endpoint (back off) from any other miss, so a
// 429 is the typed ErrUsageRateLimited. Every other failure (non-2xx, redirect,
// transport error, a body with no readable window) is a plain error whose text
// carries no token and no vendor text; the one exception is a body with no readable
// window, whose error describes the body's shape (field names and JSON types, plain
// identifiers only, never a value) so the log shows what an unknown plan sent.

// ErrUsageRateLimited is returned by a usage fetch the vendor answered with HTTP
// 429. The usage endpoint is undocumented and throttles hard, so the caller backs
// off exponentially rather than retrying.
var ErrUsageRateLimited = errors.New("vendorauth: usage endpoint rate limited")

// maxUsageResponseBytes bounds the usage body read; a real answer is a few hundred
// bytes.
const maxUsageResponseBytes = 64 << 10

// FetchAnthropicSubscriptionUsage reads the usage of a Claude subscription with
// GET AnthropicOAuthUsageURL and the bearer accessToken. The body is mapped as
// five_hour -> the five-hour window and seven_day -> the weekly window, each by
// utilization (0..100, clamped) and resets_at (RFC 3339). A window that is null or
// absent (a weekly-only plan has no five_hour) stays unknown: -1 and nil. A plan
// without any window (a budget-billed account) reads its budget from "spend"
// instead (readAnthropicBudget). A body from which neither a window nor a budget
// could be read is an error, so the caller never stores an empty snapshot as a
// success.
//
// REVERSE-ENGINEERED / VERIFY-LIVE.
func FetchAnthropicSubscriptionUsage(ctx context.Context, httpClient *http.Client, accessToken string) (OpenAISubscriptionUsage, error) {
	unknown := unknownOpenAISubscriptionUsage()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, AnthropicOAuthUsageURL, nil)
	if err != nil {
		return unknown, errors.New("vendorauth: build usage request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", authBearerPrefix+accessToken)
	req.Header.Set("anthropic-beta", AnthropicBeta)
	req.Header.Set("User-Agent", AnthropicUsageUserAgent)
	status, body, err := sendCapped(withoutRedirects(httpClient), req, maxUsageResponseBytes)
	if err != nil {
		// Transport error text may quote the request; drop it.
		return unknown, errors.New("vendorauth: usage request failed")
	}
	if status == http.StatusTooManyRequests {
		return unknown, ErrUsageRateLimited
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return unknown, fmt.Errorf("vendorauth: usage endpoint answered HTTP %d", status)
	}
	usage, known := parseAnthropicSubscriptionUsage(body)
	if !known {
		const msg = "vendorauth: usage answer carried no readable window"
		if shape := usageBodyShape(body); shape != "" {
			return unknown, fmt.Errorf("%s (shape: %s)", msg, shape)
		}
		return unknown, errors.New(msg)
	}
	return usage, nil
}

// usageFieldName is what a field name must look like to be named in an error: a
// plain snake_case identifier. Anything else is left out, so the error can never
// carry free vendor text.
var usageFieldName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

const (
	// maxUsageShapeEntries bounds how many fields (at every level together) a shape
	// lists before it is cut off with ", ...".
	maxUsageShapeEntries = 96
	// maxUsageShapeDepth is how many levels of objects (and arrays) a shape opens;
	// a deeper one reads only as "name:object" / "name[n]".
	maxUsageShapeDepth = 3
)

// usageBodyShape describes the SHAPE of a JSON object body for the error of an
// answer without a readable window, so the Debug log shows what a plan the parser
// does not know sent (a budget-billed account has no window) without any value:
// every field as name:type (null, bool, number, string), an object as
// name{fields}, an array as name[length] followed by its first element's fields
// when that is an object; sorted by name, opened up to maxUsageShapeDepth levels,
// at most maxUsageShapeEntries fields in all. Only plain snake_case names are
// listed. "" when the body is no object or has no field worth listing.
func usageBodyShape(body []byte) string {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	budget := maxUsageShapeEntries
	return describeUsageObject(obj, 1, &budget)
}

// describeUsageObject lists obj's fields as usageBodyShape describes them; budget
// is the number of fields still allowed across the whole shape.
func describeUsageObject(obj map[string]json.RawMessage, depth int, budget *int) string {
	names := make([]string, 0, len(obj))
	for name := range obj {
		if usageFieldName.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		if *budget <= 0 {
			parts = append(parts, "...")
			break
		}
		*budget--
		parts = append(parts, name+describeUsageValue(obj[name], depth, budget))
	}
	return strings.Join(parts, ", ")
}

// describeUsageValue is the type suffix of one field: ":null", ":bool", ":number",
// ":string", "{fields}" (or ":object" past the depth limit), "[n]" plus "{fields}"
// of an object first element.
func describeUsageValue(raw json.RawMessage, depth int, budget *int) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ":invalid"
	}
	switch x := v.(type) {
	case nil:
		return ":null"
	case bool:
		return ":bool"
	case float64:
		return ":number"
	case string:
		return ":string"
	case map[string]any:
		return describeUsageNested(raw, depth, budget, ":object")
	case []any:
		suffix := fmt.Sprintf("[%d]", len(x))
		var items []json.RawMessage
		if len(x) == 0 || json.Unmarshal(raw, &items) != nil {
			return suffix
		}
		if _, isObject := x[0].(map[string]any); !isObject {
			return suffix
		}
		return suffix + strings.TrimPrefix(describeUsageNested(items[0], depth, budget, ""), ":")
	}
	return ":unknown"
}

// describeUsageNested opens an object one level deeper ("{fields}"), or answers
// flat past the depth limit.
func describeUsageNested(raw json.RawMessage, depth int, budget *int, flat string) string {
	if depth >= maxUsageShapeDepth {
		return flat
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return flat
	}
	return "{" + describeUsageObject(obj, depth+1, budget) + "}"
}

// anthropicUsageWindow is one window of the usage body. The fields stay raw so a
// value of the wrong type reads as unknown instead of a fabricated zero.
type anthropicUsageWindow struct {
	Utilization json.RawMessage `json:"utilization"`
	ResetsAt    json.RawMessage `json:"resets_at"`
}

// parseAnthropicSubscriptionUsage reads the usage body and reports whether at least
// one window field could be read. Decode errors are deliberately ignored, as in
// parseOpenAISubscriptionUsage: whatever could not be decoded reads as unknown.
func parseAnthropicSubscriptionUsage(body []byte) (OpenAISubscriptionUsage, bool) {
	var env struct {
		FiveHour *anthropicUsageWindow `json:"five_hour"`
		SevenDay *anthropicUsageWindow `json:"seven_day"`
		Spend    *anthropicUsageSpend  `json:"spend"`
	}
	_ = json.Unmarshal(body, &env)

	usage := unknownOpenAISubscriptionUsage()
	usage.FiveHourPct, usage.FiveHourResetAt = readAnthropicUsageWindow(env.FiveHour)
	usage.WeeklyPct, usage.WeeklyResetAt = readAnthropicUsageWindow(env.SevenDay)
	known := usage.FiveHourPct != unknownUsagePct || usage.FiveHourResetAt != nil ||
		usage.WeeklyPct != unknownUsagePct || usage.WeeklyResetAt != nil
	// "spend" is a usage budget only on a plan without windows; beside a window
	// (Pro / Max) it describes the optional extra usage and is left out, the same
	// rule as the overage headers' scrape.
	if !known && readAnthropicBudget(env.Spend, &usage) {
		known = true
	}
	return usage, known
}

// anthropicUsageSpend is the "spend" object of a budget-billed account's usage
// body: whether the budget is on, and its limit and use as money.
type anthropicUsageSpend struct {
	Enabled bool                 `json:"enabled"`
	Limit   *anthropicUsageMoney `json:"limit"`
	Used    *anthropicUsageMoney `json:"used"`
}

// anthropicUsageMoney is an amount of money: an integer count of the currency's
// minor unit and the decimal exponent that scales it (500000 with exponent 2 is
// 5000.00). The amount and the exponent stay raw so a missing, fractional or
// wrong-typed one is refused instead of read as 0 or rounded.
type anthropicUsageMoney struct {
	AmountMinor json.RawMessage `json:"amount_minor"`
	Currency    string          `json:"currency"`
	Exponent    json.RawMessage `json:"exponent"`
}

// anthropicCurrency is what a currency code must look like to be stored: three
// ASCII letters, ISO 4217 style.
var anthropicCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

// maxMoneyExponent bounds the decimal exponent of an amount; real currencies use
// 0 to 4.
const maxMoneyExponent = 6

// readAnthropicBudget fills usage's spend control from a budget-billed account's
// "spend": SpendUnit the currency, SpendLimit / SpendUsed / SpendRemaining the
// amounts as plain decimals with the exponent's digits (remaining never below 0)
// and SpendUsedPct the used share computed from them (0..100, clamped). The
// vendor's own "percent" is not read: no live sample has pinned its scale. The
// body names no reset, so SpendResetAt stays unknown (the overage headers carry
// it, and the merge keeps theirs). It reports false, leaving usage as it was,
// for a budget that is off or not readable as one: a missing or non-positive
// limit, a used amount in another currency or exponent, a missing, non-integer
// or out-of-range exponent, a negative or non-integer amount, or a currency that
// is no three-letter code (compared and stored upper-cased).
func readAnthropicBudget(sp *anthropicUsageSpend, usage *OpenAISubscriptionUsage) bool {
	if sp == nil || !sp.Enabled || sp.Limit == nil || sp.Used == nil {
		return false
	}
	lim, used := *sp.Limit, *sp.Used
	currency := strings.ToUpper(lim.Currency)
	if currency != strings.ToUpper(used.Currency) || !anthropicCurrency.MatchString(currency) {
		return false
	}
	exp, okExp := readMoneyExponent(lim.Exponent)
	if usedExp, ok := readMoneyExponent(used.Exponent); !okExp || !ok || usedExp != exp {
		return false
	}
	limit, okLimit := readMinorAmount(lim.AmountMinor)
	spent, okUsed := readMinorAmount(used.AmountMinor)
	if !okLimit || !okUsed || limit <= 0 {
		return false
	}
	usage.SpendUnit = currency
	usage.SpendLimit = formatMinorAmount(limit, exp)
	usage.SpendUsed = formatMinorAmount(spent, exp)
	usage.SpendRemaining = formatMinorAmount(max(0, limit-spent), exp)
	usage.SpendUsedPct = math.Min(float64(spent)/float64(limit)*100, maxUsagePct)
	return true
}

// maxMinorAmount bounds an amount in minor units so the arithmetic on it cannot
// overflow (2^53, the largest integer a JSON number holds exactly).
const maxMinorAmount = 1 << 53

// readMoneyExponent reads a decimal exponent, an integer 0..maxMoneyExponent;
// false for an absent, null, fractional, wrong-typed or out-of-range one.
func readMoneyExponent(raw json.RawMessage) (int, bool) {
	var n int
	if json.Unmarshal(raw, &n) != nil || n < 0 || n > maxMoneyExponent {
		return 0, false
	}
	return n, true
}

// readMinorAmount reads a non-negative integer amount of minor units; false for an
// absent, fractional, negative, wrong-typed or too large one.
func readMinorAmount(raw json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(raw, &n) != nil || n < 0 || n > maxMinorAmount {
		return 0, false
	}
	return n, true
}

// formatMinorAmount writes n minor units with exp decimal digits: 305012 with
// exponent 2 is "3050.12", 5000 with exponent 0 is "5000".
func formatMinorAmount(n int64, exp int) string {
	if exp == 0 {
		return strconv.FormatInt(n, 10)
	}
	scale := int64(1)
	for range exp {
		scale *= 10
	}
	return fmt.Sprintf("%d.%0*d", n/scale, exp, n%scale)
}

func readAnthropicUsageWindow(w *anthropicUsageWindow) (float64, *time.Time) {
	if w == nil {
		return unknownUsagePct, nil
	}
	return readUsagePct(w.Utilization), readRFC3339Time(w.ResetsAt)
}

// readRFC3339Time reads an RFC 3339 timestamp (fractional seconds allowed) as UTC:
// nil (unknown) for an absent, null, wrong-typed or unparsable value.
func readRFC3339Time(raw json.RawMessage) *time.Time {
	var s string
	if json.Unmarshal(raw, &s) != nil || s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Unix() <= 0 || t.Unix() > maxEpochSeconds {
		return nil
	}
	t = t.UTC()
	return &t
}
