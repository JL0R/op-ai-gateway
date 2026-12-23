// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"strings"
)

// The values of a token's codex_image_target, as portal's service_codex_image_target.go
// validates and stores them.
const (
	codexImageTargetOff           = "off"
	codexImageTargetMappingPrefix = "mapping:"
)

// applyCodexImageTarget applies the token's codex_image_target to a request for
// Codex's built-in image tool, which always sends the bare model name
// gpt-image-2 and so has no way to name a local model. Only that exact name is
// affected: a prefixed name (oa/gpt-image-2), another model, and every token with
// auto (or nothing stored) resolve exactly as before.
//
//   - off refuses the request as routing.ErrNoModelRoute, even when a row named
//     gpt-image-2 exists (the OpenAI subscription's, a Copilot's);
//   - mapping:<id> sets req.MappingOverrideID, which the resolver serves from that
//     mapping and re-checks on every request, and keeps the client's name as
//     RequestedModel.
//
// It runs on the request as the client named it, BEFORE the token's model
// override rules: the mapping is the token's explicit choice and wins over
// ModelOverride and ServerOverride for this request. A stored mapping:<id> with
// an empty id is no mapping and changes nothing.
func applyCodexImageTarget(token auth.Token, req inference.Request) (inference.Request, error) {
	if req.Model != routing.OpenAISubscriptionImageModel {
		return req, nil
	}
	switch {
	case token.CodexImageTarget == codexImageTargetOff:
		return req, routing.ErrNoModelRoute
	case strings.HasPrefix(token.CodexImageTarget, codexImageTargetMappingPrefix):
		if id := strings.TrimPrefix(token.CodexImageTarget, codexImageTargetMappingPrefix); id != "" {
			req.MappingOverrideID = id
			req.RequestedModel = req.Model
		}
	}
	return req, nil
}

// codexImageServedModel is the model name a service token's allowlist is judged
// against for a request carrying a mapping override: the mapping's gateway model
// name, the model actually served, not gpt-image-2. ok is false when the mapping
// cannot be read (missing, or a store error), in which case the resolver refuses
// the request as no-route and the preflight leaves the verdict to it.
func (s *Server) codexImageServedModel(ctx context.Context, req inference.Request) (string, bool) {
	if s.Routes == nil {
		return "", false
	}
	mapping, err := s.Routes.MappingByID(ctx, req.MappingOverrideID)
	if err != nil {
		return "", false
	}
	return mapping.GatewayModelName, true
}
