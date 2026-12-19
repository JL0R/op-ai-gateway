// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi, mcpModuleEnabled, mcpModuleState } from '../api';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('mcpServersApi', () => {
  it('lists, creates, patches and deletes on the server routes', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse([]));
    const api = createPortalApi(fetcher);
    await api.listMcpServers();
    await api.createMcpServer({ slug: 'web', kind: 'builtin_web_search' });
    await api.updateMcpServer('m/1', { name: 'N', settings: { brave_api_key: '' } });
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/mcp-servers');
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/mcp-servers');
    expect(fetcher.mock.calls[1][1].method).toBe('POST');
    expect(fetcher.mock.calls[2][0]).toBe('/api/portal/mcp-servers/m%2F1');
    expect(fetcher.mock.calls[2][1].method).toBe('PATCH');
    expect(JSON.parse(fetcher.mock.calls[2][1].body)).toEqual({
      name: 'N',
      settings: { brave_api_key: '' },
    });
    fetcher.mockImplementation(async () => new Response(null, { status: 204 }));
    await api.deleteMcpServer('m1');
    expect(fetcher.mock.calls[3][1].method).toBe('DELETE');
  });

  it('tests with the unsaved settings only when given', async () => {
    const fetcher = vi
      .fn()
      .mockImplementation(async () => jsonResponse({ ok: false, error_code: 'provider_blocked' }));
    const api = createPortalApi(fetcher);
    expect(await api.testMcpServer('m1')).toEqual({ ok: false, error_code: 'provider_blocked' });
    await api.testMcpServer('m1', { provider: 'brave' });
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/mcp-servers/m1/test');
    expect(fetcher.mock.calls[0][1].body).toBeUndefined();
    expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ settings: { provider: 'brave' } });
  });

  it('replaces the group links of a server and of a group', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({}));
    const api = createPortalApi(fetcher);
    await api.setMcpServerResourceGroups('m1', ['g1']);
    await api.setResourceGroupMcpServers('g1', ['m1', 'm2']);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/mcp-servers/m1/resource-groups');
    expect(fetcher.mock.calls[0][1].method).toBe('PUT');
    expect(JSON.parse(fetcher.mock.calls[0][1].body)).toEqual({ resource_group_ids: ['g1'] });
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/resource-groups/g1/mcp-servers');
    expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ mcp_server_ids: ['m1', 'm2'] });
  });

  it('unwraps the data of the call and picker reads and passes the limit', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ data: [{ id: 'x' }] }));
    const api = createPortalApi(fetcher);
    expect(await api.mcpServerCalls('m1', 20)).toEqual([{ id: 'x' }]);
    await api.mcpServerCalls('m1');
    await api.tokenMcpCalls('t/1', 5);
    await api.myMcpServers();
    await api.serviceMcpServers('s1');
    await api.resourceGroupMcpServerCandidates('g1');
    expect(fetcher.mock.calls.map((c) => c[0])).toEqual([
      '/api/portal/mcp-servers/m1/calls?limit=20',
      '/api/portal/mcp-servers/m1/calls',
      '/api/portal/tokens/t%2F1/mcp-calls?limit=5',
      '/api/portal/me/mcp-servers',
      '/api/portal/services/s1/mcp-servers',
      '/api/portal/resource-groups/g1/mcp-server-candidates',
    ]);
  });
});

describe('mcpModuleEnabled', () => {
  it('reads the switch and fails closed', async () => {
    const on = vi.fn().mockImplementation(async () => jsonResponse({ enabled: true }));
    expect(await mcpModuleEnabled(on)).toBe(true);
    expect(on.mock.calls[0][0]).toBe('/api/portal/mcp/enabled');
    const off = vi.fn().mockImplementation(async () => jsonResponse({ enabled: false }));
    expect(await mcpModuleEnabled(off)).toBe(false);
    const down = vi.fn().mockImplementation(async () => jsonResponse({ code: 'x' }, 500));
    expect(await mcpModuleEnabled(down)).toBe(false);
  });

  it('reads can_manage_mcp_servers beside the switch', async () => {
    const f = vi
      .fn()
      .mockImplementation(async () =>
        jsonResponse({ enabled: true, can_manage_mcp_servers: true }),
      );
    expect(await mcpModuleState(f)).toEqual({ enabled: true, canManageServers: true });
    const old = vi.fn().mockImplementation(async () => jsonResponse({ enabled: true }));
    expect(await mcpModuleState(old)).toEqual({ enabled: true, canManageServers: false });
    const down = vi.fn().mockImplementation(async () => jsonResponse({ code: 'x' }, 500));
    expect(await mcpModuleState(down)).toEqual({ enabled: false, canManageServers: false });
  });

  it('reads and writes connections and signing keys on their routes', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ data: [{ kid: 'k' }] }));
    const api = createPortalApi(fetcher);
    expect(await api.mcpSigningKeys()).toEqual([{ kid: 'k' }]);
    expect(await api.myMcpConnections()).toEqual([{ kid: 'k' }]);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/mcp-signing-keys');
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/me/mcp-connections');

    fetcher.mockImplementation(async () => jsonResponse({ server_id: 's/1', fields: [] }));
    await api.setMyMcpCredentials('s/1', { a: null, b: '', c: 'v' });
    expect(fetcher.mock.calls[2][0]).toBe('/api/portal/me/mcp-connections/s%2F1');
    expect(fetcher.mock.calls[2][1].method).toBe('PUT');
    expect(JSON.parse(fetcher.mock.calls[2][1].body)).toEqual({
      values: { a: null, b: '', c: 'v' },
    });

    fetcher.mockImplementation(async () => new Response(null, { status: 204 }));
    await api.rotateMcpSigningKey();
    expect(fetcher.mock.calls[3][0]).toBe('/api/portal/mcp-signing-keys/rotate');
    expect(fetcher.mock.calls[3][1].method).toBe('POST');
  });
});
