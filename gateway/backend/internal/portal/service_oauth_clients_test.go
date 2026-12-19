// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newOAuthService(t *testing.T) *Service {
	t.Helper()
	s := NewService(ServiceDeps{Routes: routing.NewMemoryStore()})
	s.SetMcpPublicURL("https://gw.example")
	return s
}

func TestRedirectURIMatching(t *testing.T) {
	cases := []struct {
		registered []string
		presented  string
		want       bool
	}{
		{[]string{"http://127.0.0.1:1234/cb"}, "http://127.0.0.1:5555/cb", true},
		{[]string{"http://127.0.0.1:1234/cb"}, "http://localhost:5555/cb", false},
		{[]string{"http://127.0.0.1:1234/cb"}, "http://127.0.0.1:5555/other", false},
		{[]string{"http://[::1]:1/cb"}, "http://[::1]:9/cb", true},
		{[]string{"http://localhost:1/cb"}, "http://localhost:2/cb", true},
		{[]string{"http://127.0.0.1/cb"}, "http://127.0.0.1:7/cb", true},
		{[]string{"https://app.example/cb"}, "https://app.example/cb", true},
		{[]string{"https://app.example/cb"}, "https://app.example:8443/cb", false},
		{[]string{"https://app.example/cb"}, "https://app.example/cb2", false},
		{[]string{"vscode://x/cb"}, "vscode://x/cb", true},
		{[]string{"vscode://x/cb"}, "vscode://y/cb", false},
		{[]string{"http://127.0.0.1:1/cb"}, "https://127.0.0.1:1/cb", false},
		{[]string{"http://127.0.0.1:1/cb?a=1"}, "http://127.0.0.1:2/cb?a=2", false},
		{nil, "http://127.0.0.1:2/cb", false},
	}
	for _, c := range cases {
		if got := RedirectURIAllowed(c.registered, c.presented); got != c.want {
			t.Errorf("RedirectURIAllowed(%v, %q) = %v, want %v", c.registered, c.presented, got, c.want)
		}
	}
	valid := map[string]bool{
		"https://app.example/cb":                    true,
		"http://127.0.0.1:1234/cb":                  true,
		"http://[::1]:1/cb":                         true,
		"http://localhost:3000/callback":            true,
		"vscode://x/cb":                             true,
		"cursor://anysphere.cursor-retrieval/oauth": true,
		"com.example.app:/oauth2redirect":           true,
		"http://example.com/cb":                     false,
		"http://127.0.0.1.evil.example/cb":          false,
		"myapp://cb":                                false,
		"javascript:alert(1)":                       false,
		"https://app.example/cb#frag":               false,
		"https://user:pw@app.example/cb":            false,
		"/relative":                                 false,
		"":                                          false,
	}
	for u, want := range valid {
		if got := ValidRedirectURI(u); got != want {
			t.Errorf("ValidRedirectURI(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestDCR(t *testing.T) {
	s := newOAuthService(t)
	ctx := context.Background()
	dto, err := s.RegisterOAuthClient(ctx, OAuthRegisterRequest{
		ClientName: "  My\tClient\x00 ", RedirectURIs: []string{"http://127.0.0.1:8080/cb"}, TokenEndpointAuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}, Scope: "mcp",
	}, "203.0.113.1")
	if err != nil {
		t.Fatal(err)
	}
	if dto.TokenEndpointAuthMethod != "none" || dto.ClientName != "My Client" || dto.ClientID == "" || dto.ClientIDIssuedAt == 0 {
		t.Fatalf("dto = %+v", dto)
	}
	got, err := s.ResolveOAuthClient(ctx, dto.ClientID)
	if err != nil || got.Kind != routing.OAuthClientDCR || got.RedirectURIs[0] != "http://127.0.0.1:8080/cb" {
		t.Fatalf("resolve = %+v, %v", got, err)
	}
	if _, err := s.ResolveOAuthClient(ctx, "oc_unknown"); !errors.Is(err, ErrOAuthInvalidClient) {
		t.Fatalf("unknown client = %v", err)
	}

	bad := map[string]OAuthRegisterRequest{
		"http redirect":  {RedirectURIs: []string{"http://example.com/cb"}},
		"no redirect":    {},
		"fragment":       {RedirectURIs: []string{"https://a.example/cb#x"}},
		"too many":       {RedirectURIs: manyRedirects(21)},
		"secret method":  {RedirectURIs: []string{"https://a.example/cb"}, TokenEndpointAuthMethod: "client_secret_basic"},
		"password grant": {RedirectURIs: []string{"https://a.example/cb"}, GrantTypes: []string{"password"}},
		"other scope":    {RedirectURIs: []string{"https://a.example/cb"}, Scope: "mcp admin"},
	}
	for name, req := range bad {
		_, err := s.RegisterOAuthClient(ctx, req, "198.51.100.7")
		want := ErrOAuthInvalidRedirectURI
		if strings.Contains(name, "method") || strings.Contains(name, "grant") || strings.Contains(name, "scope") {
			want = ErrOAuthInvalidClientMetadata
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", name, err, want)
		}
	}
}

func manyRedirects(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("https://a.example/cb%d", i)
	}
	return out
}

func TestDCRRateLimitPerIP(t *testing.T) {
	s := newOAuthService(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	ctx := context.Background()
	req := OAuthRegisterRequest{RedirectURIs: []string{"http://127.0.0.1:1/cb"}}
	for i := 1; i <= 20; i++ {
		if _, err := s.RegisterOAuthClient(ctx, req, "203.0.113.9"); err != nil {
			t.Fatalf("registration %d: %v", i, err)
		}
	}
	if _, err := s.RegisterOAuthClient(ctx, req, "203.0.113.9"); !errors.Is(err, ErrOAuthRateLimited) {
		t.Fatalf("21st = %v, want ErrOAuthRateLimited", err)
	}
	if _, err := s.RegisterOAuthClient(ctx, req, "203.0.113.10"); err != nil {
		t.Fatalf("another IP = %v", err)
	}
	now = now.Add(time.Hour + time.Second)
	if _, err := s.RegisterOAuthClient(ctx, req, "203.0.113.9"); err != nil {
		t.Fatalf("after the window = %v", err)
	}
}

func TestPublicURLRequiredForOAuth(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{"", "http://localhost:8080"} {
		s := NewService(ServiceDeps{Routes: routing.NewMemoryStore()})
		s.SetMcpPublicURL(raw)
		if _, err := s.OAuthProtectedResource(ctx, ""); !errors.Is(err, ErrMcpPublicURLRequired) {
			t.Errorf("%q: protected resource = %v", raw, err)
		}
		if _, err := s.OAuthAuthorizationServer(ctx); !errors.Is(err, ErrMcpPublicURLRequired) {
			t.Errorf("%q: authorization server = %v", raw, err)
		}
		if _, err := s.RegisterOAuthClient(ctx, OAuthRegisterRequest{RedirectURIs: []string{"https://a.example/cb"}}, "1.2.3.4"); !errors.Is(err, ErrMcpPublicURLRequired) {
			t.Errorf("%q: register = %v", raw, err)
		}
	}
}

type cimdEnv struct {
	s       *Service
	srv     *httptest.Server
	hits    atomic.Int32
	body    atomic.Value // func(clientID string) string
	status  atomic.Int32
	opts    atomic.Value // safefetch.Options seen by the seam
	clients string
}

func newCIMDEnv(t *testing.T) *cimdEnv {
	t.Helper()
	e := &cimdEnv{s: newOAuthService(t)}
	e.status.Store(http.StatusOK)
	e.body.Store(func(id string) string {
		return fmt.Sprintf(`{"client_id":%q,"client_name":"Doc Client","redirect_uris":["http://127.0.0.1:9/cb"]}`, id)
	})
	e.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(e.status.Load()))
		_, _ = w.Write([]byte(e.body.Load().(func(string) string)("https://" + r.Host + r.URL.Path)))
	}))
	t.Cleanup(e.srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(e.srv.Certificate())
	e.s.SetOAuthFetchOptions(func(o safefetch.Options) safefetch.Options {
		e.opts.Store(o)
		return safefetchtest.LoopbackOptions(o, pool)
	})
	e.clients = e.srv.URL + "/client.json"
	return e
}

