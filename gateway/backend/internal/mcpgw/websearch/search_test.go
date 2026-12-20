// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWebSearchArgs(t *testing.T) {
	var n int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Write([]byte(`{"results":[]}`))
	}))
	defer ts.Close()
	s := New(Options{})
	srv := serverFor(t, searxSettings(ts.URL, map[string]any{"max_results": 8}))
	for name, args := range map[string]string{
		"empty query":   `{"query":""}`,
		"long query":    `{"query":"` + strings.Repeat("x", 401) + `"}`,
		"bad freshness": `{"query":"a","freshness":"hour"}`,
		"zero count":    `{"query":"a","count":0}`,
		"no arguments":  ``,
		"malformed":     `{"query":`,
	} {
		res := call(t, s, srv, args)
		if !res.IsError || res.ErrorCode != "invalid_arguments" {
			t.Errorf("%s: got %+v", name, res)
		}
	}
	if n != 0 {
		t.Errorf("invalid arguments reached the provider %d times", n)
	}
	if res := call(t, s, srv, `{"query":"`+strings.Repeat("ü", 400)+`"}`); res.IsError {
		t.Errorf("400 characters must pass: %+v", res)
	}

	// The provider is asked for twice the capped count; the answer is capped.
	var rows []Hit
	for i := 0; i < 20; i++ {
		rows = append(rows, hit("https://a.example/"+strconv.Itoa(i)))
	}
	sx := newSearx(t, rows...)
	srv = serverFor(t, searxSettings(sx.srv.URL, map[string]any{"max_results": 8}))
	res := call(t, s, srv, `{"query":"q","count":50}`)
	got, _ := res.Structured.([]Hit)
	if res.IsError || len(got) != 8 {
		t.Fatalf("want 8 hits, got %d (%+v)", len(got), res)
	}
}

func TestWebSearchAsksProviderForTwiceTheCount(t *testing.T) {
	var count string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count = r.URL.Query().Get("count")
		w.Write([]byte(`{"web":{"results":[]}}`))
	}))
	defer ts.Close()
	s := New(Options{})
	s.ep.brave = ts.URL
	srv := serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "k", "filter_mode": "blocklist", "max_results": 8})
	call(t, s, srv, `{"query":"q","count":50}`)
	if count != "16" {
		t.Errorf("count asked = %q, want 16", count)
	}
	srv = serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "k", "filter_mode": "blocklist", "max_results": 20})
	call(t, s, srv, `{"query":"q"}`)
	if count != "20" {
		t.Errorf("count asked = %q, want 20 (at most 20)", count)
	}
}

func TestWebSearchPostFiltersAlways(t *testing.T) {
	rows := []Hit{hit("https://blocked.example/a"), hit("https://ok.example/b"), hit("https://sub.blocked.example/c"), hit("https://other.example/d")}
	sx := newSearx(t, rows...)
	s := New(Options{})

	block := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "blocklist", "domains": []string{"blocked.example"}}))
	got, err := s.Search(context.Background(), block, "q", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://ok.example/b", "https://other.example/d"}; !reflect.DeepEqual(urls(got), want) {
		t.Errorf("blocklist: %v, want %v", urls(got), want)
	}

	allow := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "allowlist", "domains": []string{"ok.example"}}))
	got, err = s.Search(context.Background(), allow, "q", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://ok.example/b"}; !reflect.DeepEqual(urls(got), want) {
		t.Errorf("allowlist: %v, want %v (the provider ignored site:)", urls(got), want)
	}

	empty := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "allowlist"}))
	before := len(sx.reqs)
	got, err = s.Search(context.Background(), empty, "q", 5, "")
	if err != nil || len(got) != 0 || len(sx.reqs) != before {
		t.Errorf("empty allowlist: %v, %v, %d provider calls", got, err, len(sx.reqs)-before)
	}
}

func TestWebSearchSiteNarrowing(t *testing.T) {
	sx := newSearx(t)
	s := New(Options{})
	run := func(mode string, domains []string) string {
		srv := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": mode, "domains": domains}))
		if _, err := s.Search(context.Background(), srv, "go news", 5, ""); err != nil {
			t.Fatal(err)
		}
		return sx.lastQuery()
	}
	if got, want := run("allowlist", []string{"a.com", "b.com", "c.com"}), "go news (site:a.com OR site:b.com OR site:c.com)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	var many []string
	for i := 0; i < 11; i++ {
		many = append(many, "d"+strconv.Itoa(i)+".com")
	}
	if got := run("allowlist", many); got != "go news" {
		t.Errorf("11 domains: %q", got)
	}
	if got := run("allowlist", many[:10]); !strings.HasSuffix(got, "site:d9.com)") {
		t.Errorf("10 domains are narrowed: %q", got)
	}
	if got := run("blocklist", []string{"a.com"}); got != "go news" {
		t.Errorf("blocklist: %q", got)
	}
}

