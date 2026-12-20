// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

func newOAuthEndpointServer(t *testing.T, publicURL string) *Server {
	t.Helper()
	routes := routing.NewMemoryStore()
	now := time.Now().UTC()
	if _, err := routes.CreateMcpServer(context.Background(), routing.McpServer{
		ID: "mcp_files", Slug: "files", Name: "Files", Kind: "builtin_images", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc := portal.NewService(portal.ServiceDeps{Routes: routes, SystemSettings: mcpOnSettings(t)})
	svc.SetMcpPublicURL(publicURL)
	return New(ServerDeps{Routes: routes, Portal: svc, PublicURL: publicURL})
}

// mcpOnSettings are system settings with the MCP module switched on (the
// authorization server answers 404 while it is off).
func mcpOnSettings(t *testing.T) *portal.MemorySystemSettings {
	t.Helper()
	settings := portal.NewMemorySystemSettings()
	if err := settings.SetSystemSetting(context.Background(), "mcp_enabled", "true", time.Time{}); err != nil {
		t.Fatal(err)
	}
	return settings
}

func oauthGet(t *testing.T, s *Server, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "203.0.113.50:4000"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return m
}

func TestProtectedResourceMetadata(t *testing.T) {
	s := newOAuthEndpointServer(t, "https://gw.example/ignored/path")
	rec := oauthGet(t, s, http.MethodGet, "/.well-known/oauth-protected-resource", "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	want := map[string]any{
		"resource":                 "https://gw.example/mcp",
		"authorization_servers":    []any{"https://gw.example"},
		"scopes_supported":         []any{"mcp"},
		"bearer_methods_supported": []any{"header"},
	}
	if got := decodeMap(t, rec); !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata = %v, want %v", got, want)
	}
	// RFC 9728 path insertion for the resource <base>/mcp.
	rec = oauthGet(t, s, http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", nil)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["resource"] != "https://gw.example/mcp" {
		t.Fatalf("path-inserted /mcp = %d %v", rec.Code, got)
	}
	rec = oauthGet(t, s, http.MethodGet, "/.well-known/oauth-protected-resource/mcp/files", "", nil)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["resource"] != "https://gw.example/mcp/files" {
		t.Fatalf("per-slug = %d %v", rec.Code, got)
	}
	// An unknown slug answers like a known one: the metadata must not tell
	// which servers exist (an unknown /mcp/<slug> is a uniform 404 too).
	rec = oauthGet(t, s, http.MethodGet, "/.well-known/oauth-protected-resource/mcp/nope", "", nil)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["resource"] != "https://gw.example/mcp/nope" {
		t.Fatalf("unknown slug = %d %v", rec.Code, got)
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp/", "/.well-known/oauth-protected-resource/mcp/a%3Fb", "/.well-known/oauth-protected-resource/mcp/" + strings.Repeat("s", 2100), "/.well-known/oauth-protected-resource/mcp/files/x", "/.well-known/oauth-protected-resource/other"} {
		if rec := oauthGet(t, s, http.MethodGet, p, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", p, rec.Code)
		}
	}
	if rec := oauthGet(t, s, http.MethodPost, "/.well-known/oauth-protected-resource", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d", rec.Code)
	}
	if rec := oauthGet(t, s, http.MethodOptions, "/.well-known/oauth-protected-resource", "", nil); rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS = %d", rec.Code)
	}
}

