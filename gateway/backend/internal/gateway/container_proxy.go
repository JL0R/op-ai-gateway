// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The container URL: /containers/<slug>/<path...> is proxied to the agent's
// workload router at /c/<container id>/<path...>.
const (
	containerPathPrefix      = "/containers/"
	codeContainerUnavailable = "container.unavailable"
	codeContainerNotFound    = "container.not_found"

	// containerHeaderGrace is added to a container's startup_timeout_seconds
	// for the response-header budget: the cold start plus a slow first answer.
	containerHeaderGrace = 600 * time.Second

	containerRouterDialTimeout = 10 * time.Second
	containerRouterTLSTimeout  = 10 * time.Second
	containerRouterIdleConns   = 16
)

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
	body.Error.Code, body.Error.Message, body.Error.Reason = codeContainerUnavailable, "the container is not available", reason
	writeJSON(w, http.StatusServiceUnavailable, body)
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
		writeJSON(w, http.StatusNotFound, apierror.Response(codeContainerNotFound, "container not found", ""))
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok || !s.requireWorkloadModule(w, r) {
		return
	}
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
		writeJSON(rec, http.StatusNotFound, apierror.Response(codeContainerNotFound, "container not found", ""))
		return
	}
	s.proxyContainer(rec, r, containerProxyTarget{
		container: c, slug: slug, path: path, rawPath: rest, route: route,
	}, entry)
}

// containerProxyTarget is one resolved container request.
type containerProxyTarget struct {
	container     routing.WorkloadContainer
	slug          string
	path, rawPath string // the remainder after /containers/<slug>, unescaped and escaped
	route         portal.ContainerRouterTarget
}

// proxyContainer forwards r to the agent router with the container timer
// model: the response headers must arrive within the header budget; after
// them there is no total deadline, only the idle timeout (no byte in either
// direction), and the model path's stream watchdog never applies. Bodies
// stream unbuffered (every write is flushed) and WebSocket upgrades are passed
// through by httputil.ReverseProxy.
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
	idle := newIdleWatch(t.route.IdleTimeout, cancel)
	defer idle.stop()
	headers := newHeaderDeadline(s.containerHeaderBudget(t.container), cancel)
	defer headers.stop()

	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &countingBody{ReadCloser: r.Body, n: &entry.bytesIn, idle: idle}
	}
	proxy := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			rewriteContainerRequest(pr, base, t)
		},
		ModifyResponse: func(res *http.Response) error {
			if !headers.arrived() {
				return errContainerHeaderTimeout
			}
			hardenContainerResponse(res.Header)
			if res.StatusCode == http.StatusSwitchingProtocols {
				entry.status.Store(int64(res.StatusCode))
				if conn, ok := res.Body.(io.ReadWriteCloser); ok {
					res.Body = &countingConn{ReadWriteCloser: conn, in: &entry.bytesIn, out: &entry.bytesOut, idle: idle}
				}
			} else {
				res.Body = &countingBody{ReadCloser: res.Body, idle: idle}
			}
			idle.start()
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			switch {
			case headers.timedOut():
				writeContainerUnavailable(w, "start_timeout")
			case r.Context().Err() != nil || idle.fired():
				// The caller went away, or the idle timeout ended it.
			default:
				slog.DebugContext(r.Context(), "container router unreachable", "container_id", t.container.ID, "error", err.Error())
				writeContainerUnavailable(w, portal.ContainerUnavailableAgentOffline)
			}
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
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

// hardenContainerResponse sandboxes what a container serves under the gateway
// origin: a CSP of "sandbox" unless the container sent its own, and nosniff.
func hardenContainerResponse(h http.Header) {
	if len(h.Values("Content-Security-Policy")) == 0 {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("X-Content-Type-Options", "nosniff")
}

// headerDeadline cancels the request when the response headers miss the
// budget. arrived and the timer decide exactly once which of the two won.
type headerDeadline struct {
	mu      sync.Mutex
	done    bool // headers arrived
	expired bool
	timer   *time.Timer
}

func newHeaderDeadline(budget time.Duration, cancel context.CancelFunc) *headerDeadline {
	d := &headerDeadline{}
	d.timer = time.AfterFunc(budget, func() {
		d.mu.Lock()
		if d.done {
			d.mu.Unlock()
			return
		}
		d.expired = true
		d.mu.Unlock()
		cancel()
	})
	return d
}

// arrived records the headers; false when the budget had already run out.
func (d *headerDeadline) arrived() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.expired {
		return false
	}
	d.done = true
	d.timer.Stop()
	return true
}

func (d *headerDeadline) timedOut() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.expired
}

func (d *headerDeadline) stop() { d.timer.Stop() }

// idleWatch cancels the request once no byte moved in either direction for
// idle. It runs from start (the response headers) until stop; touch records
// activity without resetting a timer on every read.
type idleWatch struct {
	idle   time.Duration
	cancel context.CancelFunc
	origin time.Time
	last   atomic.Int64 // nanoseconds since origin

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
	expired atomic.Bool
}

func newIdleWatch(idle time.Duration, cancel context.CancelFunc) *idleWatch {
	return &idleWatch{idle: idle, cancel: cancel, origin: time.Now()}
}

func (w *idleWatch) touch() { w.last.Store(int64(time.Since(w.origin))) }

func (w *idleWatch) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.timer != nil || w.idle <= 0 {
		return
	}
	w.touch()
	w.timer = time.AfterFunc(w.idle, w.check)
}

func (w *idleWatch) check() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	quiet := time.Since(w.origin) - time.Duration(w.last.Load())
	if quiet < w.idle {
		w.timer.Reset(w.idle - quiet)
		return
	}
	w.stopped = true
	w.expired.Store(true)
	w.cancel()
}

func (w *idleWatch) fired() bool { return w.expired.Load() }

func (w *idleWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
}

// countingBody counts (when n is set) the bytes read through it and marks
// activity on every read that moved bytes.
type countingBody struct {
	io.ReadCloser
	n    *atomic.Int64
	idle *idleWatch
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.n != nil {
			b.n.Add(int64(n))
		}
		b.idle.touch()
	}
	return n, err
}

// countingConn is the router side of an upgraded connection: reads are bytes
// to the caller (out), writes bytes from the caller (in); both are activity.
type countingConn struct {
	io.ReadWriteCloser
	in, out *atomic.Int64
	idle    *idleWatch
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if n > 0 {
		c.out.Add(int64(n))
		c.idle.touch()
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Write(p)
	if n > 0 {
		c.in.Add(int64(n))
		c.idle.touch()
	}
	return n, err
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
