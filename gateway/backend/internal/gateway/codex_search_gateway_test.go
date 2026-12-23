// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"strings"
	"testing"
)

// newCodexGatewayEnv is the hosted-search environment (token tok_hosted names the
// web search instance srv_ws over a SearXNG stand-in) with the token's search mode
// set to gateway, so every /v1/alpha/search request is answered by the gateway's
// own search. With loopback true web_fetch may reach httptest servers; without it
// the production address guard applies.
func newCodexGatewayEnv(t *testing.T, loopback bool, hits ...websearch.Hit) *hostedEnv {
	t.Helper()
	e := newHostedEnv(t, &hostedStub{script: goldenScript}, nil, hits...)
	if loopback {
		g, err := mcpgw.New(mcpgw.Options{
			Directory: e.dir,
			Calls:     e.calls,
			Builtins: map[string]mcpgw.Builtin{mcpconf.KindWebSearch: websearch.New(websearch.Options{Fetch: websearch.FetchOptions{
				Transform: func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, nil) },
			}})},
		})
		if err != nil {
			t.Fatal(err)
		}
		e.srv.mcp = g
	}
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, ok := store.LookupBearer("Bearer " + hostedSecret)
	if !ok {
		t.Fatal("hosted token not found")
	}
	tok.CodexSearchMode = codexSearchModeGateway
	store.UpdateToken(tok)
	return e
}

func (e *hostedEnv) codexSearch(t *testing.T, secret, body string) codexSearchResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	var got codexSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not JSON: %v: %s", err, rec.Body.String())
	}
	if got.Results == nil {
		t.Fatalf("results is null, want a list: %s", rec.Body.String())
	}
	return got
}

func searchCommands(commands string) string {
	return `{"model":"gpt-6.2-sol","commands":` + commands + `}`
}

var twoHits = []websearch.Hit{
	{URL: "https://go.dev/doc/go1.26", Title: "Go 1.26 Release Notes", Snippet: "Go 1.26 adds things."},
	{URL: "https://example.org/blog", Title: "Blog", Snippet: "A post."},
}

func TestCodexGatewaySearchQuery(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go 1.26 release"}]}`))
	want := "Search: go 1.26 release\n" +
		"1. Go 1.26 Release Notes (https://go.dev/doc/go1.26)\n   Go 1.26 adds things.\n" +
		"2. Blog (https://example.org/blog)\n   A post."
	if got.Output != want {
		t.Fatalf("output = %q\nwant %q", got.Output, want)
	}
	wantResults := []codexSearchResult{
		{Type: "text_result", Domain: "go.dev", RefID: "https://go.dev/doc/go1.26", Title: "Go 1.26 Release Notes", URL: "https://go.dev/doc/go1.26", Snippet: "Go 1.26 adds things."},
		{Type: "text_result", Domain: "example.org", RefID: "https://example.org/blog", Title: "Blog", URL: "https://example.org/blog", Snippet: "A post."},
	}
	if fmt.Sprint(got.Results) != fmt.Sprint(wantResults) {
		t.Fatalf("results = %+v\nwant %+v", got.Results, wantResults)
	}
	rows := e.calls.all()
	if len(rows) != 1 || rows[0].Endpoint != "codex_alpha_search" || rows[0].Tool != "web_search" || rows[0].Outcome != mcpgw.OutcomeOK || rows[0].TokenID != "tok_hosted" {
		t.Fatalf("call records = %+v, want one ok web_search record under codex_alpha_search", rows)
	}
}

func TestCodexGatewaySearchRecencyBecomesFreshness(t *testing.T) {
	for _, tc := range []struct {
		days *int
		want string
	}{{nil, ""}, {daysPtr(0), ""}, {daysPtr(-3), ""}, {daysPtr(1), "day"}, {daysPtr(3), "week"}, {daysPtr(7), "week"}, {daysPtr(8), "month"}, {daysPtr(31), "month"}, {daysPtr(32), "year"}, {daysPtr(366), "year"}, {daysPtr(400), ""}} {
		if got := recencyFreshness(tc.days); got != tc.want {
			t.Errorf("recencyFreshness(%v) = %q, want %q", tc.days, got, tc.want)
		}
	}
	e := newCodexGatewayEnv(t, false, twoHits...)
	e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go","recency":3}]}`))
	if e.searx.count() != 1 {
		t.Fatalf("provider queries = %d, want 1", e.searx.count())
	}
	if f := e.searx.lastFreshness(); f != "week" {
		t.Fatalf("provider time_range = %q, want week", f)
	}
}

