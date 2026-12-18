// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// ensurer is the part of *Runtime the router uses.
type ensurer interface {
	Ensure(ctx context.Context, id string) (string, func(), error)
	Open(id string) func()
}

// ReasonUpstreamUnreachable: the container accepted no connection although the
// runtime reported it ready.
const ReasonUpstreamUnreachable = "upstream_unreachable"

// forwardedHeaders are set by the gateway; ReverseProxy strips them from the
// outbound request before Rewrite, so the router copies them back untouched.
var forwardedHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Prefix"}

// NewRouter serves /c/<id>/<rest> by reverse-proxying to the container's
// loopback address. Every request needs the bearer token (constant-time
// compare). The router never writes a status before the container answers: no
// heartbeats, no synthetic 200, no deadline of its own (Ensure bounds the
// start wait); the response streams unbuffered and Upgrade requests are
// passed through. The token is never logged.
func NewRouter(rt *Runtime, token func() string) http.Handler {
	return newRouter(rt, token)
}

func newRouter(rt ensurer, token func() string) http.Handler {
	return &router{rt: rt, token: token}
}

type router struct {
	rt    ensurer
	token func() string
}

func (rt *router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !rt.authorized(req) {
		writeCode(w, http.StatusUnauthorized, "router.unauthorized", "")
		return
	}
	id, rest, ok := splitPath(req.URL.EscapedPath())
	if !ok {
		writeCode(w, http.StatusNotFound, "container.not_found", "")
		return
	}
	addr, release, err := rt.rt.Ensure(req.Context(), id)
	if err != nil {
		rt.ensureError(w, req, err)
		return
	}
	defer release()
	if isUpgrade(req) {
		// Held for the whole upgraded connection: ServeHTTP returns only once
		// the proxy has copied both ways to the end.
		defer rt.rt.Open(id)()
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = addr
			pr.Out.URL.Path, pr.Out.URL.RawPath = unescapedPath(rest)
			pr.Out.Header.Del("Authorization")
			for _, h := range forwardedHeaders {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = append([]string(nil), v...)
				}
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(r.Context().Err(), context.Canceled) {
				return // the caller went away
			}
			writeCode(w, http.StatusServiceUnavailable, "container.unavailable", ReasonUpstreamUnreachable)
		},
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
		writeCode(w, http.StatusNotFound, "container.not_found", "")
	case errors.Is(err, ErrStartTimeout):
		writeCode(w, http.StatusServiceUnavailable, "container.unavailable", ReasonStartTimeout)
	case errors.As(err, &un):
		writeCode(w, http.StatusServiceUnavailable, "container.unavailable", un.Reason)
	case req.Context().Err() != nil:
		// The caller is gone; nothing to answer.
	default:
		writeCode(w, http.StatusServiceUnavailable, "container.unavailable", ReasonUpstreamUnreachable)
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

func unescapedPath(escaped string) (path, raw string) {
	u, err := url.Parse(escaped)
	if err != nil {
		return escaped, ""
	}
	return u.Path, u.RawPath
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

func writeCode(w http.ResponseWriter, status int, code, reason string) {
	body := map[string]string{"code": code}
	if reason != "" {
		body["reason"] = reason
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
