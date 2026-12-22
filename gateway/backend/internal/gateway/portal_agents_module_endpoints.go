// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import "net/http"

const (
	codeAgentsModuleDisabled = "agents.module_disabled"
	msgAgentsModuleDisabled  = "the agents module is switched off in the system settings or needs the workload module"
)

// requireAgentsModule answers 409 agents.module_disabled and returns false while
// the agents module is not effectively on (agents_enabled and workload_enabled;
// a switch that cannot be read counts as off: fail closed). Portal agent routes
// call it right after the scope check.
func (s *Server) requireAgentsModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: RequireAgentsModule only returns the sentinel.
	if err := s.Portal.RequireAgentsModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "agents.module_check_failed", "agents request failed")
		return false
	}
	return true
}

// handlePortalAgentsModuleEnabled backs GET /api/portal/agents/enabled: the
// effective module switch and the caller's own-agents right for the portal shell
// (any signed-in user), so it can show or hide the agents area. It answers while the module is off; a read
// error answers false (fail closed).
func (s *Server) handlePortalAgentsModuleEnabled(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	// can_create_own_agents is the caller's own-agents right; a read error
	// answers false (fail closed), like the switch.
	own, err := s.Portal.CanCreateOwnAgents(r.Context(), token.UserID)
	// can_manage_agent_templates: an admin or a holder of the workload right on a
	// workload server (independent of the MCP module).
	manage, merr := s.Portal.CanManageAgentTemplates(r.Context(), token)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                    s.Portal.AgentsEnabled(r.Context()),
		"can_create_own_agents":      err == nil && own,
		"can_manage_agent_templates": merr == nil && manage,
	})
}
