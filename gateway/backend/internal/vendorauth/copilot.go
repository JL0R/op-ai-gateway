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
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrCopilotNoSeat marks a GitHub account that has no Copilot seat: the token
// exchange answers HTTP 404. REVERSE-ENGINEERED / VERIFY-LIVE.
var ErrCopilotNoSeat = errors.New("vendorauth: GitHub account has no Copilot seat")

// CopilotHeaders carries the operator-overridable editor and plugin versions;
// an empty field falls back to the package default.
type CopilotHeaders struct {
	EditorVersion string
	PluginVersion string
}

// Static returns the five static headers every Copilot request carries.
func (h CopilotHeaders) Static() map[string]string {
	ev := firstNonEmpty(h.EditorVersion, CopilotEditorVersionDefault)
	pv := firstNonEmpty(h.PluginVersion, CopilotPluginVersionDefault)
	return map[string]string{
		"Editor-Version":         "vscode/" + ev,
		"Editor-Plugin-Version":  "copilot-chat/" + pv,
		"Copilot-Integration-Id": CopilotIntegrationID,
		"User-Agent":             "GitHubCopilotChat/" + pv,
		"Openai-Intent":          CopilotOpenAIIntent,
	}
}

// CopilotDevice is the RFC 8628 device authorization response.
type CopilotDevice struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	Interval        time.Duration
	ExpiresIn       time.Duration
}

// CopilotDeviceStart begins the GitHub device flow.
func CopilotDeviceStart(ctx context.Context, c *http.Client, ep CopilotEndpoints) (CopilotDevice, error) {
	form := url.Values{"client_id": {ep.ClientID}, "scope": {CopilotScope}}
	status, body, err := post(ctx, c, ep.DeviceCodeURL, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return CopilotDevice{}, err
	}
	if status < 200 || status > 299 {
		return CopilotDevice{}, newStatusError(status, body)
	}
	var resp struct {
		DeviceCode      string      `json:"device_code"`
		UserCode        string      `json:"user_code"`
		VerificationURI string      `json:"verification_uri"`
		Interval        json.Number `json:"interval"`
		ExpiresIn       json.Number `json:"expires_in"`
	}
	if jsonErr := json.Unmarshal(body, &resp); jsonErr != nil {
		return CopilotDevice{}, fmt.Errorf("%w: %v", ErrBadTokenResponse, jsonErr)
	}
	if resp.DeviceCode == "" || resp.UserCode == "" || resp.VerificationURI == "" {
		return CopilotDevice{}, fmt.Errorf("%w: device start missing device_code, user_code or verification_uri", ErrBadTokenResponse)
	}
	return CopilotDevice{
		DeviceCode:      resp.DeviceCode,
		UserCode:        resp.UserCode,
		VerificationURI: resp.VerificationURI,
		Interval:        intervalSeconds(resp.Interval),
		ExpiresIn:       intervalSeconds(resp.ExpiresIn),
	}, nil
}

// CopilotPollState is the outcome of one device-flow poll.
type CopilotPollState int

// Poll outcomes.
const (
	CopilotPollPending CopilotPollState = iota
	CopilotPollSlowDown
	CopilotPollDone
)

