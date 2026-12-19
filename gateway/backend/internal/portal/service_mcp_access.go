// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
)

func sortMcpServers(list []routing.McpServer) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].ID < list[j].ID
	})
}

func mcpServerRef(srv routing.McpServer) McpServerRefDTO {
	return McpServerRefDTO{ID: srv.ID, Slug: srv.Slug, Name: srv.Name, Kind: srv.Kind, Approval: mcpconf.ApprovalOf(srv.Kind, srv.Settings)}
}

// SetMcpServerResourceGroups replaces the set of resource groups an MCP server
// is linked into (admin; the server side of the both-sided editor). Every group
// added must exist (ErrResourceGroupNotFound); all checks run before the first
// write. The change hook fires with the server id when the set changed.
func (s *Service) SetMcpServerResourceGroups(ctx context.Context, principal auth.Token, id string, rgIDs []string) error {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return err
	}
	if _, err := s.mcpServerByID(ctx, id); err != nil {
		return err
	}
	current, err := s.routes.ResourceGroupsByMcpServer(ctx, id)
	if err != nil {
		return err
	}
	add, remove := idSetDelta(current, trimmedUniqueIDs(rgIDs))
	for _, rgID := range add {
		if _, err := s.routes.ResourceGroupByID(ctx, rgID); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return ErrResourceGroupNotFound
			}
			return err
		}
	}
	if err := s.writeMcpResourceGroupLinks(ctx, add, remove, func(rgID string) (string, string) { return rgID, id }); err != nil {
		return err
	}
	if len(add)+len(remove) > 0 {
		s.mcpChange(McpChange{ServerIDs: []string{id}})
	}
	return nil
}

// SetResourceGroupMcpServers replaces the set of MCP servers linked into a
// resource group (the group side). The group right gates the whole call (404
// without a leak); ADDING a server also needs the admin scope and the server
// must exist, while dropping a link needs only the group. All checks run before
// the first write, and the change hook fires with the ids of the servers whose
// link changed.
func (s *Service) SetResourceGroupMcpServers(ctx context.Context, principal auth.Token, rgID string, serverIDs []string) error {
	if err := s.RequireMcpModule(ctx); err != nil {
		return err
	}
	if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
		return err
	}
	current, err := s.routes.ResourceGroupMcpServers(ctx, rgID)
	if err != nil {
		return err
	}
	add, remove := idSetDelta(current, trimmedUniqueIDs(serverIDs))
	if len(add) > 0 && !isAdmin(principal) {
		return ErrPrincipalForbidden
	}
	for _, sid := range add {
		if _, err := s.mcpServerByID(ctx, sid); err != nil {
			return err
		}
	}
	if err := s.writeMcpResourceGroupLinks(ctx, add, remove, func(sid string) (string, string) { return rgID, sid }); err != nil {
		return err
	}
	if changed := slices.Concat(add, remove); len(changed) > 0 {
		s.mcpChange(McpChange{ServerIDs: changed})
	}
	return nil
}

// writeMcpResourceGroupLinks applies a validated delta. pair maps an element of
// add/remove to (resource group id, server id). The missing links are written
// first, then the surplus removed; each is one idempotent row, so a retry after
// a store failure converges. A target that vanished between validation and
// write is ErrNotFound from the store, reported as the matching sentinel.
func (s *Service) writeMcpResourceGroupLinks(ctx context.Context, add, remove []string, pair func(string) (string, string)) error {
	for _, el := range add {
		rgID, sid := pair(el)
		if err := s.routes.SetResourceGroupMcpServer(ctx, rgID, sid); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return s.mcpLinkTargetMissing(ctx, rgID, sid)
			}
			return err
		}
	}
	for _, el := range remove {
		rgID, sid := pair(el)
		if err := s.routes.RemoveResourceGroupMcpServer(ctx, rgID, sid); err != nil {
			return err
		}
	}
	return nil
}

// mcpLinkTargetMissing names which side of a link vanished.
func (s *Service) mcpLinkTargetMissing(ctx context.Context, rgID, sid string) error {
	if _, err := s.routes.McpServer(ctx, sid); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrMcpServerNotFound
		}
		return err
	}
	return ErrResourceGroupNotFound
}

// ResourceGroupMcpServerCandidates lists the servers the caller may add to
// resource group rgID (the membership-editor picker): the admin scope and the
// group right (404 without a leak). Servers already in the group are included,
// enabled or not. Sorted by name, then id; never nil.
func (s *Service) ResourceGroupMcpServerCandidates(ctx context.Context, principal auth.Token, rgID string) ([]McpServerRefDTO, error) {
	if err := s.requireMcpAdmin(ctx, principal); err != nil {
		return nil, err
	}
	if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
		return nil, err
	}
	list, err := s.routes.McpServers(ctx)
	if err != nil {
		return nil, err
	}
	sortMcpServers(list)
	out := make([]McpServerRefDTO, 0, len(list))
	for _, srv := range list {
		out = append(out, mcpServerRef(srv))
	}
	return out, nil
}

// resourceGroupMcpServerIDs is the server ids linked into rgID for the
// resource-group DTO; always non-nil. While the MCP module is off the answer is
// empty and the store is not read.
func (s *Service) resourceGroupMcpServerIDs(ctx context.Context, rgID string) ([]string, error) {
	if s.RequireMcpModule(ctx) != nil {
		return []string{}, nil
	}
	return s.routes.ResourceGroupMcpServers(ctx, rgID)
}

// McpGrantedServers lists the enabled servers principal may call: those linked
// into a resource group the principal is provisioned into (a user directly or
// through a group, a service only directly), sorted by slug. System scope gets
// no bypass and resource_provisioning_enforce is not read: a link is always a
// grant. The module switch is not read here (the MCP endpoint checks it); any
// store error is returned and never grants.
func (s *Service) McpGrantedServers(ctx context.Context, principal auth.Token) ([]routing.McpServer, error) {
	provisioned, err := s.provisionedRGsForPrincipal(ctx, principal)
	if err != nil {
		return nil, err
	}
	out := []routing.McpServer{}
	if len(provisioned) == 0 {
		return out, nil
	}
	rgIDs := make([]string, 0, len(provisioned))
	for id := range provisioned {
		rgIDs = append(rgIDs, id)
	}
	serverIDs, err := s.routes.McpServerIDsInResourceGroups(ctx, rgIDs)
	if err != nil {
		return nil, err
	}
	if len(serverIDs) == 0 {
		return out, nil
	}
	// One list read instead of one read per linked server: the set is on the
	// hot path of every /mcp request and re-check, and the instances are few
	// (admin-defined). A linked id without a row is skipped.
	linked := make(map[string]bool, len(serverIDs))
	for _, id := range serverIDs {
		linked[id] = true
	}
	all, err := s.routes.McpServers(ctx)
	if err != nil {
		return nil, err
	}
	for _, srv := range all {
		if linked[srv.ID] && srv.Enabled {
			out = append(out, srv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out, nil
}

// MyMcpServers is the caller's granted servers as references (the token picker
// and the chat picker); ErrMcpModuleDisabled while the module is off.
func (s *Service) MyMcpServers(ctx context.Context, principal auth.Token) ([]McpServerRefDTO, error) {
	if err := s.RequireMcpModule(ctx); err != nil {
		return nil, err
	}
	granted, err := s.McpGrantedServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	out := make([]McpServerRefDTO, 0, len(granted))
	for _, srv := range granted {
		out = append(out, mcpServerRef(srv))
	}
	return out, nil
}
