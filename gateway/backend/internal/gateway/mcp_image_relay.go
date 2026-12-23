// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/images"
	"strings"
)

// mcpSessionPrefix starts the session id of a request the built-in MCP image
// server makes: "mcp:<slug>".
const mcpSessionPrefix = "mcp:"

// mcpImageRelay sends the image requests of the built-in MCP image server to the
// gateway's own image endpoints as the calling principal, so RBAC, routing,
// usage, budgets and energy accounting apply as for any image request. It
// implements images.Relay.
type mcpImageRelay struct{ s *Server }

// errMCPRelayUnavailable means the relay cannot sign the request: the gateway
// has no self address or internal secret, or a service principal presented no
// bearer.
var errMCPRelayUnavailable = errors.New("mcp image relay is not available")

// Generate posts the JSON body to /v1/images/generations.
func (r mcpImageRelay) Generate(ctx context.Context, p mcpgw.Principal, slug string, jsonBody []byte) (int, []byte, error) {
	return r.do(ctx, p, slug, "/v1/images/generations", "application/json", jsonBody)
}

// Edit posts the multipart body to /v1/images/edits.
func (r mcpImageRelay) Edit(ctx context.Context, p mcpgw.Principal, slug, contentType string, body []byte) (int, []byte, error) {
	return r.do(ctx, p, slug, "/v1/images/edits", contentType, body)
}

func (r mcpImageRelay) do(ctx context.Context, p mcpgw.Principal, slug, path, contentType string, body []byte) (int, []byte, error) {
	s := r.s
	if s.selfBaseURL == "" || s.internalAuthSecret == "" {
		return 0, nil, errMCPRelayUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.selfBaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if err := s.setMCPImageHeaders(req, p, slug, contentType); err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	// The whole body: the answer is one buffered JSON document, and the chat's
	// image run reads it unbounded for the same reason.
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, payload, nil
}

// setMCPImageHeaders signs the loopback request as p. A user principal uses the
// trusted loopback pair naming the user plus the run-as header naming the
// effective token (not for the full grant of the portal chat, which has none); a
// service principal forwards its own bearer, the same credential to the same
// gateway. Either way the internal secret is sent, so the gateway keeps the MCP
// source marker and attributes the usage row to session "mcp:<slug>".
func (s *Server) setMCPImageHeaders(req *http.Request, p mcpgw.Principal, slug, contentType string) error {
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(internalAuthHeaderName, s.internalAuthSecret)
	req.Header.Set(sessionHeaderName, mcpSessionPrefix+slug)
	req.Header.Set(mcpSourceHeaderName, "1")
	// Only a portal chat caller's relayed image call is exempt from capture; an
	// API token's keeps its own capture flag.
	if p.Token.PortalChat {
		req.Header.Set(portalChatHeaderName, "1")
	}
	if p.Token.IsService() {
		if p.Bearer == "" {
			return errMCPRelayUnavailable
		}
		req.Header.Set("Authorization", p.Bearer)
		return nil
	}
	// Fail closed: a user principal is either the portal chat's full grant or has
	// a token to run as. Anything else would run with the bare user's rights.
	if !p.FullGrant && p.Token.ID == "" {
		return errMCPRelayUnavailable
	}
	req.Header.Set(internalUserHeaderName, p.Token.UserID)
	if !p.FullGrant {
		req.Header.Set(runAsHeaderName, p.Token.ID)
	}
	return nil
}

// ImageModels lists the gateway models token may use for images and, of those,
// the ones that take a source image: its own model listing filtered by the
// Image and ImageEdit flags. It implements images.Models.
func (s *Server) ImageModels(ctx context.Context, token auth.Token) (image, edit []string, err error) {
	if s.Portal == nil {
		return nil, nil, errors.New("the portal is not configured")
	}
	for _, m := range s.Portal.Models(ctx, token).Data {
		if m.Image {
			image = append(image, m.ID)
		}
		if m.ImageEdit {
			edit = append(edit, m.ID)
		}
	}
	return image, edit, nil
}

// mcpImageOptions wires the image server to this gateway: the loopback relay as
// the caller, the caller's model listing, the image ids in the routing store,
// sealed like chat blobs, and the gateway's own upload limit for edit sources.
func (s *Server) mcpImageOptions(routes images.Store, sealer images.Sealer) images.Options {
	return images.Options{
		Relay:          mcpImageRelay{s: s},
		Models:         s,
		Store:          routes,
		Sealer:         sealer,
		MaxSourceBytes: s.imageEditBodyLimit(),
	}
}

// mcpSessionSource reports whether h is a request of the built-in MCP image
// server: the marker and the internal secret together. (serveWith already drops
// the marker from every request without the secret; this is the second check.)
func mcpSessionSource(h http.Header) bool {
	return strings.TrimSpace(h.Get(mcpSourceHeaderName)) != "" && h.Get(internalAuthHeaderName) != ""
}
