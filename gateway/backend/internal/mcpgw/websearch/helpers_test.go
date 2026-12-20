// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/routing"
	"os"
	"sync"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// searx is a SearXNG stand-in that answers with hits and records the queries.
type searx struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
	// status, when not 0, is the answer instead of the hits.
	status int
}

func newSearx(t *testing.T, hits ...Hit) *searx {
	t.Helper()
	s := &searx{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		status := s.status
		s.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("secret provider body"))
			return
		}
		type row struct {
			URL     string `json:"url"`
			Title   string `json:"title"`
			Content string `json:"content"`
		}
		rows := []row{}
		for _, h := range hits {
			rows = append(rows, row{h.URL, h.Title, h.Snippet})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": rows})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *searx) lastQuery() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs[len(s.reqs)-1].URL.Query().Get("q")
}

func hit(u string) Hit { return Hit{Title: "T " + u, URL: u, Snippet: "S"} }

func serverFor(t *testing.T, set map[string]any) routing.McpServer {
	t.Helper()
	b, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	return routing.McpServer{ID: "mcp_1", Slug: "web", Kind: mcpconf.KindWebSearch, Enabled: true, Settings: b}
}

func searxSettings(url string, extra map[string]any) map[string]any {
	m := map[string]any{"provider": "searxng", "searxng_url": url, "filter_mode": "blocklist"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func call(t *testing.T, s *Server, srv routing.McpServer, args string) mcpgw.Result {
	t.Helper()
	res, err := s.Call(context.Background(), mcpgw.Principal{}, srv, "web_search", json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func urls(hits []Hit) []string {
	out := []string{}
	for _, h := range hits {
		out = append(out, h.URL)
	}
	return out
}

func fakeClock() (func() time.Time, func(time.Duration)) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	return func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
		func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = now.Add(d) }
}

func mcpgwPrincipal() mcpgw.Principal { return mcpgw.Principal{} }

func mcpconfSearx(url string) mcpconf.WebSearchSettings {
	return mcpconf.WebSearchSettings{Provider: mcpconf.ProviderSearxng, SearxngURL: url}
}

// testGate is a DuckDuckGo gate on a fake clock whose sleep advances it.
func testGate() (*ddgGate, func() time.Time) {
	now, advance := fakeClock()
	return newGate(now, func(_ context.Context, d time.Duration) error { advance(d); return nil }), now
}
