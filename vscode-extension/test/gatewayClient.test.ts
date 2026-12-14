// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { GatewayClient } from '../src/gatewayClient';

const TOKEN = 'tok-very-secret';
const reply = (data: unknown[], status = 200): typeof fetch =>
  (async () => new Response(JSON.stringify({ data }), { status })) as typeof fetch;

describe('GatewayClient.listModels', () => {
  it('requests flavors=all with the token only in the Authorization header', async () => {
    const calls: { url: string; init?: RequestInit }[] = [];
    const f = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return new Response(JSON.stringify({ data: [] }));
    }) as unknown as typeof fetch;
    await new GatewayClient({ url: 'https://gw.example.com', token: TOKEN }, f).listModels();
    expect(calls[0].url).toBe('https://gw.example.com/v1/models?flavors=all');
    expect(calls[0].url).not.toContain(TOKEN);
    const headers = new Headers(calls[0].init?.headers);
    expect(headers.get('authorization')).toBe(`Bearer ${TOKEN}`);
    expect(JSON.stringify(calls[0].init).split(TOKEN).length - 1).toBe(1);
  });

  it('picks native_api, else chat_completions, else the first known api entry', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([
        { id: 'a', native_api: 'messages', api: ['chat_completions', 'messages'] },
        { id: 'b', api: ['bogus', 'responses'] },
        { id: 'c', native_api: 'nope', api: ['chat_completions'] },
        { id: 'd' },
        { id: 'e', api: ['bogus'] },
        // No native wire: chat_completions when offered, even if listed later.
        { id: 'f', api: ['messages', 'chat_completions'] },
        // Anthropic-only: the only known wire.
        { id: 'g', api: ['messages'] },
      ]),
    );
    const models = await c.listModels();
    expect(models.map((m) => [m.id, m.wire])).toEqual([
      ['a', 'messages'],
      ['b', 'responses'],
      ['c', 'chat_completions'],
      ['d', 'chat_completions'],
      ['e', 'chat_completions'],
      ['f', 'chat_completions'],
      ['g', 'messages'],
    ]);
    expect(c.warnings).toHaveLength(1);
    expect(c.fallbackIds).toEqual(['d', 'e']);
  });

  it('skips alias, non-chat, id-less and duplicate rows; keeps kind-less rows', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([
        { id: 'chat', kind: 'chat', api: ['responses'] },
        { id: 'old' },
        { id: 'alias', kind: 'chat', original_model_id: 'x' },
        { id: 'emb', kind: 'embedding' },
        { kind: 'chat' },
        { id: 'chat', kind: 'chat' },
      ]),
    );
    expect((await c.listModels()).map((m) => m.id)).toEqual(['chat', 'old']);
  });

  it('keeps completion rows with fim', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([
        { id: 'chat', kind: 'chat', api: ['responses'] },
        {
          id: 'ghost',
          kind: 'completion',
          api: ['completions'],
          capabilities: { fim: true },
        },
      ]),
    );
    const models = await c.listModels();
    expect(models.map((m) => [m.id, m.kind, m.fim, m.wire])).toEqual([
      ['chat', 'chat', false, 'responses'],
      ['ghost', 'completion', true, 'chat_completions'],
    ]);
  });

  it('reads capabilities.fim', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([
        { id: 'a', api: ['messages'], capabilities: { fim: true } },
        { id: 'b', api: ['messages'], capabilities: { fim: 'yes' } },
        { id: 'c', api: ['messages'], capabilities: { vision: true } },
      ]),
    );
    expect((await c.listModels()).map((m) => [m.id, m.fim])).toEqual([
      ['a', true],
      ['b', false],
      ['c', false],
    ]);
  });

  it('completion rows do not trigger the no-wire warning', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([{ id: 'ghost', kind: 'completion', api: ['completions'] }]),
    );
    await c.listModels();
    expect(c.warnings).toEqual([]);
    expect(c.fallbackIds).toEqual([]);
  });

  it('maps name, context length, vision and reasoning', async () => {
    const c = new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      reply([
        {
          id: 'm1',
          display_name: 'Model One',
          api: ['messages'],
          context_length: 200000,
          capabilities: { vision: true, reasoning: false },
          reasoning: { levels: ['low', 'high'], default: 'high' },
        },
        { id: 'm2', api: ['messages'] },
        // Non-string levels are skipped; a default outside the levels is none.
        {
          id: 'm3',
          api: ['responses'],
          reasoning: { levels: ['low', 7, '', 'max'], default: 'medium' },
        },
      ]),
    );
    expect(await c.listModels()).toEqual([
      {
        id: 'm1',
        name: 'Model One',
        wire: 'messages',
        kind: 'chat',
        fim: false,
        contextLength: 200000,
        vision: true,
        reasoning: true,
        reasoningLevels: ['low', 'high'],
        reasoningDefault: 'high',
      },
      {
        id: 'm2',
        name: 'm2',
        wire: 'messages',
        kind: 'chat',
        fim: false,
        vision: false,
        reasoning: false,
      },
      {
        id: 'm3',
        name: 'm3',
        wire: 'responses',
        kind: 'chat',
        fim: false,
        vision: false,
        reasoning: true,
        reasoningLevels: ['low', 'max'],
      },
    ]);
  });

  it('throws without the token on HTTP errors and transport failures', async () => {
    const bad = new GatewayClient({ url: 'https://gw', token: TOKEN }, reply([], 401));
    await expect(bad.listModels()).rejects.toThrow(/401/);
    const down = new GatewayClient({ url: 'https://gw', token: TOKEN }, (async () => {
      throw new Error(`boom ${TOKEN}`);
    }) as typeof fetch);
    const err = await down.listModels().catch((e: Error) => e);
    expect((err as Error).message).not.toContain(TOKEN);
  });
});

describe('GatewayClient.request', () => {
  it('sends the token only in the Authorization header', async () => {
    const calls: { url: string; init: RequestInit & { headers: Record<string, string> } }[] = [];
    const f = (async (url: string, init: RequestInit & { headers: Record<string, string> }) => {
      calls.push({ url, init });
      return new Response('{}');
    }) as unknown as typeof fetch;
    const c = new GatewayClient({ url: 'https://gw', token: TOKEN }, f);
    await c.request('/v1/messages', {
      method: 'POST',
      headers: { Accept: 'text/event-stream', Authorization: 'Bearer spoofed' },
      body: '{}',
    });
    expect(calls[0].url).toBe('https://gw/v1/messages');
    expect(calls[0].init.method).toBe('POST');
    expect(calls[0].init.headers).toEqual({
      Accept: 'text/event-stream',
      Authorization: `Bearer ${TOKEN}`,
    });
    expect(JSON.stringify(calls[0]).split(TOKEN).length - 1).toBe(1);
  });

  it('redacts the token from a text', () => {
    const c = new GatewayClient({ url: 'https://gw', token: TOKEN });
    expect(c.redact(`a ${TOKEN} b ${TOKEN}`)).toBe('a *** b ***');
  });
});
