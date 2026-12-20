// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// OAuth client handling of the MCP authorization server (mcp-gateway.md §17.1 and §17.2):
// the discovery documents, dynamic client registration (RFC 7591) and client ID
// metadata documents.
const (
	// oauthScope is the only scope the authorization server knows.
	oauthScope = "mcp"
	// oauthRegisterPerHour is the dynamic registrations one IP may make per hour.
	oauthRegisterPerHour = 20
	// oauthRegisterGlobalPerHour is the dynamic registrations all addresses
	// together may make per hour: the per-IP limit alone does not bound the
	// table against many networks. Clients identified by a metadata document
	// do not register and are not affected.
	oauthRegisterGlobalPerHour = 200
	// oauthRegisterWindow is the registration rate window.
	oauthRegisterWindow = time.Hour
	// oauthRegisterIPCap bounds the rate table; expired entries go first.
	oauthRegisterIPCap = 10000
	// oauthClientDocTTL is how long a fetched client metadata document is reused.
	oauthClientDocTTL = time.Hour
	// oauthClientDocTimeout and oauthClientDocMaxBytes bound the fetch (mcp-gateway.md §17.2).
	oauthClientDocTimeout  = 5 * time.Second
	oauthClientDocMaxBytes = 64 << 10
	// oauthMaxRedirectURIs and oauthMaxRedirectURILen bound what a client may register.
	oauthMaxRedirectURIs   = 20
	oauthMaxRedirectURILen = 2048
	oauthClientNameMax     = 120
	// oauthFetchPerHour is the client metadata document fetches one IP may cause
	// per hour (cache hits do not count); oauthDocCacheMax bounds the in-memory
	// cache of fetched documents.
	oauthFetchPerHour      = 30
	oauthDocCacheMax       = 256
	oauthDefaultClientName = "MCP client"
)

var (
	// ErrOAuthRateLimited refuses a dynamic client registration over the per-IP
	// rate (429).
	ErrOAuthRateLimited = errors.New("oauth.rate_limited")
	// ErrOAuthInvalidRedirectURI is RFC 7591's invalid_redirect_uri.
	ErrOAuthInvalidRedirectURI = errors.New("invalid_redirect_uri")
	// ErrOAuthInvalidClientMetadata is RFC 7591's invalid_client_metadata.
	ErrOAuthInvalidClientMetadata = errors.New("invalid_client_metadata")
	// ErrOAuthInvalidClient is an unknown client or a client metadata document
	// that cannot be fetched or does not validate (invalid_client).
	ErrOAuthInvalidClient = errors.New("invalid_client")
)

