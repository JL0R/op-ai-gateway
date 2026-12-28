// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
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
	for _, c := range []struct{ ct, want string }{
		{"application/pdf", "application/pdf"},
		{"image/PNG; name=x", "image/png"},
		{"application/octet-stream", "application/octet-stream"},
	} {
		t.Run(c.ct, func(t *testing.T) {
			body := "%PDF-1.7 binary\x00\x01"
			ts := serve(t, c.ct, body)
			res := callFetch(t, s, srv, fetchArgs(ts.URL+"/doc.bin?x=1"))
			if res.IsError || len(res.Content) != 2 {
				t.Fatalf("result = %+v", res)
			}
			wantText := fmt.Sprintf("url: %s/doc.bin?x=1\ncontent_type: %s\nbytes: %d", ts.URL, c.want, len(body))
			if got := resText(res); got != wantText {
				t.Errorf("text = %q, want %q", got, wantText)
			}
			r := res.Content[1]
			if r.Type != "resource" || string(r.Data) != body || r.MimeType != c.want || r.URI != ts.URL+"/doc.bin?x=1" {
				t.Errorf("resource = %+v", r)
			}
		})
	}
	t.Run("a binary body without a content type is sniffed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3"))
		}))
		defer ts.Close()
		res := callFetch(t, s, srv, fetchArgs(ts.URL))
		if res.IsError || len(res.Content) != 2 || res.Content[1].MimeType != "application/pdf" ||
			!strings.Contains(resText(res), "content_type: application/pdf\n") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("an empty binary body has no resource", func(t *testing.T) {
		ts := serve(t, "application/pdf", "")
		res := callFetch(t, s, srv, fetchArgs(ts.URL))
		if res.IsError || len(res.Content) != 1 || !strings.HasSuffix(resText(res), "\nbytes: 0") {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("the content-disposition name is named", func(t *testing.T) {
		for disp, want := range map[string]string{
			`attachment; filename="report.pdf"`:                "\nname: report.pdf",
			`attachment; filename*=UTF-8''Gr%C3%B6%C3%9Fe.pdf`: "\nname: Größe.pdf",
			`attachment; filename="..\\..\\etc\\x.pdf"`:        "\nname: x.pdf",
			`attachment; filename="a/b/c.pdf"`:                 "\nname: c.pdf",
			"attachment; filename=\"bad\tname.pdf\"":           "",
			`attachment; filename=".."`:                        "",
			`attachment`:                                       "",
			`garbage;;`:                                        "",
		} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/pdf")
				w.Header().Set("Content-Disposition", disp)
				_, _ = w.Write([]byte("%PDF"))
			}))
			res := callFetch(t, s, srv, fetchArgs(ts.URL+"/download"))
			ts.Close()
			text := resText(res)
			if want == "" && strings.Contains(text, "name:") || want != "" && !strings.HasSuffix(text, want) {
				t.Errorf("%s: text = %q, want suffix %q", disp, text, want)
			}
			if len(res.Content) != 2 || res.Content[1].URI != ts.URL+"/download" {
				t.Fatalf("%s: the resource URI is not the final URL: %+v", disp, res.Content)
			}
			if wantName := strings.TrimPrefix(want, "\nname: "); res.Content[1].Name != wantName {
				t.Errorf("%s: resource name = %q, want %q", disp, res.Content[1].Name, wantName)
			}
			if wantFile := strings.TrimPrefix(want, "\nname: "); want != "" && mcpgw.FileName(res.Content[1]) != wantFile {
				t.Errorf("%s: chat file name = %q, want %q", disp, mcpgw.FileName(res.Content[1]), wantFile)
			}
		}
	})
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
	if err != nil || len(tools) != 2 || tools[1].Name != "web_fetch" {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
	// save_to writes, so web_fetch is not read-only; a save never overwrites
	// (not destructive) and a repeated one writes again (not idempotent).
	if h := tools[1].Hints; tools[1].ReadOnly || h == nil || h.Destructive || h.Idempotent {
		t.Errorf("web_fetch hints = read-only %v, %+v; want not read-only, not destructive, not idempotent", tools[1].ReadOnly, h)
	}
	if !tools[0].ReadOnly || tools[0].Hints != nil {
		t.Errorf("web_search = read-only %v, hints %+v; want read-only, no hints", tools[0].ReadOnly, tools[0].Hints)
	}
	if !strings.Contains(tools[1].Description, "untrusted") {
		t.Errorf("the description does not call the content untrusted: %q", tools[1].Description)
	}
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tools[1].InputSchema, &schema); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	if schema.Properties["save_to"].Type != "string" {
		t.Errorf("the schema offers no save_to string: %s", tools[1].InputSchema)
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

// fakeSaver records the saves web_fetch asks for and answers with saved or err.
type fakeSaver struct {
	mu    sync.Mutex
	calls []savedCall
	saved string // "" answers the requested path
	err   error
}

type savedCall struct {
	p      mcpgw.Principal
	policy string
	path   string
	file   filesrc.File
}

func (f *fakeSaver) Save(_ context.Context, p mcpgw.Principal, policy, path string, file filesrc.File) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, savedCall{p, policy, path, file})
	if f.err != nil {
		return "", f.err
	}
	if f.saved != "" {
		return f.saved, nil
	}
	return path, nil
}

