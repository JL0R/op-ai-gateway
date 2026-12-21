// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi } from '../api';

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

describe('agent template API', () => {
  it('uses the template routes and the own-agent servers route', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json([]))
      .mockResolvedValueOnce(json({ id: 'agt_1' }))
      .mockResolvedValueOnce(json({ id: 'agt_1' }))
      .mockResolvedValueOnce(json({ id: 'agt_1' }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockResolvedValueOnce(json({ data: [{ id: 's', name: 'S' }] }))
      .mockResolvedValueOnce(json([]))
      .mockResolvedValueOnce(json({ id: 'ags_1' }));
    const api = createPortalApi(fetcher);
    await api.listAgentTemplates();
    await api.createAgentTemplate({ slug: 'x' } as never);
    await api.updateAgentTemplate('agt_1', { name: 'n' });
    await api.setAgentTemplateResourceGroups('agt_1', ['g']);
    await api.deleteAgentTemplate('agt_1');
    expect(await api.myAgentServers()).toEqual([{ id: 's', name: 'S' }]);
    await api.managedAgentSessions();
    await api.stopAgentSession('ags_1');
    const calls = fetcher.mock.calls.map((c) => [c[0], c[1]?.method ?? 'GET']);
    expect(calls).toEqual([
      ['/api/portal/agents', 'GET'],
      ['/api/portal/agents', 'POST'],
      ['/api/portal/agents/agt_1', 'PATCH'],
      ['/api/portal/agents/agt_1/resource-groups', 'PUT'],
      ['/api/portal/agents/agt_1', 'DELETE'],
      ['/api/portal/me/agent-servers', 'GET'],
      ['/api/portal/agents/sessions?all=1', 'GET'],
      ['/api/portal/agents/sessions/ags_1/stop', 'POST'],
    ]);
  });

  it('reads the own-agents right from the module probe and fails closed', async () => {
    const ok = vi
      .fn()
      .mockResolvedValue(
        json({ enabled: true, can_create_own_agents: true, can_manage_agent_templates: true }),
      );
    expect(await createPortalApi(ok).agentsModuleState()).toEqual({
      enabled: true,
      canCreateOwnAgents: true,
      canManageAgentTemplates: true,
    });
    const old = vi.fn().mockResolvedValue(json({ enabled: true }));
    expect((await createPortalApi(old).agentsModuleState()).canCreateOwnAgents).toBe(false);
    const bad = vi.fn().mockResolvedValue(json({ error: {} }, 500));
    expect(await createPortalApi(bad).agentsModuleState()).toEqual({
      enabled: false,
      canCreateOwnAgents: false,
      canManageAgentTemplates: false,
    });
  });
});

describe('vault API', () => {
  it('addresses the personal and the shared routes', async () => {
    const fetcher = vi.fn().mockImplementation(async () => json([]));
    const api = createPortalApi(fetcher);
    await api.listVaultEntries(false);
    await api.listVaultEntries(true);
    await api.createVaultEntry(false, { kind: 'secret' } as never);
    await api.updateVaultEntry(true, 'vlt_1', { release_allowed: true });
    await api.setVaultEntryAgents(false, 'vlt_1', ['agt_1']);
    await api.setVaultEntryResourceGroups('vlt_1', ['g']);
    await api.vaultEntryLog(false, 'vlt_1', 50);
    await api.vaultEntryLog(true, 'vlt_1');
    const calls = fetcher.mock.calls.map((c) => [c[0], c[1]?.method ?? 'GET']);
    expect(calls).toEqual([
      ['/api/portal/me/vault', 'GET'],
      ['/api/portal/vault', 'GET'],
      ['/api/portal/me/vault', 'POST'],
      ['/api/portal/vault/vlt_1', 'PATCH'],
      ['/api/portal/me/vault/vlt_1/agents', 'PUT'],
      ['/api/portal/vault/vlt_1/resource-groups', 'PUT'],
      ['/api/portal/me/vault/vlt_1/log?limit=50', 'GET'],
      ['/api/portal/vault/vlt_1/log', 'GET'],
    ]);
  });
});