// CopilotDevicePoll performs one poll. GitHub reports pending, slow_down,
// expired_token and access_denied inside an HTTP 200 JSON body; expired_token
// and access_denied are returned as errors matching ErrAuthRejected. The caller
// owns the cadence. On CopilotPollSlowDown the caller must add 5 seconds to its
// polling interval (RFC 8628 section 3.5). Any non-nil error is terminal for the
// device flow: the caller must stop polling and start a new device flow.
func CopilotDevicePoll(ctx context.Context, c *http.Client, ep CopilotEndpoints, deviceCode string) (githubToken string, state CopilotPollState, err error) {
	form := url.Values{
		"client_id":   {ep.ClientID},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	status, body, err := post(ctx, c, ep.AccessTokenURL, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if jsonErr := json.Unmarshal(body, &resp); jsonErr != nil || (resp.AccessToken == "" && resp.Error == "") {
		if status < 200 || status > 299 {
			return "", 0, newStatusError(status, body)
		}
		return "", 0, fmt.Errorf("%w: device poll answer has neither access_token nor error", ErrBadTokenResponse)
	}
	switch resp.Error {
	case "":
		return resp.AccessToken, CopilotPollDone, nil
	case "authorization_pending":
		return "", CopilotPollPending, nil
	case "slow_down":
		return "", CopilotPollSlowDown, nil
	case "expired_token", "access_denied":
		return "", 0, fmt.Errorf("%w: %s", ErrAuthRejected, resp.Error)
	}
	// Unknown error code: keep the real HTTP status (GitHub answers 200).
	return "", 0, newStatusError(status, body)
}

// ValidCopilotAPIHost reports whether raw is an acceptable Copilot API root and
// returns its normalized "https://host" form. Accepted: https, no userinfo, no
// path (a lone "/" is fine), query or fragment, and host api.githubcopilot.com
// or api.<label>.githubcopilot.com. There is deliberately no bypass: the host
// receives the Copilot bearer.
func ValidCopilotAPIHost(raw string) (string, bool) {
	host, ok := copilotRootHost(raw)
	if !ok || !copilotLabelledHost(host, "api") {
		return "", false
	}
	return "https://" + host, true
}

// ValidCopilotProxyHost is ValidCopilotAPIHost for the completions proxy root
// the exchange reports as endpoints.proxy: the same URL rules (https, no
// userinfo, port, path, query or fragment, lower case) with host
// proxy.githubcopilot.com, proxy.<label>.githubcopilot.com or
// copilot-proxy.githubusercontent.com. It is as strict as the API host's
// check because the proxy host receives the Copilot bearer too.
// REVERSE-ENGINEERED / VERIFY-LIVE.
func ValidCopilotProxyHost(raw string) (string, bool) {
	host, ok := copilotRootHost(raw)
	if !ok || (host != "copilot-proxy.githubusercontent.com" && !copilotLabelledHost(host, "proxy")) {
		return "", false
	}
	return "https://" + host, true
}

// copilotRootHost is the host of raw when raw is a bare https root: no
// userinfo, port, path (a lone "/" is fine), query or fragment, and a host
// already in lower case.
func copilotRootHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" ||
		(u.Path != "" && u.Path != "/") {
		return "", false
	}
	host := u.Hostname()
	if host != strings.ToLower(host) || host != u.Host {
		return "", false
	}
	return host, true
}

// copilotLabelledHost reports whether host is <service>.githubcopilot.com or
// <service>.<label>.githubcopilot.com with label one DNS label.
func copilotLabelledHost(host, service string) bool {
	if host == service+".githubcopilot.com" {
		return true
	}
	label, ok := strings.CutPrefix(host, service+".")
	label, ok2 := strings.CutSuffix(label, ".githubcopilot.com")
	return ok && ok2 && validDNSLabel(label)
}

func validDNSLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// ExchangeCopilotToken trades the GitHub token for a short-lived Copilot bearer.
// 401/403 match ErrAuthRejected, 404 is ErrCopilotNoSeat, an endpoints.api that
// fails ValidCopilotAPIHost is ErrBadTokenResponse (no token is returned); an
// absent one falls back to CopilotDefaultAPIHost. endpoints.proxy, the
// completions proxy root, is kept as ProxyHost when it passes
// ValidCopilotProxyHost; an absent or unacceptable one leaves ProxyHost empty
// (no default is assumed) and fails nothing: it only disables the completion
// models, chat keeps the token. REVERSE-ENGINEERED / VERIFY-LIVE (the proxy
// field). Redirects are not followed.
func ExchangeCopilotToken(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) (TokenSet, error) {
	if githubToken == "" {
		return TokenSet{}, fmt.Errorf("%w: no GitHub token", ErrAuthRejected)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.TokenExchangeURL, nil)
	if err != nil {
		return TokenSet{}, fmt.Errorf("vendorauth: build request: %w", err)
	}
	for k, v := range h.Static() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "token "+githubToken)
	req.Header.Set("Accept", "application/json")
	status, body, err := sendCapped(withoutRedirects(c), req, maxResponseBytes)
	if err != nil {
		return TokenSet{}, err
	}
	if status == http.StatusNotFound {
		return TokenSet{}, ErrCopilotNoSeat
	}
	if status < 200 || status > 299 {
		return TokenSet{}, newStatusError(status, body)
	}
	var resp struct {
		Token     string `json:"token"`
		ExpiresAt any    `json:"expires_at"`
		RefreshIn any    `json:"refresh_in"`
		SKU       string `json:"sku"`
		Endpoints struct {
			API   string `json:"api"`
			Proxy string `json:"proxy"`
		} `json:"endpoints"`
	}
	if jsonErr := json.Unmarshal(body, &resp); jsonErr != nil {
		return TokenSet{}, fmt.Errorf("%w: %v", ErrBadTokenResponse, jsonErr)
	}
	if resp.Token == "" {
		return TokenSet{}, fmt.Errorf("%w: no token", ErrBadTokenResponse)
	}
	host := CopilotDefaultAPIHost
	if resp.Endpoints.API != "" {
		var ok bool
		if host, ok = ValidCopilotAPIHost(resp.Endpoints.API); !ok {
			return TokenSet{}, fmt.Errorf("%w: unacceptable API host", ErrBadTokenResponse)
		}
	}
	proxy, _ := ValidCopilotProxyHost(resp.Endpoints.Proxy)
	ts := TokenSet{AccessToken: resp.Token, PlanType: resp.SKU, GitHubToken: githubToken, APIHost: host, ProxyHost: proxy}
	ts.ExpiresAt = copilotTokenExpiry(resp.ExpiresAt, resp.RefreshIn)
	return ts, nil
}

