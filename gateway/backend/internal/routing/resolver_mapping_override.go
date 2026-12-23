// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"time"
)

// resolveMappingOverride routes a request to exactly req.MappingOverrideID: a
// token's codex_image_target mapping:<id>, the way Codex's fixed model name
// gpt-image-2 reaches a local image model. The mapping's own gateway model name,
// not the requested one, drives candidate lookup.
//
// Like the token setting itself, the override does not read server health or
// application reachability: a mapping on an unhealthy server is still chosen and
// fails at dispatch.
//
// Every refusal is ErrNoModelRoute, so a mapping that lapsed since the setting
// was saved (deleted, deactivated, its image capability withdrawn, the principal
// no longer provisioned for its server, its name locked to group use, or off a
// service token's allowlist) reads as an ordinary missing route and never as a
// different model. The checks mirror portal's codexImageMappingUsable, the
// save-time predicate; routing cannot import portal, so the two are kept in step
// by tests on both sides:
//
//   - the mapping and its server are active (ActiveMappingsForModel covers the
//     mapping and its application);
//   - the principal's provisioning allows the server (filterProvisioned);
//   - the application serves the endpoint's flavor (filterServesEndpoint) and the
//     mapping carries every required capability (filterCapable);
//   - the mapping's name is not locked (groups.DirectAllowed: locked = reachable
//     only through a group, and this is a direct request);
//   - for a service token, the name passes the service allowlist, judged against
//     the model actually served rather than gpt-image-2. The gateway's preflight
//     judges the same name first (and leaves a mapping it cannot read to this
//     resolver); this check is the defense in depth that holds for any caller
//     of Resolve.
//
// The vendor accounts, affinity and the scorer are not consulted: the token
// named the mapping. Like a server override, the request is served on the
// mapping's instances (selectPinned).
func (r *Resolver) resolveMappingOverride(ctx context.Context, token auth.Token, req inference.Request, apiFlavor string, now time.Time) (Target, error) {
	mapping, err := r.store.MappingByID(ctx, req.MappingOverrideID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return Target{}, ErrNoModelRoute
	}
	if err != nil {
		return Target{}, fmt.Errorf("resolve mapping override: %w", err)
	}
	if !r.mappingOverrideAllowed(token, mapping) {
		return Target{}, ErrNoModelRoute
	}
	candidates, err := r.store.ActiveMappingsForModel(ctx, mapping.GatewayModelName, apiFlavor)
	if err != nil {
		return Target{}, fmt.Errorf("resolve mappings: %w", err)
	}
	var mine []MappingCandidate
	for _, c := range candidates {
		if c.Mapping.ID == mapping.ID && c.Server.Status == ServerStatusActive {
			mine = append(mine, c)
		}
	}
	if mine, err = r.filterProvisioned(ctx, token, mine); err != nil {
		return Target{}, err
	}
	mine = filterServesEndpoint(mine, req.APIFlavor)
	if mine, err = r.filterCapable(ctx, mine, req.RequiredCapabilities, req.APIFlavor, token.DecisionsEmulation); err != nil {
		return Target{}, err
	}
	if len(mine) == 0 {
		return Target{}, ErrNoModelRoute
	}
	pinned := mine[0]
	// A parked request keeps the checks that held at the start: the mapping is
	// re-read through the candidate lookup on the next request, not mid-wait.
	c, _, err := r.selectPinned(ctx, pinned, req, req.PreferredInstanceKey, now, func(context.Context) error { return nil })
	if errors.Is(err, errPinnedInstancesGone) {
		return Target{}, ErrNoHealthyHost
	}
	if err != nil {
		return Target{}, err
	}
	target, err := r.targetFrom(ctx, c, apiFlavor)
	if err != nil {
		return Target{}, err
	}
	target.ViaCodexImageTarget = true
	return target, nil
}

// mappingOverrideAllowed reports whether the token may be served the mapping a
// mapping override names: the mapping is active, its name is not locked to
// groups, and a service token's allowlist covers it.
func (r *Resolver) mappingOverrideAllowed(token auth.Token, mapping ModelMapping) bool {
	if mapping.Status != ServerStatusActive {
		return false
	}
	if r.groups != nil && !r.groups.DirectAllowed(mapping.GatewayModelName) {
		return false
	}
	if token.IsService() && len(token.AllowedModels) > 0 && !slices.Contains(token.AllowedModels, mapping.GatewayModelName) {
		return false
	}
	return true
}