func daysPtr(i int) *int { return &i }

func TestCodexGatewaySearchDomainsAreAnAllowlist(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go","domains":["go.dev"]}]}`))
	if len(got.Results) != 1 || got.Results[0].Domain != "go.dev" || strings.Contains(got.Output, "example.org") {
		t.Fatalf("answer = %+v, want only the go.dev hit", got)
	}
}

func TestCodexGatewaySearchQueryCaps(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	var qs []string
	for i := 0; i < 7; i++ {
		qs = append(qs, fmt.Sprintf(`{"q":"q%d"}`, i))
	}
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[`+strings.Join(qs, ",")+`]}`))
	if e.searx.count() != 5 {
		t.Fatalf("provider queries = %d, want the first 5", e.searx.count())
	}
	if !strings.Contains(got.Output, "Search: q4") || strings.Contains(got.Output, "Search: q5") || !strings.Contains(got.Output, "first 5 searches") {
		t.Fatalf("output = %q, want 5 searches and a note about the rest", got.Output)
	}
}

// pageServer serves one text page at /page and a long one at /long.
func pageServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, "Alpha line\nbeta Line two\ngamma\nBETA again\n")
	})
	mux.HandleFunc("/long", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, strings.Repeat("0123456789\n", 20000))
	})
	mux.HandleFunc("/deep", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, strings.Repeat("filler line\n", 2500)+"the NEEDLE is here\n")
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, strings.Repeat("filler line\n", 6000)+"the NEEDLE is here\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCodexGatewaySearchOpenReturnsPageText(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"open":[{"ref_id":"`+page.URL+`/page"}]}`))
	if !strings.HasPrefix(got.Output, "Page: "+page.URL+"/page\n") || !strings.Contains(got.Output, "gamma") {
		t.Fatalf("output = %q, want the page heading and its text", got.Output)
	}
	rows := e.calls.all()
	if len(rows) != 1 || rows[0].Tool != "web_fetch" || rows[0].Endpoint != mcpgw.EndpointCodexSearch {
		t.Fatalf("call records = %+v, want one web_fetch record under codex_alpha_search", rows)
	}
}

func TestCodexGatewaySearchOpenIsBounded(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"open":[{"ref_id":"`+page.URL+`/long"}]}`))
	if !strings.Contains(got.Output, "content truncated") || len(got.Output) > 12000 {
		t.Fatalf("output has %d bytes, want the page cut at web_fetch's default length with its truncation note", len(got.Output))
	}
}

func TestCodexGatewaySearchOpenCap(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	open := `{"ref_id":"` + page.URL + `/page"}`
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"open":[`+strings.Join([]string{open, open, open, open}, ",")+`]}`))
	if n := len(e.calls.all()); n != 3 {
		t.Fatalf("web_fetch calls = %d, want 3", n)
	}
	if !strings.Contains(got.Output, "first 3 page fetches") {
		t.Fatalf("output = %q, want a note about the skipped open", got.Output)
	}
}

// The tool, not the gateway, fetches: its address guard refuses loopback and
// private destinations, and that is a 200 whose output carries the tool's code.
func TestCodexGatewaySearchOpenRefusesPrivateAddresses(t *testing.T) {
	e := newCodexGatewayEnv(t, false)
	page := pageServer(t) // a loopback server the production guard must refuse
	for _, target := range []string{page.URL + "/page", "http://10.0.0.5/admin", "http://169.254.169.254/latest/meta-data/"} {
		got := e.codexSearch(t, hostedSecret, searchCommands(`{"open":[{"ref_id":"`+target+`"}]}`))
		if !strings.Contains(got.Output, "address_not_public") || strings.Contains(got.Output, "gamma") {
			t.Fatalf("open %s: output = %q, want the tool's address_not_public code and no page text", target, got.Output)
		}
	}
	for _, row := range e.calls.all() {
		if row.Outcome != mcpgw.OutcomeToolError || row.ErrorCode != "address_not_public" {
			t.Fatalf("call record %+v, want a tool_error record with the tool's code", row)
		}
	}
}

