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
	"os"
	"path/filepath"
	"slices"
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
	fresh := TokenSet{AccessToken: "a", GitHubToken: "gho_x", APIHost: "https://api.githubcopilot.com", ExpiresAt: time.Now().Add(time.Hour)}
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

func TestValidateCopilotGitHubToken(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   CredentialStatus
	}{
		{200, copilotExchangeBody("https://api.business.githubcopilot.com"), StatusValid},
		{401, `{"message":"Bad credentials"}`, StatusInvalid},
		{404, `{"message":"Not Found"}`, StatusNoEntitlement},
		{502, `{"message":"bad gateway"}`, StatusUnverifiable},
	}
	for _, tc := range cases {
		c, _ := newProbeClient(t, respondWith(tc.status, tc.body))
		got := ValidateCopilotGitHubToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
		if got.Status != tc.want {
			t.Errorf("status %d: got %v (%s), want %v", tc.status, got.Status, got.Detail, tc.want)
		}
		if strings.Contains(got.Detail, "gho_fake") {
			t.Errorf("detail leaks token: %q", got.Detail)
		}
		if tc.want == StatusValid && got.PlanType != "copilot_for_business_seat_quota" {
			t.Errorf("PlanType = %q", got.PlanType)
		}
	}
}

const copilotModelsFixture = `{"data":[
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"model_picker_enabled":true,"policy":{"state":"enabled"},"supported_endpoints":["/v1/messages","/chat/completions"]},
 {"id":"gpt-5.3-codex","name":"GPT-5.3 Codex","capabilities":{"type":"chat"},"model_picker_enabled":true,"policy":{"state":"enabled"},"supported_endpoints":["/responses","ws:/responses"]},
 {"id":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen","capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions"]},
 {"id":"gpt-6-luna-decisions","name":"GPT-6 Luna Decisions","capabilities":{"type":"decisions"},"supported_endpoints":["/v1/decisions"]},
 {"id":"microsoft-decision-1-1","name":"Microsoft Decision 1.1","capabilities":{"type":"decisions"},"supported_endpoints":["/v1/systemone"]},
 {"id":"gpt-image-2.5-flare","name":"GPT Image 2.5 Flare","capabilities":{"type":"image"},"supported_endpoints":["/v1/images/generations","/v1/images/edits"]},
 {"id":"claude-opus-5","name":"Claude Opus 5","capabilities":{"type":"chat"},"model_picker_enabled":false,"policy":{"state":"enabled"},"supported_endpoints":["/v1/messages"]},
 {"id":"text-embedding-3-small","name":"Embedding","capabilities":{"type":"embeddings"},"supported_endpoints":["/embeddings"]},
 {"id":"gpt-4.1","name":"GPT 4.1","capabilities":{"type":"chat"}},
 {"id":"disabled-model","name":"Disabled","capabilities":{"type":"chat"},"policy":{"state":"disabled"},"supported_endpoints":["/chat/completions"]},
 {"id":"ws-only","name":"WS only","capabilities":{"type":"chat"},"supported_endpoints":["ws:/responses"]}
]}`

func TestDiscoverCopilotModelsFilters(t *testing.T) {
	c, rec := newProbeClient(t, respondWith(200, copilotModelsFixture))
	got, st := DiscoverCopilotModels(context.Background(), c, "https://api.business.githubcopilot.com", "bearer_fake", CopilotHeaders{})
	if st != DiscoveryOK {
		t.Fatalf("status = %v", st)
	}
	want := map[string][]string{
		"claude-sonnet-5.5":      {"/v1/messages", "/chat/completions"},
		"gpt-5.3-codex":          {"/responses"},
		"gemini-4-hydrogen":      {"/chat/completions"},
		"gpt-6-luna-decisions":   {"/v1/decisions"},
		"microsoft-decision-1-1": {"/v1/systemone"},
		"gpt-image-2.5-flare":    {"/v1/images/generations", "/v1/images/edits"},
		"claude-opus-5":          {"/v1/messages"},
		// The fixture names no completion model: the editor's default is added.
		CopilotDefaultCompletionModel: {CopilotEndpointCompletions},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d models: %+v", len(got), got)
	}
	for _, m := range got {
		eps, ok := want[m.Slug]
		if !ok || strings.Join(eps, ",") != strings.Join(m.Endpoints, ",") {
			t.Errorf("model %q endpoints %v, want %v (known=%v)", m.Slug, m.Endpoints, eps, ok)
		}
	}
	if got[0].DisplayName != "Claude Sonnet 5.5" {
		t.Errorf("DisplayName = %q", got[0].DisplayName)
	}
	r := rec.all()[0]
	if r.Host != "api.business.githubcopilot.com" || r.Path != "/models" ||
		r.Header.Get("Authorization") != "Bearer bearer_fake" || !strings.HasPrefix(r.Header.Get("Editor-Version"), "vscode/") {
		t.Fatalf("request = %+v", r)
	}
}

