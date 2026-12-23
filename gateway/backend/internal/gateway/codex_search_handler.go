// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
)

// The values of a token's codex_search_mode, as portal validates and stores them.
// auto (and the empty value of a token row that predates the setting) decides by
// the request's model; vendor prefers the subscription too, but is stated by the
// user; gateway always searches with the gateway's own instance.
const (
	codexSearchModeGateway = "gateway"
	codexSearchModeOff     = "off"
)

const (
	codexSearchOffOutput    = "Web search is switched off for this token."
	codexSearchNotSetUpText = "Web search is not set up for this token."
	codexSearchBadShapeText = "The web search request could not be read."
)

// codexSearchRequest is the part of Codex's web.run request the gateway's own
// search reads (design 2.3): the vendor relay forwards the raw body and reads
// only the model.
type codexSearchRequest struct {
	ID       string              `json:"id"`
	Model    string              `json:"model"`
	Commands codexSearchCommands `json:"commands"`
}

// codexSearchCommands are the commands web.run can send. Other collects every
// command the gateway does not know by name, so the answer can say it is not
// supported here instead of dropping it silently.
type codexSearchCommands struct {
	SearchQuery []codexSearchQuery         `json:"search_query"`
	Open        []codexSearchOpen          `json:"open"`
	Find        []codexSearchFind          `json:"find"`
	Other       map[string]json.RawMessage `json:"-"`
}

type codexSearchQuery struct {
	Q       string   `json:"q"`
	Recency *int     `json:"recency"`
	Domains []string `json:"domains"`
}

// codexSearchOpen opens a page by a plain URL or by a ref_id of an earlier result.
type codexSearchOpen struct {
	RefID  string `json:"ref_id"`
	Lineno *int   `json:"lineno"`
}

type codexSearchFind struct {
	RefID   string `json:"ref_id"`
	Pattern string `json:"pattern"`
}

// UnmarshalJSON decodes the known commands and collects the rest in Other.
// response_length is a setting that travels beside the commands, not a command.
func (c *codexSearchCommands) UnmarshalJSON(data []byte) error {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	type plain codexSearchCommands
	var known plain
	if err := json.Unmarshal(data, &known); err != nil {
		return err
	}
	*c = codexSearchCommands(known)
	for name, raw := range all {
		switch name {
		case "search_query", "open", "find", "response_length":
		default:
			if c.Other == nil {
				c.Other = map[string]json.RawMessage{}
			}
			c.Other[name] = raw
		}
	}
	return nil
}

// codexSearchResponse is the answer shape Codex reads. The gateway's own search
// never fills encrypted_output (only the vendor's answer carries one, and that
// is relayed untouched).
type codexSearchResponse struct {
	Output  string              `json:"output"`
	Results []codexSearchResult `json:"results"`
}

type codexSearchResult struct {
	Type    string `json:"type"`
	Domain  string `json:"domain"`
	RefID   string `json:"ref_id"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// writeCodexSearchOutput answers 200 with a text output and no results: how every
// outcome that is not a search result reaches Codex. A 4xx would be retried or
// surfaced as a transport error, so only authentication, scope and unreadable
// JSON are ever refused.
func writeCodexSearchOutput(w http.ResponseWriter, output string) {
	writeJSON(w, http.StatusOK, codexSearchResponse{Output: output, Results: []codexSearchResult{}})
}

// handleCodexAlphaSearch serves POST /v1/alpha/search, the endpoint Codex's
// standalone web search (web.run) calls under its configured base URL.
//
// The token's codex_search_mode picks who answers:
//
//   - off: a 200 saying search is switched off, no upstream call;
//   - gateway: the gateway's own search, without resolving anything;
//   - auto and vendor: the request's model is resolved as a Responses request
//     would be, and a ChatGPT subscription target that ordinary resolution gives
//     this token gets the call relayed to its backend; every other outcome
//     (including every resolution failure) takes the gateway search.
//
// The model is resolved only to choose, so a failure to resolve it never answers
// Codex with an inference error (see relayCodexSearchToVendor).
func (s *Server) handleCodexAlphaSearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	switch token.CodexSearchMode {
	case codexSearchModeOff:
		writeCodexSearchOutput(w, codexSearchOffOutput)
		return
	case codexSearchModeGateway:
	default:
		model, _ := sniffRoutingModel(raw)
		if s.relayCodexSearchToVendor(w, r, token, raw, model) {
			return
		}
	}
	var req codexSearchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeCodexSearchOutput(w, codexSearchBadShapeText)
		return
	}
	s.runCodexGatewaySearch(w, r, token, req)
}

// relayCodexSearchToVendor relays the raw search body to the ChatGPT subscription
// backend and reports true, or reports false having written nothing, which sends
// the caller to the gateway search.
//
// The shared gate is used without its writer: inferenceGate and admitPrincipal
// write their refusals (unknown model, not allowed, no route, a limit) straight to
// the ResponseWriter, and none of those may reach Codex here, so they write to a
// discarding writer and only their verdict is read. What passes is exactly what an
// ordinary /v1/responses request of this token would pass: the model override and
// allowlist, resolution, the subscription's flavor, and the principal's admission
// (spent only once a subscription target is certain, so a request that takes the
// gateway search spends none here). Only then is the vendor called.
func (s *Server) relayCodexSearchToVendor(w http.ResponseWriter, r *http.Request, token auth.Token, raw []byte, model string) bool {
	if model == "" || s.Resolver == nil {
		return false
	}
	quiet := &discardResponseWriter{}
	pf, handled := s.inferenceGate(quiet, r, token, raw, inferenceShape{apiFlavor: inference.APIFlavorOpenAIResponses, endpoint: endpointAlphaSearch, model: model})
	if handled {
		return false
	}
	target, err := s.resolveTarget(r.Context(), &token, pf.Req)
	if err != nil || !isOpenAISubscriptionTarget(target) || !targetServesFlavor(target, pf.Req.APIFlavor) {
		return false
	}
	if _, denied := s.admitPrincipal(quiet, r, token, pf.Req.APIFlavor); denied {
		return false
	}
	s.proxyNative(w, r, nativeRelay{
		token:    token,
		target:   target,
		path:     upstreamPath(target, pf.Req.APIFlavor, endpointAlphaSearch),
		raw:      raw,
		pfReq:    pf.Req,
		endpoint: endpointAlphaSearch,
	})
	return true
}

// discardResponseWriter takes a response nobody will read.
type discardResponseWriter struct{ h http.Header }

func (d *discardResponseWriter) Header() http.Header {
	if d.h == nil {
		d.h = http.Header{}
	}
	return d.h
}
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardResponseWriter) WriteHeader(int)             {}

// runCodexGatewaySearch answers a search with the gateway's own web search
// instance. Until that search exists it says web search is not set up for this
// token, which Codex shows to the model.
func (s *Server) runCodexGatewaySearch(w http.ResponseWriter, _ *http.Request, _ auth.Token, _ codexSearchRequest) {
	writeCodexSearchOutput(w, codexSearchNotSetUpText)
}
