// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
)

// codexFeatures is the answer of GET /v1/codex/features: what Codex behind this
// token may be offered.
type codexFeatures struct {
	ImageGeneration bool `json:"image_generation"`
	WebSearch       bool `json:"web_search"`
}

// handleCodexFeatures serves GET /v1/codex/features, which gateway-connect asks
// before it writes Codex's provider config: Codex offers its built-in image tool
// only when the config carries the x-openai-actor-authorization header, so the
// header is set only for a token the gateway would actually serve an image.
//
//   - image_generation is what a real gpt-image-2 request on POST
//     /v1/images/generations from this token would get (imageGenerationAvailable);
//   - web_search is true unless the token's codex_search_mode is off: the search
//     endpoint answers every other mode (the gateway's own search is the floor).
//
// It answers 200 for every authenticated, scoped caller: an image the token
// cannot get is false, never an error. Scopes are the search endpoint's.
//
// The probe reads the caller's own request headers, so a server-override header
// that a client sends only on its real image calls, not on this probe, can make
// the answer differ from what those calls get. runAsPrincipal and the loopback
// auth pair are deliberately not applied: the endpoint is bearer-only, like the
// search endpoint it sits beside.
func (s *Server) handleCodexFeatures(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireAnyScope(w, r, scopeGatewayUse, scopeLLMInvoke)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, codexFeatures{
		ImageGeneration: s.imageGenerationAvailable(r, token),
		WebSearch:       token.CodexSearchMode != codexSearchModeOff,
	})
}

// imageGenerationAvailable reports whether a gpt-image-2 request on
// /v1/images/generations from token would resolve to a target that serves it. It
// runs the images endpoint's own gate (codex_image_target, model override, server
// override, the service model allowlist) with a discarding writer, then resolves
// decision-only (inference.Request.CheckOnly) straight through the resolver: no
// last-used-model write, no vendor cost gate, no parking, no demand signal, and
// no admission, so asking spends nothing of the principal's limits. A gate
// refusal or any resolution failure means false; a limit that would refuse the
// request at this moment does not, because it passes and the tool stays useful.
func (s *Server) imageGenerationAvailable(r *http.Request, token auth.Token) bool {
	if s.Resolver == nil {
		return false
	}
	pf, handled := s.inferenceGate(&discardResponseWriter{}, r, token, nil, inferenceShape{
		apiFlavor:            apiFlavorImages,
		endpoint:             endpointImages,
		model:                routing.OpenAISubscriptionImageModel,
		requiredCapabilities: []string{routing.CapabilityImage},
	})
	if handled {
		return false
	}
	check := pf.Req
	check.CheckOnly = true
	target, err := s.Resolver.Resolve(r.Context(), token, check)
	return err == nil && targetServesFlavor(target, check.APIFlavor)
}
