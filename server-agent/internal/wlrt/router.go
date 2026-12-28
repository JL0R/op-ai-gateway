// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// ensurer is the part of *Runtime the router uses.
type ensurer interface {
	Ensure(ctx context.Context, id string) (string, func(), error)
	Open(id string) func()
	EnsureInstance(ctx context.Context, id, key string, env map[string]string, areas []InstanceArea) (string, func(), error)
	Route(id string) RouteInfo
	OpenStdio(ctx context.Context, target string) (*stdioRelay, error)
	StopInstance(ctx context.Context, id, key string) error
	InstanceLastStderr(ctx context.Context, id, key string) (StderrTail, error)
	AddInstanceMask(ctx context.Context, id, key string, values []MaskValue) (masked int, err error)
	InstanceAreaStates(ctx context.Context, id, key string) ([]AreaSyncState, error)
	// Transport reaches the addresses Ensure and EnsureInstance answer.
	Transport() http.RoundTripper
}

// Request headers the router handles itself: the JWT the gateway sends for an
// MCP container (moved into Authorization for it, deleted for every other
// container) and the environment of a per-user instance to create (base64 of
// a JSON object; used only to create, never forwarded, logged or cached).
// HeaderInstanceAreas (areas.go) is handled like the environment.
const (
	HeaderMCPAuthorization = "X-OP-MCP-Authorization"
	HeaderInstanceEnv      = "X-OP-Instance-Env"
)

// maxInstanceEnvBytes bounds the decoded X-OP-Instance-Env document. It
// holds the largest environment bounded credentials can produce (ten values
// of 4096 bytes, each byte JSON-escaped to at most two, about 82 KiB) plus
// the identity variables; its base64 (about 171 KiB) fits the listener's
// header budget (routerMaxHeaderBytes) with room for the other headers.
const maxInstanceEnvBytes = 128 << 10

const (
	codeInstanceEnvRequired = "instance_env_required"
	codeMethodNotAllowed    = "router.method_not_allowed"
	// ReasonInstanceNotFound: the instance of a DELETE is not there.
	ReasonInstanceNotFound = "instance_not_found"
)

// ReasonUpstreamUnreachable: the container accepted no connection although the
// runtime reported it ready.
const ReasonUpstreamUnreachable = "upstream_unreachable"

// RouterErrorHeader marks an answer the router wrote itself (an auth refusal,
// an unknown container, a start that failed), as opposed to the container's
// own response. The gateway rewraps marked answers into its error format and
// passes everything else through untouched. Every X-OP-* header of a
// container response is dropped, so a container cannot forge the marker.
const RouterErrorHeader = "X-OP-Router-Error"

// The error codes the router answers for a container the gateway may relay
// (the gateway keeps only its known codes).
const (
	codeContainerUnavailable = "container.unavailable"
	codeContainerNotFound    = "container.not_found"
)

// forwardedHeaders are set by the gateway; ReverseProxy strips them from the
// outbound request before Rewrite, so the router copies them back untouched.
var forwardedHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Prefix"}

// NewRouter serves /c/<id>/<rest> by reverse-proxying to the container's
// address (loopback tcp, or vsock for a VM instance). Every request needs
// the bearer token (constant-time compare). The router never writes a status
// before the container answers: no heartbeats, no synthetic 200, no deadline
// of its own (Ensure bounds the start wait); the response streams unbuffered
// and Upgrade requests are passed through. The token is never logged. A
// stdio MCP container serves no HTTP: its only path is the stdio relay
// (stdio_relay.go).
func NewRouter(rt *Runtime, token func() string) http.Handler {
	return newRouter(rt, token, rt.upgraded.track)
}

// newRouter builds the handler; track (optional) registers an upgraded,
// hijacked connection so the runtime can close it on a router stop or token
// rotation.
func newRouter(rt ensurer, token func() string, track func(net.Conn) net.Conn) http.Handler {
	return &router{rt: rt, token: token, track: track}
}

type router struct {
	rt    ensurer
	token func() string
	track func(net.Conn) net.Conn
}

// connSet holds the hijacked (upgraded) connections of the router.
type connSet struct {
	mu sync.Mutex
	m  map[net.Conn]struct{}
}

type trackedConn struct {
	net.Conn
	set *connSet
}

func (c *trackedConn) Close() error {
	c.set.mu.Lock()
	delete(c.set.m, c.Conn)
	c.set.mu.Unlock()
	return c.Conn.Close()
}

func (s *connSet) track(c net.Conn) net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[net.Conn]struct{}{}
	}
	s.m[c] = struct{}{}
	return &trackedConn{Conn: c, set: s}
}

func (s *connSet) closeAll() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.m))
	for c := range s.m {
		conns = append(conns, c)
	}
	s.m = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// hijackTracker registers the connection ReverseProxy hijacks for an Upgrade.
