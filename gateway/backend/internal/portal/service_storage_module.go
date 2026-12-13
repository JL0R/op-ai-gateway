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
