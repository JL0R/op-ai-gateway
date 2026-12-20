// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

// The agents module probe (GET /api/portal/agents/enabled), readable by every
// gateway:use caller; it answers while the module is off. enabled is the EFFECTIVE
// switch: agents_enabled AND workload_enabled. A failing probe reads as off.
export async function agentsModuleEnabled(fetcher: Fetcher): Promise<boolean> {
  try {
    const r = await request<{ enabled: boolean }>(fetcher, '/api/portal/agents/enabled');
    return Boolean(r.enabled);
  } catch {
    return false;
  }
}

export function agentsModuleApi(fetcher: Fetcher) {
  return {
    agentsModuleEnabled: () => agentsModuleEnabled(fetcher),
  };
}
