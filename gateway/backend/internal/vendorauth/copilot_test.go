// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vendorauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCopilotDeviceStartParsesRFC8628(t *testing.T) {
	c, rec := newProbeClient(t, respondWith(200,
		`{"device_code":"dc","user_code":"2531-20E6","verification_uri":"https://github.com/login/device","interval":5,"expires_in":899}`))
	d, err := CopilotDeviceStart(context.Background(), c, DefaultCopilotEndpoints())
	if err != nil {
		t.Fatal(err)
	}
	if d.DeviceCode != "dc" || d.UserCode != "2531-20E6" || d.VerificationURI != "https://github.com/login/device" ||
		d.Interval != 5*time.Second || d.ExpiresIn != 899*time.Second {
		t.Fatalf("device = %+v", d)
	}
	reqs := rec.all()
	if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Host != "github.com" || reqs[0].Path != "/login/device/code" {
		t.Fatalf("requests = %+v", reqs)
	}
	form, _ := url.ParseQuery(reqs[0].Body)
	if form.Get("client_id") != CopilotClientID || form.Get("scope") != "read:user" {
		t.Fatalf("form = %v", form)
	}
	if reqs[0].Header.Get("Accept") != "application/json" {
		t.Fatalf("Accept = %q", reqs[0].Header.Get("Accept"))
	}
}

func TestCopilotDevicePollStates(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		state   CopilotPollState
		token   string
		wantErr error
	}{
		{"pending", `{"error":"authorization_pending"}`, CopilotPollPending, "", nil},
		{"slow_down", `{"error":"slow_down","interval":10}`, CopilotPollSlowDown, "", nil},
		{"done", `{"access_token":"gho_x","token_type":"bearer","scope":"read:user"}`, CopilotPollDone, "gho_x", nil},
		{"expired", `{"error":"expired_token"}`, 0, "", ErrAuthRejected},
		{"denied", `{"error":"access_denied"}`, 0, "", ErrAuthRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// GitHub answers these with HTTP 200.
			c, rec := newProbeClient(t, respondWith(200, tc.body))
			tok, state, err := CopilotDevicePoll(context.Background(), c, DefaultCopilotEndpoints(), "dc")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if state != tc.state || tok != tc.token {
				t.Fatalf("state=%v token=%q", state, tok)
			}
			r := rec.all()[0]
			form, _ := url.ParseQuery(r.Body)
			if r.Path != "/login/oauth/access_token" || form.Get("device_code") != "dc" ||
				form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || form.Get("client_id") != CopilotClientID {
				t.Fatalf("request = %+v form=%v", r, form)
			}
		})
	}
}

func copilotExchangeBody(api string) string {
	return fmt.Sprintf(`{"token":"tid=fake;exp=1","expires_at":%d,"refresh_in":86340,"sku":"copilot_for_business_seat_quota","endpoints":{"api":%q}}`,
		time.Now().Add(24*time.Hour).Unix(), api)
}

func TestExchangeCopilotTokenBusinessHost(t *testing.T) {
	c, rec := newProbeClient(t, respondWith(200, copilotExchangeBody("https://api.business.githubcopilot.com")))
	ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
	if err != nil {
		t.Fatal(err)
	}
	if ts.APIHost != "https://api.business.githubcopilot.com" || ts.PlanType != "copilot_for_business_seat_quota" ||
		ts.AccessToken != "tid=fake;exp=1" || ts.GitHubToken != "gho_x" || ts.ExpiresAt.IsZero() {
		t.Fatalf("ts = %#v", ts)
	}
	r := rec.all()[0]
	if r.Method != http.MethodGet || r.Host != "api.github.com" || r.Path != "/copilot_internal/v2/token" {
		t.Fatalf("request = %+v", r)
	}
	if r.Header.Get("Authorization") != "token gho_x" || !strings.HasPrefix(r.Header.Get("Editor-Version"), "vscode/") {
		t.Fatalf("headers = %v", r.Header)
	}
}

