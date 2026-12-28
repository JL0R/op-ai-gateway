// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"op-ai-server-agent/internal/wlrt/docker"
	"sync"
	"time"
)

// The stdio relay (Workload Containers §4.6, ADR-170). An MCP container whose
// transport is stdio speaks MCP over its process's stdin and stdout and
// serves no port. The gateway reaches it with GET /c/<id>[/u/<key>]/stdio,
// Connection: Upgrade, Upgrade: op-mcp-stdio; after 101 Switching Protocols
// the connection carries raw bytes both ways: what the gateway writes goes to
// the process's stdin, what its stdout produces comes back. The agent frames
// nothing and parses nothing (newline-delimited JSON-RPC is the endpoints'
// business) and uses no MCP library.
//
// One relay per instance at a time: a new relay closes the old one and, when
// the process has been attached before, restarts it, so a fresh initialize
// always meets a fresh process. A process whose stdout ends (it exited) is
// inspected at once, so its exit ends the instance like any other exit.

// TransportStdio is the transport of an MCP container that speaks over its
// process's stdin and stdout.
const TransportStdio = "stdio"

// The relay's path (the rest after /c/<id>[/u/<key>]) and upgrade token.
const (
	stdioPath         = "/stdio"
	stdioUpgradeToken = "op-mcp-stdio"
)

// The router's refusals around the relay.
const (
	codeUpgradeRequired = "router.upgrade_required"
	codeStdioOnly       = "router.stdio_only"
	// codeHTTP1Required: the connection cannot be taken over for the relay
	// (it is not HTTP/1.1, so there is nothing to upgrade).
	codeHTTP1Required = "router.http1_required"
	// codeHijackFailed: taking the connection over failed anyway.
	codeHijackFailed = "router.hijack_failed"
)

// stdioRestartGrace is how long a relay restart waits for the old process
// to stop before the daemon kills it: its state is disposable, and the
// gateway's relay request waits for the restart.
var stdioRestartGrace = 2 * time.Second

func isStdio(s ContainerSpec) bool { return s.Transport == TransportStdio }

// stdioRefusal is the router's code for a request to a stdio container that
// is not a relay request: "" for GET /stdio with the op-mcp-stdio upgrade.
func stdioRefusal(req *http.Request, path string) string {
	if path != stdioPath {
		return codeStdioOnly
	}
	if req.Method != http.MethodGet || !headerHasToken(req.Header, "Upgrade", stdioUpgradeToken) ||
		!headerHasToken(req.Header, "Connection", "upgrade") {
		return codeUpgradeRequired
	}
	return ""
}

// canHijack reports whether the connection behind w can be taken over (an
// HTTP/1.x connection; an HTTP/2 stream cannot), looking through wrappers.
func canHijack(w http.ResponseWriter) bool {
	for {
		if _, ok := w.(http.Hijacker); ok {
			return true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
}

// stdioRelay is one relay between a gateway connection and an attached
// process. shut (a newer relay, a stop of the container, the bridge's own
// end) closes both sides; end runs once when the relay is over.
type stdioRelay struct {
	mu     sync.Mutex
	stream *docker.AttachedStream
	conn   net.Conn
	closed bool

	endOnce sync.Once
	onEnd   func(exited bool) // tells the runtime the relay is over
}

// setStream hands the relay its attached stream; false (and the stream is
// not taken) when the relay was shut meanwhile.
func (s *stdioRelay) setStream(st *docker.AttachedStream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.stream = st
	return true
}

// shut closes the gateway connection and the attached stream (idempotent).
func (s *stdioRelay) shut() {
	s.mu.Lock()
	s.closed = true
	conn, st := s.conn, s.stream
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	if st != nil {
		_ = st.Close()
	}
}

// end shuts the relay and reports it over, once. exited: the process's
// stdout ended on its own (it exited, or the daemon ended the attach).
func (s *stdioRelay) end(exited bool) {
	s.endOnce.Do(func() {
		s.shut()
		if s.onEnd != nil {
			s.onEnd(exited)
		}
	})
}

// bridge copies the gateway connection (buffered bytes first) to stdin and
// stdout to the connection until either side ends, then ends the relay.
func (s *stdioRelay) bridge(conn net.Conn, buffered *bufio.Reader) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		s.end(false)
		return
	}
	s.conn = conn
	st := s.stream
	s.mu.Unlock()

	var src io.Reader = conn
	if n := buffered.Buffered(); n > 0 {
		b, _ := buffered.Peek(n)
		src = io.MultiReader(bytes.NewReader(append([]byte(nil), b...)), conn)
	}
	in := make(chan struct{})
	go func() {
		defer close(in)
		_, _ = io.Copy(st.Stdin, src)
		s.shut()
	}()
	// A nil error is the end of stdout itself; a shut relay reads an error.
	_, err := io.Copy(conn, st.Stdout)
	s.shut()
	<-in
	s.end(err == nil)
}

