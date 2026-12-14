// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"time"
)

// apiFlavorOpenAICompletions is the request flavor of POST /v1/completions
// (ADR-149). It is never stored: NormalizeAPIFlavor folds it onto the coarse
// openai flavor, so every application serving OpenAI text is a candidate and
// the fim capability alone narrows them. It labels usage rows and selects
// upstreamPath's FIM branch.
const apiFlavorOpenAICompletions = "openai_completions"

// codeCompletionsUpstreamError is the code of the gateway's envelope for an
// upstream failure on /v1/completions: a non-2xx (under the upstream's own
// status) and an answer the gateway cannot relay (502). API surface, like the
// request codes compat.ParseCompletionsRequest answers with.
const codeCompletionsUpstreamError = "completions.upstream_error"

// completionsBodyLimit bounds the client's JSON body (413
// request.body_too_large above it) and the upstream answer the gateway buffers
// to translate: the /v1/decisions default. A FIM request carries at most a
// file's worth of prefix and suffix.
const completionsBodyLimit = 32 << 20

// completionsInferenceShape is the shape handleOpenAICompletions hands the ONE
// preflight gate: the openai_completions flavor, the completions endpoint and
// the fim requirement, which keeps every mapping without a fim verdict (and,
// through the resolver's vendor rule, every vendor account) out of candidacy.
func completionsInferenceShape(model string) inferenceShape {
	return inferenceShape{
		apiFlavor:            apiFlavorOpenAICompletions,
		endpoint:             endpointCompletions,
		model:                model,
		requiredCapabilities: []string{routing.CapabilityFIM},
	}
}

// completionsWire is how one upstream serves fill-in-the-middle: the path it
// is called on (a function of the target, since the Copilot path names the
// model), the body built from the client's request and the upstream model, and
// the translation of its answer into OpenAI's text_completion.
type completionsWire struct {
	path      func(target routing.Target) string
	build     func(req compat.CompletionsRequest, upstreamModel string) []byte
	translate func(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error)
}

// fixedPath is a completionsWire path that is the same for every target.
func fixedPath(path string) func(routing.Target) string {
	return func(routing.Target) string { return path }
}

// infillWire is llama.cpp's /infill, which llama-swap proxies by the body's
// model.
var infillWire = completionsWire{path: fixedPath("/infill"), build: compat.BuildInfillBody, translate: compat.TranslateInfillAnswer}

// ollamaGenerateWire is Ollama's /api/generate with a suffix.
var ollamaGenerateWire = completionsWire{path: fixedPath("/api/generate"), build: compat.BuildOllamaGenerateBody, translate: compat.TranslateOllamaGenerateAnswer}

// copilotCompletionsWire is the GitHub Copilot proxy's
// /v1/engines/{model}/completions for a Copilot completion row
// (routing.Target.CopilotCompletions); the host is the account's proxy host,
// substituted at dispatch (copilotAuthCtx). REVERSE-ENGINEERED / VERIFY-LIVE.
var copilotCompletionsWire = completionsWire{path: copilotEnginesPath, build: compat.BuildCopilotCompletionsBody, translate: compat.TranslateCopilotCompletionsAnswer}

// copilotEnginesPath is the proxy path of target's upstream model, its id
// path-escaped (a model id may hold "/" or ":", isModelIDByte).
func copilotEnginesPath(target routing.Target) string {
	return "/v1/engines/" + url.PathEscape(target.ProviderModel) + "/completions"
}

// completionsWireFor is the FIM wire of target: the Copilot proxy's for a
// Copilot completions target, else that of its effective kind (a server_agent
// child's runtime spec type included); ok is false for a target that serves no
// FIM. Its kind cases are exactly routing.FIMKinds, the kinds a fim:yes verdict
// may be written for, which a test pins.
func completionsWireFor(target routing.Target) (completionsWire, bool) {
	if target.CopilotCompletions {
		return copilotCompletionsWire, true
	}
	switch target.EffectiveKind() {
	case routing.ProviderLlamaCPP, routing.ProviderLlamaSwap:
		return infillWire, true
	case routing.ProviderOllama:
		return ollamaGenerateWire, true
	}
	return completionsWire{}, false
}

// handleOpenAICompletions serves POST /v1/completions (and
// /openai/v1/completions): an OpenAI legacy completions request for
// fill-in-the-middle, relayed to a fim-capable model's own FIM endpoint and
// answered as OpenAI's text_completion (ADR-149). Bearer only (gateway:use or
// llm:invoke): a browser session cookie and the internal loopback are no way
// in. It never streams.
func (s *Server) handleOpenAICompletions(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	liftInferenceDeadlines(w)
	raw, ok := readRawJSONLimit(w, r, completionsBodyLimit)
	if !ok {
		return
	}
	creq, perr := compat.ParseCompletionsRequest(raw)
	if perr != nil {
		writeRequestError(w, perr)
		return
	}
	token, ok = s.runAsPrincipal(w, r, token)
	if !ok {
		return
	}
	pf, handled := s.inferencePreflight(w, r, token, raw, completionsInferenceShape(creq.Model))
	if handled {
		return
	}
	s.relayCompletions(w, r, completionsCall{token: token, req: pf.Req, raw: raw, creq: creq})
}

