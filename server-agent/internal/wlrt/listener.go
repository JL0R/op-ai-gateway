// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"
)

const (
	routerReadHeaderTimeout = 10 * time.Second
	// routerIdleTimeout applies between requests on a kept-alive connection
	// only; it never cuts a response or an upgraded stream. There are
	// deliberately no read or write timeouts.
	routerIdleTimeout     = 60 * time.Second
	routerShutdownTimeout = 5 * time.Second
	// routerMaxHeaderBytes must exceed the base64 of maxInstanceEnvBytes
	// plus that of maxInstanceAreasBytes (about 171 + 342 KiB): an oversized
	// header is answered 431 by net/http, without the router's marker, so
	// the gateway could not tell it from the container's answer.
	routerMaxHeaderBytes = 640 << 10

	// A failed bind (the mesh address not up yet, the port busy) or a Serve
	// that died is retried on its own, with backoff from routerRetryMinDelay
	// doubling to routerRetryMaxDelay, while the document still wants the
	// router. A failure is logged at Warn at most every routerWarnEvery.
	routerRetryMinDelay = 2 * time.Second
	routerRetryMaxDelay = 30 * time.Second
	routerWarnEvery     = 10 * time.Minute
)

// routerWant is the binding the applied document asks for (port 0 = none).
type routerWant struct {
	host    string
	port    int
	getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// meshPrefix is the NetBird mesh range (RFC 6598 shared address space).
var meshPrefix = netip.MustParsePrefix("100.64.0.0/10")

// routerListener is the bound router; guarded by Runtime.routerMu.
type routerListener struct {
	rt   *Runtime
	host string
	port int
	srv  *http.Server
	ln   net.Listener
}

// StartRouter binds host:port and serves the workload router on it. It is
// idempotent: the same host and port keep the running listener, a different
// port rebinds, and port <= 0 stops listening. A failed bind (typically the
// mesh address is not up yet when the agent starts before NetBird) is
// returned and then retried on its own with backoff while the port stays
// wanted, so no new document is needed; a Serve that dies is cleared and
// retried the same way. TLS (min 1.2) uses getCert once it yields a leaf;
// until then connections are plaintext, accepted only from mesh or loopback
// peers (meshOrLoopbackOnly). The host is operator-chosen, never
// gateway-supplied.
func (r *Runtime) StartRouter(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error {
	old, err := r.startRouter(host, port, getCert)
	shutdownRouter(old) // outside routerMu: a graceful stop can take seconds
	return err
}

func (r *Runtime) startRouter(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) (*routerListener, error) {
	r.routerMu.Lock()
	defer r.routerMu.Unlock()
	if r.routerClosed {
		return nil, errors.New("workload router: runtime closed")
	}
	r.routerWant = routerWant{host: host, port: port, getCert: getCert}
	if port <= 0 {
		r.cancelRouterRetryLocked()
		return r.takeRouterLocked(), nil
	}
	if cur := r.router; cur != nil && cur.port == port && cur.host == host {
		return nil, nil
	}
	old := r.takeRouterLocked()
	if err := r.bindRouterLocked(); err != nil {
		r.scheduleRouterRetryLocked(err)
		return old, err
	}
	r.cancelRouterRetryLocked()
	return old, nil
}

// bindRouterLocked binds r.routerWant and serves the router on it.
func (r *Runtime) bindRouterLocked() error {
	host, port, getCert := r.routerWant.host, r.routerWant.port, r.routerWant.getCert
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("workload router: listen on port %d: %w", port, err)
	}
	if host == "" {
		slog.Warn("workload router binds all interfaces; set workload_router_bind to narrow it", "port", port)
	}
	tlsConf := func() *tls.Config {
		if getCert == nil {
			return nil
		}
		if _, err := getCert(&tls.ClientHelloInfo{}); err != nil {
			return nil // no leaf yet
		}
		return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: getCert, NextProtos: []string{"http/1.1"}}
	}
	h := r.routerHandler
	if h == nil {
		h = NewRouter(r, r.routerToken)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: routerReadHeaderTimeout,
		IdleTimeout:       routerIdleTimeout,
		MaxHeaderBytes:    routerMaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	rl := &routerListener{rt: r, host: host, port: port, srv: srv, ln: ln}
	r.router = rl
	go func() {
		err := srv.Serve(meshOrLoopbackOnly(ln, tlsConf))
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		r.routerMu.Lock()
		defer r.routerMu.Unlock()
		if r.router != rl {
			return // already replaced or stopped
		}
		r.router = nil // Serve closed ln; a retry may rebind the port
		if r.routerClosed || r.routerWant.port <= 0 {
			return
		}
		r.scheduleRouterRetryLocked(fmt.Errorf("workload router stopped: %w", err))
	}()
	slog.Info("workload router started", "addr", ln.Addr().String())
	return nil
}

// scheduleRouterRetryLocked arms the next bind retry after a failure, doubling
// the delay up to routerRetryMax. The failure is logged at Warn on the first
// of a streak and then at most every routerWarnEvery (Debug in between).
func (r *Runtime) scheduleRouterRetryLocked(cause error) {
	switch {
	case r.routerBackoff <= 0:
		r.routerBackoff = r.routerRetryMin
	case r.routerBackoff < r.routerRetryMax:
		r.routerBackoff = min(2*r.routerBackoff, r.routerRetryMax)
	}
	if now := r.o.Now(); r.routerWarnedAt.IsZero() || now.Sub(r.routerWarnedAt) >= routerWarnEvery {
		r.routerWarnedAt = now
		slog.Warn("workload router is not listening; retrying with backoff",
			"error", cause.Error(), "retry_in", r.routerBackoff.String(), "max_retry_interval", r.routerRetryMax.String())
	} else {
		slog.Debug("workload router is not listening; retrying with backoff",
			"error", cause.Error(), "retry_in", r.routerBackoff.String())
	}
	if r.routerRetry != nil {
		r.routerRetry.Stop()
	}
	r.routerRetryGen++
	gen := r.routerRetryGen
	r.routerRetry = time.AfterFunc(r.routerBackoff, func() { r.retryRouter(gen) })
}

// retryRouter is the bind retry armed by scheduleRouterRetryLocked; a stale
// one (cancelled, superseded, runtime closed, port withdrawn or already
// listening) does nothing.
func (r *Runtime) retryRouter(gen uint64) {
	r.routerMu.Lock()
	defer r.routerMu.Unlock()
	if gen != r.routerRetryGen || r.routerClosed || r.routerWant.port <= 0 || r.router != nil {
		return
	}
	r.routerRetry = nil
	if err := r.bindRouterLocked(); err != nil {
		r.scheduleRouterRetryLocked(err)
		return
	}
	r.cancelRouterRetryLocked()
}

// cancelRouterRetryLocked stops a pending retry and resets the backoff and
// the Warn rate limit, so the next failure streak starts afresh.
func (r *Runtime) cancelRouterRetryLocked() {
	if r.routerRetry != nil {
		r.routerRetry.Stop()
		r.routerRetry = nil
	}
	r.routerRetryGen++
	r.routerBackoff = 0
	r.routerWarnedAt = time.Time{}
}

// routerAddr is the bound address ("" when not listening); for tests.
func (r *Runtime) routerAddr() string {
	r.routerMu.Lock()
	defer r.routerMu.Unlock()
	if r.router == nil {
		return ""
	}
	return r.router.ln.Addr().String()
}

// routerToken is the current bearer secret of the applied document.
func (r *Runtime) routerToken() string {
	if p := r.token.Load(); p != nil {
		return *p
	}
	return ""
}

// stopRouter ends the listener for good.
func (r *Runtime) stopRouter() {
	r.routerMu.Lock()
	r.routerClosed = true
	r.cancelRouterRetryLocked()
	old := r.takeRouterLocked()
	r.routerMu.Unlock()
	shutdownRouter(old)
}

// takeRouterLocked detaches the running listener; the caller shuts it down
// after releasing routerMu.
func (r *Runtime) takeRouterLocked() *routerListener {
	cur := r.router
	r.router = nil
	return cur
}

func shutdownRouter(cur *routerListener) {
	if cur == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), routerShutdownTimeout)
	defer cancel()
	if err := cur.srv.Shutdown(ctx); err != nil {
		_ = cur.srv.Close()
	}
	_ = cur.ln.Close()
	cur.rt.upgraded.closeAll() // Shutdown ignores hijacked connections
}

