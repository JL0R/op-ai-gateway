// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	oauthTestBase     = "https://gw.example"
	oauthTestRedirect = "http://127.0.0.1:1234/cb"
	oauthTestVerifier = "verifier-0123456789-0123456789-0123456789-abc"
)

// countingOAuthRoutes counts the last-used writes of the OAuth rows. The
// hooks, set before a test step runs, interpose on the grant creation, the
// token insert and the rotation.
type countingOAuthRoutes struct {
	*routing.MemoryStore
	mu            sync.Mutex
	grantTouches  int
	clientTouches int

	beforeCreateGrant func()
	beforeRotate      func()
	insertTokenErr    error
}

func (c *countingOAuthRoutes) CreateOAuthGrant(ctx context.Context, g routing.OAuthGrant) (routing.OAuthGrant, error) {
	if c.beforeCreateGrant != nil {
		c.beforeCreateGrant()
	}
	return c.MemoryStore.CreateOAuthGrant(ctx, g)
}

func (c *countingOAuthRoutes) InsertOAuthToken(ctx context.Context, t routing.OAuthToken) error {
	if c.insertTokenErr != nil {
		return c.insertTokenErr
	}
	return c.MemoryStore.InsertOAuthToken(ctx, t)
}

func (c *countingOAuthRoutes) RotateOAuthToken(ctx context.Context, hash string, at time.Time) error {
	if c.beforeRotate != nil {
		c.beforeRotate()
	}
	return c.MemoryStore.RotateOAuthToken(ctx, hash, at)
}

func (c *countingOAuthRoutes) TouchOAuthGrant(ctx context.Context, id string, at time.Time) error {
	c.mu.Lock()
	c.grantTouches++
	c.mu.Unlock()
	return c.MemoryStore.TouchOAuthGrant(ctx, id, at)
}

func (c *countingOAuthRoutes) TouchOAuthClient(ctx context.Context, id string, at time.Time) error {
	c.mu.Lock()
	c.clientTouches++
	c.mu.Unlock()
	return c.MemoryStore.TouchOAuthClient(ctx, id, at)
}

func (c *countingOAuthRoutes) touches() (grant, client int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.grantTouches, c.clientTouches
}

type oauthFlowEnv struct {
	s        *Service
	dir      *MemoryDirectory
	routes   *countingOAuthRoutes
	now      time.Time
	clientID string
}

var oauthUser1 = auth.Token{UserID: "usr_1", Active: true, Scopes: []string{"gateway:use"}}

func oauthChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newOAuthFlowEnv(t *testing.T) *oauthFlowEnv {
	t.Helper()
	ctx := context.Background()
	e := &oauthFlowEnv{
		routes: &countingOAuthRoutes{MemoryStore: routing.NewMemoryStore()},
		dir:    NewMemoryDirectory(auth.NewTokenStore()),
		now:    time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
	}
	for _, slug := range []string{"ws", "img"} {
		if _, err := e.routes.CreateMcpServer(ctx, routing.McpServer{ID: "mcp_" + slug, Slug: slug, Name: slug, Kind: "builtin_images", Enabled: true, CreatedAt: e.now, UpdatedAt: e.now}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"usr_1", "usr_2"} {
		e.dir.AddUser(store.User{ID: id, Email: id + "@example.test", DisplayName: id, Role: "user", Status: store.UserStatusActive, CreatedAt: e.now, UpdatedAt: e.now})
	}
	past := e.now.Add(-time.Hour)
	tokens := []store.TokenRecord{
		{ID: "tok_p", UserID: "usr_1", Name: "Parent", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll},
		{ID: "tok_sel", UserID: "usr_1", Name: "Selected", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessSelected},
		{ID: "tok_none", UserID: "usr_1", Name: "NoMcp", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessNone},
		{ID: "tok_off", UserID: "usr_1", Name: "Off", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll, Status: store.TokenStatusDisabled},
		{ID: "tok_exp", UserID: "usr_1", Name: "Expired", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll, ExpiresAt: &past},
		{ID: "tok_noscope", UserID: "usr_1", Name: "NoScope", Scopes: `["llm:invoke"]`, McpAccess: auth.McpAccessAll},
		{ID: "tok_svc", UserID: "usr_1", Name: "Service", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll, Kind: store.TokenKindService, ServiceID: "svc_1"},
		{ID: "tok_other", UserID: "usr_2", Name: "Other", Scopes: `["gateway:use"]`, McpAccess: auth.McpAccessAll},
	}
	for _, rec := range tokens {
		rec.CreatedAt, rec.UpdatedAt = e.now, e.now
		if err := e.dir.CreatePlainToken(ctx, rec, "secret-"+rec.ID); err != nil {
			t.Fatal(err)
		}
	}
	e.s = NewService(ServiceDeps{Users: e.dir, Tokens: e.dir, Routes: e.routes, Clock: func() time.Time { return e.now }})
	e.s.SetMcpPublicURL(oauthTestBase)
	c, err := e.s.RegisterOAuthClient(ctx, OAuthRegisterRequest{ClientName: "Cli", RedirectURIs: []string{oauthTestRedirect}}, "203.0.113.9")
	if err != nil {
		t.Fatal(err)
	}
	e.clientID = c.ClientID
	return e
}

func (e *oauthFlowEnv) query(resource string) OAuthAuthorizeQuery {
	return OAuthAuthorizeQuery{
		ClientID: e.clientID, RedirectURI: oauthTestRedirect, ResponseType: "code", Scope: "mcp", State: "st-1",
		CodeChallenge: oauthChallenge(oauthTestVerifier), CodeChallengeMethod: "S256", Resource: resource, IP: "203.0.113.9",
	}
}

// code runs authorize and allow for resource with parent and returns the code.
func (e *oauthFlowEnv) code(t *testing.T, resource, parent string) string {
	t.Helper()
	ctx := context.Background()
	id, err := e.s.BeginOAuthAuthorization(ctx, e.query(resource))
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	redirect, err := e.s.DecideOAuthConsent(ctx, oauthUser1, id, true, parent)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("code")
}

func (e *oauthFlowEnv) exchange(code string, mutate func(*OAuthTokenRequest)) (OAuthTokenResponse, error) {
	req := OAuthTokenRequest{GrantType: "authorization_code", Code: code, RedirectURI: oauthTestRedirect, ClientID: e.clientID, CodeVerifier: oauthTestVerifier, Resource: ""}
	if mutate != nil {
		mutate(&req)
	}
	return e.s.ExchangeOAuthCode(context.Background(), req)
}

func (e *oauthFlowEnv) connect(t *testing.T, resource string) OAuthTokenResponse {
	t.Helper()
	tr, err := e.exchange(e.code(t, resource, "tok_p"), nil)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	return tr
}

func (e *oauthFlowEnv) refresh(rt string) (OAuthTokenResponse, error) {
	return e.s.RefreshOAuthToken(context.Background(), OAuthTokenRequest{GrantType: "refresh_token", RefreshToken: rt, ClientID: e.clientID})
}

func (e *oauthFlowEnv) resolves(raw, resource string) bool {
	_, _, err := e.s.ResolveOAuthAccessToken(context.Background(), raw, resource)
	return err == nil
}

func oauthCode(err error) string {
	var oe *OAuthError
	if errors.As(err, &oe) {
		return oe.Code
	}
	return ""
}

func TestAuthorizeValidation(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	if id, err := e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp")); err != nil || len(id) < 32 {
		t.Fatalf("valid request = %q, %v", id, err)
	}
	q := e.query(oauthTestBase + "/mcp/ws")
	q.RedirectURI = "http://127.0.0.1:5555/cb" // loopback: the port is ignored
	q.Scope = ""                               // an absent scope is mcp
	if _, err := e.s.BeginOAuthAuthorization(ctx, q); err != nil {
		t.Fatalf("loopback other port, no scope = %v", err)
	}

	// Errors after the client and redirect_uri matched carry the redirect
	// (the gateway shows it as a link, never redirects automatically).
	redirected := map[string]struct {
		mutate func(*OAuthAuthorizeQuery)
		code   string
	}{
		"plain PKCE":         {func(q *OAuthAuthorizeQuery) { q.CodeChallengeMethod = "plain" }, "invalid_request"},
		"no PKCE":            {func(q *OAuthAuthorizeQuery) { q.CodeChallenge, q.CodeChallengeMethod = "", "" }, "invalid_request"},
		"short challenge":    {func(q *OAuthAuthorizeQuery) { q.CodeChallenge = "abc" }, "invalid_request"},
		"scope openid":       {func(q *OAuthAuthorizeQuery) { q.Scope = "openid" }, "invalid_scope"},
		"scope mcp openid":   {func(q *OAuthAuthorizeQuery) { q.Scope = "mcp openid" }, "invalid_scope"},
		"response_type":      {func(q *OAuthAuthorizeQuery) { q.ResponseType = "token" }, "unsupported_response_type"},
		"no state":           {func(q *OAuthAuthorizeQuery) { q.State = "" }, "invalid_request"},
		"resource elsewhere": {func(q *OAuthAuthorizeQuery) { q.Resource = "https://other.example/mcp" }, "invalid_target"},
		"unknown slug":       {func(q *OAuthAuthorizeQuery) { q.Resource = oauthTestBase + "/mcp/nope" }, "invalid_target"},
		"deeper path":        {func(q *OAuthAuthorizeQuery) { q.Resource = oauthTestBase + "/mcp/ws/x" }, "invalid_target"},
		"no resource":        {func(q *OAuthAuthorizeQuery) { q.Resource = "" }, "invalid_target"},
	}
	for name, c := range redirected {
		q := e.query(oauthTestBase + "/mcp")
		c.mutate(&q)
		_, err := e.s.BeginOAuthAuthorization(ctx, q)
		var oe *OAuthError
		if !errors.As(err, &oe) || oe.Code != c.code {
			t.Errorf("%s = %v; want OAuth error %s", name, err, c.code)
			continue
		}
		u, perr := url.Parse(oe.RedirectURL())
		if perr != nil || oe.RedirectURL() == "" {
			t.Errorf("%s: redirect %q", name, oe.RedirectURL())
			continue
		}
		qv := u.Query()
		if !strings.HasPrefix(oe.RedirectURL(), oauthTestRedirect+"?") || qv.Get("error") != c.code || qv.Get("iss") != oauthTestBase || qv.Get("state") != q.State {
			t.Errorf("%s: redirect = %q", name, oe.RedirectURL())
		}
	}

	notRedirected := map[string]func(*OAuthAuthorizeQuery){
		"unknown redirect_uri": func(q *OAuthAuthorizeQuery) { q.RedirectURI = "http://127.0.0.1:1234/other" },
		"no redirect_uri":      func(q *OAuthAuthorizeQuery) { q.RedirectURI = "" },
		"unknown client":       func(q *OAuthAuthorizeQuery) { q.ClientID = "oc_unknown" },
		"no client":            func(q *OAuthAuthorizeQuery) { q.ClientID = "" },
	}
	for name, mutate := range notRedirected {
		q := e.query(oauthTestBase + "/mcp")
		mutate(&q)
		_, err := e.s.BeginOAuthAuthorization(ctx, q)
		var oe *OAuthError
		if !errors.As(err, &oe) || oe.RedirectURL() != "" {
			t.Errorf("%s = %v; want an OAuth error that is not redirected", name, err)
		}
	}

	bare := NewService(ServiceDeps{Routes: routing.NewMemoryStore()})
	if _, err := bare.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp")); !errors.Is(err, ErrMcpPublicURLRequired) {
		t.Fatalf("no public URL = %v", err)
	}
}