// copilotTokenExpiry is the bearer's expiry: expires_at when it is a positive
// number of Unix seconds, else now plus refresh_in so the bearer is not
// re-exchanged on every call, else the zero time.
func copilotTokenExpiry(expiresAt, refreshIn any) time.Time {
	if secs, ok := expiresAt.(float64); ok && secs > 0 {
		return time.Unix(int64(secs), 0).UTC()
	}
	if rs, ok := refreshIn.(float64); ok && rs > 0 {
		return time.Now().Add(time.Duration(rs * float64(time.Second))).UTC()
	}
	return time.Time{}
}

// CopilotNeedsExchange reports whether EnsureFreshCopilot would call the token
// exchange for ts: the bearer is missing, has no API host, has no known expiry,
// or is within buffer of expiring.
func CopilotNeedsExchange(ts TokenSet, buffer time.Duration) bool {
	return ts.AccessToken == "" || ts.APIHost == "" || ts.ExpiresAt.IsZero() || ts.NeedsRefresh(time.Now(), buffer)
}

// EnsureFreshCopilot re-exchanges the GitHub token when the Copilot bearer is
// missing, has no API host, has no known expiry, or is within buffer of expiring. The GitHub
// token is kept. (An unknown expiry re-exchanges because the bearer is only
// minutes old by design; unlike a refresh token the GitHub token is not burned.)
// A missing proxy host alone does not re-exchange: chat does not need one, and
// the completions dispatch asks for that exchange itself (ReexchangeCopilot).
func EnsureFreshCopilot(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, ts TokenSet, buffer time.Duration) (TokenSet, bool, error) {
	if ts.GitHubToken == "" {
		return TokenSet{}, false, fmt.Errorf("%w: no GitHub token", ErrAuthRejected)
	}
	if !CopilotNeedsExchange(ts, buffer) {
		return ts, false, nil
	}
	fresh, err := ReexchangeCopilot(ctx, c, ep, h, ts)
	if err != nil {
		return TokenSet{}, false, err
	}
	return fresh, true, nil
}