func TestDiscoverCopilotModelsEmptyIsUnverifiable(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, `{"data":[]}`))
	got, st := DiscoverCopilotModels(context.Background(), c, "https://api.githubcopilot.com", "b", CopilotHeaders{})
	if st != DiscoveryUnverifiable || len(got) != 0 {
		t.Fatalf("got=%v st=%v", got, st)
	}
}

func TestDiscoverCopilotModelsInvalidHostSendsNothing(t *testing.T) {
	c, rec := newProbeClient(t, respondWith(200, copilotModelsFixture))
	for _, host := range []string{"https://evil.test", "http://api.githubcopilot.com", ""} {
		got, st := DiscoverCopilotModels(context.Background(), c, host, "bearer_fake", CopilotHeaders{})
		if st != DiscoveryUnverifiable || len(got) != 0 {
			t.Errorf("%q: got=%v st=%v", host, got, st)
		}
	}
	if n := len(rec.all()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

func TestFetchCopilotUsageBusiness(t *testing.T) {
	body := `{"quota_snapshots":{"premium_interactions":{"entitlement":1900,"remaining":1900,"percent_remaining":100,"overage_permitted":true,"overage_count":0,"unlimited":false}},"quota_reset_date":"2027-01-01","quota_reset_date_utc":"2027-01-01T00:00:00.000Z"}`
	c, rec := newProbeClient(t, respondWith(200, body))
	u, st := FetchCopilotUsage(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
	if st != DiscoveryOK {
		t.Fatalf("st = %v", st)
	}
	wantReset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if u.SpendUnit != "credits" || u.SpendLimit != "1900" || u.SpendRemaining != "1900" || u.SpendUsed != "0" ||
		u.SpendUsedPct != 0 || u.SpendResetAt == nil || !u.SpendResetAt.Equal(wantReset) ||
		u.Overage != "permitted" || u.OverageUsed != "0" || u.CreditStatus != "has_credits" ||
		u.FiveHourPct != -1 || u.WeeklyPct != -1 || u.FiveHourResetAt != nil {
		t.Fatalf("usage = %+v", u)
	}
	r := rec.all()[0]
	if r.Host != "api.github.com" || r.Path != "/copilot_internal/user" || r.Header.Get("Authorization") != "token gho_fake" {
		t.Fatalf("request = %+v", r)
	}
}

func TestFetchCopilotUsageDateOnlyFallbackAndFloats(t *testing.T) {
	body := `{"quota_snapshots":{"premium_interactions":{"entitlement":300.0,"remaining":120.5,"percent_remaining":40.17,"overage_permitted":false,"overage_count":2.0,"unlimited":false}},"quota_reset_date":"2027-02-01"}`
	c, _ := newProbeClient(t, respondWith(200, body))
	u, st := FetchCopilotUsage(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
	if st != DiscoveryOK || u.SpendResetAt == nil || !u.SpendResetAt.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("st=%v usage=%+v", st, u)
	}
	if u.SpendLimit != "300" || u.SpendRemaining != "120.5" || u.SpendUsed != "179.5" || u.OverageUsed != "2" || u.Overage != "not_permitted" {
		t.Fatalf("usage = %+v", u)
	}
	if u.SpendUsedPct < 59.82 || u.SpendUsedPct > 59.84 {
		t.Fatalf("pct = %v", u.SpendUsedPct)
	}
}

func TestFetchCopilotUsageExhausted(t *testing.T) {
	body := `{"quota_snapshots":{"premium_interactions":{"entitlement":300,"remaining":0,"percent_remaining":0,"overage_permitted":false,"overage_count":0,"unlimited":false}},"quota_reset_date":"2027-01-01"}`
	c, _ := newProbeClient(t, respondWith(200, body))
	u, st := FetchCopilotUsage(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
	if st != DiscoveryOK || u.SpendUsedPct != 100 || u.Overage != "not_permitted" || u.CreditStatus != "none" {
		t.Fatalf("st=%v usage=%+v", st, u)
	}
}

// TestParseCopilotUsageCapturedExhaustedBody pins the copilot_internal/user body
// captured while a Business seat's allowance was exhausted (#482, redacted): the
// premium-interactions quota reads as spent with overage refused and the reset the
// body names.
func TestParseCopilotUsageCapturedExhaustedBody(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "copilot_user_quota_exhausted.json"))
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	u, ok := parseCopilotUsage(body)
	if !ok {
		t.Fatal("the captured body is not usable")
	}
	if u.SpendLimit != "1900" || u.SpendRemaining != "0" || u.SpendUsed != "1900" || u.SpendUsedPct != 100 ||
		u.Overage != "not_permitted" || u.CreditStatus != "none" {
		t.Fatalf("usage = %+v", u)
	}
	want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if u.SpendResetAt == nil || !u.SpendResetAt.Equal(want) {
		t.Fatalf("SpendResetAt = %v, want %s", u.SpendResetAt, want)
	}
}

func TestFetchCopilotUsageUnlimitedAndUnusable(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, `{"quota_snapshots":{"premium_interactions":{"unlimited":true,"entitlement":0,"remaining":0,"percent_remaining":100}}}`))
	u, st := FetchCopilotUsage(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
	if st != DiscoveryOK || u.CreditStatus != "unlimited" || u.Overage != "" {
		t.Fatalf("st=%v usage=%+v", st, u)
	}
	for _, tc := range []struct {
		status int
		body   string
	}{{200, `{}`}, {200, `not json`}, {401, `{}`}} {
		c, _ := newProbeClient(t, respondWith(tc.status, tc.body))
		u, st := FetchCopilotUsage(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_fake")
		if st != DiscoveryUnverifiable || u.SpendUsedPct != -1 {
			t.Errorf("%d %q: st=%v usage=%+v", tc.status, tc.body, st, u)
		}
	}
}

func TestEnsureFreshCopilotReexchangesWithoutAPIHost(t *testing.T) {
	calls := 0
	c, _ := newProbeClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(w, 200, copilotExchangeBody("https://api.githubcopilot.com"))
	})
	ts := TokenSet{AccessToken: "a", GitHubToken: "gho_x", ExpiresAt: time.Now().Add(time.Hour)}
	got, changed, err := EnsureFreshCopilot(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, ts, 2*time.Minute)
	if err != nil || !changed || calls != 1 || got.APIHost == "" {
		t.Fatalf("%#v changed=%v err=%v calls=%d, want a re-exchange that fills the host", got, changed, err, calls)
	}
}