func TestCIMD(t *testing.T) {
	ctx := context.Background()
	e := newCIMDEnv(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	e.s.clock = func() time.Time { return now }

	c, err := e.s.ResolveOAuthClient(ctx, e.clients)
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != routing.OAuthClientCIMD || c.ClientName != "Doc Client" || c.ClientID != e.clients || len(c.RedirectURIs) != 1 {
		t.Fatalf("client = %+v", c)
	}
	o := e.opts.Load().(safefetch.Options)
	if o.Timeout != 5*time.Second || o.MaxBytes != 64<<10 {
		t.Fatalf("fetch options = %+v, want 5 s and 64 KiB", o)
	}
	// Cached for one hour: no second fetch.
	now = now.Add(59 * time.Minute)
	if _, err := e.s.ResolveOAuthClient(ctx, e.clients); err != nil || e.hits.Load() != 1 {
		t.Fatalf("second resolve = %v, hits %d; want cached", err, e.hits.Load())
	}
	// After the hour it is fetched again and a changed name is taken.
	e.body.Store(func(id string) string {
		return fmt.Sprintf(`{"client_id":%q,"client_name":"Renamed","redirect_uris":["https://app.example/cb"]}`, id)
	})
	now = now.Add(2 * time.Minute)
	c, err = e.s.ResolveOAuthClient(ctx, e.clients)
	if err != nil || e.hits.Load() != 2 || c.ClientName != "Renamed" || c.RedirectURIs[0] != "https://app.example/cb" {
		t.Fatalf("refetch = %+v, %v, hits %d", c, err, e.hits.Load())
	}
}

func TestCIMDRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("client_id mismatch", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.body.Store(func(string) string {
			return `{"client_id":"https://evil.example/x","client_name":"X","redirect_uris":["https://a.example/cb"]}`
		})
		if _, err := e.s.ResolveOAuthClient(ctx, e.clients); !errors.Is(err, ErrOAuthInvalidClient) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no redirect_uris", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.body.Store(func(id string) string { return fmt.Sprintf(`{"client_id":%q,"client_name":"X"}`, id) })
		if _, err := e.s.ResolveOAuthClient(ctx, e.clients); !errors.Is(err, ErrOAuthInvalidClient) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("bad redirect_uri", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.body.Store(func(id string) string {
			return fmt.Sprintf(`{"client_id":%q,"redirect_uris":["http://example.com/cb"]}`, id)
		})
		if _, err := e.s.ResolveOAuthClient(ctx, e.clients); !errors.Is(err, ErrOAuthInvalidClient) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not a 200", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.status.Store(http.StatusNotFound)
		if _, err := e.s.ResolveOAuthClient(ctx, e.clients); !errors.Is(err, ErrOAuthInvalidClient) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("oversize is refused, not truncated", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.body.Store(func(id string) string {
			return fmt.Sprintf(`{"client_id":%q,"client_name":%q,"redirect_uris":["https://a.example/cb"]}`, id, strings.Repeat("x", 70<<10))
		})
		_, err := e.s.ResolveOAuthClient(ctx, e.clients)
		if !errors.Is(err, safefetch.ErrTooLarge) || !errors.Is(err, ErrOAuthInvalidClient) {
			t.Fatalf("err = %v, want ErrTooLarge and ErrOAuthInvalidClient", err)
		}
		if _, gerr := e.s.routes.OAuthClient(ctx, e.clients); gerr == nil {
			t.Fatal("an oversize document was cached")
		}
	})
	t.Run("private address", func(t *testing.T) {
		e := newCIMDEnv(t)
		hits := e.hits.Load()
		_, err := e.s.ResolveOAuthClient(ctx, "https://10.0.0.5/client.json")
		if !errors.Is(err, ErrOAuthInvalidClient) || !errors.Is(err, safefetch.ErrAddressNotPublic) || e.hits.Load() != hits {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("loopback without the test seam", func(t *testing.T) {
		e := newCIMDEnv(t)
		e.s.SetOAuthFetchOptions(nil)
		if _, err := e.s.ResolveOAuthClient(ctx, e.clients); !errors.Is(err, safefetch.ErrAddressNotPublic) || e.hits.Load() != 0 {
			t.Fatalf("err = %v, hits %d", err, e.hits.Load())
		}
	})
	t.Run("not an https document URL", func(t *testing.T) {
		e := newCIMDEnv(t)
		for _, id := range []string{"http://app.example/client.json", "https://app.example/", "https://app.example", "https://u:p@app.example/c.json", "app"} {
			if _, err := e.s.ResolveOAuthClient(ctx, id); !errors.Is(err, ErrOAuthInvalidClient) {
				t.Errorf("%q: err = %v", id, err)
			}
		}
	})
}
