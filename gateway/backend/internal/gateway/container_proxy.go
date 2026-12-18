// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The container URL: /containers/<slug>/<path...> is proxied to the agent's
// workload router at /c/<container id>/<path...>.
const (
	containerPathPrefix      = "/containers/"
	codeContainerUnavailable = "container.unavailable"
	codeContainerNotFound    = "container.not_found"
	msgContainerUnavailable  = "the container is not available"
	msgContainerNotFound     = "container not found"

	// containerHeaderGrace is added to a container's startup_timeout_seconds
	// for the response-header budget: the cold start plus a slow first answer.
	containerHeaderGrace = 600 * time.Second

	// containerRecheckEvery is how often a running response or WebSocket
	// session re-checks the token, the grant and the module.
	containerRecheckEvery = 60 * time.Second

	// codeContainerBodyStalled answers a request whose body stopped arriving
	// for the idle timeout before the container answered.
	codeContainerBodyStalled = "container.request_body_stalled"

	// routerErrorHeader marks an answer the agent's workload router wrote
	// itself (server-agent wlrt.RouterErrorHeader); the router drops every
	// X-OP-* header of a container response, so a container cannot forge it.
	routerErrorHeader = "X-OP-Router-Error"
	// maxRouterErrorBody bounds the router's own JSON answer.
	maxRouterErrorBody = 4 << 10

	containerRouterDialTimeout = 10 * time.Second
	containerRouterTLSTimeout  = 10 * time.Second
	containerRouterIdleConns   = 16
)

// containerProxyScopes are the token scopes that reach a container: users
// carry gateway:use, services llm:invoke.
var containerProxyScopes = []string{scopeGatewayUse, scopeLLMInvoke}

// errContainerHeaderTimeout ends a request whose headers missed the budget.
var errContainerHeaderTimeout = errors.New("container response headers timed out")

// baseContainerRouterTransport is the transport toward agent workload routers.
// It has deliberately no ResponseHeaderTimeout (the budget depends on the
// container and is enforced per request) and no overall timeout: a response
// or an upgraded connection lives as long as bytes keep flowing. HTTP/1.1 only
// (the router offers nothing else, and upgrades need it); no proxy from the
// environment.
func baseContainerRouterTransport() *http.Transport {
	return &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: containerRouterDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: containerRouterTLSTimeout,
		IdleConnTimeout:     storageListenerIdleConnTimeout,
		MaxIdleConnsPerHost: containerRouterIdleConns,
		ForceAttemptHTTP2:   false,
	}
}

// newContainerRouterClient is the storage listener client (same trust model:
// the agent's leaf verified for the server name against the system roots
// plus the gateway CA bundle, plaintext only where the portal allowed it, the
// same bounded transport cache) over the container router transport.
func newContainerRouterClient(caBundle func(context.Context) (string, error)) *storageListenerClient {
	c := newStorageListenerClient(caBundle)
	c.base = baseContainerRouterTransport
	return c
}

// containerRouterClient returns the server's container router client, built
// on first use unless a test set one.
func (s *Server) containerRouterClient() *storageListenerClient {
	s.containerRouterOnce.Do(func() {
		if s.containerRouter == nil {
			s.containerRouter = newContainerRouterClient(s.Portal.CertificateCABundlePEM)
		}
	})
	return s.containerRouter
}

// containerHeaderBudget is how long the response headers of a request to c
// may take: startup_timeout_seconds + 600 s (containerHeaderTimeout replaces
// the rule in tests).
func (s *Server) containerHeaderBudget(c routing.WorkloadContainer) time.Duration {
	if s.containerHeaderTimeout != nil {
		return s.containerHeaderTimeout(c.StartupTimeoutSeconds)
	}
	return time.Duration(c.StartupTimeoutSeconds)*time.Second + containerHeaderGrace
}

