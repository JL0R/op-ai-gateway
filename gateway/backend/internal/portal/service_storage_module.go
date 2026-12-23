// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// The storage module switches (spec 2026-12-13 storage module switch). Two ordinary
// system-settings rows, both OFF by default (opt-in, fail-closed):
//
//   - storage_enabled is the MASTER switch for the whole storage area (storage servers,
//     catalog, uploads, copies, installed packages).
//   - mirror_enabled is the sub-switch for the storage mirror. It only takes effect
//     while storage_enabled is on (StorageModuleFlags.MirrorEffective); it stays
//     writable while storage is off, like the vendor sharing sub-switch.
const (
	storageEnabledKey = "storage_enabled"
	mirrorEnabledKey  = "mirror_enabled"
)

// storageModuleFlagsTTL bounds how stale an out-of-band change can be for the cached
// read; every settings write drops the cache at once.
const storageModuleFlagsTTL = 5 * time.Second

// StorageModuleFlags are the two module switches as stored. Mirror is the RAW stored
// sub-switch; MirrorEffective folds in the master.
type StorageModuleFlags struct {
	Storage bool
	Mirror  bool
}

// MirrorEffective reports whether the mirror is actually on: it needs the master.
func (f StorageModuleFlags) MirrorEffective() bool { return f.Storage && f.Mirror }

// storageModuleFlagsResult is the cached value: the flags, or the read error that
// produced the zero flags (cached with a zero TTL, so never retained).
type storageModuleFlagsResult struct {
	flags StorageModuleFlags
	err   error
}

func parseModuleBool(values map[string]string, key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(values[key]))
	return err == nil && v
}

// ParseStorageModuleFlags interprets both switches leniently: absent, blank or
// unparseable is off.
func ParseStorageModuleFlags(values map[string]string) StorageModuleFlags {
	return StorageModuleFlags{
		Storage: parseModuleBool(values, storageEnabledKey),
		Mirror:  parseModuleBool(values, mirrorEnabledKey),
	}
}

// StorageModuleFlags reads both switches fresh (uncached). No settings store is zero
// flags and no error; a failed read is zero flags and the error, so a caller that must
// not act on a guess (the transfer document build) can fail instead.
func (s *Service) StorageModuleFlags(ctx context.Context) (StorageModuleFlags, error) {
	if s.settings == nil {
		return StorageModuleFlags{}, nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return StorageModuleFlags{}, err
	}
	return ParseStorageModuleFlags(values), nil
}

// storageModuleFlagsCached is the hot-path read: the 5 s invalidatable cache over
// StorageModuleFlags. A failed read is returned as an error and not retained.
func (s *Service) storageModuleFlagsCached(ctx context.Context) (StorageModuleFlags, error) {
	res := s.storageModuleFlags.GetTTL(ctx, s.loadStorageModuleFlags)
	return res.flags, res.err
}

func (s *Service) loadStorageModuleFlags(ctx context.Context) (storageModuleFlagsResult, time.Duration) {
	flags, err := s.StorageModuleFlags(ctx)
	if err != nil {
		return storageModuleFlagsResult{err: err}, 0
	}
	return storageModuleFlagsResult{flags: flags}, storageModuleFlagsTTL
}

// invalidateStorageModuleFlags drops the cached read; persistSystemSettings calls it.
func (s *Service) invalidateStorageModuleFlags() {
	s.storageModuleFlags.Invalidate()
}

// RequireStorageModule is the master guard: ErrStorageModuleDisabled while the switch
// is off or cannot be read (fail closed). Raw read, like the vendor require* guards.
func (s *Service) RequireStorageModule(ctx context.Context) error {
	flags, err := s.StorageModuleFlags(ctx)
	if err != nil || !flags.Storage {
		return ErrStorageModuleDisabled
	}
	return nil
}

// RequireMirrorModule is the mirror guard: the master answers first
// (ErrStorageModuleDisabled), then ErrMirrorModuleDisabled.
func (s *Service) RequireMirrorModule(ctx context.Context) error {
	flags, err := s.StorageModuleFlags(ctx)
	if err != nil || !flags.Storage {
		return ErrStorageModuleDisabled
	}
	if !flags.Mirror {
		return ErrMirrorModuleDisabled
	}
	return nil
}

