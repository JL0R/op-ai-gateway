// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"strconv"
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
	codexSearchLimitText    = "Web search is unavailable: this token's usage limit is reached."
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
//   - off: a 200 saying search is switched off, no upstream call, no admission;
//   - gateway: the gateway's own search, without resolving anything;
//   - auto and vendor: the request's model is resolved as a Responses request
//     would be, and a ChatGPT subscription target that ordinary resolution gives
//     this token gets the call relayed to its backend; every other outcome
//     (including every resolution failure and every vendor failure) takes the
//     gateway search.
//
// Every request that is not switched off is admitted against the principal's
// limits first (gate, then admission, then resolve, the ordinary order), whoever
// answers it: a principal at its rate limit, quota or budget gets a 200 saying so
// and neither a vendor call nor a search. Like every admission denial this writes
// no usage row. Nothing here answers Codex with an inference error: the only 4xx
// are authentication, scope and unreadable JSON, because Codex retries or
// surfaces anything else as a transport error.
func (s *Server) handleCodexAlphaSearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	// The vendor call can outlast the server's write deadline, and a web.run body
	// can carry an image: lifted and uncapped like /v1/responses.
	liftInferenceDeadlines(w)
	raw, ok := readRawJSONUnlimited(w, r)
	if !ok {
		return
	}
	if token.CodexSearchMode == codexSearchModeOff {
		writeCodexSearchOutput(w, codexSearchOffOutput)
		return
	}
	var pf preflight
	var gated bool
	if token.CodexSearchMode != codexSearchModeGateway {
		if model, _ := sniffRoutingModel(raw); model != "" {
			// The gate writes its refusals (unknown model, not allowed, ...) to a
			// discarding writer: here they only mean "no vendor".
			var handled bool
			pf, handled = s.inferenceGate(&discardResponseWriter{}, r, token, raw, inferenceShape{apiFlavor: inference.APIFlavorOpenAIResponses, endpoint: endpointAlphaSearch, model: model})
			gated = !handled
		}
	}
	if output, denied := s.codexSearchAdmission(r, token); denied {
		writeCodexSearchOutput(w, output)
		return
	}
	if gated && s.relayCodexSearchToVendor(w, r, token, raw, pf) {
		return
	}
	var req codexSearchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeCodexSearchOutput(w, codexSearchBadShapeText)
		return
	}
	writeJSON(w, http.StatusOK, s.runCodexGatewaySearch(r.Context(), token, req))
}

// codexSearchAdmission is admitPrincipal's verdict in the words Codex shows its
// model: denied is true with the output to answer when the principal's rate
// limit, quota or budget refuses the request, with the wait appended when the
// limiter knows one.
func (s *Server) codexSearchAdmission(r *http.Request, token auth.Token) (output string, denied bool) {
	p, ok := principalFor(token)
	if !ok {
		return "", false
	}
	a := s.Limiter.Evaluate(r.Context(), p)
	if a.Allow {
		return "", false
	}
	output = codexSearchLimitText
	if secs := int(math.Ceil(a.RetryAfter.Seconds())); secs > 0 {
		output += " Try again in " + strconv.Itoa(secs) + " s."
	}
	return output, true
}

// relayCodexSearchToVendor relays the raw search body to the ChatGPT subscription
// backend and reports true when the vendor answered it. It reports false, having
// written nothing to w, when the request is not for the vendor (no subscription
// target, whatever the reason) or the vendor failed it (a transport error or any
// non-2xx answer, which is recorded as an error row by the relay): the caller then
// takes the gateway search, so Codex never sees a vendor or inference error.
//
// It follows /v1/responses' dispatch with deliberate differences: pf is the gate's
// result (the model override and allowlist already judged, admission spent by the
// caller); the resolve is decision-only (inference.Request.CheckOnly), so a
// self-hosted model that only decides "gateway" never parks in the admission queue,
// signals scale-out demand or marks a dispatch; a vendor cost refusal is just a
// failed resolve and falls to the gateway; and there is no reselect and no vendor
// failover, because a failure falls to the gateway search instead.
func (s *Server) relayCodexSearchToVendor(w http.ResponseWriter, r *http.Request, token auth.Token, raw []byte, pf preflight) bool {
	if s.Resolver == nil {
		return false
	}
	check := pf.Req
	check.CheckOnly = true
	target, err := s.resolveTarget(r.Context(), &token, check)
	if err != nil || !isOpenAISubscriptionTarget(target) || !targetServesFlavor(target, pf.Req.APIFlavor) {
		return false
	}
	// The answer is held back until it is known to be a success: a failure is
	// discarded (its usage row is still recorded by the relay).
	// It is also a complete success: a 2xx status line is written before the body
	// is read, so a transfer cut off mid-body (or an answer over the hold's cap)
	// would otherwise reach Codex as a truncated document.
	held := &heldResponseWriter{h: http.Header{}, status: http.StatusOK}
	var copyErr error
	s.proxyNative(held, r, nativeRelay{
		token:    token,
		target:   target,
		path:     upstreamPath(target, pf.Req.APIFlavor, endpointAlphaSearch),
		raw:      raw,
		pfReq:    pf.Req,
		endpoint: endpointAlphaSearch,
		copyErr:  &copyErr,
	})
	if held.status < 200 || held.status > 299 || copyErr != nil || held.overflowed {
		return false
	}
	maps.Copy(w.Header(), held.h)
	w.WriteHeader(held.status)
	_, _ = w.Write(held.body.Bytes())
	return true
}

// heldResponseWriter buffers a response so the caller can decide afterwards
// whether it reaches the client. Its buffer is bounded by heldResponseCap: a
// write past it is refused (which ends the relay's copy with an error) and sets
// overflowed, so a vendor cannot make the gateway buffer without limit.
type heldResponseWriter struct {
	h          http.Header
	status     int
	body       bytes.Buffer
	overflowed bool
}

// heldResponseCap bounds a held vendor answer. A search answer is a few
// kilobytes to a few hundred; 8 MiB is far above any and still small.
const heldResponseCap = 8 << 20

var errHeldResponseTooLarge = errors.New("held response over its cap")

func (d *heldResponseWriter) Header() http.Header    { return d.h }
func (d *heldResponseWriter) WriteHeader(status int) { d.status = status }
func (d *heldResponseWriter) Write(p []byte) (int, error) {
	if d.body.Len()+len(p) > heldResponseCap {
		d.overflowed = true
		return 0, errHeldResponseTooLarge
	}
	return d.body.Write(p)
}
func (d *heldResponseWriter) Flush() { /* held until the caller decides */ }

// discardResponseWriter takes a response nobody will read.
type discardResponseWriter struct{ h http.Header }

func (d *discardResponseWriter) Header() http.Header {
	if d.h == nil {
		d.h = http.Header{}
	}
	return d.h
}
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardResponseWriter) WriteHeader(int)             { /* discarded */ }
