// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// The OAuth 2.1 authorization flow of the MCP authorization server (mcp-gateway.md §17.4
// to §17.7): the authorization request and consent, the token endpoint with
// PKCE and refresh rotation, revocation, and the resolution of an access token
// on /mcp*. A grant inherits live from the API token the user picked at
// consent (the parent token); its access token is valid only on /mcp*, and only
// the gateway's handleMCP resolves it.
const (
	// OAuthAccessTokenPrefix and OAuthRefreshTokenPrefix mark the two opaque
	// token kinds; each is followed by 43 base64url characters (32 random bytes).
	OAuthAccessTokenPrefix  = "opmcp_at_"
	OAuthRefreshTokenPrefix = "opmcp_rt_"

	// DefaultOAuthAccessTTL and DefaultOAuthRefreshTTL are the token lifetimes
	// without the env knobs; the refresh lifetime slides with every rotation.
	DefaultOAuthAccessTTL  = time.Hour
	DefaultOAuthRefreshTTL = 720 * time.Hour

	// oauthCodeTTL is the authorization code's lifetime, oauthRequestTTL how
	// long a pending authorization request waits for the consent.
	oauthCodeTTL    = 60 * time.Second
	oauthRequestTTL = 10 * time.Minute
	// oauthPendingMax bounds the pending requests (expired ones go first);
	// oauthAuthorizePerHour is the authorization requests one IP may start per
	// hour (the endpoint is unauthenticated).
	oauthPendingMax       = 10000
	oauthAuthorizePerHour = 120
	// oauthTouchEvery throttles the last-used writes to one per grant per ten
	// minutes; oauthTouchedMax bounds the throttle table.
	oauthTouchEvery = 10 * time.Minute
	oauthTouchedMax = 10000
	// oauthStateMax and oauthResourceMax bound the echoed parameters.
	oauthStateMax    = 1024
	oauthResourceMax = 2048
)

// The OAuth error codes the flow answers with (RFC 6749 4.1.2.1 and 5.2,
// RFC 8707).
const (
	OAuthErrInvalidRequest          = "invalid_request"
	OAuthErrInvalidClient           = "invalid_client"
	OAuthErrInvalidGrant            = "invalid_grant"
	OAuthErrUnsupportedGrantType    = "unsupported_grant_type"
	OAuthErrUnsupportedResponseType = "unsupported_response_type"
	OAuthErrInvalidScope            = "invalid_scope"
	OAuthErrInvalidTarget           = "invalid_target"
	OAuthErrAccessDenied            = "access_denied"
)

var (
	// ErrOAuthRequestNotFound is an unknown, expired, decided or foreign
	// pending authorization request (404).
	ErrOAuthRequestNotFound = errors.New("oauth.request_not_found")
	// ErrOAuthParentTokenInvalid is a consent naming a parent token that is not
	// one of the user's candidates (400).
	ErrOAuthParentTokenInvalid = errors.New("oauth.parent_token_invalid")
	// ErrOAuthGrantNotFound is an unknown or foreign grant (404).
	ErrOAuthGrantNotFound = errors.New("oauth.grant_not_found")
)

// OAuthError is an OAuth protocol error. An authorization-endpoint error found
// after the client and redirect_uri matched carries the redirect, which the
// gateway offers as a link the user clicks (never an automatic redirect before
// consent, RFC 9700 4.11.2); RedirectURL is empty when it must not go back at
// all (an unknown client or redirect_uri, RFC 6749 4.1.2.1).
type OAuthError struct {
	Code        string
	Description string
	redirectURI string
	state       string
	issuer      string
}

func (e *OAuthError) Error() string { return e.Code + ": " + e.Description }

// RedirectURL is the client's redirect URI carrying error, state and iss, or ""
// when the error must not go back to the client.
func (e *OAuthError) RedirectURL() string {
	if e.redirectURI == "" {
		return ""
	}
	params := url.Values{"error": {e.Code}, "error_description": {e.Description}, "iss": {e.issuer}}
	if e.state != "" {
		params.Set("state", e.state)
	}
	return withQuery(e.redirectURI, params)
}

func oauthErr(code, description string) *OAuthError {
	return &OAuthError{Code: code, Description: description}
}

// withQuery adds params to raw's query, keeping what it already carries.
func withQuery(raw string, params url.Values) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// OAuthAuthorizeQuery is the authorization request (GET /oauth/authorize) plus
// the client's address for the per-IP limits.
type OAuthAuthorizeQuery struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	Scope               string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	IP                  string
}

