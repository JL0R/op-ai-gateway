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
//     placed on ("" = none chosen). It must be a storage server that allows files
//     and whose agent currently declares area_store.
//   - files_user_area_quota_bytes is the quota of a new user area (0 = unlimited).
//   - files_project_area_quota_bytes is the same for a new project area.
const (
	filesEnabledKey              = "files_enabled"
	filesDefaultStorageServerKey = "files_default_storage_server"
	filesUserAreaQuotaBytesKey   = "files_user_area_quota_bytes"

	filesProjectAreaQuotaBytesKey = "files_project_area_quota_bytes"
)

// DefaultFilesUserAreaQuotaBytes is the per-area quota of a user area (10 GiB).
const DefaultFilesUserAreaQuotaBytes int64 = 10737418240

// DefaultFilesProjectAreaQuotaBytes is the per-area quota of a project area (10 GiB).
const DefaultFilesProjectAreaQuotaBytes int64 = 10737418240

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
	// FileAreasByOwnerTree lists the live areas of an owner and of the
	// owners below it ("<owner id>/...").
	FileAreasByOwnerTree(ctx context.Context, ownerKind, ownerID string) ([]store.FileArea, error)
	// FileAreasByOwnerKind lists the live areas of every owner of a kind.
	FileAreasByOwnerKind(ctx context.Context, ownerKind string) ([]store.FileArea, error)
	AllFileAreas(ctx context.Context) ([]store.FileArea, error)
	UpdateFileAreaQuota(ctx context.Context, id string, quota int64) error
	// UpdateFileAreaSettings applies an admin change of an area's quota
	// and/or retention bands at once: all of it or nothing (store.ErrConflict
	// when c.Expect no longer matches).
	UpdateFileAreaSettings(ctx context.Context, id string, c store.FileAreaSettings) error
	RecordFileAreaUsage(ctx context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error
	MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error
	SoftDeleteFileArea(ctx context.Context, id string, at time.Time) error
	// ReassignLiveFileAreaOwner hands the live area of an owner/scope/ref
	// over to another owner of the same kind: true when one moved, false
	// when none matched, store.ErrConflict when the new owner already holds
	// a live area of that scope.
	ReassignLiveFileAreaOwner(ctx context.Context, ownerKind, fromOwnerID, toOwnerID, scope, scopeRef string) (bool, error)
	// SoftDeleteFileAreaOwnedBy soft-deletes area id only while it is live
	// and still owned by ownerKind/ownerID: true when it deleted it, false
	// when the area is gone, already deleted or owned by another owner now.
	SoftDeleteFileAreaOwnedBy(ctx context.Context, id, ownerKind, ownerID string, at time.Time) (bool, error)
	DeleteFileArea(ctx context.Context, id string) error
	FileAreaSecrets(ctx context.Context, areaID string) ([]store.FileAreaSecret, error)
	// PutFileAreaSecret adds or replaces one principal's secret of an area.
	PutFileAreaSecret(ctx context.Context, sec store.FileAreaSecret) error
	// DeleteFileAreaSecretsByPrincipal removes a principal's secrets and
	// names the areas that held one.
	DeleteFileAreaSecretsByPrincipal(ctx context.Context, principal string) ([]string, error)
	// FileAreaSecretPrincipals lists the distinct principals with a secret
	// that start with prefix, sorted.
	FileAreaSecretPrincipals(ctx context.Context, prefix string) ([]string, error)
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
	DefaultServerID       string
	UserAreaQuotaBytes    int64
	ProjectAreaQuotaBytes int64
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
		DefaultServerID:       strings.TrimSpace(values[filesDefaultStorageServerKey]),
		UserAreaQuotaBytes:    DefaultFilesUserAreaQuotaBytes,
		ProjectAreaQuotaBytes: DefaultFilesProjectAreaQuotaBytes,
	}
	if n, ok := parseQuotaSetting(values, filesUserAreaQuotaBytesKey); ok {
		out.UserAreaQuotaBytes = n
	}
	if n, ok := parseQuotaSetting(values, filesProjectAreaQuotaBytesKey); ok {
		out.ProjectAreaQuotaBytes = n
	}
	return out
}

