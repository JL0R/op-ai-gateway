// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

// The MCP module probe (GET /api/portal/mcp/enabled), readable by every
// gateway:use caller; it answers while the module is off. enabled is the system
// switch mcp_enabled. A failing probe reads as off.
export type McpModuleState = {
  enabled: boolean;
  // The caller may open the MCP servers page: an admin, or a holder of the workload
  // right on at least one workload server (the callers the server list answers 200).
  canManageServers: boolean;
};

export async function mcpModuleState(fetcher: Fetcher): Promise<McpModuleState> {
  try {
    const r = await request<{ enabled: boolean; can_manage_mcp_servers?: boolean }>(
      fetcher,
      '/api/portal/mcp/enabled',
    );
    return { enabled: Boolean(r.enabled), canManageServers: Boolean(r.can_manage_mcp_servers) };
  } catch {
    return { enabled: false, canManageServers: false };
  }
}

export async function mcpModuleEnabled(fetcher: Fetcher): Promise<boolean> {
  return (await mcpModuleState(fetcher)).enabled;
}

export function mcpModuleApi(fetcher: Fetcher) {
  return {
    mcpModuleEnabled: () => mcpModuleEnabled(fetcher),
    mcpModuleState: () => mcpModuleState(fetcher),
  };
}
