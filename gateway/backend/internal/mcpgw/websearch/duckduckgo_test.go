// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package websearch

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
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

func TestDuckDuckGoRequestAndBlockHandling(t *testing.T) {
	var calls atomic.Int32
	var ua, cookie string
	page := fixture(t, "ddg_challenge.html")
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ua = r.UserAgent()
		if c := r.Header.Get("Cookie"); c != "" {
			cookie = c
		}
		http.SetCookie(w, &http.Cookie{Name: "kl", Value: "x"})
		w.WriteHeader(status)
		_, _ = w.Write(page)
	}))
	defer ts.Close()
	jar, _ := cookiejar.New(nil) // the provider client must not use it
	g, _ := testGate()
	s := New(Options{Version: "1.2.3", ProviderClient: &http.Client{Jar: jar}})
	s.ep.ddg, s.gate = ts.URL, g
	srv := serverFor(t, map[string]any{"provider": "duckduckgo", "filter_mode": "blocklist"})

	page = fixture(t, "ddg_results.html")
	for i := 0; i < 2; i++ {
		if _, err := s.Search(context.Background(), srv, "go", 3, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ua != "op-ai-gateway-web-fetch/1.2.3" || cookie != "" {
		t.Errorf("ua %q cookie %q", ua, cookie)
	}

	page = fixture(t, "ddg_challenge.html")
	if _, err := s.Search(context.Background(), srv, "go", 3, ""); !errors.Is(err, ErrProviderBlocked) {
		t.Fatalf("challenge: %v", err)
	}
	n := calls.Load()
	if _, err := s.Search(context.Background(), srv, "go", 3, ""); !errors.Is(err, ErrProviderBlocked) || calls.Load() != n {
		t.Errorf("a blocked provider must fail fast without a request: %v", err)
	}
	if g.lastBlocked().IsZero() {
		t.Error("block time not recorded")
	}

	g2, _ := testGate()
	s.gate = g2
	status = http.StatusAccepted
	if _, err := s.Search(context.Background(), srv, "go", 3, ""); !errors.Is(err, ErrProviderBlocked) {
		t.Errorf("202: %v", err)
	}
}
