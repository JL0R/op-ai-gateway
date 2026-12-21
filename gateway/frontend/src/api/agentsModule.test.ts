// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi } from '../api';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('agentsModuleApi', () => {
  it('GETs /api/portal/agents/enabled and returns the effective switch', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ enabled: true }));
    const on = await createPortalApi(fetcher).agentsModuleEnabled();
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/agents/enabled');
    expect(on).toBe(true);
  });

  it('reads a failing probe as off', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ code: 'internal' }, 500));
    expect(await createPortalApi(fetcher).agentsModuleEnabled()).toBe(false);
  });

  it('GETs the usable templates and the selectable vault entries', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse([{ id: 'agt_a', slug: 'alpha', name: 'Alpha' }]))
      .mockResolvedValueOnce(
        jsonResponse({ data: [{ id: 'vlt_a', name: 'k', kind: 'secret', shared: false }] }),
      );
    const api = createPortalApi(fetcher);
    expect(await api.usableAgentTemplates()).toEqual([
      { id: 'agt_a', slug: 'alpha', name: 'Alpha' },
    ]);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/agents?usable=1');
    expect((await api.myVaultEntries())[0].id).toBe('vlt_a');
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/me/vault-entries');
  });

  it('GETs the sessions of one token with their usage', async () => {
    const fetcher = vi.fn().mockResolvedValue(
      jsonResponse({
        data: [{ id: 'ags_1', state: 'ready', usage: { requests: 2, energy_wh: 1.5 } }],
      }),
    );
    const rows = await createPortalApi(fetcher).tokenAgentSessions('tok/1');
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/tokens/tok%2F1/agent-sessions');
    expect(rows[0].usage?.requests).toBe(2);
  });
});
