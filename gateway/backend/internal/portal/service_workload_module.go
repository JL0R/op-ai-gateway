// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"time"
)

// workloadEnabledKey is the workload module switch: an ordinary system-settings row,
// OFF by default (opt-in, fail-closed). Switching it off is always allowed and keeps
// the workload roles and kinds; there is no switch-off guard and no flip side effect.
const workloadEnabledKey = "workload_enabled"

// workloadModuleTTL bounds how stale an out-of-band change can be for the cached read;
// every settings write drops the cache at once.
const workloadModuleTTL = 5 * time.Second

// workloadModuleResult is the cached value: the switch, or the read error that
// produced the false value (cached with a zero TTL, so never retained).
type workloadModuleResult struct {
	enabled bool
	err     error
}

func (s *Service) readWorkloadModule(ctx context.Context) (bool, error) {
	if s.settings == nil {
		return false, nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return false, err
	}
	return parseModuleBool(values, workloadEnabledKey), nil
}

// WorkloadModuleEnabled is the cached (5 s, invalidatable) read of the switch. A failed
// read is returned as an error and not retained.
func (s *Service) WorkloadModuleEnabled(ctx context.Context) (bool, error) {
	res := s.workloadModule.GetTTL(ctx, func(ctx context.Context) (workloadModuleResult, time.Duration) {
		enabled, err := s.readWorkloadModule(ctx)
		if err != nil {
			return workloadModuleResult{err: err}, 0
		}
		return workloadModuleResult{enabled: enabled}, workloadModuleTTL
	})
	return res.enabled, res.err
}

// invalidateWorkloadModule drops the cached read; persistSystemSettings calls it.
func (s *Service) invalidateWorkloadModule() {
	s.workloadModule.Invalidate()
}

// RequireWorkloadModule is the guard: ErrWorkloadModuleDisabled while the switch is off
// or cannot be read (fail closed). Raw read, like RequireStorageModule.
func (s *Service) RequireWorkloadModule(ctx context.Context) error {
	enabled, err := s.readWorkloadModule(ctx)
	if err != nil || !enabled {
		return ErrWorkloadModuleDisabled
	}
	return nil
}

// checkWorkloadRoleAddition refuses ADDING the workload role to a server that does not
// hold it while the module is off (ErrWorkloadModuleDisabled). Keeping or removing the
// role stays allowed, so an operator can still clean up.
func (s *Service) checkWorkloadRoleAddition(ctx context.Context, server routing.AIServer, desired []string) error {
	if server.HasRole(routing.ServerRoleWorkload) || !slices.Contains(desired, routing.ServerRoleWorkload) {
		return nil
	}
	return s.RequireWorkloadModule(ctx)
}

// appendWorkloadModuleWrites adds the module switch a settings update carries.
func appendWorkloadModuleWrites(writes []settingWrite, req UpdateSystemSettingsRequest) []settingWrite {
	if req.WorkloadEnabled != nil {
		writes = append(writes, settingWrite{workloadEnabledKey, strconv.FormatBool(*req.WorkloadEnabled)})
	}
	return writes
}
