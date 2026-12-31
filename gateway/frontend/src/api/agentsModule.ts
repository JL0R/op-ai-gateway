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

// The agents module probe with the caller's own-agents right (GET
// /api/portal/agents/enabled answers both). A failing probe reads as off, without the right.
export type AgentsModuleState = {
  enabled: boolean;
  canCreateOwnAgents: boolean;
  // An admin or a holder of the workload right on a workload server (independent of MCP).
  canManageAgentTemplates: boolean;
};

export async function agentsModuleState(fetcher: Fetcher): Promise<AgentsModuleState> {
  try {
    const r = await request<{
      enabled: boolean;
      can_create_own_agents?: boolean;
      can_manage_agent_templates?: boolean;
    }>(fetcher, '/api/portal/agents/enabled');
    return {
      enabled: Boolean(r.enabled),
      canCreateOwnAgents: Boolean(r.can_create_own_agents),
      canManageAgentTemplates: Boolean(r.can_manage_agent_templates),
    };
  } catch {
    return { enabled: false, canCreateOwnAgents: false, canManageAgentTemplates: false };
  }
}

// An agent template as the token picker lists it (GET /api/portal/agents?usable=1
// returns more; only these fields are read).
export type AgentTemplateRef = {
  id: string;
  slug: string;
  name: string;
  description?: string;
  repo_url?: string;
  repo_ref?: string;
  repo_user_editable?: boolean;
  // The gateway model the template's sessions start with (empty: the agent's own default).
  default_model?: string;
};

// A vault entry the caller may select for a token (never a value).
export type VaultEntryRef = {
  id: string;
  name: string;
  kind: string;
  shared: boolean;
};

// A session's usage summary (portal.AgentSessionUsage).
export type AgentSessionUsage = {
  requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cost_eur: number;
  mcp_calls: number;
  vault_accesses: number;
  energy_wh: number;
};

// An agent session as the session API shows it (portal.AgentSessionDTO); usage is
// set on the owner's item and per-token reads, null elsewhere.
export type AgentSession = {
  id: string;
  chat_id?: string;
  user_id: string;
  template_id: string;
  template_slug?: string;
  template_name?: string;
  parent_token_id: string;
  parent_token_name?: string;
  origin: string;
  repo_url?: string;
  repo_ref?: string;
  state: string;
  end_reason?: string;
  stop_reason?: string;
  created_at: string;
  started_at?: string;
  ended_at?: string;
  last_activity_at: string;
  usage: AgentSessionUsage | null;
};

export function agentsModuleApi(fetcher: Fetcher) {
  return {
    agentsModuleEnabled: () => agentsModuleEnabled(fetcher),
    agentsModuleState: () => agentsModuleState(fetcher),
    // The templates the caller may start (the token picker and the chat picker).
    usableAgentTemplates: () => request<AgentTemplateRef[]>(fetcher, '/api/portal/agents?usable=1'),
    // The sessions started under one of the caller's tokens, newest first, each
    // with its usage summary. A foreign or unknown token is a 404.
    tokenAgentSessions: (tokenId: string) =>
      request<{ data: AgentSession[] }>(
        fetcher,
        `/api/portal/tokens/${encodeURIComponent(tokenId)}/agent-sessions`,
      ).then((r) => r.data),
    // The vault entries the caller may select for a token's agent sessions.
    myVaultEntries: () =>
      request<{ data: VaultEntryRef[] }>(fetcher, '/api/portal/me/vault-entries').then(
        (r) => r.data,
      ),
  };
}