// completionsCall is one /v1/completions request past the preflight: the
// principal, the gated request (pf.Req), the client's bytes and their parse.
type completionsCall struct {
	token auth.Token
	req   inference.Request
	raw   []byte
	creq  compat.CompletionsRequest
}

// relayCompletions resolves an already-gated request and relays the body its
// target's FIM wire builds via proxyNative; the answer comes back through
// relayCompletionsResponse. Every refusal is answered and recorded here; a
// gone instance re-runs this whole path (relayAgain).
func (s *Server) relayCompletions(w http.ResponseWriter, r *http.Request, c completionsCall) {
	start := time.Now()
	target, wire, ok := s.resolveCompletionsTarget(w, r, &c, start)
	if !ok {
		return
	}
	s.proxyNative(w, r, nativeRelay{
		token:        c.token,
		target:       target,
		path:         wire.path(target),
		raw:          c.raw,
		pfReq:        c.req,
		endpoint:     endpointCompletions,
		upstreamBody: wire.build(c.creq, effectiveProviderModel(target, c.req.Model)),
		completionsRewrite: &completionsRewrite{
			translate:   wire.translate,
			clientModel: c.req.RequestedModel,
			created:     start.Unix(),
		},
		reselect: relayAgain(c.req, func(again inference.Request) {
			next := c
			next.req = again
			s.relayCompletions(w, r, next)
		}),
	})
}

// resolveCompletionsTarget resolves the target of an already-gated request
// and applies the two post-resolve checks. The first is the text dispatch's
// own (resolveTranslateTarget): a server_agent child whose runtime spec
// narrows its flavors to images, audio or decisions only serves no text, so no
// FIM either -- and one the chat route serves (a text flavor, or a spec stored
// with none) is served here too, matching the listing, which offers
// completions on every chat row with fim. The second is the FIM wire of the
// target's effective kind (a fim:yes row on a kind without one is refused
// rather than sent a path it cannot serve). On a refusal it has already
// answered and recorded, and ok is false. c is a pointer because resolveTarget
// refreshes the token's last-used model through it.
func (s *Server) resolveCompletionsTarget(w http.ResponseWriter, r *http.Request, c *completionsCall, start time.Time) (routing.Target, completionsWire, bool) {
	target, err := s.resolveTarget(r.Context(), &c.token, c.req)
	if err != nil {
		s.recordCompletionsRoutingFailure(w, r, *c, start, routing.Target{}, err)
		return routing.Target{}, completionsWire{}, false
	}
	if targetIsImagesOnly(target) || targetIsAudioOnly(target) || targetIsDecisionsOnly(target) {
		slog.Debug("completions request rejected: resolved target's effective flavors serve no text",
			"path", r.URL.Path, "model", c.req.Model, "server", s.serverName(target.ServerID), "route_id", target.RouteID)
		s.recordCompletionsRoutingFailure(w, r, *c, start, target, routing.ErrNoModelRoute)
		return routing.Target{}, completionsWire{}, false
	}
	wire, ok := completionsWireFor(target)
	if !ok {
		slog.Debug("completions request rejected: the resolved target's kind serves no fill-in-the-middle",
			"path", r.URL.Path, "model", c.req.Model, "kind", target.EffectiveKind(), "server", s.serverName(target.ServerID), "route_id", target.RouteID)
		s.recordCompletionsRoutingFailure(w, r, *c, start, target, routing.ErrModelNotCapable)
		return routing.Target{}, completionsWire{}, false
	}
	return target, wire, true
}

// recordCompletionsRoutingFailure answers a request refused before any
// upstream call by a routing error and records its usage row. target is the
// resolved target of a post-resolve refusal (the row is attributed to it, so
// Activity shows which mapping refused; its provider path stays "" when the
// kind has no FIM wire) and the zero Target when routing itself failed. A
// vendor cost limit refusal is answered but records no row, as on the other
// routes.
func (s *Server) recordCompletionsRoutingFailure(w http.ResponseWriter, r *http.Request, c completionsCall, start time.Time, target routing.Target, err error) {
	if writeVendorCostRefusal(w, c.token, c.req.APIFlavor, err) {
		return
	}
	status := completionHTTPStatus(err)
	code := completionErrorCode(err)
	if errors.Is(err, routing.ErrAdmissionQueueTimeout) || errors.Is(err, routing.ErrAdmissionQueueFull) {
		slog.Warn("completions request admission rejected", "path", r.URL.Path, "model", c.req.Model, "code", code, "status", status)
	} else {
		slog.Debug("completions request rejected: routing failed", "path", r.URL.Path, "model", c.req.Model, "code", code, "status", status, "err", err)
	}
	body := writeCompletionErrorCaptured(w, err)
	capture := buildCaptureInput(s.capturingEnabled(c.token), c.token.UserID, c.token.Secret, r, c.raw, w.Header(), body, status, c.req.APIFlavor)
	s.recordUsage(start, c.token, c.req, target, provider.Response{}, code, "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: status, ContentType: jsonContentType, BillingUnit: billingUnitFor(c.req.APIFlavor), Endpoint: endpointCompletions}, nextRequestID(), capture, nil)
}