func TestFormatHits(t *testing.T) {
	long := strings.Repeat("ä", 350)
	got := FormatHits([]Hit{{Title: "One", URL: "https://u", Snippet: "snip\nline"}, {Title: "Two", URL: "https://v", Snippet: long}, {Title: "Three", URL: "https://w"}})
	want := "1. One\n   https://u\n   snip line\n2. Two\n   https://v\n   " + strings.Repeat("ä", 300) + "\n3. Three\n   https://w"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if FormatHits(nil) != "No results." {
		t.Errorf("empty: %q", FormatHits(nil))
	}
	sx := newSearx(t, hit("https://ok.example/"))
	res := call(t, New(Options{}), serverFor(t, searxSettings(sx.srv.URL, nil)), `{"query":"q"}`)
	if len(res.Content) != 1 || res.Content[0].Type != "text" || !strings.HasPrefix(res.Content[0].Text, "1. T https://ok.example/") {
		t.Errorf("content: %+v", res.Content)
	}
}

func TestProviderErrorsBecomeToolErrors(t *testing.T) {
	for status, code := range map[int]string{401: "provider_auth_failed", 403: "provider_unavailable", 429: "provider_rate_limited", 500: "provider_unavailable", 503: "provider_unavailable"} {
		sx := newSearx(t)
		sx.status = status
		res := call(t, New(Options{}), serverFor(t, searxSettings(sx.srv.URL, nil)), `{"query":"q"}`)
		if !res.IsError || res.ErrorCode != code || res.Content[0].Text != code {
			t.Errorf("%d: %+v, want %s", status, res, code)
		}
		if strings.Contains(res.Content[0].Text, "secret provider body") {
			t.Errorf("%d: provider body echoed", status)
		}
	}
	// A refused connection and a timeout are unavailable.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	res := call(t, New(Options{}), serverFor(t, searxSettings(dead.URL, nil)), `{"query":"q"}`)
	if res.ErrorCode != "provider_unavailable" {
		t.Errorf("refused: %+v", res)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	s := New(Options{ProviderClient: &http.Client{Timeout: 50 * time.Millisecond}})
	res = call(t, s, serverFor(t, searxSettings(slow.URL, nil)), `{"query":"q"}`)
	if res.ErrorCode != "provider_unavailable" {
		t.Errorf("timeout: %+v", res)
	}
}

func TestFreshnessMapping(t *testing.T) {
	cases := []struct {
		kind, param, body string
		want              map[string]string
	}{
		{"searxng", "time_range", `{"results":[]}`, map[string]string{"day": "day", "week": "week", "month": "month", "year": "year"}},
		{"brave", "freshness", `{"web":{"results":[]}}`, map[string]string{"day": "pd", "week": "pw", "month": "pm", "year": "py"}},
		{"duckduckgo", "df", `<div id="links" class="results"></div>`, map[string]string{"day": "d", "week": "w", "month": "m", "year": "y"}},
	}
	for _, c := range cases {
		var got url.Values
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm() // the DuckDuckGo HTML page gets the query as a POST form
			got = r.Form
			_, _ = w.Write([]byte(c.body))
		}))
		s := New(Options{})
		s.ep = endpoints{brave: ts.URL, ddg: ts.URL, ddgMain: ts.URL, ddgScripts: ts.URL}
		s.gate, _ = testGate()
		set := searxSettings(ts.URL, nil)
		set["provider"] = c.kind
		srv := serverFor(t, set)
		for fresh, want := range c.want {
			if _, err := s.Search(context.Background(), srv, "q", 3, fresh); err != nil {
				t.Fatalf("%s %s: %v", c.kind, fresh, err)
			}
			if got.Get(c.param) != want {
				t.Errorf("%s %s: %s=%q, want %q", c.kind, fresh, c.param, got.Get(c.param), want)
			}
		}
		if _, err := s.Search(context.Background(), srv, "q", 3, ""); err != nil {
			t.Fatal(err)
		}
		if got.Has(c.param) {
			t.Errorf("%s: no freshness must send no %s", c.kind, c.param)
		}
		ts.Close()
	}
}