// OAuthParentTokenDTO is one parent-token candidate of the consent page.
type OAuthParentTokenDTO struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	McpAccess   string     `json:"mcp_access"`
	ProjectName string     `json:"project_name,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	// CoversResource reports whether the token's effective MCP set holds the
	// requested resource: the server of /mcp/<slug>, or any server for /mcp. A
	// token without it may still be chosen (its selection can change later),
	// but the connection meets 404 until it does.
	CoversResource bool `json:"covers_resource"`
}

// OAuthConsentDTO is what the consent page shows: the client, where it
// redirects, the resource (ServerSlug empty for the aggregate /mcp) and the
// user's parent-token candidates.
type OAuthConsentDTO struct {
	RequestID    string                `json:"request_id"`
	ClientID     string                `json:"client_id"`
	ClientName   string                `json:"client_name"`
	RedirectHost string                `json:"redirect_host"`
	Resource     string                `json:"resource"`
	ServerSlug   string                `json:"server_slug,omitempty"`
	ServerName   string                `json:"server_name,omitempty"`
	ParentTokens []OAuthParentTokenDTO `json:"parent_tokens"`
	ExpiresAt    time.Time             `json:"expires_at"`
}

// OAuthTokenRequest is a token endpoint request (form fields of POST
// /oauth/token).
type OAuthTokenRequest struct {
	GrantType    string
	Code         string
	RedirectURI  string
	ClientID     string
	CodeVerifier string
	RefreshToken string
	Resource     string
	Scope        string
}

// OAuthTokenResponse is the RFC 6749 5.1 token response.
type OAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// OAuthContext is what an OAuth access token adds to its parent token on /mcp*.
type OAuthContext struct {
	ClientID string
	GrantID  string
}

// OAuthGrantDTO is one connected application (a grant) as its user and the
// parent token's detail see it.
type OAuthGrantDTO struct {
	ID              string    `json:"id"`
	ClientID        string    `json:"client_id"`
	ClientName      string    `json:"client_name"`
	RedirectHost    string    `json:"redirect_host"`
	Resource        string    `json:"resource"`
	ParentTokenID   string    `json:"parent_token_id"`
	ParentTokenName string    `json:"parent_token_name"`
	CreatedAt       time.Time `json:"created_at"`
	LastUsedAt      time.Time `json:"last_used_at"`
}

// oauthPending is a validated authorization request waiting for the consent.
// userID binds it to the first user who opened it.
type oauthPending struct {
	client      routing.OAuthClient
	redirectURI string
	state       string
	challenge   string
	resource    string
	serverSlug  string
	serverName  string
	userID      string
	expires     time.Time
}

// oauthFlowState is the in-memory state of the flow. Its zero value is usable;
// the TTLs are zero for the defaults.
type oauthFlowState struct {
	accessTTL  time.Duration
	refreshTTL time.Duration

	mu      sync.Mutex
	pending map[string]*oauthPending
	touched map[string]time.Time
	// denyAddrs are the gateway's own listen addresses, which the client
	// metadata document fetch refuses (SetOAuthDenyAddrs); set before serving.
	denyAddrs []netip.Addr
	// registered are the times of the dynamic registrations of the last hour,
	// from all addresses (oauthRegisterGlobalPerHour); at most that many.
	registered []time.Time
	// ceilingWarned is set when a refusal by the global ceiling was logged and
	// cleared when a registration is accepted again, so one trip logs once.
	ceilingWarned bool
}

func (s *Service) oauthAccessTTL() time.Duration {
	if s.oauthFlow.accessTTL > 0 {
		return s.oauthFlow.accessTTL
	}
	return DefaultOAuthAccessTTL
}

func (s *Service) oauthRefreshTTL() time.Duration {
	if s.oauthFlow.refreshTTL > 0 {
		return s.oauthFlow.refreshTTL
	}
	return DefaultOAuthRefreshTTL
}

// oauthRandom is 32 random bytes, base64url without padding (43 characters).
func oauthRandom() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// oauthHash is how codes and tokens are stored: SHA-256, hex.
func oauthHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// oauthGrantID is the grant id the exchange of the code with codeHash creates.
// It is derived from the code, so a code presented twice finds the grant its
// first use created (RFC 6749 4.1.2).
func oauthGrantID(codeHash string) string {
	return "oag_" + oauthHash("grant:" + codeHash)[:32]
}

// isBase64URL reports whether s consists of base64url characters only.
func isBase64URL(s string) bool {
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// validCodeVerifier is RFC 7636 4.1: 43 to 128 unreserved characters.
func validCodeVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' || r == '~') {
			return false
		}
	}
	return true
}

// redirectHost is the part of a redirect URI the consent page shows: the host
// of an https URI, the loopback host (the port is ignored), or the scheme and
// host of a private-use URI.
func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "https":
		return u.Host
	case "http":
		return u.Hostname()
	default:
		if u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
		return u.Scheme + ":"
	}
}

// oauthResource checks resource against the public base: <base>/mcp, or
// <base>/mcp/<slug> of an existing server (its slug and name are returned).
// Anything else is invalid_target.
func (s *Service) oauthResource(ctx context.Context, base, resource string) (slug, name string, err error) {
	if resource == base+"/mcp" {
		return "", "", nil
	}
	rest, ok := strings.CutPrefix(resource, base+"/mcp/")
	if !ok || rest == "" || strings.ContainsAny(rest, "/?#%") || len(resource) > oauthResourceMax {
		return "", "", oauthErr(OAuthErrInvalidTarget, "resource must be "+base+"/mcp or "+base+"/mcp/<slug> of an existing server")
	}
	srv, err := s.routes.McpServerBySlug(ctx, rest)
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", "", oauthErr(OAuthErrInvalidTarget, "resource names no MCP server")
	}
	if err != nil {
		return "", "", err
	}
	return srv.Slug, srv.Name, nil
}

// BeginOAuthAuthorization validates an authorization request and holds it for
// the consent (10 min); it returns the request id the consent page reads. An
// unknown client or redirect_uri is an *OAuthError without a redirect; any
// other invalid parameter is an *OAuthError whose RedirectURL carries error,
// state and iss (shown as a link, see OAuthError). Without a public base URL it is ErrMcpPublicURLRequired; an IP
// over its limit (120 requests or 30 client document fetches an hour) is
// ErrOAuthRateLimited.
func (s *Service) BeginOAuthAuthorization(ctx context.Context, q OAuthAuthorizeQuery) (string, error) {
	base, err := s.mcpPublicBase()
	if err != nil {
		return "", err
	}
	now := s.clock()
	if !s.allowOAuthRate("authorize", q.IP, oauthAuthorizePerHour, now) {
		return "", ErrOAuthRateLimited
	}
	client, err := s.oauthAuthorizeClient(ctx, q)
	if err != nil {
		return "", err
	}
	// From here on errors may go back to the client (as a link the user follows).
	state := q.State
	if len(state) > oauthStateMax {
		state = ""
	}
	fail := func(code, description string) (string, error) {
		return "", &OAuthError{Code: code, Description: description, redirectURI: q.RedirectURI, state: state, issuer: base}
	}
	if code, description := oauthAuthorizeParamError(q); code != "" {
		return fail(code, description)
	}
	slug, name, err := s.oauthResource(ctx, base, q.Resource)
	var oe *OAuthError
	if errors.As(err, &oe) {
		return fail(oe.Code, oe.Description)
	}
	if err != nil {
		return "", err
	}
	id, err := oauthRandom()
	if err != nil {
		return "", err
	}
	s.holdOAuthPending(id, &oauthPending{
		client: client, redirectURI: q.RedirectURI, state: q.State, challenge: q.CodeChallenge,
		resource: q.Resource, serverSlug: slug, serverName: name, expires: now.Add(oauthRequestTTL),
	}, now)
	return id, nil
}

// oauthAuthorizeClient resolves an authorization request's client and checks
// its redirect_uri; its errors never go back to the client.
func (s *Service) oauthAuthorizeClient(ctx context.Context, q OAuthAuthorizeQuery) (routing.OAuthClient, error) {
	if q.ClientID == "" {
		return routing.OAuthClient{}, oauthErr(OAuthErrInvalidRequest, "client_id is required")
	}
	client, err := s.ResolveOAuthClient(ctx, q.ClientID, q.IP)
	switch {
	case errors.Is(err, ErrOAuthInvalidClient):
		return routing.OAuthClient{}, oauthErr(OAuthErrInvalidClient, "the client is unknown or its metadata document is not valid")
	case err != nil:
		return routing.OAuthClient{}, err
	}
	if q.RedirectURI == "" || !RedirectURIAllowed(client.RedirectURIs, q.RedirectURI) {
		return routing.OAuthClient{}, oauthErr(OAuthErrInvalidRequest, "redirect_uri is not registered for this client")
	}
	return client, nil
}

// oauthAuthorizeParamError is the first problem of an authorization request's
// response_type, state, PKCE and scope parameters as an error code and
// description; the code is "" when they are valid.
func oauthAuthorizeParamError(q OAuthAuthorizeQuery) (code, description string) {
	switch {
	case q.ResponseType != "code":
		return OAuthErrUnsupportedResponseType, "response_type must be code"
	case q.State == "" || len(q.State) > oauthStateMax:
		return OAuthErrInvalidRequest, "state is required (at most 1024 bytes)"
	case q.CodeChallengeMethod != "S256":
		return OAuthErrInvalidRequest, "PKCE with code_challenge_method S256 is required"
	case len(q.CodeChallenge) != 43 || !isBase64URL(q.CodeChallenge):
		return OAuthErrInvalidRequest, "code_challenge must be a base64url SHA-256 (43 characters)"
	}
	for _, sc := range strings.Fields(q.Scope) {
		if sc != oauthScope {
			return OAuthErrInvalidScope, "the only scope is mcp"
		}
	}
	return "", ""
}

// holdOAuthPending stores a validated request under id, making room first
// when the table is full.
func (s *Service) holdOAuthPending(id string, p *oauthPending, now time.Time) {
	f := &s.oauthFlow
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending == nil {
		f.pending = map[string]*oauthPending{}
	}
	if len(f.pending) >= oauthPendingMax {
		evictOAuthPending(f.pending, now)
	}
	f.pending[id] = p
}

// evictOAuthPending makes room for one request: the expired ones go first,
// then the ones expiring soonest, those no user has opened yet before any a
// user has opened (it sits on the consent page), so a flood of requests nobody
// opens cannot push a real login out.
func evictOAuthPending(pending map[string]*oauthPending, now time.Time) {
	for id, p := range pending {
		if !now.Before(p.expires) {
			delete(pending, id)
		}
	}
	if len(pending) < oauthPendingMax {
		return
	}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := pending[ids[i]], pending[ids[j]]
		if (a.userID == "") != (b.userID == "") {
			return a.userID == ""
		}
		return a.expires.Before(b.expires)
	})
	for _, id := range ids[:len(pending)-oauthPendingMax+1] {
		delete(pending, id)
	}
}

// oauthSessionUser refuses everything but a portal session of a user: an API
// token (it has an id) or a service principal cannot consent.
func oauthSessionUser(user auth.Token) error {
	if user.ID != "" || user.IsService() || user.UserID == "" || !hasGatewayUse(user) {
		return ErrPrincipalForbidden
	}
	return nil
}

// pendingFor returns the live request id for user, binding an unbound request
// to them; take removes it. Caller holds no lock.
func (s *Service) pendingFor(user auth.Token, requestID string, take bool) (oauthPending, error) {
	now := s.clock()
	f := &s.oauthFlow
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[requestID]
	if !ok || requestID == "" {
		return oauthPending{}, ErrOAuthRequestNotFound
	}
	if !now.Before(p.expires) {
		delete(f.pending, requestID)
		return oauthPending{}, ErrOAuthRequestNotFound
	}
	if p.userID != "" && p.userID != user.UserID {
		return oauthPending{}, ErrOAuthRequestNotFound
	}
	p.userID = user.UserID
	if take {
		delete(f.pending, requestID)
	}
	return *p, nil
}

// putBackPending restores a request taken by a decision that failed after the
// take (the user may pick another parent token).
func (s *Service) putBackPending(requestID string, p oauthPending) {
	f := &s.oauthFlow
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending == nil {
		f.pending = map[string]*oauthPending{}
	}
	if _, taken := f.pending[requestID]; !taken {
		f.pending[requestID] = &p
	}
}

// oauthCandidate reports whether record may be the parent of a user's grant:
// the user's own active, unexpired user token with gateway:use and MCP access.
func oauthCandidate(record store.TokenRecord, userID string, now time.Time) bool {
	if record.UserID != userID || record.UserID == "" || record.Kind == store.TokenKindService || record.Status != store.TokenStatusActive {
		return false
	}
	if record.ExpiresAt != nil && !record.ExpiresAt.After(now) {
		return false
	}
	if !hasGatewayUse(auth.Token{Scopes: parseScopes(record.Scopes)}) {
		return false
	}
	return auth.Token{McpAccess: record.McpAccess}.EffectiveMcpAccess() != auth.McpAccessNone
}

// oauthTokenCovers reports whether record's effective MCP set holds the
// server slug, or any server for the aggregate (empty slug).
func (s *Service) oauthTokenCovers(ctx context.Context, record store.TokenRecord, slug string) (bool, error) {
	servers, err := s.McpEffectiveServers(ctx, tokenMcpPrincipal(record), false)
	if err != nil {
		return false, err
	}
	if slug == "" {
		return len(servers) > 0, nil
	}
	return slices.ContainsFunc(servers, func(srv routing.McpServer) bool { return srv.Slug == slug }), nil
}

// OAuthConsentRequest returns the pending request for the consent page. Only a
// portal session of a user may read it (ErrPrincipalForbidden otherwise); the
// first user who reads it owns it, and an unknown, expired or foreign request
// is ErrOAuthRequestNotFound.
func (s *Service) OAuthConsentRequest(ctx context.Context, user auth.Token, requestID string) (OAuthConsentDTO, error) {
	if err := oauthSessionUser(user); err != nil {
		return OAuthConsentDTO{}, err
	}
	p, err := s.pendingFor(user, requestID, false)
	if err != nil {
		return OAuthConsentDTO{}, err
	}
	records, err := s.tokens.TokensByUser(ctx, user.UserID)
	if err != nil {
		return OAuthConsentDTO{}, err
	}
	now := s.clock()
	candidates := []OAuthParentTokenDTO{}
	for _, r := range records {
		if !oauthCandidate(r, user.UserID, now) {
			continue
		}
		covers, err := s.oauthTokenCovers(ctx, r, p.serverSlug)
		if err != nil {
			return OAuthConsentDTO{}, err
		}
		candidates = append(candidates, OAuthParentTokenDTO{
			ID: r.ID, Name: r.Name, McpAccess: r.McpAccess, ProjectName: s.resolveProjectName(ctx, r.ProjectID), ExpiresAt: r.ExpiresAt,
			CoversResource: covers,
		})
	}
	return OAuthConsentDTO{
		RequestID: requestID, ClientID: p.client.ClientID, ClientName: p.client.ClientName,
		RedirectHost: redirectHost(p.redirectURI), Resource: p.resource, ServerSlug: p.serverSlug, ServerName: p.serverName,
		ParentTokens: candidates, ExpiresAt: p.expires,
	}, nil
}

// DecideOAuthConsent answers the consent and returns the URL the browser goes
// to. Allow needs one of the user's candidates as parentTokenID
// (ErrOAuthParentTokenInvalid otherwise; the request stays open) and issues a
// single-use code valid for 60 s, redirecting with code, state and iss; it also
// persists the client. Deny redirects with access_denied, state and iss. Either
// way the request is gone afterwards.
func (s *Service) DecideOAuthConsent(ctx context.Context, user auth.Token, requestID string, allow bool, parentTokenID string) (string, error) {
	if err := oauthSessionUser(user); err != nil {
		return "", err
	}
	base, err := s.mcpPublicBase()
	if err != nil {
		return "", err
	}
	p, err := s.pendingFor(user, requestID, true)
	if err != nil {
		return "", err
	}
	if !allow {
		return withQuery(p.redirectURI, url.Values{"error": {OAuthErrAccessDenied}, "state": {p.state}, "iss": {base}}), nil
	}
	redirect, err := s.issueOAuthCode(ctx, user, p, base, parentTokenID)
	if err != nil {
		s.putBackPending(requestID, p)
		return "", err
	}
	return redirect, nil
}

func (s *Service) issueOAuthCode(ctx context.Context, user auth.Token, p oauthPending, base, parentTokenID string) (string, error) {
	now := s.clock()
	parentTokenID = strings.TrimSpace(parentTokenID)
	if parentTokenID == "" {
		return "", ErrOAuthParentTokenInvalid
	}
	record, err := s.tokens.TokenByID(ctx, parentTokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", ErrOAuthParentTokenInvalid
	}
	if err != nil {
		return "", err
	}
	if !oauthCandidate(record, user.UserID, now) {
		return "", ErrOAuthParentTokenInvalid
	}
	if err := s.PersistOAuthClient(ctx, p.client); err != nil {
		return "", err
	}
	code, err := oauthRandom()
	if err != nil {
		return "", err
	}
	if err := s.routes.InsertOAuthCode(ctx, routing.OAuthCode{
		CodeHash: oauthHash(code), UserID: user.UserID, ParentTokenID: record.ID, ClientID: p.client.ClientID,
		ClientName: p.client.ClientName, RedirectURI: p.redirectURI, Resource: p.resource, CodeChallenge: p.challenge,
		ExpiresAt: now.Add(oauthCodeTTL),
	}); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return "", ErrOAuthParentTokenInvalid
		}
		return "", err
	}
	return withQuery(p.redirectURI, url.Values{"code": {code}, "state": {p.state}, "iss": {base}}), nil
}

// errOAuthParentGone is a parent token that no longer exists.
var errOAuthParentGone = errors.New("oauth parent token gone")

// oauthParent reads the parent token live: it must exist (errOAuthParentGone),
// belong to userID and be an active, unexpired user token with gateway:use
// (auth.ErrBearerRefused otherwise). Any other error is a read that failed.
func (s *Service) oauthParent(ctx context.Context, userID, tokenID string) (auth.Token, error) {
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return auth.Token{}, errOAuthParentGone
	}
	if err != nil {
		return auth.Token{}, err
	}
	tok, ok := s.liveParentToken(ctx, record, userID)
	if !ok {
		return auth.Token{}, auth.ErrBearerRefused
	}
	return tok, nil
}

// liveParentToken is the validity check shared by every credential that acts as
// a parent API token (an OAuth grant, an agent run token): record must be an
// active, unexpired user token (not a service token) owned by userID and carry
// gateway:use. It returns the bearer principal of record, or false for any
// refusal; callers answer that as an unknown bearer.
func (s *Service) liveParentToken(ctx context.Context, record store.TokenRecord, userID string) (auth.Token, bool) {
	if record.UserID != userID || record.UserID == "" || record.Kind == store.TokenKindService || record.Status != store.TokenStatusActive ||
		(record.ExpiresAt != nil && !record.ExpiresAt.After(s.clock())) {
		return auth.Token{}, false
	}
	tok := s.authTokenFromRecord(ctx, record)
	if !hasGatewayUse(tok) {
		return auth.Token{}, false
	}
	return tok, true
}

// issueOAuthTokens stores a fresh access and refresh token of grant in family.
func (s *Service) issueOAuthTokens(ctx context.Context, grant routing.OAuthGrant, family string, now time.Time) (OAuthTokenResponse, error) {
	at, err := oauthRandom()
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	rt, err := oauthRandom()
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	at, rt = OAuthAccessTokenPrefix+at, OAuthRefreshTokenPrefix+rt
	for _, t := range []routing.OAuthToken{
		{TokenHash: oauthHash(at), Kind: routing.OAuthTokenAccess, GrantID: grant.ID, FamilyID: family, ClientID: grant.ClientID, Resource: grant.Resource, ExpiresAt: now.Add(s.oauthAccessTTL())},
		{TokenHash: oauthHash(rt), Kind: routing.OAuthTokenRefresh, GrantID: grant.ID, FamilyID: family, ClientID: grant.ClientID, Resource: grant.Resource, ExpiresAt: now.Add(s.oauthRefreshTTL())},
	} {
		if err := s.routes.InsertOAuthToken(ctx, t); err != nil {
			return OAuthTokenResponse{}, err
		}
	}
	return OAuthTokenResponse{
		AccessToken: at, TokenType: "Bearer", ExpiresIn: int64(s.oauthAccessTTL() / time.Second), RefreshToken: rt, Scope: oauthScope,
	}, nil
}

// revokeOAuthGrant revokes the family's tokens and deletes the grant (reuse
// detection, revocation, a gone parent). It is best effort: failures are
// logged, and the grant's tokens go with the grant in any case.
func (s *Service) revokeOAuthGrant(ctx context.Context, family, grantID string) {
	ctx = context.WithoutCancel(ctx)
	if family != "" {
		if err := s.routes.RevokeOAuthFamily(ctx, family); err != nil {
			slog.WarnContext(ctx, "oauth: revoking a token family failed", "error", err)
		}
	}
	if grantID != "" {
		if err := s.routes.DeleteOAuthGrant(ctx, grantID); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
			slog.WarnContext(ctx, "oauth: deleting a grant failed", "grant_id", grantID, "error", err)
		}
	}
}

// ExchangeOAuthCode is the authorization_code grant: the code (single use, 60
// s), the code_verifier against its S256 challenge, the same redirect_uri,
// client_id and resource (an absent resource is the code's), and a parent
// token that is still a valid candidate. It creates the grant and answers an
// access token (1 h) and a refresh token (30 days). A code presented twice
// revokes what its first use issued and deletes that grant. Every failure is
// an *OAuthError (invalid_request, invalid_grant, or invalid_target for another
// resource, RFC 8707 2.2) or a server error.
func (s *Service) ExchangeOAuthCode(ctx context.Context, req OAuthTokenRequest) (OAuthTokenResponse, error) {
	if _, err := s.mcpPublicBase(); err != nil {
		return OAuthTokenResponse{}, err
	}
	if err := checkOAuthExchangeRequest(req); err != nil {
		return OAuthTokenResponse{}, err
	}
	codeHash := oauthHash(req.Code)
	code, now, err := s.consumeOAuthExchangeCode(ctx, req, codeHash)
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	grant, err := s.createOAuthExchangeGrant(ctx, code, codeHash, now)
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	resp, err := s.issueOAuthTokens(ctx, grant, codeHash, now)
	if err != nil {
		s.revokeOAuthGrant(ctx, codeHash, grant.ID)
		if errors.Is(err, storeerr.ErrNotFound) {
			// The grant went away meanwhile (a second presentation of the code).
			return OAuthTokenResponse{}, errOAuthCodeInvalid()
		}
		return OAuthTokenResponse{}, err
	}
	if err := s.checkOAuthCodeNotReused(ctx, codeHash, grant.ID); err != nil {
		return OAuthTokenResponse{}, err
	}
	s.touchOAuthUse(ctx, grant.ID, grant.ClientID, now)
	return resp, nil
}

// errOAuthCodeInvalid is the exchange's invalid_grant.
func errOAuthCodeInvalid() error {
	return oauthErr(OAuthErrInvalidGrant, "the authorization code is invalid, expired or was issued to another request")
}

// checkOAuthExchangeRequest checks the exchange's required parameters and the
// verifier's form.
func checkOAuthExchangeRequest(req OAuthTokenRequest) error {
	if req.Code == "" || req.RedirectURI == "" || req.ClientID == "" || req.CodeVerifier == "" {
		return oauthErr(OAuthErrInvalidRequest, "code, redirect_uri, client_id and code_verifier are required")
	}
	if !validCodeVerifier(req.CodeVerifier) {
		return oauthErr(OAuthErrInvalidRequest, "code_verifier must be 43 to 128 unreserved characters")
	}
	return nil
}

// consumeOAuthExchangeCode spends the code and checks it against the request:
// unexpired, the same client_id, redirect_uri and resource, and the verifier
// against its challenge. A code presented twice revokes what its first use
// issued. It returns the code and the time the checks ran at.
func (s *Service) consumeOAuthExchangeCode(ctx context.Context, req OAuthTokenRequest, codeHash string) (routing.OAuthCode, time.Time, error) {
	code, err := s.routes.ConsumeOAuthCode(ctx, codeHash)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		return routing.OAuthCode{}, time.Time{}, errOAuthCodeInvalid()
	case errors.Is(err, storeerr.ErrConflict):
		s.revokeOAuthGrant(ctx, codeHash, oauthGrantID(codeHash))
		return routing.OAuthCode{}, time.Time{}, errOAuthCodeInvalid()
	case err != nil:
		return routing.OAuthCode{}, time.Time{}, err
	}
	now := s.clock()
	if !now.Before(code.ExpiresAt) || code.ClientID != req.ClientID || code.RedirectURI != req.RedirectURI {
		return routing.OAuthCode{}, time.Time{}, errOAuthCodeInvalid()
	}
	if req.Resource != "" && req.Resource != code.Resource {
		return routing.OAuthCode{}, time.Time{}, oauthErr(OAuthErrInvalidTarget, "resource is not the one the code was issued for")
	}
	if subtle.ConstantTimeCompare([]byte(oauthChallengeOf(req.CodeVerifier)), []byte(code.CodeChallenge)) != 1 {
		return routing.OAuthCode{}, time.Time{}, errOAuthCodeInvalid()
	}
	return code, now, nil
}

// createOAuthExchangeGrant creates the code's grant once its parent token is
// still a valid candidate.
func (s *Service) createOAuthExchangeGrant(ctx context.Context, code routing.OAuthCode, codeHash string, now time.Time) (routing.OAuthGrant, error) {
	record, err := s.tokens.TokenByID(ctx, code.ParentTokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.OAuthGrant{}, errOAuthCodeInvalid()
	}
	if err != nil {
		return routing.OAuthGrant{}, err
	}
	if !oauthCandidate(record, code.UserID, now) {
		return routing.OAuthGrant{}, errOAuthCodeInvalid()
	}
	grant, err := s.routes.CreateOAuthGrant(ctx, routing.OAuthGrant{
		ID: oauthGrantID(codeHash), UserID: code.UserID, ParentTokenID: code.ParentTokenID, ClientID: code.ClientID,
		ClientName: code.ClientName, Resource: code.Resource, CreatedAt: now, LastUsedAt: now,
	})
	if errors.Is(err, storeerr.ErrNotFound) || errors.Is(err, storeerr.ErrConflict) {
		return routing.OAuthGrant{}, errOAuthCodeInvalid()
	}
	return grant, err
}

// checkOAuthCodeNotReused re-reads the code after the tokens were stored. A
// second presentation of the code may have run its revocation before this
// grant existed. It marks the code reused before it revokes, so either the
// mark is visible here or its revocation comes after the tokens were stored
// and catches them. Either failure revokes the new grant.
func (s *Service) checkOAuthCodeNotReused(ctx context.Context, codeHash, grantID string) error {
	switch again, err := s.routes.OAuthCode(ctx, codeHash); {
	case err == nil && again.Reused:
		s.revokeOAuthGrant(ctx, codeHash, grantID)
		return errOAuthCodeInvalid()
	case err != nil && !errors.Is(err, storeerr.ErrNotFound):
		s.revokeOAuthGrant(ctx, codeHash, grantID)
		return err
	}
	return nil
}

// oauthChallengeOf is the S256 challenge of a verifier.
func oauthChallengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// RefreshOAuthToken is the refresh_token grant: the refresh token must be
// unexpired, unrevoked and the client's, for the same resource (when given),
// with a parent token that is still a valid candidate (the exchange's rule). It
// is rotated: the answer carries a new access and refresh token (30 days from
// now), and the presented one is spent. The new tokens are stored before the
// presented one is spent, so a failure to issue leaves the client its refresh
// token. Presenting a spent refresh token again, or losing a concurrent
// refresh of the same token, revokes every token of the grant and deletes it
// (reuse detection). Failures are *OAuthError invalid_request, invalid_grant
// or invalid_target (another resource), or a server error.
func (s *Service) RefreshOAuthToken(ctx context.Context, req OAuthTokenRequest) (OAuthTokenResponse, error) {
	if _, err := s.mcpPublicBase(); err != nil {
		return OAuthTokenResponse{}, err
	}
	if err := checkOAuthRefreshRequest(req); err != nil {
		return OAuthTokenResponse{}, err
	}
	hash := oauthHash(req.RefreshToken)
	tok, now, err := s.refreshableOAuthToken(ctx, req, hash)
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	grant, err := s.oauthRefreshGrant(ctx, tok, now)
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	resp, err := s.issueOAuthTokens(ctx, grant, tok.FamilyID, now)
	if errors.Is(err, storeerr.ErrNotFound) {
		// The grant was deleted meanwhile (revoked, reused, parent gone).
		return OAuthTokenResponse{}, errOAuthRefreshInvalid()
	}
	if err != nil {
		return OAuthTokenResponse{}, err
	}
	if err := s.spendOAuthRefreshToken(ctx, hash, tok, now); err != nil {
		return OAuthTokenResponse{}, err
	}
	s.touchOAuthUse(ctx, grant.ID, grant.ClientID, now)
	return resp, nil
}

// errOAuthRefreshInvalid is the refresh grant's invalid_grant.
func errOAuthRefreshInvalid() error {
	return oauthErr(OAuthErrInvalidGrant, "the refresh token is invalid, expired or revoked")
}

// checkOAuthRefreshRequest checks the refresh grant's required parameters,
// its scope and the refresh token's prefix.
func checkOAuthRefreshRequest(req OAuthTokenRequest) error {
	if req.RefreshToken == "" || req.ClientID == "" {
		return oauthErr(OAuthErrInvalidRequest, "refresh_token and client_id are required")
	}
	for _, sc := range strings.Fields(req.Scope) {
		if sc != oauthScope {
			return oauthErr(OAuthErrInvalidScope, "the only scope is mcp")
		}
	}
	if !strings.HasPrefix(req.RefreshToken, OAuthRefreshTokenPrefix) {
		return errOAuthRefreshInvalid()
	}
	return nil
}

// refreshableOAuthToken reads the presented refresh token and checks it:
// a refresh token, unrevoked, the client's, unexpired and for the same
// resource (when given). A spent one is reuse: its grant goes. It returns the
// token and the time the checks ran at.
func (s *Service) refreshableOAuthToken(ctx context.Context, req OAuthTokenRequest, hash string) (routing.OAuthToken, time.Time, error) {
	tok, err := s.routes.OAuthTokenByHash(ctx, hash)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.OAuthToken{}, time.Time{}, errOAuthRefreshInvalid()
	}
	if err != nil {
		return routing.OAuthToken{}, time.Time{}, err
	}
	now := s.clock()
	if tok.Kind != routing.OAuthTokenRefresh || tok.Revoked || tok.ClientID != req.ClientID {
		return routing.OAuthToken{}, time.Time{}, errOAuthRefreshInvalid()
	}
	if tok.RotatedAt != nil {
		s.revokeOAuthGrant(ctx, tok.FamilyID, tok.GrantID)
		return routing.OAuthToken{}, time.Time{}, errOAuthRefreshInvalid()
	}
	if !now.Before(tok.ExpiresAt) {
		return routing.OAuthToken{}, time.Time{}, errOAuthRefreshInvalid()
	}
	if req.Resource != "" && req.Resource != tok.Resource {
		return routing.OAuthToken{}, time.Time{}, oauthErr(OAuthErrInvalidTarget, "resource is not the one the refresh token was issued for")
	}
	return tok, now, nil
}

// oauthRefreshGrant reads the token's grant and checks its parent token is
// still a valid candidate; a deleted parent takes the grant with it.
func (s *Service) oauthRefreshGrant(ctx context.Context, tok routing.OAuthToken, now time.Time) (routing.OAuthGrant, error) {
	grant, err := s.routes.OAuthGrant(ctx, tok.GrantID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.OAuthGrant{}, errOAuthRefreshInvalid()
	}
	if err != nil {
		return routing.OAuthGrant{}, err
	}
	record, err := s.tokens.TokenByID(ctx, grant.ParentTokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		s.revokeOAuthGrant(ctx, tok.FamilyID, grant.ID)
		return routing.OAuthGrant{}, errOAuthRefreshInvalid()
	}
	if err != nil {
		return routing.OAuthGrant{}, err
	}
	if !oauthCandidate(record, grant.UserID, now) {
		return routing.OAuthGrant{}, errOAuthRefreshInvalid()
	}
	return grant, nil
}

// spendOAuthRefreshToken rotates the presented token once the new tokens are
// stored.
func (s *Service) spendOAuthRefreshToken(ctx context.Context, hash string, tok routing.OAuthToken, now time.Time) error {
	switch err := s.routes.RotateOAuthToken(ctx, hash, now); {
	case errors.Is(err, storeerr.ErrConflict):
		// A concurrent refresh spent the token first: that is reuse too. The
		// grant goes, and the tokens just stored with it.
		s.revokeOAuthGrant(ctx, tok.FamilyID, tok.GrantID)
		return errOAuthRefreshInvalid()
	case errors.Is(err, storeerr.ErrNotFound):
		// The token went with its grant meanwhile; so did the new tokens.
		return errOAuthRefreshInvalid()
	case err != nil:
		// The presented token is not spent and stays usable; the tokens just
		// stored were never handed out and expire unused.
		return err
	}
	return nil
}

// RevokeOAuthToken is RFC 7009 revocation: revoking an access or a refresh
// token disconnects its grant (every token of the grant stops working, the
// grant is deleted). An unknown token, or one issued to another client than a
// given clientID, is left alone and is not an error (the endpoint always
// answers 200, RFC 7009 2.1 and 2.2). The token kind needs no hint: the prefix
// says it.
func (s *Service) RevokeOAuthToken(ctx context.Context, token, clientID string) error {
	if !strings.HasPrefix(token, OAuthAccessTokenPrefix) && !strings.HasPrefix(token, OAuthRefreshTokenPrefix) {
		return nil
	}
	tok, err := s.routes.OAuthTokenByHash(ctx, oauthHash(token))
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if clientID != "" && clientID != tok.ClientID {
		return nil
	}
	s.revokeOAuthGrant(ctx, tok.FamilyID, tok.GrantID)
	return nil
}

// oauthResourceCovers reports whether a token for tokenResource is valid on a
// request to requestResource: the same resource, or a token for <base>/mcp on
// <base>/mcp/<slug>. requestResource must itself be <base>/mcp or
// <base>/mcp/<slug>.
func oauthResourceCovers(base, tokenResource, requestResource string) bool {
	all := base + "/mcp"
	if requestResource != all {
		slug, ok := strings.CutPrefix(requestResource, all+"/")
		if !ok || slug == "" || strings.ContainsAny(slug, "/?#") {
			return false
		}
	}
	return tokenResource == requestResource || tokenResource == all
}

// ResolveOAuthAccessToken resolves an OAuth access token presented on /mcp*
// for requestResource (<base>/mcp or <base>/mcp/<slug>) to the parent token,
// read live, and the client and grant it came through. A token for
// /mcp/<slug> is valid only there, one for /mcp everywhere under it. An
// unknown, expired, revoked or misbound token, a gone grant, or a parent that
// is disabled, expired or deleted (its grant is then deleted) is
// auth.ErrBearerRefused; any other error is a read that failed. Only the
// gateway's /mcp handler calls it: an OAuth token is never a credential
// anywhere else.
func (s *Service) ResolveOAuthAccessToken(ctx context.Context, raw, requestResource string) (auth.Token, OAuthContext, error) {
	if !strings.HasPrefix(raw, OAuthAccessTokenPrefix) {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	base, err := s.mcpPublicBase()
	if err != nil {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	tok, err := s.routes.OAuthTokenByHash(ctx, oauthHash(raw))
	if errors.Is(err, storeerr.ErrNotFound) {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	if err != nil {
		return auth.Token{}, OAuthContext{}, err
	}
	now := s.clock()
	if tok.Kind != routing.OAuthTokenAccess || tok.Revoked || !now.Before(tok.ExpiresAt) || !oauthResourceCovers(base, tok.Resource, requestResource) {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	grant, err := s.routes.OAuthGrant(ctx, tok.GrantID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	if err != nil {
		return auth.Token{}, OAuthContext{}, err
	}
	if grant.ClientID != tok.ClientID {
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	}
	parent, err := s.oauthParent(ctx, grant.UserID, grant.ParentTokenID)
	switch {
	case errors.Is(err, errOAuthParentGone):
		s.revokeOAuthGrant(ctx, tok.FamilyID, grant.ID)
		return auth.Token{}, OAuthContext{}, auth.ErrBearerRefused
	case err != nil:
		return auth.Token{}, OAuthContext{}, err
	}
	s.touchOAuthUse(ctx, grant.ID, grant.ClientID, now)
	return parent, OAuthContext{ClientID: grant.ClientID, GrantID: grant.ID}, nil
}

// touchOAuthUse writes the grant's and the client's last use, at most once per
// grant per ten minutes (the 30-day client sweep and the portal read it).
// Failures are logged.
func (s *Service) touchOAuthUse(ctx context.Context, grantID, clientID string, now time.Time) {
	if !s.oauthFlow.claimTouch(grantID, now) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.routes.TouchOAuthGrant(ctx, grantID, now); err != nil {
		slog.WarnContext(ctx, "oauth: recording a grant's use failed", "grant_id", grantID, "error", err)
	}
	if err := s.routes.TouchOAuthClient(ctx, clientID, now); err != nil {
		slog.WarnContext(ctx, "oauth: recording a client's use failed", "error", err)
	}
}

// claimTouch reports whether the grant's use is due to be written (none in
// the last oauthTouchEvery) and, if so, records now as its last write.
func (f *oauthFlowState) claimTouch(grantID string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if last, ok := f.touched[grantID]; ok && now.Sub(last) < oauthTouchEvery && !now.Before(last) {
		return false
	}
	if f.touched == nil {
		f.touched = map[string]time.Time{}
	}
	if _, known := f.touched[grantID]; !known && len(f.touched) >= oauthTouchedMax {
		pruneOAuthTouched(f.touched, now)
	}
	f.touched[grantID] = now
	return true
}

// pruneOAuthTouched makes room in a full touch table: the entries older than
// oauthTouchEvery go first, then arbitrary ones until it is below the cap.
func pruneOAuthTouched(touched map[string]time.Time, now time.Time) {
	for id, at := range touched {
		if now.Sub(at) >= oauthTouchEvery {
			delete(touched, id)
		}
	}
	for id := range touched {
		if len(touched) < oauthTouchedMax {
			break
		}
		delete(touched, id)
	}
}

// deleteOAuthGrantsOfToken deletes the grants inheriting from a deleted token
// (best effort; the SQL stores cascade them anyway).
func (s *Service) deleteOAuthGrantsOfToken(ctx context.Context, tokenID string) {
	if s.routes == nil {
		return
	}
	grants, err := s.routes.OAuthGrantsByParentToken(ctx, tokenID)
	if err != nil {
		slog.WarnContext(ctx, "oauth: listing a deleted token's grants failed", "error", err)
		return
	}
	for _, g := range grants {
		s.revokeOAuthGrant(ctx, "", g.ID)
	}
}

// oauthGrantDTOs renders grants with their parent token names (from the
// user's tokens) and the client's redirect host.
func (s *Service) oauthGrantDTOs(ctx context.Context, userID string, grants []routing.OAuthGrant) ([]OAuthGrantDTO, error) {
	names := map[string]string{}
	if len(grants) > 0 {
		records, err := s.tokens.TokensByUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		for _, r := range records {
			names[r.ID] = r.Name
		}
	}
	hosts := map[string]string{}
	out := make([]OAuthGrantDTO, 0, len(grants))
	for _, g := range grants {
		host, seen := hosts[g.ClientID]
		if !seen {
			if c, err := s.routes.OAuthClient(ctx, g.ClientID); err == nil && len(c.RedirectURIs) > 0 {
				host = redirectHost(c.RedirectURIs[0])
			} else if err != nil && !errors.Is(err, storeerr.ErrNotFound) {
				return nil, err
			}
			hosts[g.ClientID] = host
		}
		out = append(out, OAuthGrantDTO{
			ID: g.ID, ClientID: g.ClientID, ClientName: g.ClientName, RedirectHost: host, Resource: g.Resource,
			ParentTokenID: g.ParentTokenID, ParentTokenName: names[g.ParentTokenID], CreatedAt: g.CreatedAt, LastUsedAt: g.LastUsedAt,
		})
	}
	return out, nil
}

// MyOAuthGrants lists the caller's connected applications, newest first.
func (s *Service) MyOAuthGrants(ctx context.Context, user auth.Token) ([]OAuthGrantDTO, error) {
	if user.IsService() || user.UserID == "" {
		return nil, ErrPrincipalForbidden
	}
	grants, err := s.routes.OAuthGrantsByUser(ctx, user.UserID)
	if err != nil {
		return nil, err
	}
	return s.oauthGrantDTOs(ctx, user.UserID, grants)
}

// DeleteMyOAuthGrant disconnects one of the caller's applications: the grant
// and its tokens are deleted. A foreign or unknown grant is
// ErrOAuthGrantNotFound.
func (s *Service) DeleteMyOAuthGrant(ctx context.Context, user auth.Token, id string) error {
	if user.IsService() || user.UserID == "" {
		return ErrPrincipalForbidden
	}
	g, err := s.routes.OAuthGrant(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && g.UserID != user.UserID) {
		return ErrOAuthGrantNotFound
	}
	if err != nil {
		return err
	}
	if err := s.routes.DeleteOAuthGrant(ctx, g.ID); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrOAuthGrantNotFound
		}
		return err
	}
	return nil
}

// TokenOAuthGrants lists the connections inheriting from one of the caller's
// tokens; a foreign or unknown token is ErrTokenNotFound (no admin reads
// another user's tokens).
func (s *Service) TokenOAuthGrants(ctx context.Context, p auth.Token, tokenID string) ([]OAuthGrantDTO, error) {
	record, err := s.tokens.TokenByID(ctx, strings.TrimSpace(tokenID))
	if err != nil || record.UserID == "" || record.UserID != p.UserID {
		return nil, ErrTokenNotFound
	}
	grants, err := s.routes.OAuthGrantsByParentToken(ctx, record.ID)
	if err != nil {
		return nil, err
	}
	return s.oauthGrantDTOs(ctx, p.UserID, grants)
}

// OAuthGrantCounts is the number of connected applications per user id, for
// the admin user list (admins see only the count). Non-admins are refused.
func (s *Service) OAuthGrantCounts(ctx context.Context, principal auth.Token) (map[string]int, error) {
	if !isAdmin(principal) {
		return nil, ErrPrincipalForbidden
	}
	return s.routes.OAuthGrantCountsByUser(ctx)
}
