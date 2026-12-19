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
	svc := portal.NewService(portal.ServiceDeps{Routes: routes})
	svc.SetMcpPublicURL(publicURL)
	return New(ServerDeps{Routes: routes, Portal: svc, PublicURL: publicURL})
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
	rec = oauthGet(t, s, http.MethodGet, "/.well-known/oauth-protected-resource/mcp/files", "", nil)
	if got := decodeMap(t, rec); rec.Code != http.StatusOK || got["resource"] != "https://gw.example/mcp/files" {
		t.Fatalf("per-slug = %d %v", rec.Code, got)
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp/nope", "/.well-known/oauth-protected-resource/mcp/", "/.well-known/oauth-protected-resource/mcp/files/x", "/.well-known/oauth-protected-resource/other"} {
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
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "mcp.public_url_required" {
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
	if last.Code != http.StatusTooManyRequests || errorCode(t, last) != "oauth.rate_limited" {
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
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.5:1", "", "203.0.113.5"},
		{"203.0.113.5:1", "1.1.1.1", "203.0.113.5"}, // a public peer is the client; the header is a client claim
		{"172.18.0.2:1", "", "172.18.0.2"},
		{"172.18.0.2:1", "6.6.6.6, 198.51.100.4", "198.51.100.4"},
		{"127.0.0.1:1", "[::ffff:192.0.2.1]", "127.0.0.1"},
		{"[::1]:1", "2001:db8::1", "2001:db8::1"},
		{"10.0.0.2:1", "garbage", "10.0.0.2"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("clientIP(%s, %q) = %q, want %q", c.remote, c.xff, got, c.want)
		}
	}
}
