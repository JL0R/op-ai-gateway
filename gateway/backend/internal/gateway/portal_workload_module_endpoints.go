// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import "net/http"

const (
	codeWorkloadModuleDisabled = "workload.module_disabled"
	msgWorkloadModuleDisabled  = "the workload module is switched off in the system settings"
)

// requireWorkloadModule answers 409 workload.module_disabled and returns false while the
// workload module is off (or its switch cannot be read: fail closed). Portal workload
// routes call it right after the scope check; agent-facing routes never do.
func (s *Server) requireWorkloadModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: RequireWorkloadModule only returns the sentinel.
	if err := s.Portal.RequireWorkloadModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "workload.module_check_failed", "workload request failed")
		return false
	}
	return true
}

// handlePortalWorkloadModuleEnabled backs GET /api/portal/workload/enabled: the module
// switch for the portal shell (any signed-in user), so it can show or hide the workload
// area. It answers while the module is off; a read error answers false (fail closed).
func (s *Server) handlePortalWorkloadModuleEnabled(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	enabled, err := s.Portal.WorkloadModuleEnabled(r.Context())
	if err != nil {
		enabled = false
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": enabled})
}
