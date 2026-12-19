// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

// The MCP module probe (GET /api/portal/mcp/enabled), readable by every
// gateway:use caller; it answers while the module is off. enabled is the system
// switch mcp_enabled. A failing probe reads as off.
export async function mcpModuleEnabled(fetcher: Fetcher): Promise<boolean> {
  try {
    const r = await request<{ enabled: boolean }>(fetcher, '/api/portal/mcp/enabled');
    return Boolean(r.enabled);
  } catch {
    return false;
  }
}

export function mcpModuleApi(fetcher: Fetcher) {
  return {
    mcpModuleEnabled: () => mcpModuleEnabled(fetcher),
  };
}