// ReexchangeCopilot exchanges ts's GitHub token for a new Copilot bearer
// whatever the state of the current one, keeping the GitHub token and the
// account id and plan when the answer names none. The completions dispatch
// uses it for a set stored without a proxy host.
func ReexchangeCopilot(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, ts TokenSet) (TokenSet, error) {
	if ts.GitHubToken == "" {
		return TokenSet{}, fmt.Errorf("%w: no GitHub token", ErrAuthRejected)
	}
	fresh, err := ExchangeCopilotToken(ctx, c, ep, h, ts.GitHubToken)
	if err != nil {
		return TokenSet{}, err
	}
	if fresh.AccountID == "" {
		fresh.AccountID = ts.AccountID
	}
	if fresh.PlanType == "" {
		fresh.PlanType = ts.PlanType
	}
	return fresh, nil
}

// Overage values reported by FetchCopilotUsage. They mirror routing.VendorOverage*,
// which vendorauth cannot import.
const (
	copilotOveragePermitted    = "permitted"
	copilotOverageNotPermitted = "not_permitted"
)

// CopilotServableEndpoints are the Copilot upstream endpoints the gateway can
// serve; a model is kept only if it offers at least one. "ws:/responses" and
// other non-HTTP endpoints are deliberately absent. REVERSE-ENGINEERED / VERIFY-LIVE.
var CopilotServableEndpoints = []string{
	"/v1/messages", "/responses", "/chat/completions", "/v1/decisions",
	"/v1/systemone", "/v1/images/generations", "/v1/images/edits",
}

// ValidateCopilotGitHubToken uses the token exchange as the probe: success is
// Valid (PlanType is the seat sku), 401/403 Invalid, 404 (no seat)
// NoEntitlement, anything else Unverifiable. Detail never contains the token.
func ValidateCopilotGitHubToken(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) CredentialCheck {
	ts, err := ExchangeCopilotToken(ctx, c, ep, h, githubToken)
	switch {
	case err == nil:
		return CredentialCheck{Status: StatusValid, Detail: "credential accepted", PlanType: ts.PlanType}
	case errors.Is(err, ErrAuthRejected):
		return CredentialCheck{Status: StatusInvalid, Detail: "credential rejected"}
	case errors.Is(err, ErrCopilotNoSeat):
		return CredentialCheck{Status: StatusNoEntitlement, Detail: "GitHub account has no Copilot seat"}
	default:
		return CredentialCheck{Status: StatusUnverifiable, Detail: "could not verify credential"}
	}
}

// DiscoverCopilotModels lists GET <apiHost>/models with the Copilot bearer. The
// apiHost must pass ValidCopilotAPIHost, else nothing is sent and the answer is
// DiscoveryUnverifiable (it cannot be verified, and the bearer must not leave).
// A model is kept iff policy.state is absent or "enabled" and either
// capabilities.type is chat, decisions or image and it offers at least one
// CopilotServableEndpoints entry (Endpoints is the servable subset in
// Copilot's order), or capabilities.type is completion, a ghost-text FIM
// model, whose Endpoints is the marker CopilotEndpointCompletions whatever it
// lists. When the list keeps at least one model but names no completion model
// at all (a policy-disabled one counts as named, so a policy that turns ghost
// text off stays in force), CopilotDefaultCompletionModel is added as a
// completion model, as the Copilot editor plugin falls back to it
// (REVERSE-ENGINEERED / VERIFY-LIVE).
func DiscoverCopilotModels(ctx context.Context, c *http.Client, apiHost, bearer string, h CopilotHeaders) ([]DiscoveredModel, DiscoveryStatus) {
	host, ok := ValidCopilotAPIHost(apiHost)
	if !ok {
		return nil, DiscoveryUnverifiable
	}
	headers := h.Static()
	headers["Authorization"] = authBearerPrefix + bearer
	body, ok := fetchModelList(ctx, c, modelListSpec{url: host + "/models", headers: headers})
	if !ok {
		return nil, DiscoveryUnverifiable
	}
	return discoveryResult(parseCopilotModels(body))
}