// requestedStorageModuleFlags overlays the non-nil request switches on the current ones.
func requestedStorageModuleFlags(cur StorageModuleFlags, req UpdateSystemSettingsRequest) StorageModuleFlags {
	if req.StorageEnabled != nil {
		cur.Storage = *req.StorageEnabled
	}
	if req.MirrorEnabled != nil {
		cur.Mirror = *req.MirrorEnabled
	}
	return cur
}

// checkStorageModuleSwitches refuses a request that turns the storage module (or the
// effective mirror) off while its work is queued or running (ErrStorageModuleInUse,
// ErrMirrorModuleInUse; storage first). It returns the flags before the write for
// applyStorageModuleFlip. A request touching neither switch reads nothing. The current
// flags are read strictly: a failed read is returned, never guessed.
func (s *Service) checkStorageModuleSwitches(ctx context.Context, req UpdateSystemSettingsRequest) (StorageModuleFlags, error) {
	if req.StorageEnabled == nil && req.MirrorEnabled == nil {
		return StorageModuleFlags{}, nil
	}
	before, err := s.StorageModuleFlags(ctx)
	if err != nil {
		return StorageModuleFlags{}, err
	}
	if s.routes == nil {
		return before, nil
	}
	return before, s.storageModuleInUse(ctx, before, requestedStorageModuleFlags(before, req))
}

// storageModuleInUse returns ErrStorageModuleInUse when the switch from before to
// after turns storage off while a storage job is active, else ErrMirrorModuleInUse
// when it turns the effective mirror off while mirror work is active.
func (s *Service) storageModuleInUse(ctx context.Context, before, after StorageModuleFlags) error {
	if before.Storage && !after.Storage {
		busy, err := s.storageJobsActive(ctx)
		if err != nil {
			return err
		}
		if busy {
			return ErrStorageModuleInUse
		}
	}
	if before.MirrorEffective() && !after.MirrorEffective() {
		busy, err := s.mirrorWorkActive(ctx)
		if err != nil {
			return err
		}
		if busy {
			return ErrMirrorModuleInUse
		}
	}
	return nil
}

// storageJobsActive reports whether any storage job is still queued or running.
func (s *Service) storageJobsActive(ctx context.Context) (bool, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	return len(jobs) > 0, err
}

// mirrorWorkActive reports whether any prefill run or cache delete is still active.
func (s *Service) mirrorWorkActive(ctx context.Context) (bool, error) {
	runs, err := s.routes.ActiveMirrorPrefillRuns(ctx)
	if err != nil || len(runs) > 0 {
		return len(runs) > 0, err
	}
	deletes, err := s.routes.ActiveMirrorCacheDeletes(ctx)
	return len(deletes) > 0, err
}

// applyStorageModuleFlip runs after a successful settings write. When the storage
// switch or the effective mirror changed it republishes every server's transfer
// document (best effort: agents also poll) and reconciles both policy families. The
// flags after the write are the flags before it overlaid with the request, so nothing
// is read again here; each document build and reconcile pass reads the switches
// itself. A request touching neither switch does nothing.
func (s *Service) applyStorageModuleFlip(ctx context.Context, req UpdateSystemSettingsRequest, before StorageModuleFlags) {
	if req.StorageEnabled == nil && req.MirrorEnabled == nil {
		return
	}
	after := requestedStorageModuleFlags(before, req)
	if after.Storage == before.Storage && after.MirrorEffective() == before.MirrorEffective() {
		return
	}
	s.republishTransferDocuments(ctx)
	s.reconcileStoragePoliciesAsync()
	s.reconcileMirrorPoliciesAsync()
}

// republishTransferDocuments pushes every server's transfer document again (best
// effort: a failed server list pushes nothing, and agents also poll).
func (s *Service) republishTransferDocuments(ctx context.Context) {
	if s.routes == nil {
		return
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return
	}
	for _, srv := range servers {
		s.transferDocumentChanged(srv.ID)
	}
}

// appendStorageModuleWrites adds the module switches a settings update carries.
func appendStorageModuleWrites(writes []settingWrite, req UpdateSystemSettingsRequest) []settingWrite {
	if req.StorageEnabled != nil {
		writes = append(writes, settingWrite{storageEnabledKey, strconv.FormatBool(*req.StorageEnabled)})
	}
	if req.MirrorEnabled != nil {
		writes = append(writes, settingWrite{mirrorEnabledKey, strconv.FormatBool(*req.MirrorEnabled)})
	}
	return writes
}
