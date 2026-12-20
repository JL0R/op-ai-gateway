// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDuckDuckGoParser(t *testing.T) {
	base, _ := url.Parse("https://html.duckduckgo.com/html/?q=go")
	hits, err := parseDuckDuckGo(fixture(t, "ddg_results.html"), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 6 {
		t.Fatalf("got %d hits: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if !strings.HasPrefix(h.URL, "https://") || strings.Contains(h.URL, "duckduckgo.com") {
			t.Errorf("redirect not unwrapped: %s", h.URL)
		}
		if h.Title == "" || h.Snippet == "" {
			t.Errorf("empty field: %+v", h)
		}
	}
	if hits[0].URL != "https://go.dev/" || hits[1].Snippet != "Official documentation for the Go language, tutorials and references." {
		t.Errorf("hits: %+v", hits[:2])
	}
	if hits[3].URL != "https://en.wikipedia.org/wiki/Go_(programming_language)" {
		t.Errorf("escaped URL: %s", hits[3].URL)
	}
	if _, err := parseDuckDuckGo(fixture(t, "ddg_challenge.html"), base); !errors.Is(err, ErrProviderBlocked) {
		t.Errorf("challenge: %v", err)
	}
	if hits, err := parseDuckDuckGo(fixture(t, "ddg_no_container.html"), base); !errors.Is(err, ErrProviderUnavailable) || hits != nil {
		t.Errorf("no container: %v %v", hits, err)
	}
	if hits, err := parseDuckDuckGo([]byte(`<div id="links" class="results"><div class="no-results">None</div></div>`), base); err != nil || len(hits) != 0 {
		t.Errorf("empty container: %v %v", hits, err)
	}
}

func TestDuckDuckGoGate(t *testing.T) {
	ctx := context.Background()
	g, now := testGate()
	start := now()
	if err := g.wait(ctx); err != nil || now() != start {
		t.Fatalf("first search must not wait: %v", err)
	}
	if err := g.wait(ctx); err != nil || now().Sub(start) != 2*time.Second {
		t.Fatalf("second search waits 2 s, waited %v (%v)", now().Sub(start), err)
	}

	// 20 searches fill the minute; the 21st is more than 10 s away.
	g, now = testGate()
	for i := 0; i < 20; i++ {
		if err := g.wait(ctx); err != nil {
			t.Fatalf("search %d: %v", i+1, err)
		}
	}
	if err := g.wait(ctx); !errors.Is(err, ErrProviderRateLimited) {
		t.Errorf("21st straight away: %v", err)
	}
	// Once enough time passed it queues: the first start leaves the window at
	// 60 s, the clock stands at 38 s, so a wait of 22 s is too long; at 52 s it
	// is 8 s and the call is queued.
	g.sleep(ctx, 14*time.Second)
	before := now()
	if err := g.wait(ctx); err != nil {
		t.Fatalf("queued search: %v", err)
	}
	if got := now().Sub(before); got != 8*time.Second {
		t.Errorf("queued for %v, want 8s", got)
	}

	// A block fails fast for 10 minutes, then lifts; the time is remembered.
	g, now = testGate()
	if !g.lastBlocked().IsZero() {
		t.Error("no block yet")
	}
	g.blocked()
	blockedAt := now()
	if err := g.wait(ctx); !errors.Is(err, ErrProviderBlocked) {
		t.Errorf("during back-off: %v", err)
	}
	g.sleep(ctx, 9*time.Minute+59*time.Second)
	if err := g.wait(ctx); !errors.Is(err, ErrProviderBlocked) {
		t.Errorf("just before the end: %v", err)
	}
	g.sleep(ctx, 2*time.Second)
	if err := g.wait(ctx); err != nil {
		t.Errorf("after the back-off: %v", err)
	}
	if !g.lastBlocked().Equal(blockedAt) {
		t.Errorf("last block %v, want %v", g.lastBlocked(), blockedAt)
	}
}