func parseCopilotModels(body []byte) []DiscoveredModel {
	var env struct {
		Data []json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(body, &env)
	var out []DiscoveredModel
	listsCompletion := false
	for _, raw := range env.Data {
		m := parseCopilotModelEntry(raw)
		if m.Capabilities.Type == "completion" {
			listsCompletion = true
		}
		if dm, ok := copilotDiscoveredModel(m); ok {
			out = append(out, dm)
		}
	}
	if !listsCompletion && len(out) > 0 {
		out = append(out, copilotCompletionModel(CopilotDefaultCompletionModel, CopilotDefaultCompletionModelName))
	}
	return out
}

// copilotModelEntry is the part of one GET /models entry discovery reads.
type copilotModelEntry struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Capabilities struct {
		Type string `json:"type"`
	} `json:"capabilities"`
	Policy struct {
		State string `json:"state"`
	} `json:"policy"`
	SupportedEndpoints []string `json:"supported_endpoints"`
}

// parseCopilotModelEntry decodes one entry; an undecodable one is the zero
// entry, which copilotDiscoveredModel drops for its empty id.
func parseCopilotModelEntry(raw json.RawMessage) copilotModelEntry {
	var m copilotModelEntry
	_ = json.Unmarshal(raw, &m)
	return m
}

// copilotDiscoveredModel applies DiscoverCopilotModels' keep rule to one
// entry: false for an entry without id, one a policy turns off, one of
// another capabilities.type, or a chat, decisions or image model offering no
// CopilotServableEndpoints entry.
func copilotDiscoveredModel(m copilotModelEntry) (DiscoveredModel, bool) {
	if m.ID == "" || (m.Policy.State != "" && m.Policy.State != "enabled") {
		return DiscoveredModel{}, false
	}
	switch m.Capabilities.Type {
	case "chat", "decisions", "image":
	case "completion":
		return copilotCompletionModel(m.ID, m.Name), true
	default:
		return DiscoveredModel{}, false
	}
	var eps []string
	for _, e := range m.SupportedEndpoints {
		if slices.Contains(CopilotServableEndpoints, e) {
			eps = append(eps, e)
		}
	}
	if len(eps) == 0 {
		return DiscoveredModel{}, false
	}
	dm := newDiscoveredModel(m.ID, m.Name)
	dm.Endpoints = eps
	return dm, true
}

// copilotCompletionModel is a ghost-text completion model as discovery stores
// it: Endpoints is the marker CopilotEndpointCompletions.
func copilotCompletionModel(id, name string) DiscoveredModel {
	dm := newDiscoveredModel(id, name)
	dm.Endpoints = []string{CopilotEndpointCompletions}
	return dm
}

// FetchCopilotUsage reads the premium-interaction quota with GET ep.UserURL and
// the GitHub token (scheme "token"). Mapping: SpendUnit "credits", SpendLimit =
// entitlement, SpendRemaining = remaining, SpendUsed = entitlement - remaining,
// SpendUsedPct = 100 - percent_remaining, SpendResetAt = quota_reset_date_utc
// (else quota_reset_date at 00:00 UTC), Overage / OverageUsed from
// overage_permitted / overage_count, CreditStatus "unlimited" or by remaining.
// The five-hour and weekly windows are unknown (-1). Numbers may be integers or
// floats. REVERSE-ENGINEERED / VERIFY-LIVE.
func FetchCopilotUsage(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) (OpenAISubscriptionUsage, DiscoveryStatus) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.UserURL, nil)
	if err != nil {
		return unknownOpenAISubscriptionUsage(), DiscoveryUnverifiable
	}
	for k, v := range h.Static() {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "token "+githubToken)
	req.Header.Set("Accept", "application/json")
	status, body, err := sendCapped(withoutRedirects(c), req, maxUsageResponseBytes)
	if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return unknownOpenAISubscriptionUsage(), DiscoveryUnverifiable
	}
	usage, known := parseCopilotUsage(body)
	if !known {
		return unknownOpenAISubscriptionUsage(), DiscoveryUnverifiable
	}
	return usage, DiscoveryOK
}

