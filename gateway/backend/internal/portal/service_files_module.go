// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strconv"
	"strings"
	"time"
)

// The files module switch and its placement settings (file areas, phase 1). Three
// ordinary system-settings rows:
//
//   - files_enabled is the sub-switch of the storage module (OFF by default). It
//     only takes effect while storage_enabled is on (FilesModuleFlags.Effective); it
//     stays writable while storage is off, like mirror_enabled.
//   - files_default_storage_server is the id of the storage server new areas are
//     placed on ("" = none chosen). It must be a storage server that allows files.
//   - files_user_area_quota_bytes is the quota of a new user area (0 = unlimited).
const (
	filesEnabledKey              = "files_enabled"
	filesDefaultStorageServerKey = "files_default_storage_server"
	filesUserAreaQuotaBytesKey   = "files_user_area_quota_bytes"
)

// DefaultFilesUserAreaQuotaBytes is the per-area quota of a user area (10 GiB).
const DefaultFilesUserAreaQuotaBytes int64 = 10737418240

// filesModuleTTL bounds how stale an out-of-band change can be for the cached read;
// every settings write drops the cache at once.
const filesModuleTTL = 5 * time.Second

// FileAreaStore is the part of the file-area store the portal service needs.
type FileAreaStore interface {
	// FileAreasOnServer lists every area on a storage server, soft-deleted ones included.
	FileAreasOnServer(ctx context.Context, serverID string) ([]store.FileArea, error)
	CreateFileArea(ctx context.Context, area store.FileArea, secret store.FileAreaSecret) error
	FileAreaByID(ctx context.Context, id string) (store.FileArea, error)
	// LiveFileAreaFor returns the live area of an owner/scope/ref, or store.ErrNotFound.
	LiveFileAreaFor(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (store.FileArea, error)
	// FileAreasByOwner lists an owner's live areas.
	FileAreasByOwner(ctx context.Context, ownerKind, ownerID string) ([]store.FileArea, error)
	AllFileAreas(ctx context.Context) ([]store.FileArea, error)
	UpdateFileAreaQuota(ctx context.Context, id string, quota int64) error
	RecordFileAreaUsage(ctx context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error
	MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error
	SoftDeleteFileArea(ctx context.Context, id string, at time.Time) error
	DeleteFileArea(ctx context.Context, id string) error
	FileAreaSecrets(ctx context.Context, areaID string) ([]store.FileAreaSecret, error)
}

// FilesModuleFlags are the two switches as stored. Files is the RAW stored
// sub-switch; Effective folds in the master.
type FilesModuleFlags struct {
	Storage bool
	Files   bool
}

// Effective reports whether the files module is actually on: it needs storage.
func (f FilesModuleFlags) Effective() bool { return f.Storage && f.Files }

// FilesSettings are the placement settings.
type FilesSettings struct {
	DefaultServerID    string
	UserAreaQuotaBytes int64
}

type filesModuleResult struct {
	flags FilesModuleFlags
	err   error
}

// ParseFilesModuleFlags interprets both switches leniently: absent, blank or
// unparseable is off.
func ParseFilesModuleFlags(values map[string]string) FilesModuleFlags {
	return FilesModuleFlags{
		Storage: parseModuleBool(values, storageEnabledKey),
		Files:   parseModuleBool(values, filesEnabledKey),
	}
}

// parseFilesSettings reads the placement settings; an unparseable or negative
// quota reads as the default.
func parseFilesSettings(values map[string]string) FilesSettings {
	out := FilesSettings{
		DefaultServerID:    strings.TrimSpace(values[filesDefaultStorageServerKey]),
		UserAreaQuotaBytes: DefaultFilesUserAreaQuotaBytes,
	}
	if raw, ok := values[filesUserAreaQuotaBytesKey]; ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && n >= 0 {
			out.UserAreaQuotaBytes = n
		}
	}
	return out
}

// FilesModuleFlags reads both switches fresh (uncached). No settings store is zero
// flags and no error.
func (s *Service) FilesModuleFlags(ctx context.Context) (FilesModuleFlags, error) {
	if s.settings == nil {
		return FilesModuleFlags{}, nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return FilesModuleFlags{}, err
	}
	return ParseFilesModuleFlags(values), nil
}

func (s *Service) loadFilesModuleFlags(ctx context.Context) (filesModuleResult, time.Duration) {
	flags, err := s.FilesModuleFlags(ctx)
	if err != nil {
		return filesModuleResult{err: err}, 0
	}
	return filesModuleResult{flags: flags}, filesModuleTTL
}

// filesModuleFlagsCached is the hot-path read: the 5 s invalidatable cache.
func (s *Service) filesModuleFlagsCached(ctx context.Context) (FilesModuleFlags, error) {
	res := s.filesModule.GetTTL(ctx, s.loadFilesModuleFlags)
	return res.flags, res.err
}

// invalidateFilesModule drops the cached read; persistSystemSettings calls it.
func (s *Service) invalidateFilesModule() {
	s.filesModule.Invalidate()
}

// RequireFilesModule is the files guard: the storage master answers first
// (ErrStorageModuleDisabled), then ErrFilesModuleDisabled. A failed read fails closed.
func (s *Service) RequireFilesModule(ctx context.Context) error {
	flags, err := s.filesModuleFlagsCached(ctx)
	if err != nil || !flags.Storage {
		return ErrStorageModuleDisabled
	}
	if !flags.Files {
		return ErrFilesModuleDisabled
	}
	return nil
}

// FilesSettings reads the placement settings. No settings store gives the defaults.
func (s *Service) FilesSettings(ctx context.Context) (FilesSettings, error) {
	if s.settings == nil {
		return parseFilesSettings(nil), nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return FilesSettings{}, err
	}
	return parseFilesSettings(values), nil
}

// serverHoldsFileAreas reports whether a server holds any area, live or soft-deleted.
// A service without an area store holds none.
func (s *Service) serverHoldsFileAreas(ctx context.Context, serverID string) (bool, error) {
	if s.fileAreas == nil {
		return false, nil
	}
	areas, err := s.fileAreas.FileAreasOnServer(ctx, serverID)
	return len(areas) > 0, err
}

// refuseServerInUse is ErrFilesServerInUse while the server holds areas.
func (s *Service) refuseServerInUse(ctx context.Context, serverID string) error {
	held, err := s.serverHoldsFileAreas(ctx, serverID)
	if err != nil {
		return err
	}
	if held {
		return ErrFilesServerInUse
	}
	return nil
}

// validateFilesDefaultServer accepts "" (none) or a storage server that allows files.
func (s *Service) validateFilesDefaultServer(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if s.routes == nil {
		return ErrFilesDefaultServerNotAllowed
	}
	srv, err := s.routes.AIServerByID(ctx, id)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrFilesDefaultServerNotAllowed
		}
		return err
	}
	if !srv.HasRole(routing.ServerRoleStorage) || !srv.FilesAllowed {
		return ErrFilesDefaultServerNotAllowed
	}
	return nil
}

// appendFilesSettingsWrites validates the files settings a request carries and adds
// their writes.
func (s *Service) appendFilesSettingsWrites(ctx context.Context, writes []settingWrite, req UpdateSystemSettingsRequest) ([]settingWrite, error) {
	if req.FilesEnabled != nil {
		writes = append(writes, settingWrite{filesEnabledKey, strconv.FormatBool(*req.FilesEnabled)})
	}
	if req.FilesDefaultStorageServer != nil {
		id := strings.TrimSpace(*req.FilesDefaultStorageServer)
		if err := s.validateFilesDefaultServer(ctx, id); err != nil {
			return nil, err
		}
		writes = append(writes, settingWrite{filesDefaultStorageServerKey, id})
	}
	if req.FilesUserAreaQuotaBytes != nil {
		if *req.FilesUserAreaQuotaBytes < 0 {
			return nil, ErrFilesQuotaInvalid
		}
		writes = append(writes, settingWrite{filesUserAreaQuotaBytesKey, strconv.FormatInt(*req.FilesUserAreaQuotaBytes, 10)})
	}
	return writes, nil
}