func TestValidCopilotProxyHost(t *testing.T) {
	ok := map[string]string{
		"https://proxy.githubcopilot.com":             "https://proxy.githubcopilot.com",
		"https://proxy.individual.githubcopilot.com":  "https://proxy.individual.githubcopilot.com",
		"https://proxy.business.githubcopilot.com/":   "https://proxy.business.githubcopilot.com",
		"https://copilot-proxy.githubusercontent.com": "https://copilot-proxy.githubusercontent.com",
	}
	for in, want := range ok {
		if got, valid := ValidCopilotProxyHost(in); !valid || got != want {
			t.Errorf("%q = %q,%v", in, got, valid)
		}
	}
	for _, in := range []string{
		"", "http://proxy.githubcopilot.com", "https://proxy.githubcopilot.com:443",
		"https://proxy.githubcopilot.com/v1", "https://proxy.githubcopilot.com?x=1", "https://proxy.githubcopilot.com#x",
		"https://u:p@proxy.githubcopilot.com", "https://proxy.evil.com", "https://proxy.a.b.githubcopilot.com",
		"https://PROXY.githubcopilot.com", "https://Proxy.Individual.githubcopilot.com", "https://proxy.githubcopilot.com.",
		"https://api.githubcopilot.com", "https://proxy.githubcopilot.com.evil.test", "https://copilot-proxy.githubusercontent.com.evil.test",
		"https://x.copilot-proxy.githubusercontent.com", "https://proxy..githubcopilot.com", "https://proxy.-x.githubcopilot.com",
	} {
		if got, valid := ValidCopilotProxyHost(in); valid {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func copilotExchangeBodyWithProxy(api, proxy string) string {
	return fmt.Sprintf(`{"token":"tid=fake;exp=1","expires_at":%d,"refresh_in":86340,"sku":"copilot_for_business_seat_quota","endpoints":{"api":%q,"proxy":%q}}`,
		time.Now().Add(24*time.Hour).Unix(), api, proxy)
}

func TestExchangeCopilotTokenReadsProxyHost(t *testing.T) {
	c, _ := newProbeClient(t, respondWith(200, copilotExchangeBodyWithProxy("https://api.business.githubcopilot.com", "https://proxy.business.githubcopilot.com/")))
	ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
	if err != nil {
		t.Fatal(err)
	}
	if ts.ProxyHost != "https://proxy.business.githubcopilot.com" || ts.APIHost != "https://api.business.githubcopilot.com" {
		t.Fatalf("ts = %#v", ts)
	}
	// An absent proxy is not defaulted: completions stay unavailable until a
	// token names one.
	c, _ = newProbeClient(t, respondWith(200, copilotExchangeBody("https://api.business.githubcopilot.com")))
	if ts, err = ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x"); err != nil || ts.ProxyHost != "" {
		t.Fatalf("no proxy: ts=%#v err=%v, want an empty ProxyHost", ts, err)
	}
}

func TestExchangeCopilotTokenDropsForeignProxyHost(t *testing.T) {
	for _, proxy := range []string{"https://proxy.evil.com", "http://proxy.githubcopilot.com", "https://proxy.githubcopilot.com:8443"} {
		c, _ := newProbeClient(t, respondWith(200, copilotExchangeBodyWithProxy("https://api.business.githubcopilot.com", proxy)))
		ts, err := ExchangeCopilotToken(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, "gho_x")
		if err != nil {
			t.Fatalf("%s: err = %v, want the token kept", proxy, err)
		}
		if ts.AccessToken == "" || ts.ProxyHost != "" || ts.APIHost != "https://api.business.githubcopilot.com" {
			t.Fatalf("%s: ts = %#v, want the token and API host kept and no proxy", proxy, ts)
		}
	}
}

func TestTokenSetStringNamesProxyHost(t *testing.T) {
	s := TokenSet{AccessToken: "tid=secret", ProxyHost: "https://proxy.githubcopilot.com"}.String()
	if !strings.Contains(s, `proxy_host:"https://proxy.githubcopilot.com"`) || strings.Contains(s, "tid=secret") {
		t.Fatalf("String() = %s", s)
	}
}

func TestReexchangeCopilotAlwaysExchanges(t *testing.T) {
	c, rec := newProbeClient(t, respondWith(200, copilotExchangeBodyWithProxy("https://api.business.githubcopilot.com", "https://proxy.business.githubcopilot.com")))
	fresh := TokenSet{GitHubToken: "gho_x", AccessToken: "old", APIHost: "https://api.githubcopilot.com", ExpiresAt: time.Now().Add(time.Hour), AccountID: "acct", PlanType: "plan"}
	got, err := ReexchangeCopilot(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.all()) != 1 || got.AccessToken != "tid=fake;exp=1" || got.ProxyHost != "https://proxy.business.githubcopilot.com" || got.AccountID != "acct" {
		t.Fatalf("got = %#v (%d calls)", got, len(rec.all()))
	}
	if _, err := ReexchangeCopilot(context.Background(), c, DefaultCopilotEndpoints(), CopilotHeaders{}, TokenSet{}); !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("no GitHub token: err = %v, want ErrAuthRejected", err)
	}
}

const copilotCompletionModelsFixture = `{"data":[
 {"id":"gpt-41-copilot","name":"GPT-4.1 Copilot","capabilities":{"type":"completion","family":"gpt-4.1"}},
 {"id":"gpt-4o-copilot","name":"GPT-4o Copilot","capabilities":{"type":"completion"},"policy":{"state":"disabled"}},
 {"id":"completion-with-endpoints","name":"C","capabilities":{"type":"completion"},"policy":{"state":"enabled"},"supported_endpoints":["/chat/completions"]},
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages"]}
]}`

func TestParseCopilotModelsKeepsCompletionModels(t *testing.T) {
	got := parseCopilotModels([]byte(copilotCompletionModelsFixture))
	want := map[string][]string{
		"gpt-41-copilot":            {CopilotEndpointCompletions},
		"completion-with-endpoints": {CopilotEndpointCompletions},
		"claude-sonnet-5.5":         {"/v1/messages"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d models: %+v", len(got), got)
	}
	for _, m := range got {
		eps, ok := want[m.Slug]
		if !ok || strings.Join(eps, ",") != strings.Join(m.Endpoints, ",") {
			t.Errorf("model %q endpoints %v, want %v (known=%v)", m.Slug, m.Endpoints, eps, ok)
		}
	}
	if got[0].Slug != "gpt-41-copilot" || got[0].DisplayName != "GPT-4.1 Copilot" {
		t.Errorf("first = %+v", got[0])
	}
}

// copilotSlugs is the slugs of models in order.
func copilotSlugs(models []DiscoveredModel) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Slug)
	}
	return out
}

