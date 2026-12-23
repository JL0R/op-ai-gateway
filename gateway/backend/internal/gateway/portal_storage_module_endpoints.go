// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/portal"
)

const (
	codeStorageModuleDisabled = "storage.module_disabled"
	msgStorageModuleDisabled  = "the storage module is switched off in the system settings"
	codeMirrorModuleDisabled  = "mirror.module_disabled"
	msgMirrorModuleDisabled   = "the storage mirror is switched off in the system settings"
	codeFilesModuleDisabled   = "files.module_disabled"
	msgFilesModuleDisabled    = "the files module is switched off in the system settings"
	codeFilesServerInUse      = "files.server_in_use"
	msgFilesServerInUse       = "the storage server holds file areas; it cannot be opted out of files, lose its storage role or be deleted"
)

// requireStorageModule answers 409 storage.module_disabled and returns false while the
// storage module is off (or its switch cannot be read: fail closed). Portal routes call
// it right after the scope check; agent-facing routes never do, so agents keep
// reporting while the module is off.
func (s *Server) requireStorageModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: Require* only returns the two module sentinels.
	if err := s.Portal.RequireStorageModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "storage.module_check_failed", "storage request failed")
		return false
	}
	return true
}

// requireMirrorModule is the mirror guard: the master switch answers first
// (storage.module_disabled), then mirror.module_disabled.
func (s *Server) requireMirrorModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: Require* only returns the two module sentinels.
	if err := s.Portal.RequireMirrorModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "storage.module_check_failed", "storage request failed")
		return false
	}
	return true
}

// handlePortalStorageModuleEnabled backs GET /api/portal/storage/enabled: the two module
// switches for the portal shell (any signed-in user, like the vendor probe), so it can
// show or hide the storage and mirror areas. It answers while the module is off.
// mirror_enabled is the EFFECTIVE mirror (needs the master); a read error answers both
// false (fail closed).
func (s *Server) handlePortalStorageModuleEnabled(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	flags, err := s.Portal.StorageModuleFlags(r.Context())
	if err != nil {
		flags.Storage, flags.Mirror = false, false
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"storage_enabled": flags.Storage,
		"mirror_enabled":  flags.MirrorEffective(),
	})
}

// requireFilesModule is the files guard: the storage master answers first
// (storage.module_disabled), then files.module_disabled.
func (s *Server) requireFilesModule(w http.ResponseWriter, r *http.Request) bool {
	// The 500 fallback is defensive: Require* only returns the two module sentinels.
	if err := s.Portal.RequireFilesModule(r.Context()); err != nil {
		writeMappedError(w, err, nil, http.StatusInternalServerError, "files.module_check_failed", "files request failed")
		return false
	}
	return true
}

// handlePortalFilesModuleEnabled backs GET /api/portal/files/enabled: the EFFECTIVE
// files switch (it needs the storage master) for the portal shell, for any caller
// with gateway:use. A read error answers false (fail closed).
func (s *Server) handlePortalFilesModuleEnabled(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	flags, err := s.Portal.FilesModuleFlags(r.Context())
	if err != nil {
		flags = portal.FilesModuleFlags{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"files_enabled": flags.Effective()})
}
