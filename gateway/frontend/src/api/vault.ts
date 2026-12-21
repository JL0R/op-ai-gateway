// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, buildQueryString, request, requestNoContent } from './transport';

export type VaultKind = 'git' | 'http' | 'secret';

// A vault entry (portal.VaultEntryDTO). The value is never part of it: value_set
// says only that one is stored.
export type VaultEntry = {
  id: string;
  name: string;
  kind: VaultKind;
  owner_user_id: string | null;
  shared: boolean;
  value_set: boolean;
  version: number;
  host: string;
  path_prefix: string;
  username: string;
  allow_push: boolean;
  base_url: string;
  header_name: string;
  header_prefix: string;
  allow_private_address: boolean;
  release_allowed: boolean;
  release_env: string;
  agent_template_ids: string[];
  resource_group_ids: string[];
  created_at: string;
  updated_at: string;
};

// POST/PATCH body (portal.VaultEntryInput). name is read on create only. value is
// write-only: omitted (or null) keeps the stored one on update.
export type VaultEntryRequest = {
  name?: string;
  kind: VaultKind;
  value?: string | null;
  host: string;
  path_prefix: string;
  username: string;
  allow_push: boolean;
  base_url: string;
  header_name: string;
  header_prefix?: string | null;
  allow_private_address: boolean;
  release_allowed: boolean;
  release_env: string;
};

// One access-log row (portal.VaultAccessDTO); never a value.
export type VaultAccess = {
  id: string;
  entry_id: string;
  entry_name: string;
  agent_session_id: string;
  user_id: string;
  kind: string;
  outcome: string;
  bytes: number;
  at: string;
};

const personalBase = '/api/portal/me/vault';
const sharedBase = '/api/portal/vault';
const root = (shared: boolean) => (shared ? sharedBase : personalBase);
const item = (shared: boolean, id: string) => `${root(shared)}/${encodeURIComponent(id)}`;

export function vaultApi(fetcher: Fetcher) {
  return {
    // shared=false: the caller's personal entries; true: the shared ones (system admins).
    listVaultEntries: (shared: boolean) => request<VaultEntry[]>(fetcher, root(shared)),
    createVaultEntry: (shared: boolean, body: VaultEntryRequest) =>
      request<VaultEntry>(fetcher, root(shared), { method: 'POST', body }),
    updateVaultEntry: (shared: boolean, id: string, body: Partial<VaultEntryRequest>) =>
      request<VaultEntry>(fetcher, item(shared, id), { method: 'PATCH', body }),
    deleteVaultEntry: (shared: boolean, id: string) =>
      requestNoContent(fetcher, item(shared, id), { method: 'DELETE' }),
    setVaultEntryAgents: (shared: boolean, id: string, templateIds: string[]) =>
      request<VaultEntry>(fetcher, `${item(shared, id)}/agents`, {
        method: 'PUT',
        body: { agent_template_ids: templateIds },
      }),
    setVaultEntryResourceGroups: (id: string, rgIds: string[]) =>
      request<VaultEntry>(fetcher, `${item(true, id)}/resource-groups`, {
        method: 'PUT',
        body: { resource_group_ids: rgIds },
      }),
    vaultEntryLog: (shared: boolean, id: string, limit?: number) =>
      request<VaultAccess[]>(
        fetcher,
        `${item(shared, id)}/log${
          limit === undefined ? '' : buildQueryString({ limit: String(limit) })
        }`,
      ),
  };
}