// ddgStub stands in for DuckDuckGo: the regular result page at /, the results
// script at /d.js and the HTML-only page at /html/. Each request is recorded.
type ddgStub struct {
	srv *httptest.Server

	mu          sync.Mutex
	mainStatus  int
	mainPage    string // "{origin}" is the stub's URL, "{alias}" the same server as localhost
	mainDelay   time.Duration
	scriptPages []string // served in request order
	scriptCalls int
	htmlDelay   time.Duration
	htmlStatus  int
	htmlPage    []byte
	reqs        []*http.Request
	forms       []url.Values
}

func newDDGStub(t *testing.T) *ddgStub {
	t.Helper()
	st := &ddgStub{mainStatus: http.StatusOK, htmlStatus: http.StatusOK}
	st.srv = httptest.NewServer(http.HandlerFunc(st.serve))
	t.Cleanup(st.srv.Close)
	return st
}

func (st *ddgStub) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	st.mu.Lock()
	delay := map[string]time.Duration{"/": st.mainDelay, "/html/": st.htmlDelay}[r.URL.Path]
	st.mu.Unlock()
	if delay > 0 {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.reqs = append(st.reqs, r)
	st.forms = append(st.forms, r.Form)
	http.SetCookie(w, &http.Cookie{Name: "kl", Value: "x"})
	switch r.URL.Path {
	case "/":
		w.WriteHeader(st.mainStatus)
		page := strings.ReplaceAll(st.mainPage, "{origin}", st.srv.URL)
		page = strings.ReplaceAll(page, "{alias}", strings.Replace(st.srv.URL, "127.0.0.1", "localhost", 1))
		_, _ = w.Write([]byte(page))
	case "/d.js":
		body := `if (DDG.pageLayout) DDG.pageLayout.load('d',[]);` // past the last page
		if st.scriptCalls < len(st.scriptPages) {
			body = st.scriptPages[st.scriptCalls]
		}
		st.scriptCalls++
		_, _ = w.Write([]byte(body))
	case "/html/":
		w.WriteHeader(st.htmlStatus)
		_, _ = w.Write(st.htmlPage)
	default:
		http.NotFound(w, r)
	}
}