type hijackTracker struct {
	http.ResponseWriter
	track func(net.Conn) net.Conn
}

func (h *hijackTracker) Unwrap() http.ResponseWriter { return h.ResponseWriter }

func (h *hijackTracker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return h.track(conn), brw, nil
}

func (rt *router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// First, before auth: every answer names the process that gave it.
	w.Header().Set(HeaderBootID, bootID)
	if !rt.authorized(req) {
		writeCode(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	rq, ok := rt.resolve(w, req)
	if !ok {
		return
	}
	if rq.agent && rq.instance && rq.bare {
		rt.serveInstanceOp(w, req, rq)
		return
	}
	if rq.agent && rq.instance && rq.path == pathLastStderr {
		rt.serveLastStderr(w, req, rq)
		return
	}
	if rq.agent && rq.instance && rq.path == pathMask {
		rt.serveMask(w, req, rq)
		return
	}
	if rq.agent && rq.instance && rq.path == pathAreas {
		rt.serveAreas(w, req, rq)
		return
	}
	if rq.stdio {
		// A stdio container serves no HTTP: only the relay request.
		if code := stdioRefusal(req, rq.path); code != "" {
			writeCode(w, http.StatusBadRequest, code, "")
			return
		}
		if !canHijack(w) {
			writeCode(w, http.StatusHTTPVersionNotSupported, codeHTTP1Required, "")
			return
		}
	}
	var addr string
	var release func()
	var err error
	if rq.instance {
		addr, release, err = rt.rt.EnsureInstance(req.Context(), rq.id, rq.key, rq.env, rq.areas)
	} else {
		addr, release, err = rt.rt.Ensure(req.Context(), rq.id)
	}
	if err != nil {
		if rq.badEnv && errors.Is(err, ErrInstanceEnvRequired) {
			writeCode(w, http.StatusBadRequest, "router.bad_instance_env", "")
			return
		}
		if rq.badAreas && errors.Is(err, ErrInstanceEnvRequired) {
			writeCode(w, http.StatusBadRequest, "router.bad_instance_areas", "")
			return
		}
		rt.ensureError(w, req, err)
		return
	}
	defer release()
	if rq.stdio {
		rt.serveStdio(w, req, rq.target)
		return
	}
	if isUpgrade(req) {
		// Held for the whole upgraded connection: ServeHTTP returns only once
		// the proxy has copied both ways to the end.
		defer rt.rt.Open(rq.target)()
	}
	rt.proxy(w, req, rq, addr)
}

// serveInstanceOp answers a request to the bare instance path
// /c/<id>/u/<key> of an agent definition: DELETE stops and removes the
// instance and answers 204 once it is gone; any other method is refused.
func (rt *router) serveInstanceOp(w http.ResponseWriter, req *http.Request, rq routed) {
	if req.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeCode(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "")
		return
	}
	switch err := rt.rt.StopInstance(req.Context(), rq.id, rq.key); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrNotFound):
		writeCode(w, http.StatusNotFound, codeContainerNotFound, ReasonInstanceNotFound)
	default:
		rt.ensureError(w, req, err)
	}
}

// pathLastStderr is the router's own route below an agent instance: the
// masked stderr tail of the instance, live or removed within the last minute.
const pathLastStderr = "/last-stderr"

// serveLastStderr answers GET /c/<id>/u/<key>/last-stderr of an agent
// definition. It never creates an instance.
func (rt *router) serveLastStderr(w http.ResponseWriter, req *http.Request, rq routed) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeCode(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "")
		return
	}
	tail, err := rt.rt.InstanceLastStderr(req.Context(), rq.id, rq.key)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
			Live      bool   `json:"live"`
		}{tail.Text, tail.Truncated, tail.Live})
	case errors.Is(err, ErrNotFound):
		writeCode(w, http.StatusNotFound, codeContainerNotFound, ReasonInstanceNotFound)
	default:
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, "")
	}
}

// pathAreas is the router's own route below an agent instance: the sync
// state of its area working copies.
const pathAreas = "/areas"

// serveAreas answers GET /c/<id>/u/<key>/areas of an agent definition with
// the JSON array of the instance's AreaSyncState. It never creates an
// instance.
func (rt *router) serveAreas(w http.ResponseWriter, req *http.Request, rq routed) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeCode(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "")
		return
	}
	states, err := rt.rt.InstanceAreaStates(req.Context(), rq.id, rq.key)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, states)
	case errors.Is(err, ErrNotFound):
		writeCode(w, http.StatusNotFound, codeContainerNotFound, ReasonInstanceNotFound)
	default:
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, "")
	}
}