// OpenStdio opens the relay to the running stdio container target (a
// document container or an instance id) for a caller that holds its Ensure.
// It claims the instance (shutting the previous relay), restarts the process
// when it was attached before, and attaches. The caller bridges the result
// or ends it.
func (r *Runtime) OpenStdio(ctx context.Context, target string) (*stdioRelay, error) {
	rel := &stdioRelay{}
	var c *ctr
	var old *stdioRelay
	var d backend
	var dockerID string
	restart := false
	r.call(func() {
		x := r.ctrs[target]
		if x == nil || x.removed || x.busy || x.dockerID == "" || x.state != StateRunning || !x.runningStdio {
			return
		}
		c, old, d, dockerID, restart = x, x.relay, r.backendOf(x), x.dockerID, x.stdioUsed
		x.relay, x.stdioUsed = rel, true
		if restart {
			x.stdioRestarting++
			x.relayEpoch++
		}
	})
	if c == nil {
		return nil, ErrUnavailable{Reason: ReasonUpstreamUnreachable}
	}
	rel.onEnd = func(exited bool) { r.post(func() { r.stdioEnded(c, rel, dockerID, exited) }) }
	if old != nil {
		old.shut()
	}
	if restart {
		// Not cut short by the caller leaving: a half-done restart would
		// read as an exit.
		err := d.Restart(context.WithoutCancel(ctx), dockerID, stdioRestartGrace)
		r.call(func() {
			c.stdioRestarting--
			c.relayEpoch++
		})
		if err != nil {
			rel.end(true) // the container may be gone: look at it
			return nil, relayErr(ctx, err)
		}
		// Mark where one process ends and the next begins in the log.
		r.logs.event(target, eventStopped, nil)
		r.logs.event(target, eventStarted, nil)
	}
	st, err := d.Attach(ctx, dockerID)
	if err != nil {
		rel.end(true)
		return nil, relayErr(ctx, err)
	}
	if !rel.setStream(st) {
		_ = st.Close()
		rel.end(false)
		return nil, ErrUnavailable{Reason: ReasonUpstreamUnreachable}
	}
	return rel, nil
}

// relayErr is a failed restart or attach as the router answers it: the
// caller's own cancellation as it is, anything else upstream_unreachable.
func relayErr(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return err
	}
	return ErrUnavailable{Reason: ReasonUpstreamUnreachable}
}

// stdioEnded (owner) forgets a relay that is over and, when the process's
// stdout ended on its own, inspects the container at once: a process that
// exited ends its instance without waiting for the monitor.
func (r *Runtime) stdioEnded(c *ctr, rel *stdioRelay, dockerID string, exited bool) {
	if c.relay == rel {
		c.relay = nil
	}
	if exited && r.ctrs[c.id] == c && c.dockerID == dockerID {
		r.inspect(c)
	}
}

// shutRelay (owner) closes c's relay, if any: its process is going away.
func (r *Runtime) shutRelay(c *ctr) {
	if c.relay != nil {
		c.relay.shut()
		c.relay = nil
	}
}

// serveStdio answers a relay request to a stdio container the caller has
// ensured: attach first (a failure is still an ordinary answer), then 101
// and the bridge, which holds an Open pin of target for its whole life.
func (rt *router) serveStdio(w http.ResponseWriter, req *http.Request, target string) {
	defer rt.rt.Open(target)()
	rel, err := rt.rt.OpenStdio(req.Context(), target)
	if err != nil {
		rt.ensureError(w, req, err)
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		rel.end(false)
		writeCode(w, http.StatusInternalServerError, codeHijackFailed, "")
		return
	}
	if rt.track != nil {
		conn = rt.track(conn)
	}
	_ = conn.SetDeadline(time.Time{})
	head := "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + stdioUpgradeToken +
		"\r\n" + HeaderBootID + ": " + bootID + "\r\n\r\n"
	if _, err := io.WriteString(conn, head); err != nil {
		_ = conn.Close()
		rel.end(false)
		return
	}
	rel.bridge(conn, brw.Reader)
}