// splitContainerPath splits the escaped request path /containers/<slug>/<rest>
// into the slug and the escaped remainder ("/" when there is none). The slug
// must be the shape the portal allows (lowercase letters, digits, hyphens).
func splitContainerPath(escaped string) (slug, rest string, ok bool) {
	tail, found := strings.CutPrefix(escaped, containerPathPrefix)
	if !found {
		return "", "", false
	}
	slug, rest, _ = strings.Cut(tail, "/")
	if len(slug) < 2 || len(slug) > 63 {
		return "", "", false
	}
	for _, ch := range slug {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' {
			return "", "", false
		}
	}
	return slug, "/" + rest, true
}

// containerErrorBody is the gateway error format with the unavailable reason.
type containerErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Reason  string `json:"reason,omitempty"`
	} `json:"error"`
}

func writeContainerUnavailable(w http.ResponseWriter, reason string) {
	var body containerErrorBody
	body.Error.Code, body.Error.Message, body.Error.Reason = codeContainerUnavailable, msgContainerUnavailable, reason
	writeJSON(w, http.StatusServiceUnavailable, body)
}

// rewrapRouterError turns an answer the agent router wrote itself (marked
// with routerErrorHeader) into the gateway's error format. The router is
// semi-trusted: only its known codes are kept, a reason only when it is a
// plain identifier. router.unauthorized means the router has another token
// than the gateway (a rotation the agent has not applied yet): the caller
// sees 503 agent_offline and a Warn makes the mismatch visible. The marker
// never reaches the caller (hardenContainerResponse drops X-OP-*).
func rewrapRouterError(ctx context.Context, res *http.Response, c routing.WorkloadContainer) {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxRouterErrorBody))
	_ = res.Body.Close()
	var agent struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &agent)
	var body containerErrorBody
	status := res.StatusCode
	switch {
	case agent.Code == "router.unauthorized" || status == http.StatusUnauthorized:
		slog.WarnContext(ctx, "workload router refused the gateway's router token; the agent has not applied the current workload document",
			"server_id", c.ServerID, "container_id", c.ID)
		status = http.StatusServiceUnavailable
		body.Error.Code, body.Error.Message, body.Error.Reason = codeContainerUnavailable, msgContainerUnavailable, portal.ContainerUnavailableAgentOffline
	case agent.Code == codeContainerNotFound || status == http.StatusNotFound:
		status = http.StatusNotFound
		body.Error.Code, body.Error.Message = codeContainerNotFound, msgContainerNotFound
	case agent.Code == codeContainerUnavailable:
		status = http.StatusServiceUnavailable
		body.Error.Code, body.Error.Message, body.Error.Reason = codeContainerUnavailable, msgContainerUnavailable, plainReason(agent.Reason)
	case agent.Code == "router.bad_path":
		status = http.StatusBadRequest
		body.Error.Code, body.Error.Message = "container.bad_path", "the container path is not a valid escaped path"
	default:
		status = http.StatusBadGateway
		body.Error.Code, body.Error.Message = "container.router_error", "the container router answered with an unexpected error"
	}
	out, _ := json.Marshal(body)
	res.StatusCode, res.Status = status, ""
	res.Body = io.NopCloser(bytes.NewReader(out))
	res.ContentLength = int64(len(out))
	res.Header = http.Header{}
	res.Header.Set("Content-Type", "application/json")
	res.Header.Set("Content-Length", strconv.Itoa(len(out)))
}

// plainReason keeps a reason of lowercase letters, digits and underscores (at
// most 64), else "".
func plainReason(r string) string {
	if r == "" || len(r) > 64 {
		return ""
	}
	for _, ch := range r {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return ""
		}
	}
	return r
}