func TestFilterEdgeForms(t *testing.T) {
	rows := []Hit{
		hit("https://user:pw@example.com/"),
		hit("https://EXAMPLE.com./page"),
		hit("https://example.com/docs/%2e%2e/admin"),
		hit("https://example.com:8443/docs/x"),
		hit("https://bücher.de/"),
		hit("https://evil.example/"),
	}
	sx := newSearx(t, rows...)
	s := New(Options{})
	srv := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "allowlist", "domains": []string{"example.com", "bücher.de"}}))
	got, err := s.Search(context.Background(), srv, "q", 20, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://EXAMPLE.com./page", "https://example.com/docs/%2e%2e/admin", "https://example.com:8443/docs/x", "https://bücher.de/"}
	if !reflect.DeepEqual(urls(got), want) {
		t.Errorf("allowlist example.com: %v, want %v", urls(got), want)
	}
	srv = serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "allowlist", "domains": []string{"example.com/docs", "bücher.de"}}))
	got, err = s.Search(context.Background(), srv, "q", 20, "")
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"https://example.com:8443/docs/x", "https://bücher.de/"}
	if !reflect.DeepEqual(urls(got), want) {
		t.Errorf("allowlist example.com/docs: %v, want %v (dot-dot resolved, port ignored)", urls(got), want)
	}
	srv = serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "blocklist", "domains": []string{"evil.example"}}))
	got, _ = s.Search(context.Background(), srv, "q", 20, "")
	for _, h := range got {
		if strings.Contains(h.URL, "@") || strings.Contains(h.URL, "evil") {
			t.Errorf("blocklist let %s through", h.URL)
		}
	}
}