// requests returns the recorded requests to path.
func (st *ddgStub) requests(path string) []*http.Request {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []*http.Request
	for _, r := range st.reqs {
		if r.URL.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// lastForm is the parsed query and form of the last request.
func (st *ddgStub) lastForm() url.Values {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.forms[len(st.forms)-1]
}

// provider builds a DuckDuckGo provider against the stub with a fresh gate.
func (st *ddgStub) provider(t *testing.T, client *http.Client) (*duckDuckGo, *ddgGate) {
	t.Helper()
	g, _ := testGate()
	p, err := newProvider(client, mcpconf.WebSearchSettings{Provider: mcpconf.ProviderDuckDuckGo}, st.endpoints(), g)
	if err != nil {
		t.Fatal(err)
	}
	return p.(*duckDuckGo), g
}

func (st *ddgStub) endpoints() endpoints {
	return endpoints{ddg: st.srv.URL + "/html/", ddgMain: st.srv.URL + "/", ddgScripts: st.srv.URL}
}

// ddgScript is a results-script answer with the given entries.
func ddgScript(entries ...string) string {
	return `if (DDG.pageLayout) DDG.pageLayout.load('d',[` + strings.Join(entries, ",") + `]);DDG.duckbar.load('images');`
}

func ddgEntry(i int) string {
	return fmt.Sprintf(`{"t":"Result <b>%d</b> &amp; more","u":"https://example.org/%d","a":"About <b>result</b> %d."}`, i, i, i)
}

const ddgMainWithPreload = `<html><head><link rel="preload" href="{origin}/d.js?q=go&amp;l=us-en&amp;vqd=4-1" as="script"></head><body>results</body></html>`

func TestDuckDuckGoScriptPath(t *testing.T) {
	st := newDDGStub(t)
	st.mainPage = ddgMainWithPreload
	st.scriptPages = []string{ddgScript(ddgEntry(1), ddgEntry(2), `{"t":"skip","u":"javascript:alert(1)"}`,
		`{"t":"Brackets ]); inside","u":"https://example.org/b","a":"x"}`, `{"n":"/d.js?s=2"}`)}
	jar, _ := cookiejar.New(nil) // the provider client must not use it
	p, _ := st.provider(t, &http.Client{Jar: jar})

	hits, err := p.Search(context.Background(), Query{Text: "go", Count: 5, Freshness: "day"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Hit{
		{Title: "Result 1 & more", URL: "https://example.org/1", Snippet: "About result 1."},
		{Title: "Result 2 & more", URL: "https://example.org/2", Snippet: "About result 2."},
		{Title: "Brackets ]); inside", URL: "https://example.org/b", Snippet: "x"},
	}
	if fmt.Sprint(hits) != fmt.Sprint(want) {
		t.Fatalf("hits %+v, want %+v", hits, want)
	}
	if n := len(st.requests("/html/")); n != 0 {
		t.Errorf("the HTML page must not be asked when the script brings hits: %d requests", n)
	}

	main := st.requests("/")[0]
	q := main.URL.Query()
	if main.Method != http.MethodGet || q.Get("q") != "go" || q.Get("t") != "h_" || q.Get("ia") != "web" || q.Get("df") != "d" {
		t.Errorf("result page request %s %s", main.Method, main.URL)
	}
	for k, v := range map[string]string{
		"User-Agent": ddgBrowserUA, "Sec-Ch-Ua": ddgSecCHUA, "Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "document", "Referer": "https://duckduckgo.com/", "Accept-Language": ddgAcceptLanguage,
	} {
		if got := main.Header.Get(k); got != v {
			t.Errorf("result page %s = %q, want %q", k, got, v)
		}
	}
	script := st.requests("/d.js")[0]
	if script.URL.Query().Get("vqd") != "4-1" || script.URL.Query().Get("s") != "0" {
		t.Errorf("script request %s", script.URL)
	}
	if script.Header.Get("Sec-Fetch-Dest") != "script" || script.Header.Get("User-Agent") != ddgBrowserUA {
		t.Errorf("script headers %v", script.Header)
	}
	for _, r := range st.requests("/d.js") {
		if c := r.Header.Get("Cookie"); c != "" {
			t.Errorf("a cookie was sent: %q", c)
		}
	}
}

func TestDuckDuckGoScriptPages(t *testing.T) {
	st := newDDGStub(t)
	st.mainPage = ddgMainWithPreload
	// The first page has three entries but two hits: the next offset counts
	// entries, as DuckDuckGo does.
	st.scriptPages = []string{
		ddgScript(ddgEntry(1), ddgEntry(2), `{"t":"No address","u":""}`, `{"n":"/d.js?s=3"}`),
		ddgScript(ddgEntry(4), ddgEntry(5), ddgEntry(6)),
		ddgScript(ddgEntry(7)),
	}
	p, _ := st.provider(t, nil)

	hits, err := p.Search(context.Background(), Query{Text: "go", Count: 5})
	if err != nil || len(hits) != 5 || hits[4].URL != "https://example.org/6" {
		t.Fatalf("hits %+v (%v)", hits, err)
	}
	reqs := st.requests("/d.js")
	if len(reqs) != 2 {
		t.Fatalf("%d script pages, want 2", len(reqs))
	}
	if got := reqs[1].URL.Query().Get("s"); got != "3" {
		t.Fatalf("second offset %q, want 3", got)
	}

	// Never more than ddgMaxScriptPages pages, however many hits are wanted.
	st2 := newDDGStub(t)
	st2.mainPage = ddgMainWithPreload
	st2.scriptPages = st.scriptPages
	p2, _ := st2.provider(t, nil)
	if hits, err := p2.Search(context.Background(), Query{Text: "go", Count: 20}); err != nil || len(hits) != 5 {
		t.Fatalf("capped pages: %d hits (%v)", len(hits), err)
	}
	if n := len(st2.requests("/d.js")); n != ddgMaxScriptPages {
		t.Errorf("%d script requests, want %d", n, ddgMaxScriptPages)
	}
}

func TestDuckDuckGoFindsTheScriptThreeWays(t *testing.T) {
	origin, _ := url.Parse("https://links.duckduckgo.com")
	pages := map[string]string{
		"preload link": `<link rel="preload" href="https://links.duckduckgo.com/d.js?q=a&amp;vqd=1">`,
		"script tag":   `<script id="deep_preload_script" src="https://links.duckduckgo.com/d.js?q=a&amp;vqd=1"></script>`,
		"inline text":  `<script>DDG.deep.initialize('https://links.duckduckgo.com/d.js?q=a&vqd=1');</script>`,
	}
	for name, page := range pages {
		u, ok := findResultsScript([]byte(page), origin, scriptURLPattern(origin))
		if !ok || u.Query().Get("vqd") != "1" || u.Query().Get("q") != "a" {
			t.Errorf("%s: %v %v", name, u, ok)
		}
	}
	// An attribute is decoded once: "&amp;amp;" stays "&amp;".
	u, ok := findResultsScript([]byte(`<link rel="preload" href="https://links.duckduckgo.com/d.js?q=a&amp;amp;b=1">`), origin, scriptURLPattern(origin))
	if !ok || u.RawQuery != "q=a&amp;b=1" {
		t.Errorf("decoded twice: %v %v", u, ok)
	}
	// A URL in the raw markup is decoded, and spaces around an attribute are
	// ignored.
	u, ok = findResultsScript([]byte(`<script>var u = "https://links.duckduckgo.com/d.js?q=a&amp;vqd=7";</script>`), origin, scriptURLPattern(origin))
	if !ok || u.Query().Get("vqd") != "7" {
		t.Errorf("raw markup: %v %v", u, ok)
	}
	u, ok = findResultsScript([]byte(`<link rel="preload" href="  https://links.duckduckgo.com/d.js?vqd=8 ">`), origin, scriptURLPattern(origin))
	if !ok || u.Query().Get("vqd") != "8" {
		t.Errorf("spaced attribute: %v %v", u, ok)
	}
	// A preload link wins over an earlier deep_preload_script element.
	u, ok = findResultsScript([]byte(`<script id="deep_preload_script" src="https://links.duckduckgo.com/d.js?vqd=deep"></script>`+
		`<link rel="preload" href="https://links.duckduckgo.com/d.js?vqd=preload">`), origin, scriptURLPattern(origin))
	if !ok || u.Query().Get("vqd") != "preload" {
		t.Errorf("priority: %v %v", u, ok)
	}
}

func TestDuckDuckGoTrustsOnlyItsScriptOrigin(t *testing.T) {
	origin, _ := url.Parse("https://links.duckduckgo.com")
	cases := map[string]bool{
		"https://links.duckduckgo.com/d.js?q=a":       true,
		"https://links.duckduckgo.com:443/d.js?q=a":   true,
		"http://links.duckduckgo.com/d.js?q=a":        false,
		"https://links.duckduckgo.com:8443/d.js?q=a":  false,
		"https://user:pw@links.duckduckgo.com/d.js":   false,
		"https://links.duckduckgo.com/other.js?q=a":   false,
		"https://links.duckduckgo.com.evil.test/d.js": false,
		"https://evil.test/d.js?x=links.duckduckgo":   false,
		"//links.duckduckgo.com/d.js":                 false,
		"/d.js?q=a":                                   false,
	}
	for raw, want := range cases {
		if _, ok := trustedScriptURL(raw, origin); ok != want {
			t.Errorf("%s: trusted %v, want %v", raw, ok, want)
		}
	}
	// A page that names only a foreign script is not followed: no hit, and the
	// caller falls back.
	if _, ok := findResultsScript([]byte(`<link rel="preload" href="https://evil.test/d.js?q=a">`), origin, scriptURLPattern(origin)); ok {
		t.Error("a foreign script was accepted")
	}
}

func TestDuckDuckGoFallsBackToTheHTMLPage(t *testing.T) {
	cases := map[string]func(st *ddgStub){
		"challenge on the result page": func(st *ddgStub) {
			st.mainStatus = http.StatusAccepted
			st.mainPage = string(fixture(t, "ddg_challenge.html"))
		},
		"no script on the result page": func(st *ddgStub) { st.mainPage = `<html><body>no preload</body></html>` },
		"foreign script": func(st *ddgStub) {
			// The same server under another host name, serving hits: only the
			// trust check keeps the provider from fetching it.
			st.mainPage = `<link rel="preload" href="{alias}/d.js?q=a">`
			st.scriptPages = []string{ddgScript(ddgEntry(1))}
		},
		"unreadable script":   func(st *ddgStub) { st.mainPage = ddgMainWithPreload; st.scriptPages = []string{"garbage"} },
		"script without hits": func(st *ddgStub) { st.mainPage = ddgMainWithPreload },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			st := newDDGStub(t)
			setup(st)
			st.htmlPage = fixture(t, "ddg_results.html")
			p, g := st.provider(t, nil)
			hits, err := p.Search(context.Background(), Query{Text: "go", Count: 3, Freshness: "week"})
			if err != nil || len(hits) != 3 || hits[0].URL != "https://go.dev/" {
				t.Fatalf("hits %+v (%v)", hits, err)
			}
			if !g.lastBlocked().IsZero() {
				t.Error("a working fallback is no block")
			}
			reqs := st.requests("/html/")
			if len(reqs) != 1 {
				t.Fatalf("%d HTML requests", len(reqs))
			}
			if name == "foreign script" && len(st.requests("/d.js")) != 0 {
				t.Error("a script on another host was fetched")
			}
			r, form := reqs[0], st.lastForm()
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				r.Header.Get("User-Agent") != ddgHTMLUserAgent || form.Get("q") != "go" || form.Get("df") != "w" {
				t.Errorf("HTML request %s %v form %v", r.Method, r.Header, form)
			}
		})
	}
}

func TestDuckDuckGoBlockHandling(t *testing.T) {
	st := newDDGStub(t)
	st.mainStatus = http.StatusAccepted
	st.mainPage = string(fixture(t, "ddg_challenge.html"))
	st.htmlPage = fixture(t, "ddg_challenge.html")
	p, g := st.provider(t, nil)

	if _, err := p.Search(context.Background(), Query{Text: "go", Count: 3}); !errors.Is(err, ErrProviderBlocked) {
		t.Fatalf("challenge on both paths: %v", err)
	}
	if g.lastBlocked().IsZero() {
		t.Error("block time not recorded")
	}
	n := len(st.requests("/")) + len(st.requests("/html/"))
	if _, err := p.Search(context.Background(), Query{Text: "go", Count: 3}); !errors.Is(err, ErrProviderBlocked) {
		t.Errorf("during the back-off: %v", err)
	}
	if m := len(st.requests("/")) + len(st.requests("/html/")); m != n {
		t.Errorf("a blocked provider must fail fast without a request: %d → %d", n, m)
	}

	// A refusal of the HTML page (403, 429, 202) is a block too; another
	// status is provider_unavailable and no block.
	for status, want := range map[int]error{
		http.StatusForbidden: ErrProviderBlocked, http.StatusTooManyRequests: ErrProviderBlocked,
		http.StatusAccepted: ErrProviderBlocked, http.StatusInternalServerError: ErrProviderUnavailable,
	} {
		st := newDDGStub(t)
		st.mainPage = `<html></html>`
		st.htmlStatus = status
		p, g := st.provider(t, nil)
		_, err := p.Search(context.Background(), Query{Text: "go", Count: 3})
		if !errors.Is(err, want) || g.lastBlocked().IsZero() != (want != ErrProviderBlocked) {
			t.Errorf("HTML %d: %v, blocked at %v", status, err, g.lastBlocked())
		}
	}
}

func TestDuckDuckGoThroughTheServer(t *testing.T) {
	st := newDDGStub(t)
	st.mainPage = ddgMainWithPreload
	st.scriptPages = []string{ddgScript(ddgEntry(1), ddgEntry(2))}
	s := New(Options{Version: "1.2.3"})
	s.ep, s.gate = st.endpoints(), func() *ddgGate { g, _ := testGate(); return g }()
	srv := serverFor(t, map[string]any{"provider": "duckduckgo", "filter_mode": "blocklist"})
	hits, err := s.Search(context.Background(), srv, "go", 3, "")
	if err != nil || len(hits) != 2 {
		t.Fatalf("hits %+v (%v)", hits, err)
	}
}

func TestDuckDuckGoPrimaryBlockStandsWhenTheFallbackFails(t *testing.T) {
	st := newDDGStub(t)
	st.mainStatus = http.StatusAccepted
	st.mainPage = string(fixture(t, "ddg_challenge.html"))
	st.htmlStatus = http.StatusInternalServerError
	p, g := st.provider(t, nil)
	if _, err := p.Search(context.Background(), Query{Text: "go", Count: 3}); !errors.Is(err, ErrProviderBlocked) {
		t.Fatalf("challenged result page, failing fallback: %v", err)
	}
	if g.lastBlocked().IsZero() {
		t.Error("the back-off must start")
	}
}

func TestDuckDuckGoSearchBudget(t *testing.T) {
	// A result page that hangs costs the primary path's share only; the
	// fallback still answers.
	st := newDDGStub(t)
	st.mainDelay = 5 * time.Second
	st.mainPage = ddgMainWithPreload
	st.htmlPage = fixture(t, "ddg_results.html")
	p, _ := st.provider(t, nil)
	p.searchBudget, p.primaryBudget = 3*time.Second, 100*time.Millisecond
	start := time.Now()
	hits, err := p.Search(context.Background(), Query{Text: "go", Count: 3})
	if err != nil || len(hits) != 3 {
		t.Fatalf("hits %+v (%v)", hits, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v: the primary path overran its share", d)
	}

	// Both paths hanging end at the search budget, as provider_unavailable.
	st.htmlDelay = 5 * time.Second
	p.searchBudget = 300 * time.Millisecond
	start = time.Now()
	if _, err := p.Search(context.Background(), Query{Text: "go", Count: 3}); !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("both hanging: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v, want about the 300 ms budget", d)
	}
}

func TestDuckDuckGoScriptInMarkupThroughTheStub(t *testing.T) {
	st := newDDGStub(t)
	st.mainPage = `<script>DDG.deep.initialize('{origin}/d.js?q=go&amp;vqd=9');</script>`
	st.scriptPages = []string{ddgScript(ddgEntry(1))}
	p, _ := st.provider(t, nil)
	hits, err := p.Search(context.Background(), Query{Text: "go", Count: 3})
	if err != nil || len(hits) != 1 {
		t.Fatalf("hits %+v (%v)", hits, err)
	}
	if r := st.requests("/d.js"); len(r) == 0 || r[0].URL.Query().Get("vqd") != "9" {
		t.Errorf("%d script requests, first %v", len(r), r)
	}
}

func TestDuckDuckGoCancelledCallerSkipsTheFallback(t *testing.T) {
	st := newDDGStub(t)
	st.mainDelay = 5 * time.Second
	st.htmlPage = fixture(t, "ddg_results.html")
	p, g := st.provider(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := p.Search(ctx, Query{Text: "go", Count: 3}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search: %v", err)
	}
	if n := len(st.requests("/html/")); n != 0 {
		t.Errorf("%d fallback requests after the caller left", n)
	}
	if !g.lastBlocked().IsZero() {
		t.Error("a cancellation is no block")
	}
}
