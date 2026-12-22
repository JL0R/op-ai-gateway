// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/safefetch"
	"strings"
	"sync/atomic"
	"time"
)

// The brokers (git and HTTP) add a vault credential to a request on the
// server side, so the agent never sees it. Both authenticate a run token only,
// take their entries from portal.BrokerGit / BrokerHTTP (never from names or
// filters of their own), refuse every address that is not public unless the
// entry allows private addresses, never follow a redirect, and stream bodies in
// both directions with no deadline of their own.

const (
	pathGitBroker  = "/git/"
	pathHTTPBroker = "/broker/"

	codeBrokerNotFound        = "broker.not_found"
	codeBrokerBadPath         = "broker.bad_path"
	codeBrokerPushNotAllowed  = "broker.push_not_allowed"
	codeBrokerTooLarge        = "broker.too_large"
	codeBrokerUpstreamError   = "broker.upstream_error"
	codeBrokerFailed          = "broker.request_failed"
	msgBrokerNotFound         = "not found"
	msgBrokerBadPath          = "the request path is not allowed"
	msgBrokerPushNotAllowed   = "pushing through this credential is not allowed"
	msgBrokerTooLarge         = "the request or response is larger than the broker allows"
	msgBrokerUpstreamError    = "the upstream request failed"
	msgBrokerFailed           = "broker request failed"
	defaultBrokerMaxBytes     = 2 << 30
	maxBrokerPathBytes        = 4096
	maxBrokerHostBytes        = 253
	brokerTransportDialBudget = 30 * time.Second
)

// errBrokerTooLarge marks a body that went over the per-request cap.
var errBrokerTooLarge = errors.New("broker: body too large")

// brokerRunContext is the gate of both brokers: only a run token resolves. A
// portal session, a normal API token, an unknown run token and no credential
// are the same 401, and nothing here reads a cookie.
func (s *Server) brokerRunContext(w http.ResponseWriter, r *http.Request) (portal.RunContext, bool) {
	_, rc, handled, err := s.resolveRunBearerContext(r.Context(), r, r.Header.Get("Authorization"))
	if !handled || err != nil {
		writeJSON(w, http.StatusUnauthorized, apierror.Response("auth.invalid_token", "invalid bearer token", ""))
		return portal.RunContext{}, false
	}
	return rc, true
}

func writeBrokerError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apierror.Response(code, msg, ""))
}

func writeBrokerNotFound(w http.ResponseWriter) {
	writeBrokerError(w, http.StatusNotFound, codeBrokerNotFound, msgBrokerNotFound)
}

// brokerSegments splits an escaped request path remainder into its decoded
// segments, refusing everything that could walk out of the target or smuggle a
// different path past it: an empty segment, ".", "..", an encoded or raw
// backslash, an encoded slash, a control character and a malformed escape. The
// path is otherwise forwarded verbatim.
func brokerSegments(escaped string) ([]string, bool) {
	if len(escaped) > maxBrokerPathBytes {
		return nil, false
	}
	parts := strings.Split(escaped, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, false
		}
		dec, err := url.PathUnescape(p)
		if err != nil || dec == "." || dec == ".." || strings.ContainsAny(dec, "\\/") {
			return nil, false
		}
		for _, c := range dec {
			if c < 0x20 || c == 0x7f {
				return nil, false
			}
		}
		out = append(out, dec)
	}
	return out, true
}

// brokerUpstream is one request the broker is about to send.
type brokerUpstream struct {
	target     *url.URL
	headerName string
	headerVal  string
	cred       *portal.BrokerCredential
	logKind    string
}

// brokerResolver is the resolver the upstream dialer uses (the system one
// unless a test replaces it).
func (s *Server) brokerOptions(allowPrivate bool) safefetch.Options {
	o := safefetch.Options{
		Resolver:     s.brokerResolver,
		DenyAddrs:    s.brokerDenyAddrs,
		AllowPrivate: allowPrivate,
	}
	if s.brokerTransform != nil {
		o = s.brokerTransform(o)
	}
	return o
}

func (s *Server) brokerLimit() int64 {
	if s.brokerMaxBytes > 0 {
		return s.brokerMaxBytes
	}
	return defaultBrokerMaxBytes
}

// capReader fails with errBrokerTooLarge once more than limit bytes passed.
type capReader struct {
	rc    io.ReadCloser
	left  int64
	n     *atomic.Int64
	trips *atomic.Bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, errBrokerTooLarge
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.rc.Read(p)
	if int64(n) > c.left {
		n = int(c.left)
		c.left = -1
		c.n.Add(int64(n))
		c.trips.Store(true)
		return n, errBrokerTooLarge
	}
	c.left -= int64(n)
	c.n.Add(int64(n))
	return n, err
}

func (c *capReader) Close() error { return c.rc.Close() }