// handleContainerProxy serves /containers/<slug>/<path...>: an API bearer token
// (gateway:use or llm:invoke; no portal session, which would let a container
// serve script under the portal origin), the workload module, the grant
// (portal.ContainerAccess, 404 without a leak), the runnable checks
// (portal.ContainerRoute, 503 container.unavailable with a reason), then the
// proxy to the agent's workload router. Container traffic writes no usage
// event, takes no limit and is never captured; one access-log line per
// request or WebSocket session records it.
func (s *Server) handleContainerProxy(w http.ResponseWriter, r *http.Request) {
	slug, rest, ok := splitContainerPath(r.URL.EscapedPath())
	if !ok {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeContainerNotFound, msgContainerNotFound, ""))
		return
	}
	token, ok := s.requireAnyScope(w, r, containerProxyScopes...)
	if !ok || !s.requireWorkloadModule(w, r) {
		return
	}
	credential := r.Header.Get("Authorization")
	rec := &containerAccessWriter{ResponseWriter: w}
	entry := newContainerAccessEntry(token, r.Method)
	defer func() { entry.write(r.Context(), rec) }()

	c, err := s.Portal.ContainerAccess(r.Context(), token, slug)
	if err != nil {
		writeWorkloadContainerError(rec, err)
		return
	}
	entry.containerID = c.ID
	route, err := s.Portal.ContainerRoute(r.Context(), c)
	var unavailable *portal.ContainerUnavailableError
	switch {
	case errors.As(err, &unavailable):
		writeContainerUnavailable(rec, unavailable.Reason)
		return
	case err != nil:
		writeWorkloadContainerError(rec, err)
		return
	}
	path, err := url.PathUnescape(rest)
	if err != nil {
		writeJSON(rec, http.StatusNotFound, apierror.Response(codeContainerNotFound, msgContainerNotFound, ""))
		return
	}
	s.proxyContainer(rec, r, containerProxyTarget{
		container: c, slug: slug, path: path, rawPath: rest, route: route,
		credential: credential, tokenID: token.ID,
	}, entry)
}

// containerProxyTarget is one resolved container request.
type containerProxyTarget struct {
	container     routing.WorkloadContainer
	slug          string
	path, rawPath string // the remainder after /containers/<slug>, unescaped and escaped
	route         portal.ContainerRouterTarget
	credential    string // the caller's Authorization value, for the session re-check; never logged
	tokenID       string // the admitted token; the re-check must resolve to the same one
}

// proxyContainer forwards r to the agent router with the container timer
// model (container_proxy_timers.go):
//
//   - while a request body uploads, the idle timeout applies to it;
//   - once the body is complete (at once without one) the response headers
//     must arrive within the header budget (startup_timeout_seconds + 600 s);
//   - after the headers there is no total deadline, only the idle timeout (no
//     byte in either direction), and a re-check of the token, the grant and
//     the module every containerRecheckEvery;
//   - the model path's stream watchdog never applies.
//
// Bodies stream unbuffered (every write is flushed) and WebSocket upgrades
// are passed through by httputil.ReverseProxy.
func (s *Server) proxyContainer(w *containerAccessWriter, r *http.Request, t containerProxyTarget, entry *containerAccessEntry) {
	base, err := url.Parse(t.route.BaseURL)
	if err != nil || base.Host == "" {
		writeContainerUnavailable(w, portal.ContainerUnavailableAgentOffline)
		return
	}
	tr, err := s.containerRouterClient().transport(r.Context(), portal.StorageListenerTarget{TLS: t.route.TLS, ServerName: t.route.ServerName})
	if err != nil {
		writeContainerUnavailable(w, portal.ContainerUnavailableAgentOffline)
		return
	}
	// The main listener's 30 s read and write deadlines would cut a slow
	// upload, a cold start and every stream; the timers below replace them.
	liftInferenceDeadlines(w)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	x := &containerExchange{
		s: s, r: r, t: t, entry: entry, ctx: ctx, cancel: cancel,
		hasBody: r.ContentLength != 0 && r.Body != nil && r.Body != http.NoBody,
		rc:      http.NewResponseController(w),
	}
	x.idle = newIdleWatch(t.route.IdleTimeout, x.abort)
	defer x.idle.stop()
	x.headers = newHeaderDeadline(s.containerHeaderBudget(t.container), x.abort)
	defer x.headers.stop()

	if x.hasBody {
		// Full duplex: a container may answer while the body still uploads,
		// and net/http must not try to drain the body before the headers
		// (it would block on a client that stopped sending).
		_ = x.rc.EnableFullDuplex()
		// A body left unread (an early answer, a stalled upload) must not
		// hold the handler: net/http reads it after the handler, and the read
		// deadline is lifted.
		defer x.unblockBody()
		x.idle.start()
	} else {
		x.headers.arm()
	}
	// The counting wrapper goes on the outbound copy only: net/http's own
	// end-of-request bookkeeping keeps seeing the original body.
	out := r.WithContext(ctx)
	if x.hasBody {
		out.Body = &countingBody{ReadCloser: r.Body, n: &entry.bytesIn, idle: x.idle, onEOF: func() {
			x.bodyDone.Store(true)
			x.idle.pause()
			x.headers.arm()
		}}
	}
	proxy := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			rewriteContainerRequest(pr, base, t)
		},
		ModifyResponse: x.modifyResponse,
		ErrorHandler:   x.handleError,
		ErrorLog:       slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	proxy.ServeHTTP(w, out)
}

