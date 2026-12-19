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

describe('oauthApi', () => {
  it('reads the consent request and posts the decision with the CSRF header', async () => {
    const fetcher = vi.fn().mockImplementation(async (_path: string, init?: RequestInit) =>
      init?.method === 'POST'
        ? jsonResponse({ redirect_url: 'https://client.example/cb?code=c' })
        : jsonResponse({
            request_id: 'r/1',
            parent_tokens: [{ id: 't1', name: 'T', mcp_access: 'all', covers_resource: false }],
          }),
    );
    const api = createPortalApi(fetcher);
    const req = await api.oauthConsentRequest('r/1');
    const covers: boolean = req.parent_tokens[0].covers_resource;
    expect(covers).toBe(false);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/oauth/requests/r%2F1');
    const res = await api.decideOAuthConsent('r/1', { allow: true, parent_token_id: 'tok1' });
    expect(res).toEqual({ redirect_url: 'https://client.example/cb?code=c' });
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/oauth/requests/r%2F1/decision');
    expect(fetcher.mock.calls[1][1].method).toBe('POST');
    expect(fetcher.mock.calls[1][1].headers['X-OP-CSRF']).toBe('1');
    expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({
      allow: true,
      parent_token_id: 'tok1',
    });
  });

  it('lists, disconnects and lists per token', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ data: [{ id: 'g1' }] }));
    const api = createPortalApi(fetcher);
    expect(await api.myOAuthGrants()).toEqual([{ id: 'g1' }]);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/me/oauth-grants');
    expect(await api.tokenOAuthGrants('t/1')).toEqual([{ id: 'g1' }]);
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/tokens/t%2F1/oauth-grants');
    fetcher.mockImplementation(async () => new Response(null, { status: 204 }));
    await api.deleteMyOAuthGrant('g/1');
    expect(fetcher.mock.calls[2][0]).toBe('/api/portal/me/oauth-grants/g%2F1');
    expect(fetcher.mock.calls[2][1].method).toBe('DELETE');
    expect(fetcher.mock.calls[2][1].headers['X-OP-CSRF']).toBe('1');
  });
});
