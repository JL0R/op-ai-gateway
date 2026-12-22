// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/store"
	"time"
)

// agentsEnabledKey is the agents module switch: an ordinary system-settings row,
// OFF by default (opt-in, fail-closed). It only takes effect while the workload
// module is on too (AgentsEnabled). Switching it off keeps templates, vault
// entries and tokens; only the running sessions end.
const agentsEnabledKey = "agents_enabled"

// agentsModuleTTL bounds how stale an out-of-band change can be for the cached
// read; every settings write drops the cache at once.
const agentsModuleTTL = 5 * time.Second

// agentsModuleResult is the cached value: the effective switch, or the read
// error that produced the false value (cached with a zero TTL, so never
// retained).
type agentsModuleResult struct {
	enabled bool
	err     error
}

// readAgentsModule is the raw read: agents_enabled AND workload_enabled, from
// one settings snapshot so the two cannot disagree.
func (s *Service) readAgentsModule(ctx context.Context) (bool, error) {
	if s.settings == nil {
		return false, nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return false, err
	}
	return parseModuleBool(values, agentsEnabledKey) && parseModuleBool(values, workloadEnabledKey), nil
}

// AgentsEnabled reports the effective agents switch: true only while both
// agents_enabled and workload_enabled are on. It is the cached (5 s,
// invalidatable) read; a failed read answers false (fail closed) and is not
// retained.
func (s *Service) AgentsEnabled(ctx context.Context) bool {
	res := s.agentsModule.GetTTL(ctx, func(ctx context.Context) (agentsModuleResult, time.Duration) {
		enabled, err := s.readAgentsModule(ctx)
		if err != nil {
			return agentsModuleResult{err: err}, 0
		}
		return agentsModuleResult{enabled: enabled}, agentsModuleTTL
	})
	return res.err == nil && res.enabled
}

// invalidateAgentsModule drops the cached read; persistSystemSettings calls it.
func (s *Service) invalidateAgentsModule() {
	s.agentsModule.Invalidate()
}

// RequireAgentsModule is the guard: ErrAgentsModuleDisabled while the module is
// not effectively on or cannot be read (fail closed). Raw read, like
// RequireWorkloadModule.
func (s *Service) RequireAgentsModule(ctx context.Context) error {
	enabled, err := s.readAgentsModule(ctx)
	if err != nil || !enabled {
		return ErrAgentsModuleDisabled
	}
	return nil
}

// CanCreateOwnAgents reports whether the user holds the own-agents right: true
// when a co-manager row of a group the user is an active member of (admin or
// user tier) carries can_create_own_agents. The right is granted explicitly
// through a group like can_manage_workload_servers, but unlike the manage
// rights it has no implicit holder: group owners, admins and system admins get
// nothing from their role. Whether a personal template may then be created is
// decided per server (user_agents_allowed).
func (s *Service) CanCreateOwnAgents(ctx context.Context, userID string) (bool, error) {
	if s.groups == nil || userID == "" {
		return false, nil
	}
	for _, tier := range []string{store.GroupTierAdmin, store.GroupTierUser} {
		groups, err := s.groups.UserGroupsForUser(ctx, userID, tier, store.GroupStateMember)
		if err != nil {
			return false, err
		}
		for _, g := range groups {
			if ok, err := s.groupGrantsOwnAgents(ctx, g.ID, userID); err != nil || ok {
				return ok, err
			}
		}
	}
	return false, nil
}

// groupGrantsOwnAgents reports whether the group's co-manager row for userID
// carries can_create_own_agents.
func (s *Service) groupGrantsOwnAgents(ctx context.Context, groupID, userID string) (bool, error) {
	perms, err := s.groups.UserGroupManagerPerms(ctx, groupID)
	if err != nil {
		return false, err
	}
	for _, p := range perms {
		if p.UserID == userID && p.CanCreateOwnAgents {
			return true, nil
		}
	}
	return false, nil
}

// CanManageAgentTemplates reports whether the caller may open the agent template
// page: an admin, or a holder of the workload right on at least one workload
// server. It does not depend on the MCP module. False while the workload module
// is off.
func (s *Service) CanManageAgentTemplates(ctx context.Context, principal auth.Token) (bool, error) {
	if s.RequireWorkloadModule(ctx) != nil {
		return false, nil
	}
	if isAdmin(principal) {
		return true, nil
	}
	managed, err := s.manageableWorkloadServers(ctx, principal)
	if err != nil {
		return false, err
	}
	return len(managed) > 0, nil
}