// containerExchange is the state of one proxied container exchange
// (proxyContainer): its timers, its cancel and what is known about the
// request body and an upgrade.
type containerExchange struct {
	s       *Server
	r       *http.Request
	t       containerProxyTarget
	entry   *containerAccessEntry
	ctx     context.Context
	cancel  context.CancelFunc
	rc      *http.ResponseController
	idle    *idleWatch
	headers *headerDeadline
	hasBody bool

	revoked, bodyDone, upgraded atomic.Bool
}

// unblockBody ends a request-body read that waits on a stalled client.
// It never touches an upgraded connection: after a 101 the connection
// belongs to the WebSocket relay, which ends on cancel alone.
func (x *containerExchange) unblockBody() {
	if x.hasBody && !x.bodyDone.Load() && !x.upgraded.Load() {
		_ = x.rc.SetReadDeadline(time.Now())
	}
}

// abort ends the exchange. The outbound transport returns only once its
// body writer stopped, so a body read that blocks on a stalled client is
// unblocked by an immediate read deadline.
func (x *containerExchange) abort() {
	x.cancel()
	x.unblockBody()
}

// closeIfBodyUnread ends the keep-alive connection when an answer goes
// out before the request body was read to its end: the rest of that body
// would otherwise be parsed as the connection's next request.
func (x *containerExchange) closeIfBodyUnread(h http.Header) {
	if x.hasBody && !x.bodyDone.Load() {
		h.Set("Connection", "close")
	}
}

// modifyResponse is the proxy's ModifyResponse: it enforces the header
// budget, rewraps a router error, hardens the headers, wraps the body (or
// the upgraded connection) for counting and the idle timeout, and starts the
// session re-check.
func (x *containerExchange) modifyResponse(res *http.Response) error {
	if !x.headers.arrived() {
		return errContainerHeaderTimeout
	}
	if res.Header.Get(routerErrorHeader) != "" && res.StatusCode != http.StatusSwitchingProtocols {
		rewrapRouterError(x.r.Context(), res, x.t.container)
	}
	hardenContainerResponse(res.Header)
	if res.StatusCode == http.StatusSwitchingProtocols {
		x.upgraded.Store(true)
		x.entry.status.Store(int64(res.StatusCode))
		if conn, ok := res.Body.(io.ReadWriteCloser); ok {
			res.Body = &countingConn{ReadWriteCloser: conn, in: &x.entry.bytesIn, out: &x.entry.bytesOut, idle: x.idle}
		}
	} else {
		res.Body = &countingBody{ReadCloser: res.Body, idle: x.idle}
		x.closeIfBodyUnread(res.Header)
	}
	x.idle.resumeFinal()
	go x.s.recheckContainerSession(x.ctx, x.t, x.entry, func() {
		x.revoked.Store(true)
		x.abort()
	})
	return nil
}