func TestConsentFlow(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	id, err := e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp/ws"))
	if err != nil {
		t.Fatal(err)
	}
	dto, err := e.s.OAuthConsentRequest(ctx, oauthUser1, id)
	if err != nil {
		t.Fatal(err)
	}
	if dto.ClientName != "Cli" || dto.RedirectHost != "127.0.0.1" || dto.Resource != oauthTestBase+"/mcp/ws" || dto.ServerSlug != "ws" || dto.ClientID != e.clientID {
		t.Fatalf("dto = %+v", dto)
	}
	var ids []string
	for _, c := range dto.ParentTokens {
		ids = append(ids, c.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"tok_p", "tok_sel"}) {
		t.Fatalf("candidates = %v; want only the active user tokens with gateway:use and MCP access", ids)
	}

	// The request is bound to the user who opened it.
	user2 := auth.Token{UserID: "usr_2", Active: true, Scopes: []string{"gateway:use"}}
	if _, err := e.s.OAuthConsentRequest(ctx, user2, id); !errors.Is(err, ErrOAuthRequestNotFound) {
		t.Fatalf("other user view = %v", err)
	}
	if _, err := e.s.DecideOAuthConsent(ctx, user2, id, true, "tok_other"); !errors.Is(err, ErrOAuthRequestNotFound) {
		t.Fatalf("other user decide = %v", err)
	}
	// Only a portal session decides: an API token or a service principal cannot.
	for _, p := range []auth.Token{
		{ID: "tok_p", UserID: "usr_1", Active: true, Scopes: []string{"gateway:use"}},
		{ID: "tok_svc", ServiceID: "svc_1", Kind: "service", Active: true, Scopes: []string{"gateway:use"}},
	} {
		if _, err := e.s.DecideOAuthConsent(ctx, p, id, true, "tok_p"); !errors.Is(err, ErrPrincipalForbidden) {
			t.Fatalf("decide as %+v = %v", p, err)
		}
	}
	for _, bad := range []string{"tok_other", "tok_none", "tok_off", "tok_exp", "tok_svc", "tok_noscope", "", "nope"} {
		if _, err := e.s.DecideOAuthConsent(ctx, oauthUser1, id, true, bad); !errors.Is(err, ErrOAuthParentTokenInvalid) {
			t.Fatalf("parent %q = %v; want ErrOAuthParentTokenInvalid", bad, err)
		}
	}
	redirect, err := e.s.DecideOAuthConsent(ctx, oauthUser1, id, true, "tok_p")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(redirect)
	if q := u.Query(); !strings.HasPrefix(redirect, oauthTestRedirect+"?") || len(q.Get("code")) < 43 || q.Get("state") != "st-1" || q.Get("iss") != oauthTestBase {
		t.Fatalf("allow redirect = %q", redirect)
	}
	if _, err := e.s.DecideOAuthConsent(ctx, oauthUser1, id, true, "tok_p"); !errors.Is(err, ErrOAuthRequestNotFound) {
		t.Fatalf("second decision = %v; want the request gone", err)
	}

	id, _ = e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp"))
	redirect, err = e.s.DecideOAuthConsent(ctx, oauthUser1, id, false, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(redirect)
	if q := u.Query(); q.Get("error") != "access_denied" || q.Get("state") != "st-1" || q.Get("iss") != oauthTestBase || q.Has("code") {
		t.Fatalf("deny redirect = %q", redirect)
	}

	// A request expires after 10 minutes.
	id, _ = e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp"))
	e.now = e.now.Add(10*time.Minute + time.Second)
	if _, err := e.s.OAuthConsentRequest(ctx, oauthUser1, id); !errors.Is(err, ErrOAuthRequestNotFound) {
		t.Fatalf("expired request = %v", err)
	}
}

func TestPKCEAndCodeRules(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"

	bad := map[string]func(*OAuthTokenRequest){
		"wrong verifier":     func(r *OAuthTokenRequest) { r.CodeVerifier = oauthTestVerifier + "x" },
		"other redirect_uri": func(r *OAuthTokenRequest) { r.RedirectURI = "http://127.0.0.1:1234/other" },
		"other client_id":    func(r *OAuthTokenRequest) { r.ClientID = "oc_other" },
	}
	for name, mutate := range bad {
		if _, err := e.exchange(e.code(t, resource, "tok_p"), mutate); oauthCode(err) != "invalid_grant" {
			t.Errorf("%s = %v; want invalid_grant", name, err)
		}
	}
	// Another resource is invalid_target (RFC 8707 2.2).
	if _, err := e.exchange(e.code(t, resource, "tok_p"), func(r *OAuthTokenRequest) { r.Resource = oauthTestBase + "/mcp/ws" }); oauthCode(err) != "invalid_target" {
		t.Errorf("other resource = %v; want invalid_target", err)
	}
	if _, err := e.exchange(e.code(t, resource, "tok_p"), func(r *OAuthTokenRequest) { r.CodeVerifier = "" }); oauthCode(err) != "invalid_request" {
		t.Errorf("no verifier = %v; want invalid_request", err)
	}
	if _, err := e.exchange("unknown-code", nil); oauthCode(err) != "invalid_grant" {
		t.Errorf("unknown code = %v", err)
	}

	// The same resource given explicitly is accepted.
	if _, err := e.exchange(e.code(t, resource, "tok_p"), func(r *OAuthTokenRequest) { r.Resource = resource }); err != nil {
		t.Fatalf("explicit resource = %v", err)
	}

	// Reuse: the second exchange fails and revokes what the first issued.
	code := e.code(t, resource, "tok_p")
	tr, err := e.exchange(code, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tr.AccessToken, "opmcp_at_") || len(tr.AccessToken) != len("opmcp_at_")+43 ||
		!strings.HasPrefix(tr.RefreshToken, "opmcp_rt_") || len(tr.RefreshToken) != len("opmcp_rt_")+43 ||
		tr.TokenType != "Bearer" || tr.ExpiresIn != 3600 || tr.Scope != "mcp" {
		t.Fatalf("token response = %+v", tr)
	}
	if !e.resolves(tr.AccessToken, resource) {
		t.Fatal("fresh access token does not resolve")
	}
	before, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1)
	if _, err := e.exchange(code, nil); oauthCode(err) != "invalid_grant" {
		t.Fatalf("code reuse = %v", err)
	}
	if e.resolves(tr.AccessToken, resource) {
		t.Fatal("the access token of a reused code still resolves")
	}
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh after code reuse = %v", err)
	}
	after, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1)
	if len(after) != len(before)-1 {
		t.Fatalf("grants %d -> %d; want the reused code's grant deleted", len(before), len(after))
	}

	// Expiry: 60 s.
	code = e.code(t, resource, "tok_p")
	e.now = e.now.Add(61 * time.Second)
	if _, err := e.exchange(code, nil); oauthCode(err) != "invalid_grant" {
		t.Fatalf("expired code = %v", err)
	}

	// The parent is read live at the exchange.
	code = e.code(t, resource, "tok_p")
	setTokenStatus(t, e.dir, "tok_p", store.TokenStatusDisabled)
	if _, err := e.exchange(code, nil); oauthCode(err) != "invalid_grant" {
		t.Fatalf("disabled parent at exchange = %v", err)
	}
}