// TestParseCopilotModelsAddsDefaultCompletionModel: a /models answer naming
// no completion model (the live answer) gains the editor plugin's default
// ghost-text model, stored like a discovered completion model.
func TestParseCopilotModelsAddsDefaultCompletionModel(t *testing.T) {
	got := parseCopilotModels([]byte(`{"data":[
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages"]},
 {"id":"text-embedding-4","name":"Embedding","capabilities":{"type":"embeddings"},"supported_endpoints":["/embeddings"]}
]}`))
	if slugs := copilotSlugs(got); strings.Join(slugs, ",") != "claude-sonnet-5.5,"+CopilotDefaultCompletionModel {
		t.Fatalf("slugs = %v, want the chat model plus %s", slugs, CopilotDefaultCompletionModel)
	}
	want := DiscoveredModel{Slug: "gpt-41-copilot", DisplayName: "GPT-4.1 Copilot", Endpoints: []string{CopilotEndpointCompletions}}
	if def := got[1]; def.Slug != want.Slug || def.DisplayName != want.DisplayName || !slices.Equal(def.Endpoints, want.Endpoints) {
		t.Fatalf("default = %+v, want %+v", def, want)
	}
}

// TestParseCopilotModelsListedCompletionModelSuppressesDefault: when /models
// names a completion model, only that one is kept and no default is added --
// also when the named one is policy-disabled, so the policy stays in force.
func TestParseCopilotModelsListedCompletionModelSuppressesDefault(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"listed": {
			body: `{"data":[
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages"]},
 {"id":"gpt-4o-copilot","name":"GPT-4o Copilot","capabilities":{"type":"completion"}}
]}`,
			want: "claude-sonnet-5.5,gpt-4o-copilot",
		},
		"policy-disabled": {
			body: `{"data":[
 {"id":"claude-sonnet-5.5","name":"Claude Sonnet 5.5","capabilities":{"type":"chat"},"supported_endpoints":["/v1/messages"]},
 {"id":"gpt-41-copilot","name":"GPT-4.1 Copilot","capabilities":{"type":"completion"},"policy":{"state":"disabled"}}
]}`,
			want: "claude-sonnet-5.5",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := strings.Join(copilotSlugs(parseCopilotModels([]byte(tc.body))), ","); got != tc.want {
				t.Fatalf("slugs = %s, want %s", got, tc.want)
			}
		})
	}
}
