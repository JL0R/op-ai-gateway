// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"strings"
	"sync"
	"testing"
	"time"
)

// loopbackFetch is a Server whose fetch guard also admits loopback, and the
// options web_fetch built for its last call.
func loopbackFetch(t *testing.T) (*Server, func() safefetch.Options) {
	t.Helper()
	var mu sync.Mutex
	var last safefetch.Options
	s := New(Options{Fetch: FetchOptions{Transform: func(o safefetch.Options) safefetch.Options {
		mu.Lock()
		last = o
		mu.Unlock()
		return safefetchtest.LoopbackOptions(o, nil)
	}}})
	return s, func() safefetch.Options { mu.Lock(); defer mu.Unlock(); return last }
}

func fetchServer(t *testing.T, extra map[string]any) routing.McpServer {
	t.Helper()
	return serverFor(t, searxSettings("http://127.0.0.1:9", extra))
}

func callFetch(t *testing.T, s *Server, srv routing.McpServer, args string) mcpgw.Result {
	t.Helper()
	return callFetchCtx(t, context.Background(), s, srv, args)
}

func callFetchCtx(t *testing.T, ctx context.Context, s *Server, srv routing.McpServer, args string) mcpgw.Result {
	t.Helper()
	res, err := s.Call(ctx, mcpgw.Principal{}, srv, "web_fetch", json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func resText(res mcpgw.Result) string {
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0].Text
}

func fetchArgs(u string, rest ...string) string {
	extra := ""
	for _, r := range rest {
		extra += "," + r
	}
	return fmt.Sprintf(`{"url":%q%s}`, u, extra)
}

func serve(t *testing.T, ct, body string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestWebFetchArgs(t *testing.T) {
	s, _ := loopbackFetch(t)
	srv := fetchServer(t, nil)
	ts := serve(t, "text/plain", "hello")
	long := "http://example.com/" + strings.Repeat("a", 2049-len("http://example.com/"))
	if len(long) != 2049 {
		t.Fatalf("test url is %d long", len(long))
	}
	for name, c := range map[string]struct{ args, code string }{
		"file":       {fetchArgs("file:///x"), "invalid_url"},
		"ftp":        {fetchArgs("ftp://x"), "invalid_url"},
		"too long":   {fetchArgs(long), "invalid_url"},
		"missing":    {`{}`, "invalid_url"},
		"userinfo":   {fetchArgs("http://u:p@example.com/"), "invalid_url"},
		"len 499":    {fetchArgs(ts.URL, `"max_length":499`), "invalid_arguments"},
		"len 50001":  {fetchArgs(ts.URL, `"max_length":50001`), "invalid_arguments"},
		"neg start":  {fetchArgs(ts.URL, `"start_index":-1`), "invalid_arguments"},
		"bad json":   {`{"url":`, "invalid_arguments"},
		"wrong type": {`{"url":5}`, "invalid_arguments"},
	} {
		t.Run(name, func(t *testing.T) {
			res := callFetch(t, s, srv, c.args)
			if !res.IsError || res.ErrorCode != c.code {
				t.Errorf("result = %+v, want error %s", res, c.code)
			}
		})
	}
	// defaults: a 12000-character document comes back as 10000 from index 0
	doc := serve(t, "text/plain", strings.Repeat("x", 12000))
	res := callFetch(t, s, srv, fetchArgs(doc.URL))
	if res.IsError || !strings.Contains(resText(res), "start_index=10000") {
		t.Errorf("default paging = %v", resText(res))
	}
	for _, c := range []string{`"max_length":500`, `"max_length":50000`, `"start_index":0`} {
		if res := callFetch(t, s, srv, fetchArgs(ts.URL, c)); res.IsError {
			t.Errorf("%s refused: %s", c, resText(res))
		}
	}
}

func TestWebFetchRefusals(t *testing.T) {
	s, _ := loopbackFetch(t)
	ok := serve(t, "text/plain", "hello")

	t.Run("filter on the first hop", func(t *testing.T) {
		srv := fetchServer(t, map[string]any{"filter_mode": "blocklist", "domains": []string{"blocked.example"}})
		res := callFetch(t, s, srv, fetchArgs("http://blocked.example/x"))
		if res.ErrorCode != "blocked_by_filter" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("an empty allowlist reaches nothing", func(t *testing.T) {
		srv := fetchServer(t, map[string]any{"filter_mode": "allowlist"})
		if res := callFetch(t, s, srv, fetchArgs(ok.URL)); res.ErrorCode != "blocked_by_filter" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("extra filter from the context", func(t *testing.T) {
		d, err := mcpconf.NormalizeDomain("blocked.example")
		if err != nil {
			t.Fatal(err)
		}
		ctx := mcpconf.WithExtraFilters(context.Background(), mcpconf.Filter{Mode: mcpconf.FilterBlocklist, Domains: []mcpconf.Domain{d}})
		res := callFetchCtx(t, ctx, s, fetchServer(t, nil), fetchArgs("http://blocked.example/x"))
		if res.ErrorCode != "blocked_by_filter" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("redirect to a blocklisted host", func(t *testing.T) {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://blocked.example/inner", http.StatusFound)
		}))
		defer redir.Close()
		srv := fetchServer(t, map[string]any{"filter_mode": "blocklist", "domains": []string{"blocked.example"}})
		if res := callFetch(t, s, srv, fetchArgs(redir.URL)); res.ErrorCode != "blocked_by_filter" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("six redirects", func(t *testing.T) {
		var ts *httptest.Server
		ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, ts.URL+"/next", http.StatusFound)
		}))
		defer ts.Close()
		if res := callFetch(t, s, fetchServer(t, nil), fetchArgs(ts.URL)); res.ErrorCode != "too_many_redirects" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("five redirects are followed", func(t *testing.T) {
		var ts *httptest.Server
		ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var n int
			_, _ = fmt.Sscanf(r.URL.Path, "/%d", &n)
			if n < 5 {
				http.Redirect(w, r, fmt.Sprintf("%s/%d", ts.URL, n+1), http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("done"))
		}))
		defer ts.Close()
		res := callFetch(t, s, fetchServer(t, nil), fetchArgs(ts.URL+"/0"))
		if res.IsError || !strings.Contains(resText(res), "done") || !strings.Contains(resText(res), "URL: "+ts.URL+"/5\n") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("a host that resolves to a private address", func(t *testing.T) {
		priv := New(Options{Fetch: FetchOptions{Resolver: fakeResolver{"public.example": netip.MustParseAddr("10.0.0.1")}}})
		res := callFetch(t, priv, fetchServer(t, nil), fetchArgs("http://public.example/x"))
		if res.ErrorCode != "address_not_public" {
			t.Fatalf("result = %+v", res)
		}
		if strings.Contains(resText(res), "10.0.0.1") {
			t.Errorf("the refusal names the resolved address: %q", resText(res))
		}
	})
	t.Run("loopback is refused without the test seam", func(t *testing.T) {
		prod := New(Options{})
		if res := callFetch(t, prod, fetchServer(t, nil), fetchArgs(ok.URL)); res.ErrorCode != "address_not_public" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("a redirect to a private address", func(t *testing.T) {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://10.0.0.1:81/secret", http.StatusFound)
		}))
		defer redir.Close()
		res := callFetch(t, s, fetchServer(t, nil), fetchArgs(redir.URL))
		if res.ErrorCode != "address_not_public" || strings.Contains(resText(res), "10.0.0.1") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("a redirect to another scheme", func(t *testing.T) {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "ftp://example.com/x", http.StatusFound)
		}))
		defer redir.Close()
		res := callFetch(t, s, fetchServer(t, nil), fetchArgs(redir.URL))
		if res.ErrorCode != "invalid_url" || !strings.Contains(resText(res), "redirect") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("an own listener address is refused", func(t *testing.T) {
		own := New(Options{Fetch: FetchOptions{
			Resolver:  fakeResolver{"own.example": netip.MustParseAddr("8.8.8.8")},
			DenyAddrs: []netip.Addr{netip.MustParseAddr("8.8.8.8")},
		}})
		if res := callFetch(t, own, fetchServer(t, nil), fetchArgs("http://own.example/")); res.ErrorCode != "address_not_public" {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("an http error status", func(t *testing.T) {
		ts := httptest.NewServer(http.NotFoundHandler())
		defer ts.Close()
		res := callFetch(t, s, fetchServer(t, nil), fetchArgs(ts.URL))
		if res.ErrorCode != "fetch_failed" || !strings.Contains(resText(res), "HTTP 404") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("a timeout", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer slow.Close()
		quick := New(Options{Fetch: FetchOptions{Transform: func(o safefetch.Options) safefetch.Options {
			o.Timeout = 100 * time.Millisecond
			return safefetchtest.LoopbackOptions(o, nil)
		}}})
		res := callFetch(t, quick, fetchServer(t, nil), fetchArgs(slow.URL))
		if res.ErrorCode != "fetch_failed" || !strings.Contains(resText(res), "timeout") || strings.Contains(resText(res), "127.0.0.1") {
			t.Errorf("result = %q", resText(res))
		}
	})
	t.Run("a refused connection names no address", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		u := dead.URL
		dead.Close()
		res := callFetch(t, s, fetchServer(t, nil), fetchArgs(u))
		if res.ErrorCode != "fetch_failed" || strings.Contains(resText(res), "127.0.0.1") {
			t.Errorf("result = %q", resText(res))
		}
	})
}

type fakeResolver map[string]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, fmt.Errorf("no such host %q", host)
}

func TestWebFetchContentTypes(t *testing.T) {
	s, _ := loopbackFetch(t)
	srv := fetchServer(t, nil)
	for _, c := range []struct{ ct, body, want string }{
		{"text/plain; charset=utf-8", "plain *body*", "plain *body*"},
		{"text/markdown", "# Title\n\ntext", "# Title\n\ntext"},
		{"application/json", `{"a":1}`, `{"a":1}`},
		{"application/ld+json", `{"b":2}`, `{"b":2}`},
		{"text/html", "<html><title>T</title><body><h1>H</h1></body></html>", "# H"},
	} {
		t.Run(c.ct, func(t *testing.T) {
			ts := serve(t, c.ct, c.body)
			res := callFetch(t, s, srv, fetchArgs(ts.URL))
			if res.IsError || !strings.Contains(resText(res), c.want) {
				t.Errorf("result = %+v", res)
			}
		})
	}
	for _, ct := range []string{"application/pdf", "image/png", "application/octet-stream"} {
		t.Run(ct, func(t *testing.T) {
			ts := serve(t, ct, "%PDF-1.7 binary")
			res := callFetch(t, s, srv, fetchArgs(ts.URL))
			if res.ErrorCode != "unsupported_content_type" {
				t.Errorf("result = %+v", res)
			}
		})
	}
	t.Run("latin1 plain text", func(t *testing.T) {
		ts := serve(t, "text/plain; charset=iso-8859-1", "Gr\xf6\xdfe")
		if res := callFetch(t, s, srv, fetchArgs(ts.URL)); !strings.Contains(resText(res), "Größe") {
			t.Errorf("result = %q", resText(res))
		}
	})
	t.Run("no content type is sniffed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("just words"))
		}))
		defer ts.Close()
		if res := callFetch(t, s, srv, fetchArgs(ts.URL)); res.IsError || !strings.Contains(resText(res), "just words") {
			t.Errorf("result = %+v", res)
		}
	})
}

func TestWebFetchPaging(t *testing.T) {
	s, _ := loopbackFetch(t)
	srv := fetchServer(t, nil)
	body := strings.Repeat("a", 10000) + strings.Repeat("b", 10000) + strings.Repeat("ö", 5000)
	ts := serve(t, "text/plain; charset=utf-8", body)

	res := callFetch(t, s, srv, fetchArgs(ts.URL, `"max_length":10000`))
	text := resText(res)
	trailer := "\n\n[content truncated: call web_fetch again with start_index=10000 to continue]"
	if !strings.HasSuffix(text, trailer) {
		t.Fatalf("first page does not end with the trailer: ...%q", text[len(text)-120:])
	}
	if got := strings.Count(strings.TrimSuffix(text, trailer), "a"); got != 10000 {
		t.Errorf("first page has %d characters of content, want 10000", got)
	}

	res = callFetch(t, s, srv, fetchArgs(ts.URL, `"start_index":30000`))
	if text = resText(res); res.IsError || strings.Contains(text, "continue") ||
		!strings.HasSuffix(text, "[no content at start_index=30000; the text has 25000 characters]") {
		t.Errorf("past the end = %q", text)
	}

	res = callFetch(t, s, srv, fetchArgs(ts.URL, `"max_length":10000`, `"start_index":20000`))
	text = resText(res)
	if strings.Contains(text, "truncated") || strings.Count(text, "ö") != 5000 || strings.Contains(text, "b") {
		t.Errorf("last page = %.80q (len %d)", text, len(text))
	}
}

func TestWebFetchCapAndHeaders(t *testing.T) {
	s, opts := loopbackFetch(t)
	var mu sync.Mutex
	var hdr http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hdr = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("z", 70000)))
	}))
	defer ts.Close()
	srv := fetchServer(t, map[string]any{"fetch_max_bytes": 65536})
	res := callFetch(t, s, srv, fetchArgs(ts.URL, `"max_length":50000`, `"start_index":50000`))
	if res.IsError {
		t.Fatalf("an oversized body is truncated, not refused: %+v", res)
	}
	text := resText(res)
	if got := strings.Count(strings.Split(text, "\n\n[download")[0], "z"); got != 65536-50000 {
		t.Errorf("z count = %d, want %d (cut at the cap)", got, 65536-50000)
	}
	if !strings.Contains(text, truncatedDownloadMsg) {
		t.Errorf("the download cut is not marked: %.200q", text)
	}
	o := opts()
	if o.MaxBytes != 0 {
		t.Errorf("safefetch MaxBytes = %d, want 0 (web_fetch caps the read itself)", o.MaxBytes)
	}
	if o.Timeout != FetchTimeout || FetchTimeout.Seconds() != 20 || o.MaxRedirects != 5 {
		t.Errorf("timeout %v redirects %d", o.Timeout, o.MaxRedirects)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "op-ai-gateway-web-fetch/" + DefaultVersion; hdr.Get("User-Agent") != want {
		t.Errorf("User-Agent = %q, want %q", hdr.Get("User-Agent"), want)
	}
	for _, h := range []string{"Cookie", "Authorization", "Proxy-Authorization", "X-Forwarded-For"} {
		if hdr.Get(h) != "" {
			t.Errorf("request carries %s: %q", h, hdr.Get(h))
		}
	}
}