// routed is what a request addresses: the container id, the runtime target
// (the id, or the instance id for /u/<key>), the remaining path (escaped
// and unescaped), and for an instance its key and the environment header.
type routed struct {
	id, target string
	rest, path string
	mcp, stdio bool
	agent      bool // an agent definition: stdio and always per-instance
	bare       bool // the instance path itself, "/u/<key>" with no tail
	instance   bool
	key        string
	env        map[string]string
	badEnv     bool
	// areas (X-OP-Instance-Areas, agent instances only) and whether the
	// header was malformed.
	areas    []InstanceArea
	badAreas bool
}

// resolve parses the request path into what it addresses; false when it
// has answered the request itself (not found, bad path).
func (rt *router) resolve(w http.ResponseWriter, req *http.Request) (routed, bool) {
	id, rest, ok := splitPath(req.URL.EscapedPath())
	if !ok {
		writeCode(w, http.StatusNotFound, codeContainerNotFound, "")
		return routed{}, false
	}
	path, ok := unescapePath(rest)
	if !ok {
		writeCode(w, http.StatusBadRequest, "router.bad_path", "")
		return routed{}, false
	}
	// id stays as escaped in the URL; container ids are [a-z0-9-], so an id
	// with escapes simply is not found.
	rq := routed{id: id, target: id, rest: rest, path: path}
	info := rt.rt.Route(id)
	rq.mcp = info.WorkloadType == WorkloadTypeMCP
	rq.agent = info.WorkloadType == WorkloadTypeAgent
	rq.stdio = rq.agent || rq.mcp && info.Transport == TransportStdio
	if key, instRest, isInst := splitInstance(rest); isInst && (rq.agent || rq.mcp && info.PerUser) {
		if !ValidInstanceKey(key) {
			writeCode(w, http.StatusNotFound, codeContainerNotFound, "")
			return routed{}, false
		}
		// A malformed header matters only when it is needed: an existing
		// instance ignores the header, so it is refused only if the runtime
		// finds the instance missing.
		env, envOK := parseInstanceEnv(req.Header.Get(HeaderInstanceEnv))
		if rq.path, ok = unescapePath(instRest); !ok {
			writeCode(w, http.StatusBadRequest, "router.bad_path", "")
			return routed{}, false
		}
		rq.instance, rq.key, rq.env, rq.badEnv = true, key, env, !envOK
		// Like the environment, malformed areas matter only when the
		// instance must be created: without an environment it is not. An
		// MCP server's instance takes only its volumes from them.
		areas, areasOK := parseInstanceAreas(req.Header.Get(HeaderInstanceAreas))
		if !rq.agent {
			areas = volumeEntries(areas)
		}
		rq.areas, rq.badAreas = areas, !areasOK
		if !areasOK {
			rq.env = nil
		}
		rq.bare = !strings.Contains(strings.TrimPrefix(rest, "/u/"), "/")
		rq.rest, rq.target = instRest, InstanceID(id, key)
	}
	return rq, true
}

// proxy reverse-proxies the request to the container at addr, through
// the runtime's transport (tcp, or vsock for a VM instance).
func (rt *router) proxy(w http.ResponseWriter, req *http.Request, rq routed, addr string) {
	proxy := &httputil.ReverseProxy{
		Transport: rt.rt.Transport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = addr
			pr.Out.URL.Path, pr.Out.URL.RawPath = rq.path, rq.rest
			// ReverseProxy rewrites ";" queries before Rewrite: restore the
			// exact one.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Header.Del("Authorization")
			if rq.mcp {
				if v := pr.In.Header.Get(HeaderMCPAuthorization); v != "" {
					pr.Out.Header.Set("Authorization", v)
				}
			}
			pr.Out.Header.Del(HeaderMCPAuthorization)
			pr.Out.Header.Del(HeaderInstanceEnv)
			pr.Out.Header.Del(HeaderInstanceAreas)
			for _, h := range forwardedHeaders {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = append([]string(nil), v...)
				}
			}
		},
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			stripOPHeaders(res.Header)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(r.Context().Err(), context.Canceled) {
				return // the caller went away
			}
			writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, ReasonUpstreamUnreachable)
		},
	}
	if isUpgrade(req) && rt.track != nil {
		w = &hijackTracker{ResponseWriter: w, track: rt.track}
	}
	proxy.ServeHTTP(w, req)
}

func (rt *router) authorized(req *http.Request) bool {
	want := rt.token()
	if want == "" {
		return false
	}
	h := req.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(h[len(prefix):]), []byte(want)) == 1
}