func (*fakeSaver) AreaAccess(context.Context, mcpgw.Principal, string) error { return nil }

func (f *fakeSaver) last(t *testing.T) savedCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 {
		t.Fatalf("saver called %d times, want once", len(f.calls))
	}
	return f.calls[0]
}

func savingFetch(t *testing.T, saver filesrc.Saver) *Server {
	t.Helper()
	s, _ := loopbackFetch(t)
	s.opts.Saver = saver
	return s
}

func callFetchAs(t *testing.T, s *Server, p mcpgw.Principal, srv routing.McpServer, args string) mcpgw.Result {
	t.Helper()
	res, err := s.Call(context.Background(), p, srv, "web_fetch", json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestWebFetchSaveTo(t *testing.T) {
	body := "%PDF-1.7 raw\x00bytes"
	pdf := serve(t, "application/pdf; qs=1", body)
	who := mcpgw.Principal{Token: auth.Token{ID: "tok_1", UserID: "usr_1"}}

	t.Run("a binary file is saved and the path named", func(t *testing.T) {
		saver := &fakeSaver{}
		s := savingFetch(t, saver)
		res := callFetchAs(t, s, who, fetchServer(t, nil), fetchArgs(pdf.URL+"/a.pdf", `"save_to":"/me/x.pdf"`))
		if res.IsError || len(res.Content) != 2 || string(res.Content[1].Data) != body {
			t.Fatalf("result = %+v", res)
		}
		if !strings.HasSuffix(resText(res), fmt.Sprintf("\nbytes: %d\nsaved: /me/x.pdf", len(body))) {
			t.Errorf("text = %q", resText(res))
		}
		c := saver.last(t)
		if c.p.Token.UserID != "usr_1" || c.policy != mcpconf.SaveToFilesRules || c.path != "/me/x.pdf" {
			t.Errorf("save = %+v", c)
		}
		if string(c.file.Data) != body || c.file.MimeType != "application/pdf" || c.file.Name != "x.pdf" {
			t.Errorf("saved file = %q %q %q", c.file.Data, c.file.MimeType, c.file.Name)
		}
	})
	t.Run("the server's save_to policy goes to the saver", func(t *testing.T) {
		saver := &fakeSaver{}
		s := savingFetch(t, saver)
		srv := fetchServer(t, map[string]any{"save_to": "area_rights"})
		callFetchAs(t, s, who, srv, fetchArgs(pdf.URL, `"save_to":"/me/x.pdf"`))
		if c := saver.last(t); c.policy != mcpconf.SaveToAreaRights {
			t.Errorf("policy = %q", c.policy)
		}
	})
	t.Run("a conflict copy is the path named", func(t *testing.T) {
		saver := &fakeSaver{saved: "/me/x (conflict).pdf"}
		res := callFetchAs(t, savingFetch(t, saver), who, fetchServer(t, nil), fetchArgs(pdf.URL, `"save_to":"/me/x.pdf"`))
		if !strings.HasSuffix(resText(res), "\nsaved: /me/x (conflict).pdf") {
			t.Errorf("text = %q", resText(res))
		}
	})
	t.Run("a refused save keeps the content and names the refusal", func(t *testing.T) {
		saver := &fakeSaver{err: files.Refuse("files.exists", "/me/x.pdf already exists; a save never overwrites, choose a new path")}
		res := callFetchAs(t, savingFetch(t, saver), who, fetchServer(t, nil), fetchArgs(pdf.URL, `"save_to":"/me/x.pdf"`))
		if res.IsError || len(res.Content) != 2 || string(res.Content[1].Data) != body {
			t.Fatalf("result = %+v", res)
		}
		want := "\nsave_error: files.exists: /me/x.pdf already exists; a save never overwrites, choose a new path"
		if !strings.HasSuffix(resText(res), want) || strings.Contains(resText(res), "saved:") {
			t.Errorf("text = %q", resText(res))
		}
	})
	t.Run("a failing save keeps the content and names no cause", func(t *testing.T) {
		saver := &fakeSaver{err: errors.New("dial tcp 10.0.0.9:443: connection refused")}
		res := callFetchAs(t, savingFetch(t, saver), who, fetchServer(t, nil), fetchArgs(pdf.URL, `"save_to":"/me/x.pdf"`))
		if res.IsError || len(res.Content) != 2 {
			t.Fatalf("result = %+v", res)
		}
		if !strings.HasSuffix(resText(res), "\nsave_error: save_failed: the file could not be saved") || strings.Contains(resText(res), "10.0.0.9") {
			t.Errorf("text = %q", resText(res))
		}
	})
	t.Run("a text page saves its raw body and keeps its text", func(t *testing.T) {
		saver := &fakeSaver{}
		page := serve(t, "text/html; charset=utf-8", "<html><title>T</title><body><h1>H</h1></body></html>")
		res := callFetchAs(t, savingFetch(t, saver), who, fetchServer(t, nil), fetchArgs(page.URL, `"save_to":"/me/p.html"`))
		want := "URL: " + page.URL + "\nTitle: T\n\n# H\n\nsaved: /me/p.html"
		if res.IsError || len(res.Content) != 1 || resText(res) != want {
			t.Errorf("text = %q, want %q", resText(res), want)
		}
		c := saver.last(t)
		if string(c.file.Data) != "<html><title>T</title><body><h1>H</h1></body></html>" || c.file.MimeType != "text/html" || c.file.Name != "p.html" {
			t.Errorf("saved file = %q %q %q", c.file.Data, c.file.MimeType, c.file.Name)
		}
	})
	t.Run("a cut text download is not saved", func(t *testing.T) {
		saver := &fakeSaver{}
		big := serve(t, "text/plain", strings.Repeat("z", 70000))
		srv := fetchServer(t, map[string]any{"fetch_max_bytes": 65536})
		res := callFetchAs(t, savingFetch(t, saver), who, srv, fetchArgs(big.URL, `"save_to":"/me/z.txt"`, `"start_index":60000`))
		want := truncatedDownloadMsg + "\n\nsave_error: files.too_large: the download was cut at fetch_max_bytes (65536 bytes); a cut file is not saved"
		if res.IsError || !strings.HasSuffix(resText(res), want) {
			t.Errorf("text ends %q, want %q", resText(res)[max(0, len(resText(res))-200):], want)
		}
		if len(saver.calls) != 0 {
			t.Errorf("a cut download was saved")
		}
	})
	t.Run("an empty save_to saves nothing", func(t *testing.T) {
		saver := &fakeSaver{}
		res := callFetchAs(t, savingFetch(t, saver), who, fetchServer(t, nil), fetchArgs(pdf.URL, `"save_to":""`))
		if res.IsError || strings.Contains(resText(res), "save") || len(saver.calls) != 0 {
			t.Errorf("result = %+v, %d saves", res, len(saver.calls))
		}
	})
	t.Run("refusals before the fetch", func(t *testing.T) {
		var hits int
		var mu sync.Mutex
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF"))
		}))
		defer ts.Close()
		for name, c := range map[string]struct {
			saver      filesrc.Saver
			args, code string
		}{
			"no saver":         {nil, fetchArgs(ts.URL, `"save_to":"/me/x.pdf"`), "files.module_disabled"},
			"not an area path": {&fakeSaver{}, fetchArgs(ts.URL, `"save_to":"x.pdf"`), "invalid_arguments"},
			"not a string":     {&fakeSaver{}, fetchArgs(ts.URL, `"save_to":5`), "invalid_arguments"},
		} {
			res := callFetchAs(t, savingFetch(t, c.saver), who, fetchServer(t, nil), c.args)
			if !res.IsError || res.ErrorCode != c.code {
				t.Errorf("%s: result = %+v, want error %s", name, res, c.code)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if hits != 0 {
			t.Errorf("a refused save_to still fetched %d times", hits)
		}
	})
}

// A binary download over fetch_max_bytes is refused: a cut file is no file.
func TestWebFetchBinaryStaysWithinFetchMaxBytes(t *testing.T) {
	saver := &fakeSaver{}
	s := savingFetch(t, saver)
	srv := fetchServer(t, map[string]any{"fetch_max_bytes": 65536})
	at := serve(t, "application/pdf", strings.Repeat("p", 65536))
	if res := callFetch(t, s, srv, fetchArgs(at.URL)); res.IsError || len(res.Content) != 2 || len(res.Content[1].Data) != 65536 {
		t.Fatalf("a file at the cap = %+v", res.IsError)
	}
	over := serve(t, "application/pdf", strings.Repeat("p", 65537))
	res := callFetch(t, s, srv, fetchArgs(over.URL, `"save_to":"/me/big.pdf"`))
	if !res.IsError || res.ErrorCode != "fetch_failed" || resText(res) != "fetch_failed: the file is larger than fetch_max_bytes (65536 bytes)" {
		t.Errorf("result = %+v", res)
	}
	if len(saver.calls) != 0 {
		t.Errorf("an oversized file was saved")
	}
}

func TestDispositionName(t *testing.T) {
	long := strings.Repeat("a", 252) + ".pdf"
	for header, want := range map[string]string{
		`attachment; filename="report.pdf"`:                                       "report.pdf",
		`attachment; filename="` + long + `"`:                                     "",
		`attachment; filename="` + long[4:] + `"`:                                 long[4:],
		"attachment; filename=\"\xff\xfe.pdf\"":                                   "",
		`attachment; filename="plain.pdf"; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf`: "résumé.pdf",
		`attachment; filename*=UTF-8''r%C3%A9sum%C3%A9.pdf; filename="plain.pdf"`: "résumé.pdf",
		`attachment; filename="plain.pdf"; filename*=UTF-8''%FF.pdf`:              "",
		`attachment; filename*=UTF-8''invoice%E2%80%AEfdp.exe`:                    "",
		`attachment; filename*=UTF-8''a%E2%80%8Bb.pdf`:                            "",
		`attachment; filename*=UTF-8''a%E2%80%A8b.pdf`:                            "",
		`attachment; filename*=UTF-8''a%C2%85b.pdf`:                               "",
		`attachment; filename="dir\\sub\\x.pdf"`:                                  "x.pdf",
	} {
		if got := dispositionName(header); got != want {
			t.Errorf("dispositionName(%q) = %q, want %q", header, got, want)
		}
	}
}