func TestWebSearchAppliesExtraFiltersFromContext(t *testing.T) {
	sx := newSearx(t, hit("https://a.com/x"), hit("https://b.com/y"), hit("https://sub.a.com/z"))
	s := New(Options{})
	srv := serverFor(t, searxSettings(sx.srv.URL, nil))
	d, _ := mcpconf.NormalizeDomain("a.com")
	ctx := mcpconf.WithExtraFilters(context.Background(), mcpconf.Filter{Mode: mcpconf.FilterAllowlist, Domains: []mcpconf.Domain{d}})
	res, err := s.Call(ctx, mcpgwPrincipal(), srv, "web_search", []byte(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := res.Structured.([]Hit)
	if want := []string{"https://a.com/x", "https://sub.a.com/z"}; !reflect.DeepEqual(urls(got), want) {
		t.Errorf("got %v, want %v", urls(got), want)
	}
	if strings.Contains(res.Content[0].Text, "b.com") {
		t.Errorf("text leaks a dropped hit: %s", res.Content[0].Text)
	}
}

func TestSecretsNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	for _, status := range []int{200, 401, 500} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Subscription-Token") != "sk-test" {
				t.Errorf("key not sent")
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"web":{"results":[]}}`))
		}))
		s := New(Options{Open: func(v string) (string, error) { return strings.TrimPrefix(v, "sealed:"), nil }})
		s.ep.brave = ts.URL
		srv := serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "sealed:sk-test", "filter_mode": "blocklist"})
		call(t, s, srv, `{"query":"q"}`)
		ts.Close()
	}
	if strings.Contains(buf.String(), "sk-test") {
		t.Errorf("a secret reached the log: %s", buf.String())
	}
}

func TestRedirectKeepsHeadersOnTheHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request followed a redirect to another host")
	}))
	defer other.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer ts.Close()
	s := New(Options{})
	s.ep.brave = ts.URL
	srv := serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "k", "filter_mode": "blocklist"})
	if res := call(t, s, srv, `{"query":"q"}`); res.ErrorCode != "provider_unavailable" {
		t.Errorf("got %+v", res)
	}
}

func TestSearxngAuthHeaderAndBasePath(t *testing.T) {
	var auth, path string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_, _ = w.Write(fixture(t, "searxng.json"))
	}))
	defer ts.Close()
	s := New(Options{})
	srv := serverFor(t, searxSettings(ts.URL+"/sx/", map[string]any{"searxng_auth_header": "Bearer abc", "filter_mode": "blocklist", "domains": []string{"blocked.example"}}))
	got, err := s.Search(context.Background(), srv, "go", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer abc" || path != "/sx/search" {
		t.Errorf("auth %q path %q", auth, path)
	}
	if want := []string{"https://go.dev/", "https://github.com/golang/go"}; !reflect.DeepEqual(urls(got), want) {
		t.Errorf("got %v", urls(got))
	}
	if got[0].Snippet != "Go is an open source programming language." {
		t.Errorf("markup not stripped: %q", got[0].Snippet)
	}
}

func TestBraveFixture(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fixture(t, "brave.json"))
	}))
	defer ts.Close()
	s := New(Options{})
	s.ep.brave = ts.URL
	srv := serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "k", "filter_mode": "blocklist", "domains": []string{"blocked.example"}})
	got, err := s.Search(context.Background(), srv, "go", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Title != "The Go Programming Language" || got[0].Snippet != "Go is an open source programming language & toolchain." || got[0].PageAge != "2 days ago" {
		t.Errorf("got %+v", got)
	}
}

func TestTestFunction(t *testing.T) {
	sx := newSearx(t)
	if err := Test(context.Background(), nil, mcpconfSearx(sx.srv.URL)); err != nil {
		t.Errorf("reachable provider: %v", err)
	}
	sx.status = 401
	if err := Test(context.Background(), nil, mcpconfSearx(sx.srv.URL)); err != ErrProviderAuthFailed {
		t.Errorf("got %v", err)
	}
}

func TestBraveForbiddenIsAuthFailed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer ts.Close()
	s := New(Options{})
	s.ep.brave = ts.URL
	srv := serverFor(t, map[string]any{"provider": "brave", "brave_api_key": "k", "filter_mode": "blocklist"})
	if res := call(t, s, srv, `{"query":"q"}`); res.ErrorCode != "provider_auth_failed" {
		t.Errorf("got %+v", res)
	}
}

func TestWebSearchDropsNonHTTPHits(t *testing.T) {
	sx := newSearx(t, hit("javascript://allowed.com/%0aalert(1)"), hit("ftp://allowed.com/f"), hit("//allowed.com/x"), hit("https://allowed.com/ok"), hit("http://allowed.com/ok2"))
	s := New(Options{})
	for _, mode := range []map[string]any{
		{"filter_mode": "blocklist"},
		{"filter_mode": "allowlist", "domains": []string{"allowed.com"}},
	} {
		srv := serverFor(t, searxSettings(sx.srv.URL, mode))
		got, err := s.Search(context.Background(), srv, "q", 10, "")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"https://allowed.com/ok", "http://allowed.com/ok2"}; !reflect.DeepEqual(urls(got), want) {
			t.Errorf("%v: got %v, want %v", mode["filter_mode"], urls(got), want)
		}
	}
}

func TestWebSearchSiteNarrowingUsesHostOnly(t *testing.T) {
	sx := newSearx(t, hit("https://a.com/docs/x"), hit("https://a.com/other"))
	s := New(Options{})
	srv := serverFor(t, searxSettings(sx.srv.URL, map[string]any{"filter_mode": "allowlist", "domains": []string{"a.com/docs", "a.com/blog", "b.com"}}))
	got, err := s.Search(context.Background(), srv, "go", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if q := sx.lastQuery(); q != "go (site:a.com OR site:b.com)" {
		t.Errorf("query %q", q)
	}
	if want := []string{"https://a.com/docs/x"}; !reflect.DeepEqual(urls(got), want) {
		t.Errorf("the path prefix must still be enforced: %v", urls(got))
	}
}

// The tools ignore unknown argument fields (hosted search and the portal chat
// pass a model's arguments on as they are), so their schemas must not claim
// that extra fields are refused.
func TestToolSchemasAdmitUnknownFields(t *testing.T) {
	tools, err := New(Options{}).Tools(context.Background(), mcpgwPrincipal(), serverFor(t, searxSettings("http://127.0.0.1:9", nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if bytes.Contains(tool.InputSchema, []byte("additionalProperties")) {
			t.Errorf("%s schema claims additionalProperties: %s", tool.Name, tool.InputSchema)
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer ts.Close()
	if res := call(t, New(Options{}), serverFor(t, searxSettings(ts.URL, nil)), `{"query":"a","extra":true}`); res.IsError {
		t.Errorf("an unknown field failed the search: %+v", res)
	}
}

// A redirect on the provider's own host may not downgrade https to http: the
// Brave key or the SearXNG auth header would be resent in clear.
func TestProviderRedirectKeepsTheScheme(t *testing.T) {
	check := providerClient(nil).CheckRedirect
	req := func(u string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := []*http.Request{req("https://search.example/res?q=1")}
	if err := check(req("http://search.example/res?q=1"), first); err != http.ErrUseLastResponse {
		t.Errorf("an https to http redirect on the same host was followed (%v)", err)
	}
	if err := check(req("https://search.example/other"), first); err != nil {
		t.Errorf("a same-host https redirect was refused: %v", err)
	}
	if err := check(req("https://search.example/"), []*http.Request{req("http://search.example/")}); err != nil {
		t.Errorf("an http to https upgrade on the same host was refused: %v", err)
	}
	if err := check(req("https://other.example/"), first); err != http.ErrUseLastResponse {
		t.Errorf("a redirect to another host was followed (%v)", err)
	}
}
