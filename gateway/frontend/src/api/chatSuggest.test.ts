// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { chatSuggestApi } from './chatSuggest';
import { PortalApiError } from './transport';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const args = {
  model: 'qwen',
  prefix: 'Hello ',
  suffix: '',
  history: [{ role: 'user' as const, text: 'hi' }],
};

describe('chatSuggestApi', () => {
  it('POSTs the body with CSRF and resolves to the suggestion', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ suggestion: 'world' }));
    const signal = new AbortController().signal;
    const result = await chatSuggestApi(fetcher).suggest(args, signal);
    expect(result).toBe('world');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/chat-suggest');
    expect(init.method).toBe('POST');
    expect(init.signal).toBe(signal);
    expect(init.headers['X-OP-CSRF']).toBe('1');
    expect(init.headers['X-OP-Run-As-Token']).toBeUndefined();
    expect(JSON.parse(init.body)).toEqual({
      model: 'qwen',
      prefix: 'Hello ',
      suffix: '',
      history: [{ role: 'user', text: 'hi' }],
    });
  });

  it('sends X-OP-Run-As-Token only when runAsTokenId is set', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ suggestion: '' }));
    await chatSuggestApi(fetcher).suggest(
      { ...args, runAsTokenId: 'tok_1' },
      new AbortController().signal,
    );
    const [, init] = fetcher.mock.calls[0];
    expect(init.headers['X-OP-Run-As-Token']).toBe('tok_1');
    expect(JSON.parse(init.body).runAsTokenId).toBeUndefined();
  });

  it('rejects with the backend code on 409', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValue(
        jsonResponse({ error: { code: 'portal.chat_suggest_not_ready', message: 'nope' } }, 409),
      );
    const err = await chatSuggestApi(fetcher)
      .suggest(args, new AbortController().signal)
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(PortalApiError);
    expect((err as PortalApiError).status).toBe(409);
    expect((err as PortalApiError).code).toBe('portal.chat_suggest_not_ready');
  });

  it('rejects a 401 with a PortalApiError and makes no further request', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValue(jsonResponse({ error: { code: 'auth.upstream', message: 'x' } }, 401));
    const err = await chatSuggestApi(fetcher)
      .suggest(args, new AbortController().signal)
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(PortalApiError);
    expect((err as PortalApiError).status).toBe(401);
    // The client only rejects: it makes no second request (no retry, no re-login probe).
    // The session-expiry reaction lives in callers (App.tsx), not in the transport, so
    // whether the suggest hook keeps out of it is tested there (Chat.suggest.test.tsx).
    expect(fetcher).toHaveBeenCalledTimes(1);
  });
});