func setTokenStatus(t *testing.T, dir *MemoryDirectory, id, status string) {
	t.Helper()
	rec, err := dir.TokenByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = status
	if err := dir.UpdateTokenMetadata(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func setTokenMcpAccess(t *testing.T, dir *MemoryDirectory, id, access string) {
	t.Helper()
	rec, err := dir.TokenByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	rec.McpAccess = access
	if err := dir.UpdateTokenMetadata(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	first := e.connect(t, resource)

	if _, err := e.s.RefreshOAuthToken(context.Background(), OAuthTokenRequest{RefreshToken: first.RefreshToken, ClientID: "oc_other"}); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh by another client = %v", err)
	}
	if _, err := e.s.RefreshOAuthToken(context.Background(), OAuthTokenRequest{RefreshToken: first.RefreshToken, ClientID: e.clientID, Resource: oauthTestBase + "/mcp/ws"}); oauthCode(err) != "invalid_target" {
		t.Fatalf("refresh for another resource = %v, want invalid_target", err)
	}
	if _, err := e.refresh(first.AccessToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh with an access token = %v", err)
	}
	e.now = e.now.Add(time.Minute)
	second, err := e.refresh(first.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken || !strings.HasPrefix(second.RefreshToken, "opmcp_rt_") {
		t.Fatalf("refresh did not rotate: %+v", second)
	}
	if !e.resolves(second.AccessToken, resource) {
		t.Fatal("refreshed access token does not resolve")
	}
	// Reuse of the rotated refresh token revokes the whole grant.
	if _, err := e.refresh(first.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("reuse = %v", err)
	}
	for _, at := range []string{first.AccessToken, second.AccessToken} {
		if e.resolves(at, resource) {
			t.Fatal("an access token of the revoked grant still resolves")
		}
	}
	if _, err := e.refresh(second.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("the newest refresh token after reuse = %v", err)
	}
	if grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1); len(grants) != 0 {
		t.Fatalf("grants after reuse = %+v; want none", grants)
	}

	// Sliding 30 days: a refresh token unused for longer is expired.
	third := e.connect(t, resource)
	e.now = e.now.Add(719 * time.Hour)
	fourth, err := e.refresh(third.RefreshToken)
	if err != nil {
		t.Fatalf("refresh within 30 days = %v", err)
	}
	e.now = e.now.Add(721 * time.Hour)
	if _, err := e.refresh(fourth.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh after 30 days unused = %v", err)
	}
}

// TestDeadGrantIsSwept ties the daily dead-grant sweep to the service: a grant
// whose refresh token expired cannot be revived (the refresh is invalid_grant),
// so the sweep's rule, no token unexpired at now, removes it from the
// connected applications, while a grant refreshed meanwhile stays.
func TestDeadGrantIsSwept(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	resource := oauthTestBase + "/mcp"
	dead := e.connect(t, resource)
	e.now = e.now.Add(700 * time.Hour)
	kept := e.connect(t, resource)
	e.now = e.now.Add(21 * time.Hour) // dead's refresh token is now past its 30 days
	if _, err := e.refresh(dead.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh of the expired token = %v, want invalid_grant", err)
	}
	if grants, _ := e.s.MyOAuthGrants(ctx, oauthUser1); len(grants) != 2 {
		t.Fatalf("grants before the sweep = %d, want 2", len(grants))
	}
	if n, err := e.routes.PruneOAuthGrants(ctx, e.now, e.now.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want 1", n, err)
	}
	grants, err := e.s.MyOAuthGrants(ctx, oauthUser1)
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants after the sweep = %+v, %v; want the live one", grants, err)
	}
	if _, err := e.refresh(kept.RefreshToken); err != nil {
		t.Fatalf("the live grant's refresh after the sweep = %v", err)
	}
}

func TestOAuthTTLsConfigurable(t *testing.T) {
	e := newOAuthFlowEnv(t)
	e.s = NewService(ServiceDeps{Users: e.dir, Tokens: e.dir, Routes: e.routes, Clock: func() time.Time { return e.now }, OAuthAccessTTL: 90 * time.Second, OAuthRefreshTTL: 2 * time.Hour})
	e.s.SetMcpPublicURL(oauthTestBase)
	tr := e.connect(t, oauthTestBase+"/mcp")
	if tr.ExpiresIn != 90 {
		t.Fatalf("expires_in = %d", tr.ExpiresIn)
	}
	e.now = e.now.Add(91 * time.Second)
	if e.resolves(tr.AccessToken, oauthTestBase+"/mcp") {
		t.Fatal("access token valid after its lifetime")
	}
	e.now = e.now.Add(2 * time.Hour)
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh after its lifetime = %v", err)
	}
}

