// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"time"
)

// mcpEnabledKey is the MCP module switch: an ordinary system-settings row, off
// by default (opt-in, fail-closed). Switching it off keeps the instances.
const mcpEnabledKey = "mcp_enabled"

// mcpModuleTTL bounds how stale an out-of-band change can be for the cached read;
// every settings write drops the cache at once.
const mcpModuleTTL = 5 * time.Second

// mcpModuleResult is the cached value: the switch, or the read error that
// produced the false value (cached with a zero TTL, so never retained).
type mcpModuleResult struct {
	enabled bool
	err     error
}

func (s *Service) readMcpModule(ctx context.Context) (bool, error) {
	if s.settings == nil {
		return false, nil
	}
	values, err := s.settings.SystemSettings(ctx)
	if err != nil {
		return false, err
	}
	return parseModuleBool(values, mcpEnabledKey), nil
}

// McpModuleEnabled is the cached (5 s, invalidatable) read of the switch. A failed
// read is returned as an error and not retained.
func (s *Service) McpModuleEnabled(ctx context.Context) (bool, error) {
	res := s.mcpModule.GetTTL(ctx, func(ctx context.Context) (mcpModuleResult, time.Duration) {
		enabled, err := s.readMcpModule(ctx)
		if err != nil {
			return mcpModuleResult{err: err}, 0
		}
		return mcpModuleResult{enabled: enabled}, mcpModuleTTL
	})
	return res.enabled, res.err
}

// invalidateMcpModule drops the cached read; persistSystemSettings calls it.
func (s *Service) invalidateMcpModule() {
	s.mcpModule.Invalidate()
}

// RequireMcpModule is the guard: ErrMcpModuleDisabled while the switch is off or
// cannot be read (fail closed). Raw read, like RequireWorkloadModule.
func (s *Service) RequireMcpModule(ctx context.Context) error {
	enabled, err := s.readMcpModule(ctx)
	if err != nil || !enabled {
		return ErrMcpModuleDisabled
	}
	return nil
}
