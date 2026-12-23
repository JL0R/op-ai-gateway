// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
)

// The values of a token's codex_image_target.
const (
	// codexImageTargetAuto is ordinary name resolution for the literal model
	// gpt-image-2: a row of that name (the OpenAI subscription's, a Copilot's)
	// serves it, with none the normal no-route error.
	codexImageTargetAuto = "auto"
	// codexImageTargetOff refuses gpt-image-2 even when a row of that name exists.
	codexImageTargetOff = "off"
	// codexImageTargetMappingPrefix introduces mapping:<id>, which sends
	// gpt-image-2 to that local image mapping whatever rows share the name.
	codexImageTargetMappingPrefix = "mapping:"
)

var (
	// ErrTokenCodexImageTargetInvalid: codex_image_target is not auto, off or
	// mapping:<id> (400 on the wire).
	ErrTokenCodexImageTargetInvalid = errors.New("token.codex_image_target_invalid")
	// ErrTokenCodexImageMappingInvalid: codex_image_target names a mapping that is
	// not an image mapping the token's principal can use (400 on the wire).
	ErrTokenCodexImageMappingInvalid = errors.New("token.codex_image_mapping_invalid")
)

// codexImageTargetOrAuto is the stored value, with an unset one read as auto (a
// record written before migration 162 by a driver that keeps no default).
func codexImageTargetOrAuto(stored string) string {
	if stored == "" {
		return codexImageTargetAuto
	}
	return stored
}

// codexImageTargetMappingID is the mapping id of a mapping:<id> value; ok is
// false for auto, off and anything else.
func codexImageTargetMappingID(target string) (id string, ok bool) {
	id, ok = strings.CutPrefix(target, codexImageTargetMappingPrefix)
	return id, ok && id != ""
}

// codexImageTargetPrincipal is the identity whose reach a token's image target
// is judged against: the token's OWN principal (its owner, or its service), never
// the caller who happens to be saving it, as validateVendorAccess does.
func codexImageTargetPrincipal(record store.TokenRecord) auth.Token {
	if record.Kind == store.TokenKindService {
		return serviceTokenPrincipal(record.ServiceID)
	}
	return userTokenPrincipal(auth.Token{UserID: record.UserID})
}

// prepareCodexImageTarget validates a request's codex_image_target for the token
// record (zero ID while creating) and returns the value the record ends with.
// nil keeps the stored one (auto for a new token) and "" means auto. The shape
// is always checked; the mapping is checked only when the value CHANGES, so
// writing the stored mapping back, even a lapsed one, is accepted and a plain
// rename never fails.
func (s *Service) prepareCodexImageTarget(ctx context.Context, record store.TokenRecord, req *string) (string, error) {
	stored := codexImageTargetOrAuto(record.CodexImageTarget)
	if req == nil {
		return stored, nil
	}
	target := strings.TrimSpace(*req)
	switch {
	case target == "":
		return codexImageTargetAuto, nil
	case target == codexImageTargetAuto || target == codexImageTargetOff:
		return target, nil
	}
	id, ok := codexImageTargetMappingID(target)
	if !ok || strings.ContainsAny(id, " \t\r\n") {
		return "", ErrTokenCodexImageTargetInvalid
	}
	if target == stored {
		return target, nil
	}
	usable, err := s.codexImageMappingUsable(ctx, record, id)
	if err != nil {
		return "", err
	}
	if !usable {
		return "", ErrTokenCodexImageMappingInvalid
	}
	return target, nil
}

// codexImageTargetActive reports whether a token's stored setting is in force.
// auto and off always are; mapping:<id> is only while the mapping still resolves
// for the token's principal. A lapsed mapping is NOT cleared: the value stays so
// the portal can show it, and a request for gpt-image-2 gets the normal no-route
// error rather than another model. A store error fails the read.
func (s *Service) codexImageTargetActive(ctx context.Context, record store.TokenRecord) (bool, error) {
	id, ok := codexImageTargetMappingID(record.CodexImageTarget)
	if !ok {
		return true, nil
	}
	return s.codexImageMappingUsable(ctx, record, id)
}

// codexImageMappingUsable is THE predicate for "may this token send its
// gpt-image-2 requests to mapping id": validation of a changed value and the
// DTO's codex_image_target_active flag both call it, so the two can never
// disagree. The request-time re-check (routing's resolveMappingOverride) cannot
// import portal and keeps its twin of these rules. It holds when:
//
//   - the mapping, its application and its server are active;
//   - the mapping's model name is not "locked" (a group-only model is an access
//     boundary: dispatch refuses it for a direct request, and a mapping:<id> target
//     is a direct request; "hidden" is a display switch only and stays usable);
//   - for a service token, the mapping's model name passes the service's model
//     allowlist exactly as the gateway's preflight modelAllowed judges it (an
//     empty allowlist allows everything), because at request time the effective
//     model is gpt-image-2, not the mapping's name, so the preflight alone would
//     let a delegate point the token at a model the allowlist excludes;
//   - the token's principal may use the server under resource-group provisioning
//     (filterVisibleMappingViews, the portal's gate for the same question);
//   - the application serves the openai_images flavor, by the runtime spec's
//     effective flavors for a server_agent mapping;
//   - the mapping's capability rows carry a yes verdict for image. A missing row
//     is unknown, not yes, as in routing's capability filter.
//
// Server health and reachability are deliberately not read: they flap, and a
// setting must not flicker between lapsed and active with them. An unknown id is
// false, not an error; a store error is returned and never read as allowed.
func (s *Service) codexImageMappingUsable(ctx context.Context, record store.TokenRecord, mappingID string) (bool, error) {
	mapping, err := s.routes.MappingByID(ctx, mappingID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if mapping.Status != routing.ServerStatusActive {
		return false, nil
	}
	allowed, err := s.codexImageModelNameAllowed(ctx, record, mapping.GatewayModelName)
	if err != nil || !allowed {
		return false, err
	}
	app, err := s.routes.ApplicationByID(ctx, mapping.ApplicationID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if app.Status != routing.ServerStatusActive {
		return false, nil
	}
	server, err := s.routes.AIServerByID(ctx, app.ServerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if server.Status != routing.ServerStatusActive {
		return false, nil
	}
	views := []mappingView{{server: server, app: app, mapping: mapping}}
	visible, err := s.filterVisibleMappingViews(ctx, codexImageTargetPrincipal(record), views)
	if err != nil {
		return false, err
	}
	if len(visible) == 0 {
		return false, nil
	}
	if !viewServesImages(views[0], s.runtimeSpecIndexForViews(ctx, views)) {
		return false, nil
	}
	rows, err := s.routes.MappingCapabilities(ctx, mappingID)
	if err != nil {
		return false, err
	}
	return routing.YesCapabilities(rows)[routing.CapabilityImage], nil
}

// codexImageModelNameAllowed applies the two name-level rules of
// codexImageMappingUsable: the name must not be locked, and a service token's
// name must be on the service's allowlist (empty = everything, as modelAllowed).
func (s *Service) codexImageModelNameAllowed(ctx context.Context, record store.TokenRecord, name string) (bool, error) {
	visByLower, err := s.modelVisibilityByLower(ctx)
	if err != nil {
		return false, err
	}
	if isLocked(visByLower[strings.ToLower(strings.TrimSpace(name))]) {
		return false, nil
	}
	if record.Kind != store.TokenKindService {
		return true, nil
	}
	allowlist, err := s.routes.ServiceAllowedModels(ctx, record.ServiceID)
	if err != nil {
		return false, err
	}
	return len(allowlist) == 0 || slices.Contains(allowlist, name), nil
}