func TestExchangeCopilotTokenDefaultsHost(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, `{"token":"t","expires_at":4102444800,"sku":"x"}`))
	ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
	if err != nil || ts.APIHost != "https://api.githubcopilot.com" {
		t.Fatalf("ts=%#v err=%v", ts, err)
	}
}

func TestValidCopilotAPIHost(t *testing.T) {
	ok := map[string]string{
		"https://api.githubcopilot.com":           "https://api.githubcopilot.com",
		"https://api.business.githubcopilot.com/": "https://api.business.githubcopilot.com",
	}
	for in, want := range ok {
		if got, valid := ValidCopilotAPIHost(in); !valid || got != want {
			t.Errorf("%q = %q,%v", in, got, valid)
		}
	}
	for _, in := range []string{
		"http://api.githubcopilot.com", "https://evil.test", "https://api.githubcopilot.com.evil.test",
		"https://u:p@api.githubcopilot.com", "https://api.githubcopilot.com/v1", "https://api.githubcopilot.com?x=1",
		"https://proxy.business.githubcopilot.com", "",
		"https://api.githubcopilot.com:443", "https://api.githubcopilot.com.", "https://API.githubcopilot.com",
		"https://api.githubcopilot.com#x", "https://api.a.b.githubcopilot.com",
	} {
		if got, valid := ValidCopilotAPIHost(in); valid {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestExchangeCopilotTokenRejectsForeignHost(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, copilotExchangeBody("https://evil.test")))
	ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
	if !errors.Is(err, ErrBadTokenResponse) || ts.AccessToken != "" {
		t.Fatalf("ts=%#v err=%v", ts, err)
	}
}

func TestExchangeCopilotTokenStatuses(t *testing.T) {
	for status, check := range map[int]func(error) bool{
		401: func(e error) bool { return errors.Is(e, ErrAuthRejected) },
		403: func(e error) bool { return errors.Is(e, ErrAuthRejected) },
		404: func(e error) bool { return errors.Is(e, ErrCopilotNoSeat) },
		500: func(e error) bool {
			return e != nil && !errors.Is(e, ErrAuthRejected) && !errors.Is(e, ErrCopilotNoSeat)
		},
	} {
		c, _ := newProbeClient(t, respondWith(status, `{"message":"x"}`))
		_, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
		if !check(err) {
			t.Errorf("status %d: err = %v", status, err)
		}
	}
}

func TestEnsureFreshCopilot(t *testing.T) {
	calls := 0
	c, _ := newProbeClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(w, 200, copilotExchangeBody("https://api.githubcopilot.com"))
	})
	ep := DefaultCopilotEndpoints()
	fresh := TokenSet{AccessToken: "a", GitHubToken: "gho_x", ExpiresAt: time.Now().Add(time.Hour)}
	got, changed, err := EnsureFreshCopilot(context.Background(), c, ep, CopilotHeaders{}, fresh, 2*time.Minute)
	if err != nil || changed || got.AccessToken != "a" || calls != 0 {
		t.Fatalf("fresh: %#v changed=%v err=%v calls=%d", got, changed, err, calls)
	}
	stale := TokenSet{AccessToken: "a", GitHubToken: "gho_x", ExpiresAt: time.Now().Add(time.Minute)}
	got, changed, err = EnsureFreshCopilot(context.Background(), c, ep, CopilotHeaders{}, stale, 2*time.Minute)
	if err != nil || !changed || got.AccessToken == "a" || got.GitHubToken != "gho_x" || calls != 1 {
		t.Fatalf("stale: %#v changed=%v err=%v calls=%d", got, changed, err, calls)
	}
}

func TestTokenSetRedactsGitHubToken(t *testing.T) {
	ts := TokenSet{AccessToken: "bearer-x", GitHubToken: "gho_secret_value"}
	if s := fmt.Sprintf("%v %#v %s", ts, ts, ts); strings.Contains(s, "gho_secret_value") {
		t.Fatalf("leaked: %s", s)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "ts", ts)
	if strings.Contains(buf.String(), "gho_secret_value") {
		t.Fatalf("slog leaked: %s", buf.String())
	}
}

