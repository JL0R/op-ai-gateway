// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/routing"
	"strings"
)

const (
	gitServiceUpload  = "git-upload-pack"
	gitServiceReceive = "git-receive-pack"
	gitInfoRefs       = "info/refs"
)

// handleGitBroker backs GET|POST /git/{host}/{path...}: the git smart HTTP
// protocol relayed to https://{host}/{path} with the credential of the
// session's matching git entry. Allowed: GET <repo>/info/refs?service=
// git-upload-pack|git-receive-pack and POST <repo>/git-upload-pack|
// git-receive-pack; everything else is 404. receive-pack (and its probe) needs
// allow_push on the entry.
func (s *Server) handleGitBroker(w http.ResponseWriter, r *http.Request) {
	rc, ok := s.brokerRunContext(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), pathGitBroker)
	segs, ok := brokerSegments(rest)
	if !ok {
		writeBrokerError(w, http.StatusBadRequest, codeBrokerBadPath, msgBrokerBadPath)
		return
	}
	rawHost, rawPath, _ := strings.Cut(rest, "/")
	host, ok := brokerHost(rawHost)
	if !ok {
		writeBrokerError(w, http.StatusBadRequest, codeBrokerBadPath, msgBrokerBadPath)
		return
	}
	service, repo, shapeOK := gitRequestShape(r, segs[1:])
	if !shapeOK {
		writeBrokerNotFound(w)
		return
	}
	cred, err := s.Portal.BrokerGit(r.Context(), rc, host, repo)
	if err != nil {
		writeBrokerPortalError(w, err)
		return
	}
	push := service == gitServiceReceive
	kind := routing.VaultAccessGitFetch
	if push {
		kind = routing.VaultAccessGitPush
		if cred == nil || !cred.AllowPush {
			s.logBroker(r.Context(), cred, kind, "refused", 0)
			writeBrokerError(w, http.StatusForbidden, codeBrokerPushNotAllowed, msgBrokerPushNotAllowed)
			return
		}
	}
	target := brokerTarget("https://"+host+"/"+rawPath, r.URL.RawQuery)
	if s.brokerRewriteURL != nil {
		s.brokerRewriteURL(target)
	}
	up := brokerUpstream{target: target, cred: cred, logKind: kind}
	if cred != nil {
		up.headerName = "Authorization"
		up.headerVal = "Basic " + base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Value))
	}
	s.forwardBroker(w, r, up)
}

// gitRequestShape accepts the four smart HTTP requests and returns the
// service they name and the repository path ("owner/repo.git") in front of the
// protocol suffix.
func gitRequestShape(r *http.Request, segs []string) (service, repo string, ok bool) {
	n := len(segs)
	switch {
	case r.Method == http.MethodGet && n >= 3 && segs[n-2] == "info" && segs[n-1] == "refs":
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["service"]) != 1 {
			return "", "", false
		}
		svc := q.Get("service")
		if svc != gitServiceUpload && svc != gitServiceReceive {
			return "", "", false
		}
		return svc, strings.Join(segs[:n-2], "/"), true
	case r.Method == http.MethodPost && n >= 2 && (segs[n-1] == gitServiceUpload || segs[n-1] == gitServiceReceive):
		return segs[n-1], strings.Join(segs[:n-1], "/"), true
	}
	return "", "", false
}

// brokerTarget parses a built upstream URL. The escaped path is kept as sent.
func brokerTarget(raw, rawQuery string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return &url.URL{}
	}
	u.RawQuery = rawQuery
	return u
}