// OAuthProtectedResourceDTO is the protected-resource metadata of RFC 9728.
type OAuthProtectedResourceDTO struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// OAuthServerMetadataDTO is the authorization-server metadata of RFC 8414.
type OAuthServerMetadataDTO struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint"`
	RevocationEndpoint                         string   `json:"revocation_endpoint"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
}

// OAuthRegisterRequest is the RFC 7591 client metadata the gateway reads.
type OAuthRegisterRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// OAuthClientDTO is the RFC 7591 registration response.
type OAuthClientDTO struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// SetOAuthFetchOptions is the test seam of the client metadata fetch: tests pass
// a function that relaxes the options to a loopback TLS server (safefetchtest).
// It is nil in production.
func (s *Service) SetOAuthFetchOptions(f func(safefetch.Options) safefetch.Options) {
	s.oauthFetchOptions = f
}

// SetOAuthDenyAddrs sets the addresses the client metadata document fetch
// refuses even though they are public: the gateway's own listeners
// (safefetch.OwnAddrs), the list web_fetch refuses too. Call it before serving.
func (s *Service) SetOAuthDenyAddrs(addrs []netip.Addr) {
	s.oauthFlow.denyAddrs = slices.Clone(addrs)
}

// SetOAuthListenAddrs sets the deny list from the gateway's listen addresses
// (host:port), resolved by safefetch.OwnAddrs like web_fetch's list.
func (s *Service) SetOAuthListenAddrs(listenAddrs []string) {
	s.SetOAuthDenyAddrs(safefetch.OwnAddrs(listenAddrs))
}

// OAuthProtectedResource answers the protected-resource metadata of /mcp (empty
// slug) or of /mcp/<slug>. Any well-formed slug is answered without a lookup,
// so the public metadata cannot tell which servers exist (/mcp/<slug> answers
// one 404 for an unknown, disabled and ungranted slug alike); a malformed one
// (a slash, '?', '#' or '%', or a resource over 2048 bytes) is
// ErrMcpServerNotFound.
func (s *Service) OAuthProtectedResource(_ context.Context, slug string) (OAuthProtectedResourceDTO, error) {
	base, err := s.mcpPublicBase()
	if err != nil {
		return OAuthProtectedResourceDTO{}, err
	}
	resource := base + "/mcp"
	if slug != "" {
		resource += "/" + slug
		if strings.ContainsAny(slug, "/?#%") || len(resource) > oauthResourceMax {
			return OAuthProtectedResourceDTO{}, ErrMcpServerNotFound
		}
	}
	return OAuthProtectedResourceDTO{
		Resource:               resource,
		AuthorizationServers:   []string{base},
		ScopesSupported:        []string{oauthScope},
		BearerMethodsSupported: []string{"header"},
	}, nil
}

// OAuthAuthorizationServer answers the authorization-server metadata.
func (s *Service) OAuthAuthorizationServer(context.Context) (OAuthServerMetadataDTO, error) {
	base, err := s.mcpPublicBase()
	if err != nil {
		return OAuthServerMetadataDTO{}, err
	}
	return OAuthServerMetadataDTO{
		Issuer:                                     base,
		AuthorizationEndpoint:                      base + "/oauth/authorize",
		TokenEndpoint:                              base + "/oauth/token",
		RegistrationEndpoint:                       base + "/oauth/register",
		RevocationEndpoint:                         base + "/oauth/revoke",
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		TokenEndpointAuthMethodsSupported:          []string{"none"},
		ClientIDMetadataDocumentSupported:          true,
		AuthorizationResponseIssParameterSupported: true,
		ScopesSupported:                            []string{oauthScope},
	}, nil
}

// oauthRateKey is the bucket of a client address: an IPv4 address (4-in-6
// unmapped) as is, an IPv6 address by its /64, since one subscriber holds a
// whole /64. An unparsable value is its own bucket.
func oauthRateKey(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}

// allowOAuthRate counts one attempt of bucket (registration or document fetch)
// by ip and reports whether it is within limit per hour. The table is bounded:
// expired entries are swept at most once a minute, and a new key at the cap
// evicts an arbitrary one instead of growing the table.
func (s *Service) allowOAuthRate(bucket, ip string, limit int, now time.Time) bool {
	key := bucket + "|" + oauthRateKey(ip)
	s.oauthRegMu.Lock()
	defer s.oauthRegMu.Unlock()
	if s.oauthRegs == nil {
		s.oauthRegs = map[string][]time.Time{}
	}
	cutoff := now.Add(-oauthRegisterWindow)
	if _, known := s.oauthRegs[key]; !known && len(s.oauthRegs) >= oauthRegisterIPCap {
		s.makeOAuthRateRoom(now, cutoff)
	}
	kept := slices.DeleteFunc(s.oauthRegs[key], func(at time.Time) bool { return !at.After(cutoff) })
	if len(kept) >= limit {
		s.oauthRegs[key] = kept
		return false
	}
	s.oauthRegs[key] = append(kept, now)
	return true
}

// makeOAuthRateRoom makes room for one key in the full rate table (the caller
// holds oauthRegMu): the keys without an attempt after cutoff go first (swept
// at most once a minute), then arbitrary ones until it is below the cap.
func (s *Service) makeOAuthRateRoom(now, cutoff time.Time) {
	if now.Sub(s.oauthRegSwept) >= time.Minute {
		s.oauthRegSwept = now
		maps.DeleteFunc(s.oauthRegs, func(_ string, stamps []time.Time) bool {
			return len(stamps) == 0 || !stamps[len(stamps)-1].After(cutoff)
		})
	}
	for k := range s.oauthRegs {
		if len(s.oauthRegs) < oauthRegisterIPCap {
			break
		}
		delete(s.oauthRegs, k)
	}
}

// RegisterOAuthClient is dynamic client registration (RFC 7591): it creates a
// public client (token_endpoint_auth_method none). At most 20 attempts per hour
// per ip, and 200 valid registrations per hour from all addresses together,
// are accepted (ErrOAuthRateLimited). Without a public base URL it is
// ErrMcpPublicURLRequired.
func (s *Service) RegisterOAuthClient(ctx context.Context, req OAuthRegisterRequest, ip string) (OAuthClientDTO, error) {
	if _, err := s.mcpPublicBase(); err != nil {
		return OAuthClientDTO{}, err
	}
	now := s.clock()
	if !s.allowOAuthRate("register", ip, oauthRegisterPerHour, now) {
		return OAuthClientDTO{}, ErrOAuthRateLimited
	}
	if err := checkOAuthRegisterRequest(req); err != nil {
		return OAuthClientDTO{}, err
	}
	name := cleanOAuthClientName(req.ClientName)
	if name == "" {
		name = oauthDefaultClientName
	}
	if ok, warn := s.allowOAuthRegistration(now); !ok {
		if warn {
			slog.WarnContext(ctx, "oauth: dynamic client registration ceiling reached; new registrations from every address are refused until the hourly window frees a slot",
				"limit", oauthRegisterGlobalPerHour, "window", oauthRegisterWindow.String())
		}
		return OAuthClientDTO{}, ErrOAuthRateLimited
	}
	c := routing.OAuthClient{
		ID:           "oac_" + compactRandomHex(16),
		ClientID:     "oc_" + compactRandomHex(24),
		Kind:         routing.OAuthClientDCR,
		ClientName:   name,
		RedirectURIs: append([]string{}, req.RedirectURIs...),
		CreatedAt:    now,
		LastUsedAt:   now,
		FetchedAt:    now,
	}
	if err := s.routes.UpsertOAuthClient(ctx, c); err != nil {
		return OAuthClientDTO{}, err
	}
	return OAuthClientDTO{
		ClientID:                c.ClientID,
		ClientIDIssuedAt:        now.Unix(),
		ClientName:              name,
		RedirectURIs:            c.RedirectURIs,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
		Scope:                   oauthScope,
	}, nil
}

// checkOAuthRegisterRequest checks a registration's metadata: 1 to
// oauthMaxRedirectURIs valid redirect URIs (ErrOAuthInvalidRedirectURI), and
// only the method none, the two grants, response type code and scope mcp
// (ErrOAuthInvalidClientMetadata).
func checkOAuthRegisterRequest(req OAuthRegisterRequest) error {
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > oauthMaxRedirectURIs ||
		slices.ContainsFunc(req.RedirectURIs, func(u string) bool { return !ValidRedirectURI(u) }) {
		return ErrOAuthInvalidRedirectURI
	}
	if m := req.TokenEndpointAuthMethod; m != "" && m != "none" {
		return ErrOAuthInvalidClientMetadata
	}
	if slices.ContainsFunc(req.GrantTypes, func(g string) bool { return g != "authorization_code" && g != "refresh_token" }) {
		return ErrOAuthInvalidClientMetadata
	}
	if slices.ContainsFunc(req.ResponseTypes, func(rt string) bool { return rt != "code" }) {
		return ErrOAuthInvalidClientMetadata
	}
	if slices.ContainsFunc(strings.Fields(req.Scope), func(sc string) bool { return sc != oauthScope }) {
		return ErrOAuthInvalidClientMetadata
	}
	return nil
}

// allowOAuthRegistration counts one valid registration against the hourly
// budget of all addresses together and reports whether it is within it. warn
// is true for the first refusal since a registration was last accepted, so a
// trip of the ceiling (a possible lockout, mcp-gateway.md §17.2) logs once.
func (s *Service) allowOAuthRegistration(now time.Time) (ok, warn bool) {
	f := &s.oauthFlow
	f.mu.Lock()
	defer f.mu.Unlock()
	cutoff := now.Add(-oauthRegisterWindow)
	f.registered = slices.DeleteFunc(f.registered, func(at time.Time) bool { return !at.After(cutoff) })
	if len(f.registered) >= oauthRegisterGlobalPerHour {
		warn = !f.ceilingWarned
		f.ceilingWarned = true
		return false, warn
	}
	f.registered = append(f.registered, now)
	f.ceilingWarned = false
	return true, false
}

// cleanOAuthClientName makes a client-supplied name safe to display: control
// characters go, whitespace collapses, and the result is cut to 120 bytes at a
// rune boundary.
func cleanOAuthClientName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case unicode.IsControl(r) || !unicode.IsPrint(r):
		default:
			b.WriteRune(r)
		}
	}
	name := strings.Join(strings.Fields(b.String()), " ")
	if len(name) > oauthClientNameMax {
		name = name[:oauthClientNameMax]
		for !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	return name
}

// ResolveOAuthClient returns the client for a client_id. An https client_id is a
// client ID metadata document: reused for an hour (from the client's stored row
// when it was persisted, else from a bounded in-memory cache) and otherwise
// fetched through safefetch, one fetch per URL at a time and at most 30 per ip
// per hour (ErrOAuthRateLimited). A fetched document is NOT written to the
// store: the caller persists the client with PersistOAuthClient when it issues
// a code for it, so an unconsented URL costs no row. Any other client_id must be
// a registered client. An unknown client, a document that cannot be fetched or
// fails validation is ErrOAuthInvalidClient (an oversize document also matches
// safefetch.ErrTooLarge).
func (s *Service) ResolveOAuthClient(ctx context.Context, clientID, ip string) (routing.OAuthClient, error) {
	stored, err := s.routes.OAuthClient(ctx, clientID)
	if err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return routing.OAuthClient{}, err
	}
	known := err == nil
	now := s.clock()
	if !strings.HasPrefix(clientID, "https://") {
		if !known || stored.Kind != routing.OAuthClientDCR {
			return routing.OAuthClient{}, ErrOAuthInvalidClient
		}
		return stored, nil
	}
	if known && stored.Kind == routing.OAuthClientCIMD && now.Sub(stored.FetchedAt) < oauthClientDocTTL {
		return stored, nil
	}
	c, err := s.fetchOAuthClientOnce(ctx, clientID, ip)
	if err != nil {
		return routing.OAuthClient{}, err
	}
	if known && stored.Kind == routing.OAuthClientCIMD {
		// A persisted client (it has had a consent) is refreshed in place.
		c.ID, c.CreatedAt, c.LastUsedAt = stored.ID, stored.CreatedAt, stored.LastUsedAt
		if err := s.routes.UpsertOAuthClient(ctx, c); err != nil {
			return routing.OAuthClient{}, err
		}
	}
	return c, nil
}

// PersistOAuthClient stores the client (a resolved CIMD client, or a DCR one)
// and marks it used now. The authorization endpoint calls it when it issues a
// code for the client, so only clients somebody consented to are kept.
func (s *Service) PersistOAuthClient(ctx context.Context, c routing.OAuthClient) error {
	now := s.clock()
	c.LastUsedAt = now
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.FetchedAt.IsZero() {
		c.FetchedAt = now
	}
	if c.ID == "" {
		c.ID = "oac_" + compactRandomHex(16)
	}
	return s.routes.UpsertOAuthClient(ctx, c)
}

type oauthDocEntry struct {
	client routing.OAuthClient
	at     time.Time
}

type oauthFlight struct {
	done   chan struct{}
	client routing.OAuthClient
	err    error
}

// fetchOAuthClientOnce serves a document from the in-memory cache or fetches it,
// with one fetch per URL in flight and the per-IP fetch limit on real fetches.
func (s *Service) fetchOAuthClientOnce(ctx context.Context, clientID, ip string) (routing.OAuthClient, error) {
	now := s.clock()
	s.oauthDocMu.Lock()
	if e, ok := s.oauthDocs[clientID]; ok && now.Sub(e.at) < oauthClientDocTTL {
		s.oauthDocMu.Unlock()
		return e.client, nil
	}
	if f, ok := s.oauthFlights[clientID]; ok {
		s.oauthDocMu.Unlock()
		return f.wait(ctx)
	}
	if !s.allowOAuthRate("fetch", ip, oauthFetchPerHour, now) {
		s.oauthDocMu.Unlock()
		return routing.OAuthClient{}, ErrOAuthRateLimited
	}
	f := &oauthFlight{done: make(chan struct{})}
	if s.oauthFlights == nil {
		s.oauthFlights = map[string]*oauthFlight{}
	}
	s.oauthFlights[clientID] = f
	s.oauthDocMu.Unlock()

	// The fetch outlives a cancelled caller: other callers may be waiting on it,
	// and it is bounded by its own timeout.
	doc, err := s.fetchOAuthClientDocument(context.WithoutCancel(ctx), clientID)
	if err == nil {
		f.client = routing.OAuthClient{
			ID:           "oac_" + compactRandomHex(16),
			ClientID:     clientID,
			Kind:         routing.OAuthClientCIMD,
			ClientName:   doc.name,
			RedirectURIs: doc.redirectURIs,
			CreatedAt:    now,
			LastUsedAt:   now,
			FetchedAt:    now,
		}
	}
	f.err = err
	s.finishOAuthFlight(clientID, f, now)
	return f.client, f.err
}

// wait waits for the flight's result, or the caller's cancellation.
func (f *oauthFlight) wait(ctx context.Context) (routing.OAuthClient, error) {
	select {
	case <-f.done:
		return f.client, f.err
	case <-ctx.Done():
		return routing.OAuthClient{}, ctx.Err()
	}
}

// finishOAuthFlight ends a fetch: the flight leaves the table, a fetched
// client enters the cache, and the waiters are released.
func (s *Service) finishOAuthFlight(clientID string, f *oauthFlight, now time.Time) {
	s.oauthDocMu.Lock()
	delete(s.oauthFlights, clientID)
	if f.err == nil {
		s.cacheOAuthDoc(clientID, f.client, now)
	}
	s.oauthDocMu.Unlock()
	close(f.done)
}

// cacheOAuthDoc stores a fetched client (the caller holds oauthDocMu). A new
// key in a full cache evicts the expired entries first, then arbitrary ones.
func (s *Service) cacheOAuthDoc(clientID string, client routing.OAuthClient, now time.Time) {
	if s.oauthDocs == nil {
		s.oauthDocs = map[string]oauthDocEntry{}
	}
	if _, present := s.oauthDocs[clientID]; !present && len(s.oauthDocs) >= oauthDocCacheMax {
		maps.DeleteFunc(s.oauthDocs, func(_ string, e oauthDocEntry) bool { return now.Sub(e.at) >= oauthClientDocTTL })
		for k := range s.oauthDocs {
			if len(s.oauthDocs) < oauthDocCacheMax {
				break
			}
			delete(s.oauthDocs, k)
		}
	}
	s.oauthDocs[clientID] = oauthDocEntry{client: client, at: now}
}

type oauthClientDocument struct {
	name         string
	redirectURIs []string
}

func invalidOAuthClient(reason string, cause error) error {
	if cause != nil {
		return fmt.Errorf("%w: %s: %w", ErrOAuthInvalidClient, reason, cause)
	}
	return fmt.Errorf("%w: %s", ErrOAuthInvalidClient, reason)
}

// fetchOAuthClientDocument reads and validates the metadata document at rawURL.
func (s *Service) fetchOAuthClientDocument(ctx context.Context, rawURL string) (oauthClientDocument, error) {
	u, ok := oauthClientDocumentURL(rawURL)
	if !ok {
		return oauthClientDocument{}, invalidOAuthClient("client_id is not a client metadata document URL", nil)
	}
	body, err := s.readOAuthClientDocument(ctx, rawURL)
	if err != nil {
		return oauthClientDocument{}, err
	}
	return parseOAuthClientDocument(body, rawURL, u.Hostname())
}

// oauthClientDocumentURL parses a client_id as a metadata document URL: https
// with a host and a path beyond "/", no credentials, query, fragment or dot
// segment, and not over oauthMaxRedirectURILen.
func oauthClientDocumentURL(rawURL string) (*url.URL, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
		strings.Contains(rawURL, "#") || strings.Contains(rawURL, "?") || hasDotSegment(u.Path) ||
		u.Path == "" || u.Path == "/" || len(rawURL) > oauthMaxRedirectURILen {
		return nil, false
	}
	return u, true
}

// readOAuthClientDocument fetches the document through safefetch and returns
// the body of a 200 application/json answer.
func (s *Service) readOAuthClientDocument(ctx context.Context, rawURL string) ([]byte, error) {
	opts := safefetch.Options{Timeout: oauthClientDocTimeout, MaxBytes: oauthClientDocMaxBytes, DenyAddrs: s.oauthFlow.denyAddrs}
	if s.oauthFetchOptions != nil {
		opts = s.oauthFetchOptions(opts)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, invalidOAuthClient("client_id is not a client metadata document URL", nil)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := safefetch.NewClient(opts).Do(req)
	if err != nil {
		return nil, invalidOAuthClient("the client metadata document cannot be fetched", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, invalidOAuthClient(fmt.Sprintf("the client metadata document answered %d", resp.StatusCode), nil)
	}
	if mt, _, merr := mime.ParseMediaType(resp.Header.Get("Content-Type")); merr != nil || mt != "application/json" {
		return nil, invalidOAuthClient("the client metadata document is not application/json", nil)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, invalidOAuthClient("the client metadata document cannot be read", err)
	}
	return body, nil
}

// parseOAuthClientDocument validates a document's body: JSON whose client_id
// is its URL, a public client, and 1 to oauthMaxRedirectURIs valid redirect
// URIs. A document without a usable name is named after host.
func parseOAuthClientDocument(body []byte, rawURL, host string) (oauthClientDocument, error) {
	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		ClientSecret            string   `json:"client_secret"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return oauthClientDocument{}, invalidOAuthClient("the client metadata document is not JSON", nil)
	}
	if doc.ClientID != rawURL {
		return oauthClientDocument{}, invalidOAuthClient("client_id in the document differs from its URL", nil)
	}
	if doc.ClientSecret != "" || (doc.TokenEndpointAuthMethod != "" && doc.TokenEndpointAuthMethod != "none") {
		return oauthClientDocument{}, invalidOAuthClient("only public clients are supported", nil)
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > oauthMaxRedirectURIs {
		return oauthClientDocument{}, invalidOAuthClient("redirect_uris are missing or too many", nil)
	}
	if slices.ContainsFunc(doc.RedirectURIs, func(r string) bool { return !ValidRedirectURI(r) }) {
		return oauthClientDocument{}, invalidOAuthClient("a redirect_uri is not allowed", nil)
	}
	name := cleanOAuthClientName(doc.ClientName)
	if name == "" {
		name = host
	}
	return oauthClientDocument{name: name, redirectURIs: doc.RedirectURIs}, nil
}