// parseQuotaSetting reads a quota row; an absent, unparseable or negative one is
// not a value.
func parseQuotaSetting(values map[string]string, key string) (int64, bool) {
	raw, ok := values[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n, err == nil && n >= 0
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

// validateFilesDefaultServer accepts "" (none) or a storage server that allows
// files and whose agent currently declares area_store (an unknown declaration
// counts as missing, as in placementServer).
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
	if !srv.HasRole(routing.ServerRoleStorage) || !srv.FilesAllowed || !s.agentHas(srv.ID, AgentFeatureAreaStore) {
		return ErrFilesDefaultServerNotAllowed
	}
	return nil
}

// appendFilesSettingsWrites validates the files settings a request carries and adds
// their writes. It returns the stored files switches before the write, for
// applyFilesModuleFlip (zero when the request carries no files field).
//
// The default server is validated only when files is being enabled (the stored
// switch goes from off to on) or when the default itself changes. A stored
// default that became ineligible later (opted out, role removed) therefore
// never blocks switching files off or changing the quota; enabling files with
// it, carried or not, is refused until the admin picks another or none.
func (s *Service) appendFilesSettingsWrites(ctx context.Context, writes []settingWrite, req UpdateSystemSettingsRequest) ([]settingWrite, FilesModuleFlags, error) {
	if req.FilesEnabled == nil && req.FilesDefaultStorageServer == nil && req.FilesUserAreaQuotaBytes == nil && req.FilesProjectAreaQuotaBytes == nil {
		return writes, FilesModuleFlags{}, nil
	}
	values, err := s.readSystemSettings(ctx)
	if err != nil {
		return nil, FilesModuleFlags{}, err
	}
	before := ParseFilesModuleFlags(values)
	defaultID := parseFilesSettings(values).DefaultServerID
	check := req.FilesEnabled != nil && *req.FilesEnabled && !before.Files
	if req.FilesEnabled != nil {
		writes = append(writes, settingWrite{filesEnabledKey, strconv.FormatBool(*req.FilesEnabled)})
	}
	if req.FilesDefaultStorageServer != nil {
		id := strings.TrimSpace(*req.FilesDefaultStorageServer)
		if id != defaultID {
			check, defaultID = true, id
		}
		writes = append(writes, settingWrite{filesDefaultStorageServerKey, id})
	}
	if check {
		if err := s.validateFilesDefaultServer(ctx, defaultID); err != nil {
			return nil, FilesModuleFlags{}, err
		}
	}
	if writes, err = appendFilesQuotaWrite(writes, filesUserAreaQuotaBytesKey, req.FilesUserAreaQuotaBytes); err != nil {
		return nil, FilesModuleFlags{}, err
	}
	if writes, err = appendFilesQuotaWrite(writes, filesProjectAreaQuotaBytesKey, req.FilesProjectAreaQuotaBytes); err != nil {
		return nil, FilesModuleFlags{}, err
	}
	return writes, before, nil
}

// appendFilesQuotaWrite adds the write of a per-area quota (key) when the
// request carries one; a negative quota is ErrFilesQuotaInvalid.
func appendFilesQuotaWrite(writes []settingWrite, key string, quota *int64) ([]settingWrite, error) {
	if quota == nil {
		return writes, nil
	}
	if *quota < 0 {
		return nil, ErrFilesQuotaInvalid
	}
	return append(writes, settingWrite{key, strconv.FormatInt(*quota, 10)}), nil
}

// applyFilesModuleFlip runs after a successful settings write. The areas section
// of a storage server's transfer document exists only while files is effective,
// so when the request flips the effective files switch every server's document
// is republished (best effort: agents also poll). A flip that comes with a
// storage switch change is left to applyStorageModuleFlip, which republishes
// already. The placement settings are not in the document and push nothing.
func (s *Service) applyFilesModuleFlip(ctx context.Context, req UpdateSystemSettingsRequest, before FilesModuleFlags) {
	if req.FilesEnabled == nil {
		return
	}
	after := before
	after.Files = *req.FilesEnabled
	if req.StorageEnabled != nil {
		after.Storage = *req.StorageEnabled
	}
	if after.Storage != before.Storage || after.Effective() == before.Effective() {
		return
	}
	s.republishTransferDocuments(ctx)
}
