// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, buildQueryString, request, requestNoContent } from './transport';

export type McpServerKind = 'builtin_web_search' | 'builtin_images' | 'builtin_files' | 'container';

// One non-blocking finding about a saved builtin_images server
// (portal.McpServerWarning): a model id the gateway does not know, one that
// cannot generate images, or a default that cannot edit.
export type McpServerWarning = { code: string; model: string };

// Mirrors portal.McpServerDTO (internal/portal/service_mcp_servers.go). A secret
// setting never appears in `settings`: the document carries `<key>_set: boolean`
// instead (brave_api_key_set, searxng_auth_header_set).
export type McpServer = {
  id: string;
  slug: string;
  name: string;
  description: string;
  kind: McpServerKind;
  enabled: boolean;
  settings: Record<string, unknown>;
  resource_group_ids: string[];
  // The container definition of a container server.
  container_id?: string;
  // Set only for a DuckDuckGo web search instance while the provider is blocked.
  provider_blocked_at?: string;
  // Present only on the create/update response of a builtin_images server.
  warnings?: McpServerWarning[];
  created_at: string;
  updated_at: string;
};

// The server as the pickers and the token DTOs carry it
// (portal.McpServerRefDTO).
export type McpServerRef = {
  id: string;
  slug: string;
  name: string;
  kind: string;
  approval: string;
};

// POST/PATCH body (portal.McpServerRequest). slug is read on create only; on
// PATCH a nil field keeps its value, `settings` replaces the whole document
// except that an absent secret key keeps its stored value and "" clears it.
export type McpServerRequest = {
  slug?: string;
  name?: string;
  description?: string;
  kind?: McpServerKind;
  enabled?: boolean;
  settings?: Record<string, unknown>;
  // Container servers: sent on create only, read-only afterwards.
  container_id?: string;
};

// One call record (portal.McpCallDTO); no arguments or results are stored.
export type McpCall = {
  id: string;
  at: string;
  server_id: string;
  server_slug: string;
  tool: string;
  user_id: string;
  service_id: string;
  token_id: string;
  project_id: string;
  endpoint: string;
  duration_ms: number;
  outcome: string;
  error_code: string;
  client_name: string;
  client_version: string;
  oauth_client_id: string;
};

// POST /mcp-servers/{id}/test: a failed test is a 200 with ok false.
export type McpTestResult = { ok: boolean; error_code?: string };

// One credential a per_user container server asks each user for
// (mcpconf.CredentialField): `name` is the API key of the value, `env` the
// environment variable the instance gets.
export type McpCredentialField = {
  name: string;
  label: string;
  env: string;
  required: boolean;
};

// One of the caller's per_user connections (portal.McpConnectionDTO). A value is
// write-only: the DTO says only whether one is set.
export type McpConnection = {
  server_id: string;
  slug: string;
  name: string;
  fields: { name: string; label: string; required: boolean; set: boolean }[];
};

// One signing key of the JWKS (portal.McpSigningKeyDTO); no key material.
// A key published ahead of activate_at is pending (published, not active).
export type McpSigningKey = {
  kid: string;
  created_at: string;
  rotated_at?: string;
  activate_at: string;
  active: boolean;
  published: boolean;
};

const base = '/api/portal/mcp-servers';
const connectionsBase = '/api/portal/me/mcp-connections';
const item = (id: string) => `${base}/${encodeURIComponent(id)}`;
const limitQuery = (limit?: number) =>
  limit === undefined ? '' : buildQueryString({ limit: String(limit) });

export function mcpServersApi(fetcher: Fetcher) {
  return {
    listMcpServers: () => request<McpServer[]>(fetcher, base),
    createMcpServer: (body: McpServerRequest) =>
      request<McpServer>(fetcher, base, { method: 'POST', body }),
    updateMcpServer: (id: string, body: McpServerRequest) =>
      request<McpServer>(fetcher, item(id), { method: 'PATCH', body }),
    deleteMcpServer: (id: string) => requestNoContent(fetcher, item(id), { method: 'DELETE' }),
    // The optional settings are the unsaved form values (a secret key absent from
    // them keeps the stored value, "" clears it); without them the stored
    // settings run.
    testMcpServer: (id: string, settings?: Record<string, unknown>) =>
      request<McpTestResult>(fetcher, `${item(id)}/test`, {
        method: 'POST',
        ...(settings ? { body: { settings } } : {}),
      }),
    setMcpServerResourceGroups: (id: string, rgIds: string[]) =>
      request<McpServer>(fetcher, `${item(id)}/resource-groups`, {
        method: 'PUT',
        body: { resource_group_ids: rgIds },
      }),
    mcpServerCalls: (id: string, limit?: number) =>
      request<{ data: McpCall[] }>(fetcher, `${item(id)}/calls${limitQuery(limit)}`).then(
        (r) => r.data,
      ),
    tokenMcpCalls: (tokenId: string, limit?: number) =>
      request<{ data: McpCall[] }>(
        fetcher,
        `/api/portal/tokens/${encodeURIComponent(tokenId)}/mcp-calls${limitQuery(limit)}`,
      ).then((r) => r.data),
    // The servers the caller is granted (the token picker of a user token).
    myMcpServers: () =>
      request<{ data: McpServerRef[] }>(fetcher, '/api/portal/me/mcp-servers').then((r) => r.data),
    // The servers granted to a service itself (the service-token picker).
    serviceMcpServers: (serviceId: string) =>
      request<{ data: McpServerRef[] }>(
        fetcher,
        `/api/portal/services/${encodeURIComponent(serviceId)}/mcp-servers`,
      ).then((r) => r.data),
    // Every instance the group could be linked to (admin plus the group right).
    resourceGroupMcpServerCandidates: (groupId: string) =>
      request<{ data: McpServerRef[] }>(
        fetcher,
        `/api/portal/resource-groups/${encodeURIComponent(groupId)}/mcp-server-candidates`,
      ).then((r) => r.data),
    // The caller's per_user connections with the set flags of their credentials.
    myMcpConnections: () =>
      request<{ data: McpConnection[] }>(fetcher, connectionsBase).then((r) => r.data),
    // null keeps a stored value, "" clears it, any other string replaces it.
    setMyMcpCredentials: (serverId: string, values: Record<string, string | null>) =>
      request<McpConnection>(fetcher, `${connectionsBase}/${encodeURIComponent(serverId)}`, {
        method: 'PUT',
        body: { values },
      }),
    // Admin: the signing keys with their state.
    mcpSigningKeys: () =>
      request<{ data: McpSigningKey[] }>(fetcher, '/api/portal/mcp-signing-keys').then(
        (r) => r.data,
      ),
    // Admin: switches to a new signing key at once (the emergency path).
    rotateMcpSigningKey: () =>
      requestNoContent(fetcher, '/api/portal/mcp-signing-keys/rotate', { method: 'POST' }),
  };
}
