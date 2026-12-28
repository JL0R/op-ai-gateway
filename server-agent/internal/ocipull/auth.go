// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// This file is the registry authentication of a pull: the registry_auth
// credential, the Bearer and Basic challenges, the token realm and the
// redirect rule that keeps the credential on the ref's registry host and
// its token realm.

package ocipull

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	maxTokenBody = 64 << 10
	maxTokenLen  = 8192
	// defaultTokenTTL is the lifetime of a token whose answer names none
	// (the distribution token spec's default); tokenSkew renews it early.
	defaultTokenTTL = 60 * time.Second
	maxTokenTTL     = time.Hour
	tokenSkew       = 10 * time.Second
	maxRedirects    = 10
)

// errInsecureRedirect: a redirect hop to plain http that is not from one
// loopback http host to another.
var errInsecureRedirect = errors.New("ocipull: redirect to plain http refused")

// credentials is the username and password of registry_auth ("" = anonymous).
type credentials struct{ username, password string }

// parseRegistryAuth decodes registry_auth: a JSON object
// {"username","password","serveraddress"}, plain or base64 (URL or standard
// alphabet, padded or not). serveraddress is ignored: the credential only
// ever goes to the ref's registry and its token realm. "" is anonymous; a
// value without a username is refused.
func parseRegistryAuth(s string) (credentials, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return credentials{}, nil
	}
	raw := []byte(s)
	if !strings.HasPrefix(s, "{") {
		var ok bool
		if raw, ok = decodeBase64(s); !ok {
			return credentials{}, errors.New("ocipull: registry_auth is neither JSON nor base64")
		}
	}
	var a struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || a.Username == "" {
		return credentials{}, errors.New("ocipull: registry_auth is not a username and password")
	}
	return credentials{username: a.Username, password: a.Password}, nil
}

func decodeBase64(s string) ([]byte, bool) {
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.StdEncoding, base64.RawURLEncoding, base64.RawStdEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, true
		}
	}
	return nil, false
}

// basicAuth is the Authorization value of c.
func (c credentials) basicAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.username+":"+c.password))
}

// challenge is a parsed WWW-Authenticate value; scope is dropped (the
// puller asks for the pull scope of the ref's repository).
type challenge struct {
	scheme  string // "bearer" or "basic"
	realm   string
	service string
}

// pickChallenge returns the Bearer challenge of the values, else the Basic
// one; false when neither is there.
func pickChallenge(values []string) (challenge, bool) {
	var basic *challenge
	for _, v := range values {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
		switch strings.ToLower(scheme) {
		case "bearer":
			params := parseAuthParams(rest)
			return challenge{scheme: "bearer", realm: params["realm"], service: params["service"]}, true
		case "basic":
			basic = &challenge{scheme: "basic"}
		}
	}
	if basic != nil {
		return *basic, true
	}
	return challenge{}, false
}

// parseAuthParams reads key=value pairs separated by commas; a value is a
// quoted string (backslash escapes, commas allowed) or a bare token. Keys
// are lower-cased; the first occurrence of a key wins.
func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		key, after, ok := strings.Cut(s, "=")
		if !ok {
			return out
		}
		key = strings.ToLower(strings.TrimSpace(key))
		var val string
		val, s = readAuthValue(strings.TrimLeft(after, " \t"))
		if _, dup := out[key]; !dup && key != "" {
			out[key] = val
		}
	}
}

// readAuthValue returns the value at the start of s and the rest after it.
func readAuthValue(s string) (val, rest string) {
	if !strings.HasPrefix(s, `"`) {
		val, rest, _ = strings.Cut(s, ",")
		return strings.TrimSpace(val), rest
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case c == '"':
			return b.String(), s[i+1:]
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), ""
}

// session is the authentication state of one pull against the ref's
// registry: the Authorization value its requests carry and, for a Bearer
// registry, the challenge to renew the token with.
type session struct {
	p       *Puller
	ref     Ref
	creds   credentials
	header  string
	bearer  *challenge
	expires time.Time
}

// get sends a GET for u to the ref's registry with the session's
// Authorization. A 401 of the registry itself (not of a redirect host) is
// answered once: the challenge is followed and the request repeated. A
// Bearer token past its lifetime is renewed before the request.
func (s *session) get(ctx context.Context, u string, accept []string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		if err := s.renewExpiredToken(ctx); err != nil {
			return nil, err
		}
		req, err := s.newRequest(ctx, u, accept)
		if err != nil {
			return nil, err
		}
		resp, err := s.p.client.Do(req)
		if err != nil {
			return nil, transportError(ctx, err)
		}
		if resp.StatusCode != http.StatusUnauthorized || attempt > 0 || resp.Request.URL.Host != s.ref.Registry {
			return resp, nil
		}
		values := resp.Header.Values("WWW-Authenticate")
		drain(resp)
		if err := s.authenticate(ctx, values); err != nil {
			return nil, err
		}
	}
}

// renewExpiredToken fetches a new token from the Bearer challenge once the
// session's token is past its lifetime; without a Bearer challenge it does
// nothing.
func (s *session) renewExpiredToken(ctx context.Context) error {
	if s.bearer == nil || s.p.now().Before(s.expires) {
		return nil
	}
	return s.fetchToken(ctx, *s.bearer)
}

