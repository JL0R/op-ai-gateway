// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpjwt"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

type fakeJWTSource struct {
	key       mcpjwt.Key
	keyReads  int
	identity  portal.McpUserIdentityDTO
	identityN int
}

func (f *fakeJWTSource) CurrentMcpSigningKey(context.Context) (mcpjwt.Key, error) {
	f.keyReads++
	return f.key, nil
}

func (f *fakeJWTSource) McpUserIdentity(context.Context, string) (portal.McpUserIdentityDTO, error) {
	f.identityN++
	return f.identity, nil
}

type mintEnv struct {
	m    *mcpMinter
	src  *fakeJWTSource
	now  time.Time
	jwks []byte
}

func newMintEnv(t *testing.T) *mintEnv {
	t.Helper()
	k, err := mcpjwt.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e := &mintEnv{
		src: &fakeJWTSource{key: k, identity: portal.McpUserIdentityDTO{Email: "u@example.test", Name: "User", Groups: []string{"a", "b"}}},
		now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	e.m = newMcpMinter(e.src, "https://gw.example/portal", func() time.Time { return e.now })
	e.jwks, _ = mcpjwt.JWKS([]*ecdsa.PublicKey{&k.Private.PublicKey}, []string{k.KID})
	return e
}

func (e *mintEnv) verify(t *testing.T, tok, slug string) mcpjwt.Claims {
	t.Helper()
	c, err := mcpjwt.Verify(tok, e.jwks, "https://gw.example", "https://gw.example/mcp/"+slug, e.now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	return c
}

func userPrincipal(tokenID, clientID string) mcpgw.Principal {
	return mcpgw.Principal{Token: auth.Token{ID: tokenID, UserID: "usr_1", ProjectID: "prj_1"}, OAuthClientID: clientID}
}

func TestMintClaims(t *testing.T) {
	e := newMintEnv(t)
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	tok, err := e.m.MintMcpJWT(context.Background(), userPrincipal("tok_1", ""), srv)
	if err != nil {
		t.Fatal(err)
	}
	c := e.verify(t, tok, "files")
	if c.Sub != "usr_1" || c.Email != "u@example.test" || c.Name != "User" || len(c.Groups) != 2 || c.Project != "prj_1" ||
		c.TokenID != "tok_1" || c.ClientID != "" || c.Exp-c.Iat != 300 || c.Jti == "" {
		t.Fatalf("user claims = %+v", c)
	}
	// A service principal has no email, name or groups.
	svc := mcpgw.Principal{Token: auth.Token{ID: "tok_s", ServiceID: "svc_1", Kind: "service"}}
	tok, err = e.m.MintMcpJWT(context.Background(), svc, srv)
	if err != nil {
		t.Fatal(err)
	}
	c = e.verify(t, tok, "files")
	if c.Sub != "service:svc_1" || c.Email != "" || c.Name != "" || len(c.Groups) != 0 || c.Project != "" {
		t.Fatalf("service claims = %+v", c)
	}
	// Through OAuth the client id is in the claims.
	tok, _ = e.m.MintMcpJWT(context.Background(), userPrincipal("tok_1", "client_x"), srv)
	if c = e.verify(t, tok, "files"); c.ClientID != "client_x" {
		t.Fatalf("client_id = %q", c.ClientID)
	}
	// Two mints for different inputs carry different jti values.
	a, _ := e.m.MintMcpJWT(context.Background(), userPrincipal("tok_a", ""), srv)
	b, _ := e.m.MintMcpJWT(context.Background(), userPrincipal("tok_b", ""), srv)
	if e.verify(t, a, "files").Jti == e.verify(t, b, "files").Jti {
		t.Error("jti repeats")
	}
	// An unconfigured base URL refuses.
	e.m.publicURL = "http://localhost:8080"
	if _, err := e.m.MintMcpJWT(context.Background(), userPrincipal("tok_1", ""), srv); !errors.Is(err, portal.ErrMcpPublicURLRequired) {
		t.Fatalf("default URL = %v", err)
	}
}

func TestMintCacheUntil60sBeforeExpiry(t *testing.T) {
	e := newMintEnv(t)
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	p := userPrincipal("tok_1", "")
	first, _ := e.m.MintMcpJWT(context.Background(), p, srv)
	e.now = e.now.Add(200 * time.Second)
	if again, _ := e.m.MintMcpJWT(context.Background(), p, srv); again != first {
		t.Error("a token 100 s from expiry was not served from the cache")
	}
	if e.src.keyReads != 1 || e.src.identityN != 1 {
		t.Errorf("cache hit read the key %d and the identity %d times", e.src.keyReads, e.src.identityN)
	}
	e.now = e.now.Add(41 * time.Second) // t+241 s: 59 s before exp
	fresh, _ := e.m.MintMcpJWT(context.Background(), p, srv)
	if fresh == first {
		t.Error("a token 59 s from expiry was still served")
	}
	// Another server is its own entry.
	if other, _ := e.m.MintMcpJWT(context.Background(), p, routing.McpServer{ID: "mcp_2", Slug: "other"}); other == fresh {
		t.Error("two servers share a token")
	}
}

func TestMintCacheKeyedByTokenAndClient(t *testing.T) {
	e := newMintEnv(t)
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	claims := func(tokenID, client string) mcpjwt.Claims {
		tok, err := e.m.MintMcpJWT(context.Background(), userPrincipal(tokenID, client), srv)
		if err != nil {
			t.Fatal(err)
		}
		return e.verify(t, tok, "files")
	}
	if a, b := claims("tok_1", ""), claims("tok_2", ""); a.TokenID != "tok_1" || b.TokenID != "tok_2" {
		t.Fatalf("two tokens of one user share claims: %q, %q", a.TokenID, b.TokenID)
	}
	if x, y := claims("tok_1", "client_x"), claims("tok_1", "client_y"); x.ClientID != "client_x" || y.ClientID != "client_y" {
		t.Fatalf("two OAuth clients of one token share claims: %q, %q", x.ClientID, y.ClientID)
	}
	if plain := claims("tok_1", ""); plain.ClientID != "" {
		t.Fatalf("the direct call got a client id: %q", plain.ClientID)
	}
}

func TestJWKSRoute(t *testing.T) {
	env := newMcpEndpointEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil) // no cookie, no bearer
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "max-age=300" ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || strings.TrimSpace(rec.Body.String()) != `{"keys":[]}` {
		t.Fatalf("jwks = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	post := httptest.NewRecorder()
	env.srv.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/.well-known/jwks.json", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", post.Code)
	}
}

func TestMcpSigningKeyRoutes(t *testing.T) {
	env := newMcpEndpointEnv(t)
	const list = "/api/portal/mcp-signing-keys"
	var got struct {
		Data []portal.McpSigningKeyDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, list, nil, http.StatusOK, &got)
	if got.Data == nil || len(got.Data) != 0 {
		t.Fatalf("empty list = %#v", got.Data)
	}
	if rec := doJSON(t, env.srv, env.stranger, http.MethodGet, list, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin list = %d, want 403", rec.Code)
	}
	if rec := doJSON(t, env.srv, env.stranger, http.MethodPost, list+"/rotate", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin rotate = %d, want 403", rec.Code)
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodGet, list+"/rotate", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rotate = %d", rec.Code)
	}
	for i := 0; i < 2; i++ {
		if rec := doJSON(t, env.srv, env.owner, http.MethodPost, list+"/rotate", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("rotate = %d %s", rec.Code, rec.Body.String())
		}
	}
	rec := doJSON(t, env.srv, env.owner, http.MethodGet, list, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "PRIVATE") || strings.Contains(rec.Body.String(), "enc:") {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, list, nil, http.StatusOK, &got)
	// A manual rotation revokes the key it replaces: only the newest is left.
	if len(got.Data) != 1 || !got.Data[0].Active || !got.Data[0].Published {
		t.Fatalf("after two rotations = %+v", got.Data)
	}
	// The public document lists only that key.
	pub := httptest.NewRecorder()
	env.srv.ServeHTTP(pub, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	if n := strings.Count(pub.Body.String(), `"kid"`); n != 1 || !strings.Contains(pub.Body.String(), got.Data[0].KID) {
		t.Fatalf("jwks lists %d keys: %s", n, pub.Body.String())
	}
}

func TestMintCacheIsBounded(t *testing.T) {
	e := newMintEnv(t)
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	for i := 0; i < mcpJWTCacheMax+50; i++ {
		id := "tok_" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + time.Duration(i).String()
		if _, err := e.m.MintMcpJWT(context.Background(), userPrincipal(id, ""), srv); err != nil {
			t.Fatal(err)
		}
		if n := len(e.m.cache); n > mcpJWTCacheMax {
			t.Fatalf("cache holds %d entries after %d mints, cap %d", n, i+1, mcpJWTCacheMax)
		}
	}
	// Expired entries are the first to go.
	e.now = e.now.Add(10 * time.Minute)
	if _, err := e.m.MintMcpJWT(context.Background(), userPrincipal("fresh", ""), srv); err != nil {
		t.Fatal(err)
	}
	if n := len(e.m.cache); n != 1 {
		t.Fatalf("expired entries stayed: %d", n)
	}
}

// TestRotateNowDropsCachedJWTs pins that "rotate now" empties the minter's
// cache: the rotation deletes the old key, so a cached token it signed would
// fail at a container that already verifies against the new document.
func TestRotateNowDropsCachedJWTs(t *testing.T) {
	env := newMcpEndpointEnv(t)
	m := env.srv.mcpMinter
	if m == nil {
		t.Fatal("the server has no minter")
	}
	m.publicURL = "https://gw.example"
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_s", ServiceID: "svc_1", Kind: "service"}}
	kidOf := func(tok string) string {
		t.Helper()
		hb, err := base64.RawURLEncoding.DecodeString(strings.SplitN(tok, ".", 2)[0])
		if err != nil {
			t.Fatal(err)
		}
		var h struct {
			Kid string `json:"kid"`
		}
		if err := json.Unmarshal(hb, &h); err != nil {
			t.Fatal(err)
		}
		return h.Kid
	}
	before, err := m.MintMcpJWT(context.Background(), p, srv)
	if err != nil {
		t.Fatal(err)
	}
	// A refused rotation leaves the cache alone.
	if rec := doJSON(t, env.srv, env.stranger, http.MethodPost, "/api/portal/mcp-signing-keys/rotate", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin rotate = %d", rec.Code)
	}
	if again, _ := m.MintMcpJWT(context.Background(), p, srv); again != before {
		t.Fatal("a refused rotation dropped the cache")
	}
	if rec := doJSON(t, env.srv, env.owner, http.MethodPost, "/api/portal/mcp-signing-keys/rotate", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("rotate = %d %s", rec.Code, rec.Body.String())
	}
	after, err := m.MintMcpJWT(context.Background(), p, srv)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data []portal.McpSigningKeyDTO `json:"data"`
	}
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/mcp-signing-keys", nil, http.StatusOK, &got)
	if len(got.Data) != 1 {
		t.Fatalf("keys after rotation = %+v", got.Data)
	}
	if after == before || kidOf(after) != got.Data[0].KID || kidOf(before) == got.Data[0].KID {
		t.Fatalf("after rotate now the cached token of the deleted key %s was served (new key %s, token key %s)",
			kidOf(before), got.Data[0].KID, kidOf(after))
	}
}

// forgettingJWTSource drops the minter's cache while a mint reads the signing
// key, as a rotation running between the read and the cache store would.
type forgettingJWTSource struct {
	*fakeJWTSource
	m *mcpMinter
}

func (f *forgettingJWTSource) CurrentMcpSigningKey(ctx context.Context) (mcpjwt.Key, error) {
	k, err := f.fakeJWTSource.CurrentMcpSigningKey(ctx)
	if f.keyReads == 1 {
		f.m.forget()
	}
	return k, err
}

func TestMintDoesNotCacheAcrossForget(t *testing.T) {
	e := newMintEnv(t)
	src := &forgettingJWTSource{fakeJWTSource: e.src}
	e.m.src = src
	src.m = e.m
	srv := routing.McpServer{ID: "mcp_1", Slug: "files"}
	p := userPrincipal("tok_1", "")
	if _, err := e.m.MintMcpJWT(context.Background(), p, srv); err != nil {
		t.Fatal(err)
	}
	if len(e.m.cache) != 0 {
		t.Fatal("a token minted with a key read before a rotation was cached")
	}
	if _, err := e.m.MintMcpJWT(context.Background(), p, srv); err != nil {
		t.Fatal(err)
	}
	if e.src.keyReads != 2 || len(e.m.cache) != 1 {
		t.Fatalf("key reads = %d, cache = %d; want 2 and 1", e.src.keyReads, len(e.m.cache))
	}
}
