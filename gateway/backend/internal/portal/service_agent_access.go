// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
)

// agentUsableScope answers "may this principal use this template" for a batch
// of templates, reading the principal's provisioning and managed servers once.
type agentUsableScope struct {
	s           *Service
	principal   auth.Token
	provisioned map[string]bool // template ids reachable through a provisioned resource group
	managed     map[string]bool // server id -> principal manages it on the workload side
	ownRight    *bool           // the principal's own-agents right, read once
}

func (s *Service) newAgentUsableScope(ctx context.Context, principal auth.Token) (*agentUsableScope, error) {
	u := &agentUsableScope{s: s, principal: principal, provisioned: map[string]bool{}, managed: map[string]bool{}}
	rgs, err := s.provisionedRGsForPrincipal(ctx, principal)
	if err != nil {
		return nil, err
	}
	if len(rgs) == 0 {
		return u, nil
	}
	ids := make([]string, 0, len(rgs))
	for id := range rgs {
		ids = append(ids, id)
	}
	templateIDs, err := s.routes.AgentTemplateIDsInResourceGroups(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range templateIDs {
		u.provisioned[id] = true
	}
	return u, nil
}

// allows is the grant: a personal template belongs to its creator alone; an
// operator template is usable when provisioned into one of the principal's
// resource groups, or when the principal manages its server. System scope
// gets no bypass here (as for container URLs): it is stripped before the
// server check.
func (u *agentUsableScope) allows(ctx context.Context, t routing.AgentTemplate, serverID string) (bool, error) {
	if t.OwnerUserID != nil {
		if u.principal.UserID == "" || *t.OwnerUserID != u.principal.UserID {
			return false, nil
		}
		return u.personalStillAllowed(ctx, serverID)
	}
	if u.provisioned[t.ID] {
		return true, nil
	}
	managed, seen := u.managed[serverID]
	if !seen {
		stripped := u.principal
		stripped.Scopes = slices.DeleteFunc(slices.Clone(u.principal.Scopes), func(scope string) bool { return scope == "system" })
		_, err := u.s.authorizeWorkloadServer(ctx, stripped, serverID)
		switch {
		case err == nil:
			managed = true
		case errors.Is(err, ErrServerNotFound):
		default:
			return false, err
		}
		u.managed[serverID] = managed
	}
	return managed, nil
}

// personalStillAllowed holds while the creator still has the own-agents right
// and the server still allows personal agents: withdrawing either ends the use
// of the personal templates (they stay, and can be deleted).
func (u *agentUsableScope) personalStillAllowed(ctx context.Context, serverID string) (bool, error) {
	if u.ownRight == nil {
		right, err := u.s.CanCreateOwnAgents(ctx, u.principal.UserID)
		if err != nil {
			return false, err
		}
		u.ownRight = &right
	}
	if !*u.ownRight {
		return false, nil
	}
	server, err := u.s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return server.UserAgentsAllowed && server.HasRole(routing.ServerRoleWorkload), nil
}

// narrowAgentTemplates is the single place where what a principal may use is
// narrowed by the token it acts with: a portal session (no token id) keeps the
// whole usable set; a token principal's agent_access setting filters it here:
// none is empty, all is the usable set, selected is the usable set intersected
// with the token's stored template selection.
func (s *Service) narrowAgentTemplates(ctx context.Context, principal auth.Token, templates []routing.AgentTemplate) ([]routing.AgentTemplate, error) {
	if principal.ID == "" {
		return templates, nil
	}
	switch principal.EffectiveAgentAccess() {
	case auth.AgentAccessAll:
		return templates, nil
	case auth.AgentAccessSelected:
		selected, err := s.routes.TokenAgents(ctx, principal.ID)
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(slices.Clone(templates), func(t routing.AgentTemplate) bool { return !slices.Contains(selected, t.ID) }), nil
	default:
		return nil, nil
	}
}

// TokenCoversTemplate reports whether the token's agent access covers the
// template right now: the template is usable by the token's owner and passes
// the token's agent_access. Any read failure answers false (never allows).
// The run token resolution asks this on every request.
func (s *Service) TokenCoversTemplate(ctx context.Context, tok auth.Token, templateID string) bool {
	if templateID == "" || tok.ID == "" {
		return false
	}
	usable, _, err := s.usableAgentTemplates(ctx, tok)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(usable, func(t routing.AgentTemplate) bool { return t.ID == templateID })
}

// usableAgentTemplates is the set of templates principal may start, before the
// DTO is built; the module switch and the principal kind are checked here.
func (s *Service) usableAgentTemplates(ctx context.Context, principal auth.Token) ([]routing.AgentTemplate, map[string]routing.WorkloadContainer, error) {
	if !s.AgentsEnabled(ctx) {
		return nil, nil, nil
	}
	return s.usableAgentTemplatesModuleOn(ctx, principal)
}

// usableAgentTemplatesModuleOn is usableAgentTemplates for a caller that has
// already read the module switch itself (the parent check, which must tell a
// failed read from a definite "off").
func (s *Service) usableAgentTemplatesModuleOn(ctx context.Context, principal auth.Token) ([]routing.AgentTemplate, map[string]routing.WorkloadContainer, error) {
	if principal.IsService() {
		return nil, nil, nil
	}
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, nil, err
	}
	scope, err := s.newAgentUsableScope(ctx, principal)
	if err != nil {
		return nil, nil, err
	}
	containers := map[string]routing.WorkloadContainer{}
	var usable []routing.AgentTemplate
	for _, t := range templates {
		c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		ok, err := scope.allows(ctx, t, c.ServerID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			usable = append(usable, t)
			containers[t.ID] = c
		}
	}
	usable, err = s.narrowAgentTemplates(ctx, principal, usable)
	if err != nil {
		return nil, nil, err
	}
	return usable, containers, nil
}

// UsableAgentTemplates lists the templates principal may start: operator
// templates provisioned into its resource groups or on servers it manages,
// plus its own personal templates. A token principal is narrowed by the token
// (narrowAgentTemplates). While the module is off the list is empty. Sorted by
// slug, never nil; the DTOs carry no container details.
func (s *Service) UsableAgentTemplates(ctx context.Context, principal auth.Token) ([]AgentTemplateDTO, error) {
	usable, containers, err := s.usableAgentTemplates(ctx, principal)
	if err != nil {
		return nil, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	out := make([]AgentTemplateDTO, 0, len(usable))
	for _, t := range usable {
		dto, err := s.agentTemplateDTO(ctx, t, containers[t.ID], false, nil, values, settingsOK, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	slices.SortFunc(out, func(a, b AgentTemplateDTO) int { return strings.Compare(a.Slug, b.Slug) })
	return out, nil
}

// AgentTemplateUsable returns template templateID when principal may start it;
// every refusal, unknown ids included, is ErrAgentNotFound. A module that is
// off is ErrAgentsModuleDisabled.
func (s *Service) AgentTemplateUsable(ctx context.Context, principal auth.Token, templateID string) (routing.AgentTemplate, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return routing.AgentTemplate{}, err
	}
	usable, _, err := s.usableAgentTemplates(ctx, principal)
	if err != nil {
		return routing.AgentTemplate{}, err
	}
	for _, t := range usable {
		if t.ID == templateID {
			return t, nil
		}
	}
	return routing.AgentTemplate{}, ErrAgentNotFound
}