// hasDotSegment reports a "." or ".." path segment.
func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

var oauthLoopbackHosts = map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true}

func isLoopbackRedirect(u *url.URL) bool {
	return u.Scheme == "http" && oauthLoopbackHosts[strings.ToLower(u.Hostname())]
}

// privateUseScheme reports whether scheme is allowed as a private-use redirect
// scheme: the known desktop apps, or a reverse-domain name (RFC 8252, 7.1).
func privateUseScheme(scheme string) bool {
	if scheme == "vscode" || scheme == "cursor" {
		return true
	}
	if !strings.Contains(scheme, ".") {
		return false
	}
	for _, label := range strings.Split(scheme, ".") {
		if label == "" {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// ValidRedirectURI reports whether u may be registered as a redirect URI: an
// https URI, a loopback http URI (127.0.0.1, [::1] or localhost, any port), or a
// private-use scheme (vscode, cursor, or reverse-domain). No fragment, no
// credentials.
func ValidRedirectURI(raw string) bool {
	if raw == "" || len(raw) > oauthMaxRedirectURILen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.User != nil || strings.Contains(raw, "#") {
		return false
	}
	switch u.Scheme {
	case "https":
		return u.Hostname() != ""
	case "http":
		return isLoopbackRedirect(u)
	case "":
		return false
	default:
		return privateUseScheme(u.Scheme)
	}
}

// RedirectURIAllowed reports whether presented matches one of the registered
// redirect URIs: exactly, or, for a loopback http URI, with the port ignored but
// the host literal, path and query equal (RFC 8252, 7.3).
func RedirectURIAllowed(registered []string, presented string) bool {
	if !ValidRedirectURI(presented) {
		return false
	}
	p, err := url.Parse(presented)
	if err != nil {
		return false
	}
	for _, r := range registered {
		if r == presented {
			return true
		}
		ru, err := url.Parse(r)
		if err != nil || !isLoopbackRedirect(ru) || !isLoopbackRedirect(p) {
			continue
		}
		if strings.EqualFold(ru.Hostname(), p.Hostname()) && ru.EscapedPath() == p.EscapedPath() && ru.RawQuery == p.RawQuery {
			return true
		}
	}
	return false
}