func TestResourceBinding(t *testing.T) {
	e := newOAuthFlowEnv(t)
	slugTok := e.connect(t, oauthTestBase+"/mcp/ws").AccessToken
	allTok := e.connect(t, oauthTestBase+"/mcp").AccessToken
	cases := []struct {
		tok, resource string
		want          bool
	}{
		{slugTok, oauthTestBase + "/mcp/ws", true},
		{slugTok, oauthTestBase + "/mcp", false},
		{slugTok, oauthTestBase + "/mcp/img", false},
		{allTok, oauthTestBase + "/mcp", true},
		{allTok, oauthTestBase + "/mcp/ws", true},
		{allTok, oauthTestBase + "/mcp/img", true},
		{allTok, oauthTestBase + "/mcp/ws/x", false},
		{allTok, "https://other.example/mcp", false},
		{allTok, oauthTestBase + "/mcpx", false},
		{"opmcp_at_unknown", oauthTestBase + "/mcp", false},
		{"secret-tok_p", oauthTestBase + "/mcp", false},
	}
	for _, c := range cases {
		if got := e.resolves(c.tok, c.resource); got != c.want {
			t.Errorf("resolve(%.14s…, %s) = %v; want %v", c.tok, c.resource, got, c.want)
		}
	}
	tok, oc, err := e.s.ResolveOAuthAccessToken(context.Background(), allTok, oauthTestBase+"/mcp")
	if err != nil || tok.ID != "tok_p" || tok.UserID != "usr_1" || tok.McpAccess != auth.McpAccessAll || !tok.HasScope("gateway:use") || oc.ClientID != e.clientID || oc.GrantID == "" {
		t.Fatalf("resolved = %+v %+v %v", tok, oc, err)
	}
	if _, _, err := e.s.ResolveOAuthAccessToken(context.Background(), "opmcp_at_unknown", oauthTestBase+"/mcp"); !errors.Is(err, auth.ErrBearerRefused) {
		t.Fatalf("unknown token = %v; want ErrBearerRefused", err)
	}
}

func TestParentTokenLocking(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	tr := e.connect(t, resource)
	setTokenStatus(t, e.dir, "tok_p", store.TokenStatusDisabled)
	if _, _, err := e.s.ResolveOAuthAccessToken(context.Background(), tr.AccessToken, resource); !errors.Is(err, auth.ErrBearerRefused) {
		t.Fatalf("disabled parent = %v", err)
	}
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh with a disabled parent = %v", err)
	}
	setTokenStatus(t, e.dir, "tok_p", store.TokenStatusActive)
	if !e.resolves(tr.AccessToken, resource) {
		t.Fatal("re-enabled parent does not resolve")
	}
	// Refresh applies the exchange's rule: a parent without MCP access refuses
	// it, without revoking the grant.
	setTokenMcpAccess(t, e.dir, "tok_p", auth.McpAccessNone)
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh with a parent without MCP access = %v", err)
	}
	setTokenMcpAccess(t, e.dir, "tok_p", auth.McpAccessAll)
	if tr2, err := e.refresh(tr.RefreshToken); err != nil {
		t.Fatalf("refresh after MCP access came back = %v", err)
	} else {
		tr = tr2
	}
	if err := e.s.DeleteToken(context.Background(), oauthUser1, "tok_p"); err != nil {
		t.Fatal(err)
	}
	if e.resolves(tr.AccessToken, resource) {
		t.Fatal("deleted parent still resolves")
	}
	if grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1); len(grants) != 0 {
		t.Fatalf("grants of a deleted parent = %+v", grants)
	}
}

