// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vendorauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	if host != "api.githubcopilot.com" {
		label, ok := strings.CutPrefix(host, "api.")
		label, ok2 := strings.CutSuffix(label, ".githubcopilot.com")
		if !ok || !ok2 || !validDNSLabel(label) {
			return "", false
		}
	}
	return "https://" + host, true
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
// absent one falls back to CopilotDefaultAPIHost. Redirects are not followed.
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
			API string `json:"api"`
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
	ts := TokenSet{AccessToken: resp.Token, PlanType: resp.SKU, GitHubToken: githubToken, APIHost: host}
	if secs, ok := resp.ExpiresAt.(float64); ok && secs > 0 {
		ts.ExpiresAt = time.Unix(int64(secs), 0).UTC()
	} else if rs, ok := resp.RefreshIn.(float64); ok && rs > 0 {
		// No usable expires_at: fall back to refresh_in so the bearer is not
		// re-exchanged on every call.
		ts.ExpiresAt = time.Now().Add(time.Duration(rs * float64(time.Second))).UTC()
	}
	return ts, nil
}

// EnsureFreshCopilot re-exchanges the GitHub token when the Copilot bearer is
// missing, has no known expiry, or is within buffer of expiring. The GitHub
// token is kept. (An unknown expiry re-exchanges because the bearer is only
// minutes old by design; unlike a refresh token the GitHub token is not burned.)
func EnsureFreshCopilot(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, ts TokenSet, buffer time.Duration) (TokenSet, bool, error) {
	if ts.GitHubToken == "" {
		return TokenSet{}, false, fmt.Errorf("%w: no GitHub token", ErrAuthRejected)
	}
	if ts.AccessToken != "" && !ts.ExpiresAt.IsZero() && !ts.NeedsRefresh(time.Now(), buffer) {
		return ts, false, nil
	}
	fresh, err := ExchangeCopilotToken(ctx, c, ep, h, ts.GitHubToken)
	if err != nil {
		return TokenSet{}, false, err
	}
	if fresh.AccountID == "" {
		fresh.AccountID = ts.AccountID
	}
	if fresh.PlanType == "" {
		fresh.PlanType = ts.PlanType
	}
	return fresh, true, nil
}