// meshOrLoopbackOnly wraps the raw listener and decides per accepted
// connection: when tlsConfig returns a config the connection is served TLS
// (any peer; the bearer secret and TLS protect it); otherwise it is served
// plaintext only when its local and remote IPs are both in the NetBird mesh
// (100.64.0.0/10) or both loopback, and closed at once in every other case.
//
// Copied from internal/storage/listener.go (meshOrLoopbackOnly, peerAllowed,
// addrIP); the two packages must not import each other.
func meshOrLoopbackOnly(l net.Listener, tlsConfig func() *tls.Config) net.Listener {
	return &meshFilter{Listener: l, tlsConfig: tlsConfig}
}

type meshFilter struct {
	net.Listener
	tlsConfig func() *tls.Config
}

func (m *meshFilter) Accept() (net.Conn, error) {
	for {
		c, err := m.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if cfg := m.tlsConfig(); cfg != nil {
			return tls.Server(c, cfg), nil
		}
		if peerAllowed(c.LocalAddr(), c.RemoteAddr()) {
			return c, nil
		}
		slog.Debug("workload router refused a plaintext connection from outside the mesh")
		_ = c.Close()
	}
}

func peerAllowed(local, remote net.Addr) bool {
	l, ok := addrIP(local)
	if !ok {
		return false
	}
	r, ok := addrIP(remote)
	if !ok {
		return false
	}
	if l.IsLoopback() && r.IsLoopback() {
		return true
	}
	return meshPrefix.Contains(l) && meshPrefix.Contains(r)
}

func addrIP(a net.Addr) (netip.Addr, bool) {
	if a == nil {
		return netip.Addr{}, false
	}
	if t, ok := a.(*net.TCPAddr); ok {
		ip, ok := netip.AddrFromSlice(t.IP)
		return ip.Unmap(), ok
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap(), true
}