func TestOAuthLastUsedTouched(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	g0, c0 := e.routes.touches()
	tr := e.connect(t, resource)
	g1, c1 := e.routes.touches()
	if g1 != g0+1 || c1 != c0+1 {
		t.Fatalf("exchange touches = grant %d client %d; want one each", g1-g0, c1-c0)
	}
	grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1)
	if len(grants) != 1 || !grants[0].LastUsedAt.Equal(e.now) {
		t.Fatalf("grant last used = %+v", grants)
	}
	// Within 10 minutes neither a refresh nor a use writes again.
	e.now = e.now.Add(time.Minute)
	tr, err := e.refresh(tr.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if !e.resolves(tr.AccessToken, resource) {
		t.Fatal("no resolve")
	}
	if g, c := e.routes.touches(); g != g1 || c != c1 {
		t.Fatalf("touches within 10 min = grant %d client %d; want none", g-g1, c-c1)
	}
	e.now = e.now.Add(10 * time.Minute)
	if _, err := e.refresh(tr.RefreshToken); err != nil {
		t.Fatal(err)
	}
	g2, c2 := e.routes.touches()
	if g2 != g1+1 || c2 != c1+1 {
		t.Fatalf("refresh after 10 min touches = grant %d client %d; want one each", g2-g1, c2-c1)
	}
	e.now = e.now.Add(11 * time.Minute)
	// tr was rotated above: presenting it again is reuse and clears the grant.
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("reuse = %v; want invalid_grant", err)
	}
	if grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1); len(grants) != 0 {
		t.Fatalf("grants after reuse = %+v; want none", grants)
	}
	tr3 := e.connect(t, resource)
	e.now = e.now.Add(11 * time.Minute)
	g3, _ := e.routes.touches()
	if !e.resolves(tr3.AccessToken, resource) {
		t.Fatal("no resolve")
	}
	if g, _ := e.routes.touches(); g != g3+1 {
		t.Fatalf("use after 10 min wrote %d grant touches; want 1", g-g3)
	}
	grants, _ = e.s.MyOAuthGrants(context.Background(), oauthUser1)
	if len(grants) != 1 || !grants[0].LastUsedAt.Equal(e.now) {
		t.Fatalf("grant last used after use = %+v (now %v)", grants, e.now)
	}
	client, err := e.routes.OAuthClient(context.Background(), e.clientID)
	if err != nil || !client.LastUsedAt.Equal(e.now) {
		t.Fatalf("client last used = %v, %v (now %v)", client.LastUsedAt, err, e.now)
	}
}

func TestRevoke(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	resource := oauthTestBase + "/mcp"
	tr := e.connect(t, resource)
	// A token presented by another client is not revoked (RFC 7009 2.1).
	if err := e.s.RevokeOAuthToken(ctx, tr.AccessToken, "oc_other"); err != nil {
		t.Fatal(err)
	}
	if !e.resolves(tr.AccessToken, resource) {
		t.Fatal("another client revoked the access token")
	}
	if err := e.s.RevokeOAuthToken(ctx, tr.AccessToken, e.clientID); err != nil {
		t.Fatal(err)
	}
	if e.resolves(tr.AccessToken, resource) {
		t.Fatal("revoked access token resolves")
	}
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh after revocation = %v", err)
	}
	for _, unknown := range []string{"opmcp_at_unknown", "opmcp_rt_unknown", "anything", ""} {
		if err := e.s.RevokeOAuthToken(ctx, unknown, ""); err != nil {
			t.Fatalf("revoke %q = %v; want nil", unknown, err)
		}
	}
	tr = e.connect(t, resource)
	if err := e.s.RevokeOAuthToken(ctx, tr.RefreshToken, ""); err != nil {
		t.Fatal(err)
	}
	if e.resolves(tr.AccessToken, resource) {
		t.Fatal("access token resolves after its refresh token was revoked")
	}
	if grants, _ := e.s.MyOAuthGrants(ctx, oauthUser1); len(grants) != 0 {
		t.Fatalf("grants after revocations = %+v", grants)
	}
}

func TestOAuthGrantViews(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	tr := e.connect(t, oauthTestBase+"/mcp/ws")
	grants, err := e.s.MyOAuthGrants(ctx, oauthUser1)
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants = %+v, %v", grants, err)
	}
	g := grants[0]
	if g.ClientName != "Cli" || g.ClientID != e.clientID || g.ParentTokenID != "tok_p" || g.ParentTokenName != "Parent" || g.Resource != oauthTestBase+"/mcp/ws" || g.RedirectHost != "127.0.0.1" || !g.CreatedAt.Equal(e.now) {
		t.Fatalf("grant = %+v", g)
	}
	user2 := auth.Token{UserID: "usr_2", Active: true, Scopes: []string{"gateway:use"}}
	if other, _ := e.s.MyOAuthGrants(ctx, user2); len(other) != 0 {
		t.Fatalf("other user's grants = %+v", other)
	}
	if err := e.s.DeleteMyOAuthGrant(ctx, user2, g.ID); !errors.Is(err, ErrOAuthGrantNotFound) {
		t.Fatalf("delete foreign grant = %v", err)
	}
	if list, err := e.s.TokenOAuthGrants(ctx, oauthUser1, "tok_p"); err != nil || len(list) != 1 || list[0].ID != g.ID {
		t.Fatalf("token grants = %+v, %v", list, err)
	}
	if _, err := e.s.TokenOAuthGrants(ctx, user2, "tok_p"); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("foreign token grants = %v", err)
	}
	admin := auth.Token{UserID: "usr_2", Active: true, Scopes: []string{"gateway:use", "admin"}}
	if counts, err := e.s.OAuthGrantCounts(ctx, admin); err != nil || counts["usr_1"] != 1 || counts["usr_2"] != 0 {
		t.Fatalf("counts = %v, %v", counts, err)
	}
	if _, err := e.s.OAuthGrantCounts(ctx, user2); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("counts as a user = %v", err)
	}
	if err := e.s.DeleteMyOAuthGrant(ctx, oauthUser1, g.ID); err != nil {
		t.Fatal(err)
	}
	if e.resolves(tr.AccessToken, oauthTestBase+"/mcp/ws") {
		t.Fatal("a disconnected grant's token resolves")
	}
}