func TestCodexGatewaySearchFind(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"find":[{"ref_id":"`+page.URL+`/page","pattern":"beta"}]}`))
	want := "Find: beta in " + page.URL + "/page\nbeta Line two\nBETA again"
	if got.Output != want {
		t.Fatalf("output = %q, want %q", got.Output, want)
	}
	got = e.codexSearch(t, hostedSecret, searchCommands(`{"find":[{"ref_id":"`+page.URL+`/page","pattern":"zzz"}]}`))
	if !strings.Contains(got.Output, "No matches") {
		t.Fatalf("output = %q, want a no-match line", got.Output)
	}
}

func TestCodexGatewaySearchFindIsLimitedTo20Lines(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"find":[{"ref_id":"`+page.URL+`/long","pattern":"0123"}]}`))
	if n := strings.Count(got.Output, "0123456789"); n != 20 {
		t.Fatalf("matching lines = %d, want 20", n)
	}
}

// find reads past web_fetch's default 10000 characters (the needle sits near
// character 30000).
func TestCodexGatewaySearchFindReadsBeyondTheDefaultLength(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"find":[{"ref_id":"`+page.URL+`/deep","pattern":"needle"}]}`))
	if !strings.Contains(got.Output, "the NEEDLE is here") || strings.Contains(got.Output, "searched") {
		t.Fatalf("output = %q, want the match and no truncation note", got.Output)
	}
}

// A page longer than find can read says how much was searched.
func TestCodexGatewaySearchFindNotesATruncatedPage(t *testing.T) {
	e := newCodexGatewayEnv(t, true)
	page := pageServer(t)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"find":[{"ref_id":"`+page.URL+`/huge","pattern":"needle"}]}`))
	if !strings.Contains(got.Output, "No matches.") || !strings.Contains(got.Output, "Only the first 50000 characters of the page were searched.") {
		t.Fatalf("output = %q, want no match and the truncation note", got.Output)
	}
	if strings.Contains(got.Output, "content truncated") {
		t.Fatalf("output = %q, the tool's own marker must not be a match line", got.Output)
	}
}

func TestCodexGatewaySearchUnsupportedCommand(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"weather":[{"location":"Berlin"}]}`))
	if got.Output != "weather is not supported by this gateway's web search." {
		t.Fatalf("output = %q", got.Output)
	}
	if e.searx.count() != 0 || len(e.calls.all()) != 0 {
		t.Fatal("an unsupported command reached the instance")
	}
}

func TestCodexGatewaySearchNotSetUp(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	// A token that names no instance.
	store := e.srv.Tokens.(*auth.TokenStore)
	tok, _ := store.LookupBearer("Bearer " + plainSecret)
	tok.CodexSearchMode = codexSearchModeGateway
	store.UpdateToken(tok)
	if got := e.codexSearch(t, plainSecret, searchCommands(`{"search_query":[{"q":"go"}]}`)); got.Output != codexSearchNotSetUp || len(got.Results) != 0 {
		t.Fatalf("answer = %+v, want the not-set-up output", got)
	}
	// An instance whose module is off, and one that is not granted.
	e.dir.setOff(true)
	if got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go"}]}`)); got.Output != codexSearchNotSetUp {
		t.Fatalf("module off: answer = %+v", got)
	}
	e.dir.setOff(false)
	e.dir.setGranted("tok_hosted")
	if got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go"}]}`)); got.Output != codexSearchNotSetUp {
		t.Fatalf("not granted: answer = %+v", got)
	}
	if e.searx.count() != 0 {
		t.Fatal("a search ran without an instance")
	}
}

func TestCodexGatewaySearchProviderRateLimited(t *testing.T) {
	e := newCodexGatewayEnv(t, false, twoHits...)
	e.searx.mu.Lock()
	e.searx.status = http.StatusTooManyRequests
	e.searx.mu.Unlock()
	got := e.codexSearch(t, hostedSecret, searchCommands(`{"search_query":[{"q":"go"}]}`))
	if !strings.Contains(got.Output, "provider_rate_limited") || len(got.Results) != 0 {
		t.Fatalf("answer = %+v, want the tool's code in the output", got)
	}
	if rows := e.calls.all(); len(rows) != 1 || rows[0].Outcome != mcpgw.OutcomeToolError {
		t.Fatalf("call records = %+v", rows)
	}
}