func parseCopilotUsage(body []byte) (OpenAISubscriptionUsage, bool) {
	var env struct {
		Snapshots struct {
			Premium *struct {
				Entitlement      json.RawMessage `json:"entitlement"`
				Remaining        json.RawMessage `json:"remaining"`
				PercentRemaining json.RawMessage `json:"percent_remaining"`
				OveragePermitted json.RawMessage `json:"overage_permitted"`
				OverageCount     json.RawMessage `json:"overage_count"`
				Unlimited        json.RawMessage `json:"unlimited"`
			} `json:"premium_interactions"`
		} `json:"quota_snapshots"`
		ResetDate    string `json:"quota_reset_date"`
		ResetDateUTC string `json:"quota_reset_date_utc"`
	}
	usage := unknownOpenAISubscriptionUsage()
	if json.Unmarshal(body, &env) != nil || env.Snapshots.Premium == nil {
		return usage, false
	}
	p := env.Snapshots.Premium
	usage.SpendUnit = "credits"
	ent, entOK := readJSONNumber(p.Entitlement)
	rem, remOK := readJSONNumber(p.Remaining)
	if entOK {
		usage.SpendLimit = formatCopilotNumber(ent)
	}
	if remOK {
		usage.SpendRemaining = formatCopilotNumber(rem)
	}
	if entOK && remOK {
		usage.SpendUsed = formatCopilotNumber(ent - rem)
	}
	if pct, ok := readJSONNumber(p.PercentRemaining); ok && pct >= 0 {
		usage.SpendUsedPct = math.Max(0, maxUsagePct-math.Min(pct, maxUsagePct))
	}
	usage.SpendResetAt = copilotResetAt(env.ResetDateUTC, env.ResetDate)
	usage.Overage = copilotOverage(p.OveragePermitted, usage.Overage)
	if n, ok := readJSONNumber(p.OverageCount); ok && n >= 0 {
		usage.OverageUsed = formatCopilotNumber(n)
	}
	var unlimited bool
	_ = json.Unmarshal(p.Unlimited, &unlimited)
	if status := copilotCreditStatus(unlimited, rem, remOK); status != "" {
		usage.CreditStatus = status
	}
	known := entOK || remOK || usage.SpendUsedPct >= 0 || usage.CreditStatus != ""
	return usage, known
}

// copilotResetAt is the quota reset instant: the RFC 3339 utc stamp when it
// parses, else the date-only one, else nil.
func copilotResetAt(utc, dateOnly string) *time.Time {
	if t, err := time.Parse(time.RFC3339, utc); err == nil {
		t = t.UTC()
		return &t
	}
	if t, err := time.Parse(time.DateOnly, dateOnly); err == nil {
		return &t
	}
	return nil
}

// copilotOverage maps the overage_permitted member to the permitted or
// not-permitted constant; when it is absent or not a boolean it answers
// current unchanged.
func copilotOverage(raw json.RawMessage, current string) string {
	var permitted *bool
	if json.Unmarshal(raw, &permitted) != nil || permitted == nil {
		return current
	}
	if *permitted {
		return copilotOveragePermitted
	}
	return copilotOverageNotPermitted
}

// copilotCreditStatus classifies the premium quota: unlimited, credits left,
// none left, or "" when the remaining count is unknown.
func copilotCreditStatus(unlimited bool, rem float64, remOK bool) string {
	switch {
	case unlimited:
		return creditStatusUnlimited
	case remOK && rem > 0:
		return creditStatusHasCredits
	case remOK:
		return creditStatusNone
	}
	return ""
}

// formatCopilotNumber renders a quota number without a trailing ".0".
func formatCopilotNumber(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