// forwardBroker relays r to up.target through a public-addresses-only client.
// It answers 413 for an oversized request, 502 broker.upstream_error for any
// transport failure (the message never names the target), and writes one
// access row for up.cred, whatever the outcome.
func (s *Server) forwardBroker(w http.ResponseWriter, r *http.Request, up brokerUpstream) {
	limit := s.brokerLimit()
	var in, out atomic.Int64
	var tooLarge, upstreamFailed atomic.Bool
	logCtx := context.WithoutCancel(r.Context())
	defer func() {
		outcome := portal.BrokerOutcomeOK
		switch {
		case tooLarge.Load():
			outcome = portal.BrokerOutcomeRefused
		case upstreamFailed.Load():
			outcome = portal.BrokerOutcomeUpstreamError
		}
		s.logBroker(logCtx, up.cred, up.logKind, outcome, in.Load()+out.Load())
	}()

	if r.ContentLength > limit {
		tooLarge.Store(true)
		writeBrokerError(w, http.StatusRequestEntityTooLarge, codeBrokerTooLarge, msgBrokerTooLarge)
		return
	}
	// A clone or push outlives the server's own read and write deadlines; the
	// request context (client gone) and the upstream are the limits.
	rcn := http.NewResponseController(w)
	_ = rcn.SetReadDeadline(time.Time{})
	_ = rcn.SetWriteDeadline(time.Time{})
	_ = rcn.EnableFullDuplex()

	transport := safefetch.NewClient(s.brokerOptions(up.cred != nil && up.cred.AllowPrivate)).Transport
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = up.target
			pr.Out.Host = up.target.Host
			pr.Out.RequestURI = ""
			stripBrokerRequestHeaders(pr.Out.Header)
			if up.headerName != "" {
				pr.Out.Header.Set(up.headerName, up.headerVal)
			}
			if pr.Out.Body != nil && pr.Out.Body != http.NoBody {
				pr.Out.Body = &capReader{rc: pr.Out.Body, left: limit, n: &in, trips: &tooLarge}
			}
		},
		ModifyResponse: func(res *http.Response) error {
			if res.ContentLength > limit {
				tooLarge.Store(true)
				return errBrokerTooLarge
			}
			stripBrokerResponseHeaders(res.Header)
			res.Body = &capReader{rc: res.Body, left: limit, n: &out, trips: &tooLarge}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, errBrokerTooLarge) || tooLarge.Load() {
				tooLarge.Store(true)
				writeBrokerError(w, http.StatusRequestEntityTooLarge, codeBrokerTooLarge, msgBrokerTooLarge)
				return
			}
			upstreamFailed.Store(true)
			writeBrokerError(w, http.StatusBadGateway, codeBrokerUpstreamError, msgBrokerUpstreamError)
		},
	}
	proxy.ServeHTTP(w, r)
}

// stripBrokerRequestHeaders removes what must not reach the upstream: the
// caller's credentials (run token, cookies), the gateway's own headers and the
// hop-by-hop proxy credential.
func stripBrokerRequestHeaders(h http.Header) {
	h.Del("Authorization")
	h.Del("Cookie")
	h.Del("Proxy-Authorization")
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(h, name)
		}
	}
}

// stripBrokerResponseHeaders drops what an upstream must not set on the
// gateway's origin: cookies and the gateway's own X-OP-* namespace.
func stripBrokerResponseHeaders(h http.Header) {
	h.Del("Set-Cookie")
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(h, name)
		}
	}
}

// logBroker writes the access row. A failure is logged without any value; the
// credential never leaves the gateway, so the request itself is not undone.
func (s *Server) logBroker(ctx context.Context, cred *portal.BrokerCredential, kind, outcome string, bytes int64) {
	if cred == nil || s.Portal == nil {
		return
	}
	if err := s.Portal.LogBrokerAccess(ctx, cred, kind, outcome, bytes); err != nil {
		slog.WarnContext(ctx, "broker access row not written", "kind", kind, "outcome", outcome)
	}
}

// brokerHost accepts a bare host name: labels of letters, digits and hyphens
// (a dotted IPv4 literal fits too and is then judged by the dialer), lower-cased.
// A port, an escape or any other character is refused.
func brokerHost(seg string) (string, bool) {
	h := strings.ToLower(seg)
	if h == "" || len(h) > maxBrokerHostBytes || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return "", false
	}
	for _, c := range h {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return "", false
		}
	}
	return h, true
}

// writeBrokerPortalError maps a failed lookup: not found for every entry or
// grant miss, one generic 500 for anything else.
func writeBrokerPortalError(w http.ResponseWriter, err error) {
	if errors.Is(err, portal.ErrVaultNotFound) {
		writeBrokerNotFound(w)
		return
	}
	writeBrokerError(w, http.StatusInternalServerError, codeBrokerFailed, msgBrokerFailed)
}
