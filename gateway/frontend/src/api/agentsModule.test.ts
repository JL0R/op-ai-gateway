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
});