func TestCopilotHeadersStatic(t *testing.T) {
	h := CopilotHeaders{}.Static()
	if h["Copilot-Integration-Id"] != "vscode-chat" || h["Openai-Intent"] != "conversation-panel" ||
		h["Editor-Version"] != "vscode/"+CopilotEditorVersionDefault ||
		h["Editor-Plugin-Version"] != "copilot-chat/"+CopilotPluginVersionDefault ||
		h["User-Agent"] != "GitHubCopilotChat/"+CopilotPluginVersionDefault || len(h) != 5 {
		t.Fatalf("headers = %v", h)
	}
}

func TestEnsureFreshCopilotCarriesPlanType(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, `{"token":"n","expires_at":4102444800}`))
	ts := TokenSet{AccessToken: "a", GitHubToken: "gho_x", PlanType: "old_sku", ExpiresAt: time.Now().Add(-time.Minute)}
	got, changed, err := EnsureFreshCopilot(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, ts, time.Minute)
	if err != nil || !changed || got.PlanType != "old_sku" || got.AccessToken != "n" {
		t.Fatalf("%#v changed=%v err=%v", got, changed, err)
	}
}

func TestExchangeCopilotTokenRefreshInFallback(t *testing.T) {
	for _, body := range []string{
		`{"token":"t","refresh_in":1500}`,
		`{"token":"t","expires_at":0,"refresh_in":1500}`,
		`{"token":"t","expires_at":"soon","refresh_in":1500}`,
	} {
		c, _ := newProbeClient(t, respondWith(200, body))
		ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Until(ts.ExpiresAt); d < 1400*time.Second || d > 1501*time.Second {
			t.Errorf("%s: expiry in %v", body, d)
		}
	}
}

func TestCopilotEmptyGitHubTokenIsRejectedLocally(t *testing.T) {
	calls := 0
	c, _ := newProbeClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(w, 200, copilotExchangeBody("https://api.githubcopilot.com"))
	})
	ep := DefaultCopilotEndpoints()
	if _, err := ExchangeCopilotToken(context.Background(), c, ep, CopilotHeaders{}, ""); !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("exchange err = %v", err)
	}
	if _, _, err := EnsureFreshCopilot(context.Background(), c, ep, CopilotHeaders{}, TokenSet{}, time.Minute); !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("ensure err = %v", err)
	}
	if calls != 0 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestExchangeCopilotTokenDoesNotFollowRedirect(t *testing.T) {
	target, targetRec := newProbeClient(t, respondWith(200, `{}`))
	_ = target
	// A second server that redirects to the first one's URL is reached through
	// the rewrite client; the redirect target must never be requested.
	hits := 0
	c, _ := newProbeClient(t, func(w http.ResponseWriter, _ *http.Request) {
		hits++
		http.Redirect(w, &http.Request{}, "https://api.github.com/elsewhere", http.StatusFound)
	})
	_, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
	if err == nil || hits != 1 || len(targetRec.all()) != 0 {
		t.Fatalf("err=%v hits=%d", err, hits)
	}
}

func TestEnsureFreshCopilotExchangesOnMissingState(t *testing.T) {
	for name, ts := range map[string]TokenSet{
		"empty access token": {GitHubToken: "gho_x", ExpiresAt: time.Now().Add(time.Hour)},
		"zero expiry":        {AccessToken: "a", GitHubToken: "gho_x"},
	} {
		calls := 0
		c, _ := newProbeClient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls++
			writeJSON(w, 200, copilotExchangeBody("https://api.githubcopilot.com"))
		})
		_, changed, err := EnsureFreshCopilot(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, ts, time.Minute)
		if err != nil || !changed || calls != 1 {
			t.Errorf("%s: changed=%v err=%v calls=%d", name, changed, err, calls)
		}
	}
}