func (rt *router) ensureError(w http.ResponseWriter, req *http.Request, err error) {
	var un ErrUnavailable
	switch {
	case errors.Is(err, ErrNotFound):
		writeCode(w, http.StatusNotFound, codeContainerNotFound, "")
	case errors.Is(err, ErrInstanceEnvRequired):
		writeCode(w, http.StatusConflict, codeInstanceEnvRequired, "")
	case errors.Is(err, ErrStartTimeout):
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, ReasonStartTimeout)
	case errors.As(err, &un):
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, un.Reason)
	case req.Context().Err() != nil:
		// The caller is gone; nothing to answer.
	default:
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, ReasonUpstreamUnreachable)
	}
}

// splitPath splits the escaped path /c/<id>/<rest> into id and "/<rest>".
func splitPath(p string) (id, rest string, ok bool) {
	p, found := strings.CutPrefix(p, "/c/")
	if !found || p == "" {
		return "", "", false
	}
	id, rest, _ = strings.Cut(p, "/")
	if id == "" {
		return "", "", false
	}
	return id, "/" + rest, true
}

// splitInstance recognizes the instance form "/u/<key>[/<rest>]" of the rest
// of a container path: key as given (not yet validated) and the remaining
// path "/<rest>".
func splitInstance(rest string) (key, instRest string, ok bool) {
	p, found := strings.CutPrefix(rest, "/u/")
	if !found {
		return "", "", false
	}
	key, tail, _ := strings.Cut(p, "/")
	return key, "/" + tail, true
}

// parseInstanceEnv decodes an X-OP-Instance-Env value. An absent header is
// (nil, true): the request brought no environment. A present one is a
// non-nil map (empty for {}); false when it is not base64 of a JSON object of
// string values with valid names, or is too large.
func parseInstanceEnv(h string) (map[string]string, bool) {
	if h == "" {
		return nil, true
	}
	raw, err := base64.StdEncoding.DecodeString(h)
	if err != nil || len(raw) > maxInstanceEnvBytes {
		return nil, false
	}
	var env map[string]string
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	if env == nil {
		env = map[string]string{}
	}
	for name, value := range env {
		if !ValidInstanceEnvName(name) || !ValidInstanceEnvValue(value) {
			return nil, false
		}
	}
	return env, true
}

func unescapePath(escaped string) (string, bool) {
	p, err := url.PathUnescape(escaped)
	return p, err == nil
}

func isUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		(r.Header.Get("Upgrade") != "" && headerHasToken(r.Header, "Connection", "upgrade"))
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// stripOPHeaders drops every X-OP-* header (any case) of a container
// response: that namespace belongs to the router and the gateway.
func stripOPHeaders(h http.Header) {
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(h, name)
		}
	}
}

// writeCode writes one of the router's own answers, marked with
// RouterErrorHeader.
func writeCode(w http.ResponseWriter, status int, code, reason string) {
	body := map[string]string{"code": code}
	if reason != "" {
		body["reason"] = reason
	}
	w.Header().Set(RouterErrorHeader, "1")
	writeJSON(w, status, body)
}

// writeJSON writes v as a JSON answer with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// pathMask is the router's own write route below an agent instance: vault
// values to add to the instance's log masker.
const pathMask = "/mask"

// Mask push limits: the request body, the values in one request, and the
// error codes of a refused one.
const (
	maxMaskBodyBytes     = 64 << 10
	maxMaskRequestValues = 32
	codeInvalidMask      = "invalid_mask_request"
	codeMaskLimit        = "mask_limit"
)

// maskNamePattern is the gateway's vault name pattern: the name ends up in the
// placeholder ${secret:vault:<name>}, so it must not carry anything else.
var maskNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func validMaskValues(vs []MaskValue) bool {
	if len(vs) > maxMaskRequestValues {
		return false
	}
	for _, v := range vs {
		if !maskNamePattern.MatchString(v.Name) {
			return false
		}
	}
	return true
}

// serveMask answers POST /c/<id>/u/<key>/mask of an agent definition. It
// never creates an instance.
func (rt *router) serveMask(w http.ResponseWriter, req *http.Request, rq routed) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeCode(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "")
		return
	}
	var body struct {
		Values []MaskValue `json:"values"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxMaskBodyBytes))
	if err := dec.Decode(&body); err != nil || dec.More() || !validMaskValues(body.Values) {
		writeCode(w, http.StatusBadRequest, codeInvalidMask, "")
		return
	}
	masked, err := rt.rt.AddInstanceMask(req.Context(), rq.id, rq.key, body.Values)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, struct {
			Masked int `json:"masked"`
		}{masked})
	case errors.Is(err, ErrMaskLimit):
		writeCode(w, http.StatusBadRequest, codeMaskLimit, "")
	case errors.Is(err, ErrNotFound):
		writeCode(w, http.StatusNotFound, codeContainerNotFound, ReasonInstanceNotFound)
	default:
		writeCode(w, http.StatusServiceUnavailable, codeContainerUnavailable, "")
	}
}