func TestWebFetchStripsControlCharacters(t *testing.T) {
	s, _ := loopbackFetch(t)
	ts := serve(t, "text/plain", "red\x1b[31m text\x01\r\nnext\tline")
	got := resText(callFetch(t, s, fetchServer(t, nil), fetchArgs(ts.URL)))
	if !strings.HasSuffix(got, "red[31m text\nnext\tline") {
		t.Errorf("text = %q", got)
	}
}

func TestWebFetchResultHead(t *testing.T) {
	s, _ := loopbackFetch(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final?q=1", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><head><title> My  Page </title></head><body><p>Body</p></body></html>"))
	}))
	defer ts.Close()
	res := callFetch(t, s, fetchServer(t, nil), fetchArgs(ts.URL+"/start"))
	want := "URL: " + ts.URL + "/final?q=1\nTitle: My Page\n\nBody"
	if resText(res) != want {
		t.Errorf("text = %q, want %q", resText(res), want)
	}
}

func TestWebFetchListedAndDescribed(t *testing.T) {
	tools, err := New(Options{}).Tools(context.Background(), mcpgw.Principal{}, routing.McpServer{})
	if err != nil || len(tools) != 2 || tools[1].Name != "web_fetch" || !tools[1].ReadOnly {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
	if !strings.Contains(tools[1].Description, "untrusted") {
		t.Errorf("the description does not call the content untrusted: %q", tools[1].Description)
	}
	if !json.Valid(tools[1].InputSchema) {
		t.Errorf("schema is not valid JSON")
	}
}

// HTML conversions are bounded process-wide: a call waits for a free slot and
// gives up with its context, plain text needs no slot.
func TestWebFetchConversionSlots(t *testing.T) {
	s, _ := loopbackFetch(t)
	srv := fetchServer(t, nil)
	page := serve(t, "text/html", "<p>converted</p>")
	plain := serve(t, "text/plain", "plain words")
	for range cap(convertSlots) {
		convertSlots <- struct{}{}
	}
	release := func() {
		for len(convertSlots) > 0 {
			<-convertSlots
		}
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	res := callFetchCtx(t, ctx, s, srv, fetchArgs(page.URL))
	if res.ErrorCode != "fetch_failed" || !strings.Contains(resText(res), "timeout") {
		t.Fatalf("a conversion with every slot taken = %q (%s), want a timeout", resText(res), res.ErrorCode)
	}
	if res := callFetch(t, s, srv, fetchArgs(plain.URL)); res.IsError || !strings.Contains(resText(res), "plain words") {
		t.Errorf("plain text waited for a conversion slot: %q", resText(res))
	}
	release()
	if res := callFetch(t, s, srv, fetchArgs(page.URL)); res.IsError || !strings.Contains(resText(res), "converted") {
		t.Errorf("a conversion after the slots were freed = %q", resText(res))
	}
	if len(convertSlots) != 0 {
		t.Errorf("a finished conversion kept its slot")
	}
}

// A conversion that panics still gives its slot back, so panics cannot wedge
// every later HTML fetch.
func TestConvertHTMLReleasesSlotOnPanic(t *testing.T) {
	prev := htmlToMarkdown
	htmlToMarkdown = func(io.Reader, string, *url.URL) (string, string, error) { panic("boom") }
	defer func() { htmlToMarkdown = prev }()
	for i := range cap(convertSlots) + 1 {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			defer func() {
				if recover() == nil {
					t.Errorf("conversion %d did not panic (it waited for a slot)", i)
				}
			}()
			_, _, _ = convertHTML(ctx, []byte("<p>x</p>"), "text/html", &url.URL{Scheme: "https", Host: "example.test"})
		}()
	}
	if n := len(convertSlots); n != 0 {
		for len(convertSlots) > 0 {
			<-convertSlots
		}
		t.Fatalf("%d conversion slots leaked after panics", n)
	}
}
