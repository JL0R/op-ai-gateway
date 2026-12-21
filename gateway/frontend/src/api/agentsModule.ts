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

// An agent template as the token picker lists it (GET /api/portal/agents?usable=1
// returns more; only these fields are read).
export type AgentTemplateRef = { id: string; slug: string; name: string };

// A vault entry the caller may select for a token (never a value).
export type VaultEntryRef = {
  id: string;
  name: string;
  kind: string;
  shared: boolean;
};

export function agentsModuleApi(fetcher: Fetcher) {
  return {
    agentsModuleEnabled: () => agentsModuleEnabled(fetcher),
    // The templates the caller may start (the token picker and the chat picker).
    usableAgentTemplates: () => request<AgentTemplateRef[]>(fetcher, '/api/portal/agents?usable=1'),
    // The vault entries the caller may select for a token's agent sessions.
    myVaultEntries: () =>
      request<{ data: VaultEntryRef[] }>(fetcher, '/api/portal/me/vault-entries').then(
        (r) => r.data,
      ),
  };
}