func TestOAuthCodePersistsCIMDClient(t *testing.T) {
	ce := newCIMDEnv(t)
	e := newOAuthFlowEnv(t)
	e.s = NewService(ServiceDeps{Users: e.dir, Tokens: e.dir, Routes: e.routes, Clock: func() time.Time { return e.now }})
	e.s.SetMcpPublicURL(oauthTestBase)
	e.s.SetOAuthFetchOptions(ce.s.oauthFetchOptions)
	ctx := context.Background()
	q := e.query(oauthTestBase + "/mcp")
	q.ClientID, q.RedirectURI = ce.clients, "http://127.0.0.1:9/cb"
	id, err := e.s.BeginOAuthAuthorization(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.routes.OAuthClient(ctx, ce.clients); err == nil {
		t.Fatal("an unconsented client metadata document was stored")
	}
	if _, err := e.s.DecideOAuthConsent(ctx, oauthUser1, id, true, "tok_p"); err != nil {
		t.Fatal(err)
	}
	if c, err := e.routes.OAuthClient(ctx, ce.clients); err != nil || c.Kind != routing.OAuthClientCIMD {
		t.Fatalf("persisted client = %+v, %v", c, err)
	}
}

// TestConcurrentRefresh runs two refreshes of one token into the rotation at
// the same time: one wins, the loser answers invalid_grant (never a server
// error) and, as reuse, revokes the grant.
func TestConcurrentRefresh(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	tr := e.connect(t, resource)
	var arrived atomic.Int32
	both := make(chan struct{})
	e.routes.beforeRotate = func() {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(5 * time.Second):
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.refresh(tr.RefreshToken)
		}()
	}
	wg.Wait()
	if arrived.Load() != 2 {
		t.Fatalf("%d refreshes reached the rotation; want both", arrived.Load())
	}
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case oauthCode(err) != "invalid_grant":
			t.Fatalf("losing refresh = %v; want invalid_grant", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d refreshes won; want exactly 1 (%v)", won, errs)
	}
	if grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1); len(grants) != 0 {
		t.Fatalf("grants after a concurrent refresh = %+v; want the grant revoked", grants)
	}
}

// TestRefreshIssueFailureKeepsToken: the new tokens are stored before the
// presented refresh token is spent, so a failed issue leaves it usable.
func TestRefreshIssueFailureKeepsToken(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	tr := e.connect(t, resource)
	e.routes.insertTokenErr = errors.New("disk full")
	if _, err := e.refresh(tr.RefreshToken); err == nil || oauthCode(err) != "" {
		t.Fatalf("refresh with a failing store = %v; want a server error", err)
	}
	// A grant deleted meanwhile surfaces from the insert as ErrNotFound: that is
	// invalid_grant, not a server error.
	e.routes.insertTokenErr = store.ErrNotFound
	if _, err := e.refresh(tr.RefreshToken); oauthCode(err) != "invalid_grant" {
		t.Fatalf("refresh whose grant went away = %v; want invalid_grant", err)
	}
	e.routes.insertTokenErr = nil
	next, err := e.refresh(tr.RefreshToken)
	if err != nil {
		t.Fatalf("refresh after the failures = %v; the token must not be spent", err)
	}
	if !e.resolves(next.AccessToken, resource) {
		t.Fatal("refreshed access token does not resolve")
	}
}

// TestCodeReuseBeforeGrantExists: a second presentation of a code whose
// revocation runs before the first exchange created its grant still stops the
// first exchange from handing out tokens.
func TestCodeReuseBeforeGrantExists(t *testing.T) {
	e := newOAuthFlowEnv(t)
	resource := oauthTestBase + "/mcp"
	code := e.code(t, resource, "tok_p")
	var second error
	ran := false
	e.routes.beforeCreateGrant = func() {
		if ran {
			return
		}
		ran = true
		_, second = e.exchange(code, nil)
	}
	_, first := e.exchange(code, nil)
	if !ran || oauthCode(second) != "invalid_grant" {
		t.Fatalf("second presentation ran=%v = %v; want invalid_grant", ran, second)
	}
	if oauthCode(first) != "invalid_grant" {
		t.Fatalf("first exchange after a reuse = %v; want invalid_grant", first)
	}
	if grants, _ := e.s.MyOAuthGrants(context.Background(), oauthUser1); len(grants) != 0 {
		t.Fatalf("grants after the reuse race = %+v; want none", grants)
	}
}

func TestAuthorizeRateLimit(t *testing.T) {
	e := newOAuthFlowEnv(t)
	ctx := context.Background()
	for i := range oauthAuthorizePerHour {
		if _, err := e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp")); err != nil {
			t.Fatalf("request %d = %v", i+1, err)
		}
	}
	if _, err := e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp")); !errors.Is(err, ErrOAuthRateLimited) {
		t.Fatalf("request %d = %v; want ErrOAuthRateLimited", oauthAuthorizePerHour+1, err)
	}
	other := e.query(oauthTestBase + "/mcp")
	other.IP = "198.51.100.7"
	if _, err := e.s.BeginOAuthAuthorization(ctx, other); err != nil {
		t.Fatalf("another address = %v", err)
	}
	e.now = e.now.Add(time.Hour + time.Second)
	if _, err := e.s.BeginOAuthAuthorization(ctx, e.query(oauthTestBase+"/mcp")); err != nil {
		t.Fatalf("an hour later = %v", err)
	}
}