func TestAuthorizationServerMetadata(t *testing.T) {
	s := newOAuthEndpointServer(t, "https://gw.example")
	rec := oauthGet(t, s, http.MethodGet, "/.well-known/oauth-authorization-server", "", nil)
	want := map[string]any{
		"issuer":                                         "https://gw.example",
		"authorization_endpoint":                         "https://gw.example/oauth/authorize",
		"token_endpoint":                                 "https://gw.example/oauth/token",
		"registration_endpoint":                          "https://gw.example/oauth/register",
		"revocation_endpoint":                            "https://gw.example/oauth/revoke",
		"response_types_supported":                       []any{"code"},
		"grant_types_supported":                          []any{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []any{"S256"},
		"token_endpoint_auth_methods_supported":          []any{"none"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
		"scopes_supported":                               []any{"mcp"},
	}
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata = %d %v\nwant %v", rec.Code, got, want)
	}
}

func TestPublicURLRequiredForOAuth(t *testing.T) {
	for _, raw := range []string{"", "http://localhost:8080"} {
		s := newOAuthEndpointServer(t, raw)
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/.well-known/oauth-protected-resource"},
			{http.MethodGet, "/.well-known/oauth-protected-resource/mcp/files"},
			{http.MethodGet, "/.well-known/oauth-authorization-server"},
			{http.MethodPost, "/oauth/register"},
		} {
			rec := oauthGet(t, s, tc.method, tc.path, `{"redirect_uris":["https://a.example/cb"]}`, nil)
			code := ""
			if tc.path == "/oauth/register" {
				code, _ = decodeMap(t, rec)["error"].(string) // the RFC 7591 body
			} else if rec.Code >= 400 {
				code = errorCode(t, rec)
			}
			if rec.Code != http.StatusConflict || code != "mcp.public_url_required" {
				t.Errorf("%q %s = %d %s", raw, tc.path, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestDCR(t *testing.T) {
	s := newOAuthEndpointServer(t, "https://gw.example")
	post := func(body string, hdr map[string]string) *httptest.ResponseRecorder {
		return oauthGet(t, s, http.MethodPost, "/oauth/register", body, hdr)
	}
	rec := post(`{"client_name":"Tool","redirect_uris":["http://127.0.0.1:7000/cb"],"token_endpoint_auth_method":"none"}`, nil)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusCreated || got["token_endpoint_auth_method"] != "none" || got["client_id"] == "" || got["client_name"] != "Tool" {
		t.Fatalf("register = %d %v", rec.Code, got)
	}
	if _, secret := got["client_secret"]; secret {
		t.Fatal("a public client got a secret")
	}
	rec = post(`{"redirect_uris":["http://example.com/cb"]}`, nil)
	if got := decodeMap(t, rec); rec.Code != http.StatusBadRequest || got["error"] != "invalid_redirect_uri" {
		t.Fatalf("bad redirect = %d %v", rec.Code, got)
	}
	if rec := post(`not json`, nil); rec.Code != http.StatusBadRequest || decodeMap(t, rec)["error"] != "invalid_client_metadata" {
		t.Fatalf("bad body = %d %s", rec.Code, rec.Body.String())
	}
	if rec := oauthGet(t, s, http.MethodGet, "/oauth/register", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	// 2 attempts above counted for 203.0.113.50 (plus the invalid-JSON one did not reach the service).
	ok := `{"redirect_uris":["https://a.example/cb"]}`
	var last *httptest.ResponseRecorder
	for i := 0; i < 25; i++ {
		last = post(ok, nil)
		if last.Code == http.StatusTooManyRequests {
			break
		}
	}
	if last.Code != http.StatusTooManyRequests || decodeMap(t, last)["error"] != "oauth.rate_limited" {
		t.Fatalf("rate limit = %d %s", last.Code, last.Body.String())
	}
	// A different client behind the proxy is counted on its own: the last
	// X-Forwarded-For entry is the address the proxy saw.
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(ok))
	req.RemoteAddr = "172.18.0.2:5000"
	req.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.4")
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("other IP behind the proxy = %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestClientIP(t *testing.T) {
	cases := []struct {
		name, remote, xff string
		hops              int
		want              string
	}{
		{"public peer is the client", "203.0.113.5:1", "1.1.1.1", 1, "203.0.113.5"},
		{"4-in-6 public peer is unmapped", "[::ffff:203.0.113.5]:1", "", 1, "203.0.113.5"},
		{"private peer, no header", "172.18.0.2:1", "", 1, "172.18.0.2"},
		{"hops 1: the last entry", "172.18.0.2:1", "6.6.6.6, 198.51.100.4", 1, "198.51.100.4"},
		{"hops 1 ignores forged leading entries", "172.18.0.2:1", "6.6.6.6, 7.7.7.7, 198.51.100.4", 1, "198.51.100.4"},
		{"hops 2: edge proxy in front", "172.18.0.2:1", "198.51.100.4, 192.0.2.50", 2, "198.51.100.4"},
		{"hops 2 ignores a forged first entry", "172.18.0.2:1", "6.6.6.6, 198.51.100.4, 192.0.2.50", 2, "198.51.100.4"},
		// The shipped k8s chain: Ingress controller, then op-gateway-web's nginx
		// (which appends the Ingress pod), then the backend; it needs hops 2.
		{"hops 2: k8s Ingress in front", "10.244.1.7:1", "198.51.100.4, 10.244.0.12", 2, "198.51.100.4"},
		{"hops 1 behind the k8s Ingress collapses to the Ingress pod", "10.244.1.7:1", "198.51.100.4, 10.244.0.12", 1, "10.244.0.12"},
		{"fewer entries than hops: the leftmost", "172.18.0.2:1", "198.51.100.4", 2, "198.51.100.4"},
		{"hops 0 reads as 1", "172.18.0.2:1", "6.6.6.6, 198.51.100.4", 0, "198.51.100.4"},
		{"several header lines", "10.0.0.2:1", "1.1.1.1, 2.2.2.2", 1, "2.2.2.2"},
		{"ipv6 client", "[::1]:1", "2001:db8::1", 1, "2001:db8::1"},
		{"4-in-6 client entry is unmapped", "127.0.0.1:1", "::ffff:192.0.2.1", 1, "192.0.2.1"},
		{"garbage falls back to the peer", "10.0.0.2:1", "garbage", 1, "10.0.0.2"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.name == "several header lines" {
			r.Header.Set("X-Forwarded-For", "1.1.1.1")
			r.Header.Add("X-Forwarded-For", "2.2.2.2")
		}
		if got := clientIP(r, c.hops); got != c.want {
			t.Errorf("%s: clientIP(%s, %q, %d) = %q, want %q", c.name, c.remote, c.xff, c.hops, got, c.want)
		}
	}
}

func TestTrustedProxyHopsWiring(t *testing.T) {
	// Behind two proxies (hops 2) clients are told apart by the second entry
	// from the right; with the default of 1 they would all share the edge proxy.
	routes := routing.NewMemoryStore()
	svc := portal.NewService(portal.ServiceDeps{Routes: routes, SystemSettings: mcpOnSettings(t)})
	svc.SetMcpPublicURL("https://gw.example")
	s := New(ServerDeps{Routes: routes, Portal: svc, PublicURL: "https://gw.example", TrustedProxyHops: 2})
	ok := `{"redirect_uris":["https://a.example/cb"]}`
	post := func(client string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(ok))
		req.RemoteAddr = "172.18.0.2:5000"
		req.Header.Set("X-Forwarded-For", client+", 192.0.2.50") // edge proxy appended by the bundled nginx
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < 20; i++ {
		if c := post("198.51.100.4"); c != http.StatusCreated {
			t.Fatalf("registration %d = %d", i, c)
		}
	}
	if c := post("198.51.100.4"); c != http.StatusTooManyRequests {
		t.Fatalf("21st from one client = %d", c)
	}
	if c := post("198.51.100.5"); c != http.StatusCreated {
		t.Fatalf("another client behind the same edge proxy = %d, want 201", c)
	}
}