// handleError is the proxy's ErrorHandler: it answers by what ended the
// exchange, or not at all when the caller went away or a timer or the
// session re-check ended it.
func (x *containerExchange) handleError(w http.ResponseWriter, _ *http.Request, err error) {
	x.closeIfBodyUnread(w.Header())
	switch {
	case x.headers.timedOut():
		writeContainerUnavailable(w, "start_timeout")
	case x.idle.fired() && !x.headers.done():
		// Before the caller-gone check: the read deadline that unblocks
		// the stalled body also ends the request context.
		writeJSON(w, http.StatusRequestTimeout, apierror.Response(codeContainerBodyStalled, "the request body stopped arriving", ""))
	case x.r.Context().Err() != nil:
		// The caller went away.
	case x.idle.fired() || x.revoked.Load():
		// The idle timeout or the session re-check ended it.
	default:
		slog.DebugContext(x.r.Context(), "container router unreachable", "container_id", x.t.container.ID, "error", err.Error())
		writeContainerUnavailable(w, portal.ContainerUnavailableAgentOffline)
	}
}

// recheckContainerSession re-checks a running response or WebSocket session
// every containerRecheckEvery (60 s): the caller's credential must still
// resolve to the admitted token with a container scope (containerBearerRecheck),
// the workload module must be on and the grant must
// still hold for the same container. Any failure, a store error included
// (fail closed: a client simply reconnects), ends the session. It returns
// when ctx ends.
func (s *Server) recheckContainerSession(ctx context.Context, t containerProxyTarget, entry *containerAccessEntry, end func()) {
	every := s.containerRecheckInterval
	if every <= 0 {
		every = containerRecheckEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		reason := s.containerSessionRefusal(ctx, t)
		if reason == "" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		slog.InfoContext(ctx, "container session closed",
			"reason", reason, "container_id", t.container.ID,
			"principal_id", entry.principalID, "principal_kind", entry.principalKind)
		end()
		return
	}
}

// containerSessionRefusal is "" while the session may go on, else the reason
// it must end.
func (s *Server) containerSessionRefusal(ctx context.Context, t containerProxyTarget) string {
	token, reason := s.containerBearerRecheck(ctx, t)
	if reason != "" {
		return reason
	}
	if err := s.Portal.RequireWorkloadModule(ctx); err != nil {
		return "module_disabled"
	}
	c, err := s.Portal.ContainerAccess(ctx, token, t.slug)
	switch {
	case errors.Is(err, portal.ErrContainerNotFound) || (err == nil && c.ID != t.container.ID):
		return "grant_revoked"
	case err != nil:
		return "grant_check_failed"
	}
	return ""
}

// containerBearerRecheck re-resolves the session's credential. A store that
// implements auth.BearerRechecker is asked side-effect free and with ctx
// (LookupBearer may record the token's use, uncancellably); only
// auth.ErrBearerRefused is a definite refusal, any other error is a failed
// read (grant_check_failed, still fail closed). The credential must resolve
// to the admitted token with a container scope.
func (s *Server) containerBearerRecheck(ctx context.Context, t containerProxyTarget) (auth.Token, string) {
	if s.Tokens == nil {
		return auth.Token{}, "token_revoked"
	}
	var token auth.Token
	if rechecker, ok := s.Tokens.(auth.BearerRechecker); ok {
		var err error
		token, err = rechecker.RecheckBearer(ctx, t.credential)
		switch {
		case errors.Is(err, auth.ErrBearerRefused):
			return auth.Token{}, "token_revoked"
		case err != nil:
			return auth.Token{}, "grant_check_failed"
		}
	} else {
		var ok bool
		if token, ok = s.Tokens.LookupBearer(t.credential); !ok {
			return auth.Token{}, "token_revoked"
		}
	}
	if token.ID != t.tokenID || !hasAnyScope(token, containerProxyScopes) {
		return auth.Token{}, "token_revoked"
	}
	return token, ""
}