func TestPendingRequestEviction(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	fill := func(expired int) map[string]*oauthPending {
		m := make(map[string]*oauthPending, oauthPendingMax)
		for i := range oauthPendingMax {
			exp := now.Add(time.Duration(i+1) * time.Second)
			if i < expired {
				exp = now.Add(-time.Duration(i+1) * time.Second)
			}
			m[fmt.Sprintf("r%05d", i)] = &oauthPending{expires: exp}
		}
		return m
	}
	// The expired requests go first, and only they.
	m := fill(3)
	evictOAuthPending(m, now)
	if len(m) != oauthPendingMax-3 {
		t.Fatalf("after evicting expired = %d entries; want %d", len(m), oauthPendingMax-3)
	}
	for i := range 3 {
		if _, ok := m[fmt.Sprintf("r%05d", i)]; ok {
			t.Fatalf("expired request r%05d kept", i)
		}
	}
	// With none expired, the one expiring soonest makes room.
	m = fill(0)
	evictOAuthPending(m, now)
	if _, ok := m["r00000"]; ok || len(m) != oauthPendingMax-1 {
		t.Fatalf("after evicting the soonest = %d entries, r00000 kept=%v", len(m), ok)
	}

	// A request a user has opened on the consent page goes after every
	// unopened one, so a flood of requests nobody opens cannot evict it.
	m = fill(0)
	m["r00000"].userID = "usr_1"
	evictOAuthPending(m, now)
	if _, ok := m["r00000"]; !ok || len(m) != oauthPendingMax-1 {
		t.Fatalf("opened request evicted (%d entries)", len(m))
	}
	if _, ok := m["r00001"]; ok {
		t.Fatal("the soonest unopened request r00001 kept")
	}
	// Only when every request is opened does the soonest of them go.
	m = fill(0)
	for _, p := range m {
		p.userID = "usr_1"
	}
	evictOAuthPending(m, now)
	if _, ok := m["r00000"]; ok || len(m) != oauthPendingMax-1 {
		t.Fatalf("all opened: %d entries, r00000 kept=%v", len(m), ok)
	}

	// Through the authorization request: a full table still takes a new one.
	e := newOAuthFlowEnv(t)
	e.s.oauthFlow.pending = fill(0)
	id, err := e.s.BeginOAuthAuthorization(context.Background(), e.query(oauthTestBase+"/mcp"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.s.oauthFlow.pending[id]; !ok || len(e.s.oauthFlow.pending) != oauthPendingMax {
		t.Fatalf("full table: new request held=%v, %d entries", ok, len(e.s.oauthFlow.pending))
	}
}

// Each parent-token candidate says whether it can use the requested resource:
// a token whose effective MCP set lacks /mcp/<slug>'s server would connect and
// then meet 404 on every request, so the consent page can say so.
func TestConsentCandidatesCoverResource(t *testing.T) {
	m := newMcpFixture(t)
	a, b := m.grantTwo(t)
	all := m.newUserToken(t, CreateTokenRequest{Name: "all", McpAccess: sp("all")})
	sel := m.newUserToken(t, CreateTokenRequest{Name: "sel", McpAccess: sp("selected"), McpServerIDs: ssp(a.ID)})
	m.s.SetMcpPublicURL(oauthTestBase)
	c, err := m.s.RegisterOAuthClient(m.ctx, OAuthRegisterRequest{RedirectURIs: []string{oauthTestRedirect}}, "203.0.113.9")
	if err != nil {
		t.Fatal(err)
	}
	user := auth.Token{UserID: "usr_pdirect", Scopes: []string{"gateway:use"}}
	covers := func(resource string) map[string]bool {
		t.Helper()
		id, err := m.s.BeginOAuthAuthorization(m.ctx, OAuthAuthorizeQuery{
			ClientID: c.ClientID, RedirectURI: oauthTestRedirect, ResponseType: "code", Scope: "mcp", State: "st",
			CodeChallenge: oauthChallenge(oauthTestVerifier), CodeChallengeMethod: "S256", Resource: resource, IP: "203.0.113.9",
		})
		if err != nil {
			t.Fatalf("authorize %s: %v", resource, err)
		}
		dto, err := m.s.OAuthConsentRequest(m.ctx, user, id)
		if err != nil {
			t.Fatalf("consent %s: %v", resource, err)
		}
		out := map[string]bool{}
		for _, p := range dto.ParentTokens {
			out[p.ID] = p.CoversResource
		}
		return out
	}
	if got := covers(oauthTestBase + "/mcp/" + b.Slug); !got[all.ID] || got[sel.ID] {
		t.Fatalf("/mcp/%s covers = %v, want %s only", b.Slug, got, all.ID)
	}
	if got := covers(oauthTestBase + "/mcp/" + a.Slug); !got[all.ID] || !got[sel.ID] {
		t.Fatalf("/mcp/%s covers = %v, want both", a.Slug, got)
	}
	if got := covers(oauthTestBase + "/mcp"); !got[all.ID] || !got[sel.ID] {
		t.Fatalf("/mcp covers = %v, want both", got)
	}
}
