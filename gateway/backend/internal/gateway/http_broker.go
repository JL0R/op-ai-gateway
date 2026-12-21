// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"net/url"
	"op-ai-gateway/internal/routing"
	"regexp"
	"strings"
)

// brokerNamePattern is the shape of a vault entry name; anything else is the
// same 404 as an unknown entry.
var brokerNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// handleHTTPBroker backs ANY /broker/{name}/{path...}: the request is relayed
// to base_url + "/" + path + query of the session's http entry called name,
// with the entry's header (header_name: header_prefix + value). An unknown
// name, a name of another kind and a name the session may not use are all one
// 404 broker.not_found.
func (s *Server) handleHTTPBroker(w http.ResponseWriter, r *http.Request) {
	rc, ok := s.brokerRunContext(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), pathHTTPBroker)
	name, rawPath, _ := strings.Cut(rest, "/")
	if rawPath != "" {
		if _, ok := brokerSegments(rawPath); !ok {
			writeBrokerError(w, http.StatusBadRequest, codeBrokerBadPath, msgBrokerBadPath)
			return
		}
	}
	if !brokerNamePattern.MatchString(name) {
		writeBrokerNotFound(w)
		return
	}
	cred, err := s.Portal.BrokerHTTP(r.Context(), rc, name)
	if err != nil {
		writeBrokerPortalError(w, err)
		return
	}
	if cred == nil {
		writeBrokerNotFound(w)
		return
	}
	base, err := url.Parse(cred.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" {
		writeBrokerNotFound(w)
		return
	}
	target := *base
	basePath := strings.TrimSuffix(base.EscapedPath(), "/")
	raw := basePath + "/" + rawPath
	if dec, err := url.PathUnescape(raw); err == nil {
		target.Path, target.RawPath = dec, raw
	}
	target.RawQuery = r.URL.RawQuery
	target.Fragment = ""
	if s.brokerRewriteURL != nil {
		s.brokerRewriteURL(&target)
	}
	s.forwardBroker(w, r, brokerUpstream{
		target: &target, cred: cred, logKind: routing.VaultAccessHTTP,
		headerName: cred.HeaderName, headerVal: cred.HeaderPrefix + cred.Value,
	})
}