// newRequest builds the GET for u with the accepted media types and the
// session's Authorization.
func (s *session) newRequest(ctx context.Context, u string, accept []string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, fail(codeRegistryError, err)
	}
	for _, a := range accept {
		req.Header.Add("Accept", a)
	}
	// Bytes are checked against their digest as sent: the transport must
	// not ask for, and then transparently decode, a gzip answer (a CDN
	// labelling a gzip layer Content-Encoding: gzip).
	req.Header.Set("Accept-Encoding", "identity")
	if s.header != "" {
		req.Header.Set("Authorization", s.header)
	}
	return req, nil
}

// authenticate follows the registry's challenge: a Bearer challenge fetches
// a pull token from its realm (with the credential as Basic), a Basic one
// sends the credential to the registry itself.
func (s *session) authenticate(ctx context.Context, values []string) error {
	ch, ok := pickChallenge(values)
	if !ok {
		return fail(codeAuthFailed, errors.New("registry answered 401 without a usable challenge"))
	}
	if ch.scheme == "basic" {
		if s.creds.username == "" {
			return fail(codeAuthFailed, errors.New("registry requires a credential"))
		}
		s.header = s.creds.basicAuth()
		return nil
	}
	s.bearer = &ch
	return s.fetchToken(ctx, ch)
}

// fetchToken asks the challenge's realm for a pull token of the ref's
// repository and makes it the session's Authorization. The realm must be
// https (plain http only on a loopback host) without userinfo.
func (s *session) fetchToken(ctx context.Context, ch challenge) error {
	realm, err := url.Parse(ch.realm)
	if err != nil || !s.realmAllowed(realm) || realm.Host == "" || realm.User != nil || realm.Opaque != "" {
		return fail(codeAuthFailed, errors.New("registry named an unusable token realm"))
	}
	q := realm.Query()
	if ch.service != "" {
		q.Set("service", ch.service)
	}
	q.Set("scope", "repository:"+s.ref.Repository+":pull")
	realm.RawQuery = q.Encode()
	realm.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), http.NoBody)
	if err != nil {
		return fail(codeAuthFailed, err)
	}
	req.Header.Set("Accept", "application/json")
	if s.creds.username != "" {
		req.Header.Set("Authorization", s.creds.basicAuth())
	}
	issued := s.p.now()
	resp, err := s.p.client.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return fail(codeAuthFailed, fmt.Errorf("token realm answered %d", resp.StatusCode))
	default:
		return fail(codeRegistryError, fmt.Errorf("token realm answered %d", resp.StatusCode))
	}
	tok, ttl, err := readToken(resp.Body)
	if err != nil {
		return fail(codeAuthFailed, err)
	}
	s.header = "Bearer " + tok
	s.expires = issued.Add(ttl - tokenSkew)
	return nil
}

// readToken decodes the realm's JSON answer: token (else access_token) of
// 1..8192 visible ASCII bytes and its lifetime (absent or not positive =
// 60 s, at most 1 h).
func readToken(body io.Reader) (string, time.Duration, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxTokenBody+1))
	if err != nil || len(raw) > maxTokenBody {
		return "", 0, errors.New("unusable token answer")
	}
	var doc struct {
		Token       string  `json:"token"`
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, errors.New("unusable token answer")
	}
	tok := doc.Token
	if tok == "" {
		tok = doc.AccessToken
	}
	if !validToken(tok) {
		return "", 0, errors.New("unusable token")
	}
	ttl := defaultTokenTTL
	if doc.ExpiresIn > 0 {
		// Clamped as seconds first: a huge value overflows the Duration.
		ttl = time.Duration(min(doc.ExpiresIn, maxTokenTTL.Seconds()) * float64(time.Second))
	}
	return tok, max(ttl, defaultTokenTTL), nil
}

// validToken: 1..8192 bytes of visible ASCII (no space, no control byte).
func validToken(t string) bool {
	if t == "" || len(t) > maxTokenLen {
		return false
	}
	for i := range len(t) {
		if t[i] <= ' ' || t[i] >= 0x7f {
			return false
		}
	}
	return true
}

// realmAllowed reports whether the credential may go to realm: https, or
// plain http when both the realm and the ref's registry are loopback (the
// storage mirror's local forwarder). An https registry naming an http realm
// on loopback would have the credential sent in cleartext to whatever local
// process listens there.
func (s *session) realmAllowed(realm *url.URL) bool {
	return realm.Scheme == "https" || (realm.Scheme == "http" && isLoopbackHost(realm.Host) && isLoopbackHost(s.ref.Registry))
}

// redirectPolicy is the client's redirect rule:
//   - a hop to plain http is refused (errInsecureRedirect) unless it goes
//     from a loopback http host to another one: an https answer must not
//     continue in cleartext;
//   - a hop to another scheme or host:port than the original request's
//     carries no Authorization (net/http alone keeps it for another port of
//     the same host).
//
// The caller's own rule, if any, still applies; without one, 10 hops are
// the limit.
func redirectPolicy(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		prev := via[len(via)-1].URL
		if req.URL.Scheme != "https" && (req.URL.Scheme != "http" || prev.Scheme != "http" || !isLoopbackHost(prev.Host) || !isLoopbackHost(req.URL.Host)) {
			return errInsecureRedirect
		}
		orig := via[0].URL
		if req.URL.Scheme != orig.Scheme || !strings.EqualFold(req.URL.Host, orig.Host) {
			req.Header.Del("Authorization")
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return nil
	}
}

// drain reads a bounded rest of the body (so the connection can be reused)
// and closes it.
func drain(resp *http.Response) {
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	_ = resp.Body.Close()
}