// rewriteContainerRequest builds the outbound request: the router URL with the
// exact remainder (escaping and query kept), the router's bearer token instead
// of the caller's credentials, no cookies and no X-OP-* header, and the
// X-Forwarded-* set of the gateway hop.
func rewriteContainerRequest(pr *httputil.ProxyRequest, base *url.URL, t containerProxyTarget) {
	prefix := "/c/" + t.container.ID
	pr.Out.URL.Scheme, pr.Out.URL.Host = base.Scheme, base.Host
	pr.Out.URL.Path, pr.Out.URL.RawPath = prefix+t.path, prefix+t.rawPath
	// ReverseProxy drops unparsable (";") query parameters before Rewrite.
	pr.Out.URL.RawQuery = pr.In.URL.RawQuery
	pr.Out.Host = ""
	for name := range pr.Out.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(pr.Out.Header, name)
		}
	}
	pr.Out.Header.Del("Cookie")
	pr.Out.Header.Del("Proxy-Authorization")
	pr.Out.Header.Set("Authorization", "Bearer "+t.route.Token)

	forwardedFor := strings.Join(pr.In.Header.Values("X-Forwarded-For"), ", ")
	if ip, _, err := net.SplitHostPort(pr.In.RemoteAddr); err == nil {
		if forwardedFor != "" {
			forwardedFor += ", "
		}
		forwardedFor += ip
	}
	if forwardedFor != "" {
		pr.Out.Header.Set("X-Forwarded-For", forwardedFor)
	}
	scheme, _, _ := strings.Cut(requestOrigin(pr.In), "://")
	pr.Out.Header.Set("X-Forwarded-Proto", scheme)
	pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
	pr.Out.Header.Set("X-Forwarded-Prefix", strings.TrimSuffix(containerPathPrefix, "/")+"/"+t.slug)
}

// originScopedHeaders act on the whole gateway origin, not on the container's
// path: cookies (the portal session lives there), site-data wipes, HSTS and
// widening a service worker's scope. A container never sets them.
var originScopedHeaders = []string{"Set-Cookie", "Clear-Site-Data", "Strict-Transport-Security", "Service-Worker-Allowed"}

// hardenContainerResponse sandboxes what a container serves under the gateway
// origin: the origin-scoped headers and every X-OP-* header are dropped, a
// CSP of "sandbox" is added unless the container sent its own, and nosniff.
func hardenContainerResponse(h http.Header) {
	for _, name := range originScopedHeaders {
		h.Del(name)
	}
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(h, name)
		}
	}
	if len(h.Values("Content-Security-Policy")) == 0 {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("X-Content-Type-Options", "nosniff")
}

// containerAccessWriter records the status and the body bytes the caller got
// (HTTP; an upgraded session counts on countingConn). Unwrap keeps flushing,
// hijacking and deadlines reachable through http.NewResponseController.
type containerAccessWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *containerAccessWriter) WriteHeader(code int) {
	if w.status == 0 && !isInterimStatus(code) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *containerAccessWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *containerAccessWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// containerAccessEntry is the access-log line of one request or session. It
// never holds the query string, a header value or a body.
type containerAccessEntry struct {
	principalID, principalKind, tokenID string
	method, containerID                 string
	start                               time.Time
	status                              atomic.Int64 // 101 for an upgraded session
	bytesIn, bytesOut                   atomic.Int64
}

func newContainerAccessEntry(token auth.Token, method string) *containerAccessEntry {
	e := &containerAccessEntry{tokenID: token.ID, method: method, start: time.Now(), principalID: token.UserID, principalKind: "user"}
	if token.IsService() {
		e.principalID, e.principalKind = token.ServiceID, "service"
	}
	return e
}

func (e *containerAccessEntry) write(ctx context.Context, w *containerAccessWriter) {
	status := int(e.status.Load())
	out := e.bytesOut.Load()
	if status == 0 {
		status, out = w.status, w.bytes
	}
	slog.InfoContext(ctx, "container access",
		"principal_id", e.principalID,
		"principal_kind", e.principalKind,
		"token_id", e.tokenID,
		"container_id", e.containerID,
		"method", e.method,
		"status", status,
		"bytes_in", e.bytesIn.Load(),
		"bytes_out", out,
		"duration_ms", time.Since(e.start).Milliseconds())
}
