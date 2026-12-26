// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"op-ai-gateway/internal/portal"
	"strings"
	"time"
)

// areaRelayRoot is the agent route a workload ServerAgent without a direct
// path to the storage server reaches an area through: the gateway forwards
// <root>/<area>/<rest> to the storage listener's /v1/areas/<area>/<rest>.
const areaRelayRoot = portal.AgentAreaRelayPath + "/"

const (
	areaCodeUnauthorized = "area.unauthorized"
	areaCodeUnavailable  = "area.unavailable"
)

// areaRelayStrip are the request headers the relay never forwards: the
// gateway's own credentials and the client-address trail. The area bearer
// (Authorization) is the one credential that goes through. Hop-by-hop
// headers are removed by the reverse proxy itself.
var areaRelayStrip = []string{
	"Cookie", "Proxy-Authorization", "X-Api-Key", "Forwarded",
	"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip",
}

// handleAreaRelay relays one request of an agent's working copy to the
// area's storage server. It is authenticated by the area bearer alone, not
// by a ServerAgent token: the bearer must be the secret of an agent-session
// or workload grant of the area (portal.AreaRelayTarget, read on every
// request). The gateway stores nothing and buffers neither direction: the
// request body and the response (a journal subscription included) stream
// through, flushed as they arrive; a failed request is never retried. The
// same bearer goes upstream, so the storage listener makes its own access
// decision.
//
// Every refusal before the upstream is the storage listener's own 401
// (area.unauthorized, WWW-Authenticate: Bearer): an unknown area, an unknown
// or wrong bearer, a bearer of another principal kind (the gateway's own
// secret included) and a path that tries to leave the area's routes look
// alike, so the answer does not reveal the routing.
func (s *Server) handleAreaRelay(w http.ResponseWriter, r *http.Request) {
	areaID, rest, ok := splitAreaRelayPath(r.URL.EscapedPath())
	bearer := areaRelayBearer(r.Header.Get("Authorization"))
	if !ok || bearer == "" || s.Portal == nil {
		writeAreaRelayError(w, areaCodeUnauthorized)
		return
	}
	target, err := s.Portal.AreaRelayTarget(r.Context(), areaID, bearer)
	switch {
	case errors.Is(err, portal.ErrAreaRelayUnauthorized):
		writeAreaRelayError(w, areaCodeUnauthorized)
		return
	case err != nil:
		writeAreaRelayError(w, areaCodeUnavailable)
		return
	}
	base, err := url.Parse(target.BaseURL)
	if err != nil || base.Host == "" {
		writeAreaRelayError(w, areaCodeUnavailable)
		return
	}
	upstream := "/v1/areas/" + url.PathEscape(areaID) + "/" + rest
	// The listeners' 30 s read and write limits would cut a chunk batch or a
	// journal subscription; the storage listener bounds both itself (idle
	// body timeout, heartbeat). A writer that cannot clear them (a test
	// recorder) is left alone.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host = base.Scheme, base.Host
			out.URL.Path, _ = url.PathUnescape(upstream)
			out.URL.RawPath = upstream
			out.URL.RawQuery = pr.In.URL.RawQuery
			out.Host = base.Host
			for _, h := range areaRelayStrip {
				out.Header.Del(h)
			}
		},
		Transport:     &areaRoundTripper{transports: &s.storageListenerClient().listenerTransports, target: target},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeAreaRelayError(w, areaCodeUnavailable)
		},
	}
	proxy.ServeHTTP(w, r)
}

// splitAreaRelayPath takes the escaped request path apart into the area id
// and the escaped rest of the route. It refuses what could make the upstream
// path mean something else: no area or rest, an empty segment, "." or "..",
// and a slash, backslash or control character inside a segment (decoded, so
// %2F and %5C count).
func splitAreaRelayPath(escaped string) (areaID, rest string, ok bool) {
	tail, found := strings.CutPrefix(escaped, areaRelayRoot)
	if !found {
		return "", "", false
	}
	segments := strings.Split(tail, "/")
	if len(segments) < 2 {
		return "", "", false
	}
	clean := make([]string, len(segments))
	for i, seg := range segments {
		name, err := url.PathUnescape(seg)
		if err != nil || !safeRelaySegment(name) {
			return "", "", false
		}
		clean[i] = url.PathEscape(name)
	}
	areaID, err := url.PathUnescape(segments[0])
	if err != nil {
		return "", "", false
	}
	return areaID, strings.Join(clean[1:], "/"), true
}

func safeRelaySegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, c := range name {
		if c == '/' || c == '\\' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// areaRelayBearer returns the token of a Bearer authorization header, "" for
// anything else (the storage listener's parsing).
func areaRelayBearer(header string) string {
	scheme, token, found := strings.Cut(header, " ")
	token = strings.TrimSpace(token)
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}

// writeAreaRelayError answers like the storage listener does: its status,
// JSON body and headers.
func writeAreaRelayError(w http.ResponseWriter, code string) {
	status := http.StatusServiceUnavailable
	if code == areaCodeUnauthorized {
		status = http.StatusUnauthorized
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}
