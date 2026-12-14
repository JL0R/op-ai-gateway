// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import {
  CompletionEngine,
  NOT_FIM_CAPABLE_MESSAGE,
  type EngineDeps,
} from '../../src/completions/engine';
import type { GatewayClient, GatewayModel } from '../../src/gatewayClient';
import { model } from '../wires/helpers';

const fimModel = model({ id: 'fim-1', fim: true });
const chatModel = model({ id: 'chat-1', wire: 'chat_completions' });

function chatSse(...deltas: object[]): string {
  return (
    deltas
      .map((d) => `data: ${JSON.stringify({ choices: [{ index: 0, delta: d }] })}\n\n`)
      .join('') + 'data: [DONE]\n\n'
  );
}

type Answer = Response | (() => Promise<Response>);

function setup(answers: Answer[], over: Partial<EngineDeps> = {}) {
  const calls: { path: string; init: RequestInit }[] = [];
  const queue = [...answers];
  const client = {
    request: vi.fn(async (path: string, init: RequestInit) => {
      calls.push({ path, init });
      const a = queue.length > 1 ? queue.shift()! : queue[0]!;
      return typeof a === 'function' ? a() : a.clone();
    }),
    redact: (s: string) => s,
  };
  const state = { model: fimModel as GatewayModel | undefined, client: client as unknown };
  const pending: (() => void)[] = [];
  const unauthorized = vi.fn();
  const errors: string[] = [];
  let clock = 0;
  const engine = new CompletionEngine({
    client: async () => state.client as GatewayClient,
    model: () => state.model,
    onUnauthorized: unauthorized,
    onError: (m) => errors.push(m),
    sleep: (_ms, signal) =>
      new Promise<void>((resolve) => {
        pending.push(resolve);
        signal.addEventListener('abort', () => resolve(), { once: true });
      }),
    now: () => clock,
    ...over,
  });
  const req = (prefix: string, explicit = false, suffix = '') => ({
    text: prefix + suffix,
    offset: prefix.length,
    path: 'a.ts',
    languageId: 'typescript',
    explicit,
  });
  return {
    engine,
    client,
    calls,
    state,
    unauthorized,
    errors,
    req,
    release: () => pending.splice(0).forEach((r) => r()),
    advance: (ms: number) => (clock += ms),
  };
}

const fimOk = (text: string) =>
  new Response(JSON.stringify({ choices: [{ text }] }), { status: 200 });
const fail = (status: number, body: object | string = '') =>
  new Response(typeof body === 'string' ? body : JSON.stringify(body), { status });
const live = new AbortController().signal;

describe('CompletionEngine', () => {
  it('sends a FIM model to /v1/completions and returns choices[0].text', async () => {
    const t = setup([fimOk('abc')]);
    const p = t.engine.complete(t.req('foo('), live);
    await Promise.resolve();
    t.release();
    expect(await p).toBe('abc');
    expect(t.calls[0]!.path).toBe('/v1/completions');
    expect(JSON.parse(t.calls[0]!.init.body as string)).toMatchObject({
      model: 'fim-1',
      prompt: 'foo(',
    });
  });

  it('sends a chat model over its wire and collects text, ignoring thinking', async () => {
    const t = setup([
      new Response(chatSse({ reasoning_content: 'hmm' }, { content: 'a +' }, { content: ' b' })),
    ]);
    t.state.model = chatModel;
    expect(await t.engine.complete(t.req('x = ', true), live)).toBe('a + b');
    expect(t.calls[0]!.path).toBe('/v1/chat/completions');
  });

  it('returns undefined without a model, without a request', async () => {
    const t = setup([fimOk('abc')]);
    t.state.model = undefined;
    expect(await t.engine.complete(t.req('x', true), live)).toBeUndefined();
    expect(t.client.request).not.toHaveBeenCalled();
  });

  it('debounces: only the last of three calls sends a request', async () => {
    const t = setup([fimOk('abc')]);
    const a = t.engine.complete(t.req('x'), live);
    await Promise.resolve();
    const b = t.engine.complete(t.req('xy'), live);
    await Promise.resolve();
    const c = t.engine.complete(t.req('xyz'), live);
    await Promise.resolve();
    t.release();
    expect(await Promise.all([a, b, c])).toEqual([undefined, undefined, 'abc']);
    expect(t.client.request).toHaveBeenCalledTimes(1);
  });

  it('sends no request when the call aborts during the debounce', async () => {
    const t = setup([fimOk('abc')]);
    const ctrl = new AbortController();
    const p = t.engine.complete(t.req('a'), ctrl.signal);
    await Promise.resolve();
    ctrl.abort();
    expect(await p).toBeUndefined();
    expect(t.client.request).not.toHaveBeenCalled();
  });

  it('skips the debounce for an explicit trigger', async () => {
    const t = setup([fimOk('abc')]);
    expect(await t.engine.complete(t.req('a', true), live)).toBe('abc');
  });

  it('aborts the fetch when the signal aborts and resolves undefined', async () => {
    let fetchSignal: AbortSignal | undefined;
    const t = setup([
      () =>
        new Promise<Response>((_res, rej) => {
          fetchSignal = t.calls[0]!.init.signal as AbortSignal;
          fetchSignal.addEventListener('abort', () => rej(new Error('aborted')));
        }),
    ]);
    const ctrl = new AbortController();
    const p = t.engine.complete(t.req('a', true), ctrl.signal);
    await vi.waitFor(() => expect(fetchSignal).toBeDefined());
    ctrl.abort();
    expect(await p).toBeUndefined();
    expect(fetchSignal!.aborted).toBe(true);
    expect(t.errors).toEqual([]);
  });

  it('aborts the previous in-flight fetch when a new call starts', async () => {
    let first: AbortSignal | undefined;
    const t = setup([
      () =>
        new Promise<Response>((_res, rej) => {
          first = t.calls[0]!.init.signal as AbortSignal;
          first.addEventListener('abort', () => rej(new Error('aborted')));
        }),
      fimOk('second'),
    ]);
    const a = t.engine.complete(t.req('a', true), live);
    await vi.waitFor(() => expect(first).toBeDefined());
    expect(await t.engine.complete(t.req('b', true), live)).toBe('second');
    expect(first!.aborted).toBe(true);
    expect(await a).toBeUndefined();
  });

  it('answers typing-through from the cache without a request', async () => {
    const t = setup([fimOk('abc')]);
    expect(await t.engine.complete(t.req('P', true), live)).toBe('abc');
    expect(await t.engine.complete(t.req('Pa'), live)).toBe('bc');
    expect(await t.engine.complete(t.req('Pab'), live)).toBe('c');
    expect(t.client.request).toHaveBeenCalledTimes(1);
    // typed text that diverges, equals the whole completion, or a new path: a request
    expect(await t.engine.complete(t.req('Px', true), live)).toBe('abc');
    expect(t.client.request).toHaveBeenCalledTimes(2);
  });

  it('fires onSuccess for a 2xx answer, even an empty one, but not for a cache hit or a failure', async () => {
    const onSuccess = vi.fn();
    const t = setup([fimOk('abc'), fimOk(''), fail(500, 'x')], { onSuccess });
    await t.engine.complete(t.req('P', true), live);
    expect(onSuccess).toHaveBeenCalledTimes(1);
    await t.engine.complete(t.req('Pa'), live); // cache hit
    expect(onSuccess).toHaveBeenCalledTimes(1);
    expect(await t.engine.complete(t.req('Q', true), live)).toBeUndefined(); // empty 2xx
    expect(onSuccess).toHaveBeenCalledTimes(2);
    await t.engine.complete(t.req('R', true), live); // 500
    expect(onSuccess).toHaveBeenCalledTimes(2);
  });

  it('dispose aborts the request in flight', async () => {
    let sig!: AbortSignal;
    const t = setup([fimOk('x')]);
    t.client.request.mockImplementationOnce(async (_p: string, init: RequestInit) => {
      sig = init.signal!;
      return new Promise<Response>(() => {});
    });
    const p = t.engine.complete(t.req('a', true), live);
    await new Promise((r) => setTimeout(r, 0));
    t.engine.dispose();
    expect(sig.aborted).toBe(true);
    void p;
  });

  it('latches on 401 until the model or client changes', async () => {
    const t = setup([fail(401, { error: 'no' }), fimOk('abc')]);
    expect(await t.engine.complete(t.req('a', true), live)).toBeUndefined();
    expect(t.unauthorized).toHaveBeenCalledTimes(1);
    expect(await t.engine.complete(t.req('b', true), live)).toBeUndefined();
    expect(t.client.request).toHaveBeenCalledTimes(1);
    expect(t.unauthorized).toHaveBeenCalledTimes(1);
    t.state.model = model({ id: 'fim-2', fim: true });
    expect(await t.engine.complete(t.req('c', true), live)).toBe('abc');
    expect(t.client.request).toHaveBeenCalledTimes(2);
  });

  it('releases the 401 latch for a different client', async () => {
    const t = setup([fail(401, { error: 'no' }), fimOk('abc')]);
    await t.engine.complete(t.req('a', true), live);
    t.state.client = { request: t.client.request, redact: (s: string) => s };
    expect(await t.engine.complete(t.req('b', true), live)).toBe('abc');
  });

  it('treats a 401 from the gateway itself as a token rejection', async () => {
    const t = setup([fail(401, { error: { code: 'auth.invalid_token', message: 'no' } })]);
    await t.engine.complete(t.req('a', true), live);
    expect(t.unauthorized).toHaveBeenCalledTimes(1);
    expect(t.errors).toEqual([]);
  });

  it('reports an upstream 401/403 relayed as completions.upstream_error without latching', async () => {
    const upstream = (status: number) =>
      fail(status, {
        error: { code: 'completions.upstream_error', message: `upstream said ${status}` },
      });
    const t = setup([upstream(401), upstream(401), upstream(403), fimOk('abc')]);
    expect(await t.engine.complete(t.req('a', true), live)).toBeUndefined();
    expect(await t.engine.complete(t.req('b', true), live)).toBeUndefined();
    expect(await t.engine.complete(t.req('c', true), live)).toBeUndefined();
    expect(t.unauthorized).not.toHaveBeenCalled();
    // throttled like any other failure: the second 401 is not reported again
    expect(t.errors).toEqual([
      'Completion request failed: upstream said 401',
      'Completion request failed: upstream said 403',
    ]);
    // no latch: the next call is sent
    expect(await t.engine.complete(t.req('d', true), live)).toBe('abc');
    expect(t.client.request).toHaveBeenCalledTimes(4);
  });

  it('reports a failure once a minute per message', async () => {
    const t = setup([fail(500, { error: 'boom' })]);
    await t.engine.complete(t.req('a', true), live);
    await t.engine.complete(t.req('b', true), live);
    expect(t.errors).toEqual(['Completion request failed: boom']);
    t.advance(60_001);
    await t.engine.complete(t.req('c', true), live);
    expect(t.errors).toHaveLength(2);
  });

  it('says the model is not FIM-capable on 404 routing.model_not_capable', async () => {
    const t = setup([fail(404, { error: { code: 'routing.model_not_capable', message: 'x' } })]);
    await t.engine.complete(t.req('a', true), live);
    expect(t.errors).toEqual([NOT_FIM_CAPABLE_MESSAGE]);
  });

  it('reports an unreachable gateway', async () => {
    const t = setup([() => Promise.reject(new TypeError('fetch failed'))]);
    expect(await t.engine.complete(t.req('a', true), live)).toBeUndefined();
    expect(t.errors).toEqual(['Gateway unreachable']);
  });

  it('passes a prompt budget derived from context_length', async () => {
    const t = setup([fimOk('abc')]);
    t.state.model = model({ id: 'fim-1', fim: true, contextLength: 1128 });
    const prefix = 'line\n'.repeat(2000);
    await t.engine.complete(t.req(prefix, true), live);
    const body = JSON.parse(t.calls[0]!.init.body as string) as { prompt: string; suffix: string };
    expect(body.prompt.length + body.suffix.length).toBeLessThanOrEqual((1128 - 128) * 3);
  });

  it('does not use the cache for another model, path, or a fully typed completion', async () => {
    const t = setup([fimOk('abc')]);
    await t.engine.complete(t.req('P', true), live);
    t.state.model = model({ id: 'fim-2', fim: true });
    await t.engine.complete(t.req('Pa', true), live);
    expect(t.client.request).toHaveBeenCalledTimes(2);
    t.state.model = fimModel;
    await t.engine.complete(t.req('P', true), live);
    expect(t.client.request).toHaveBeenCalledTimes(3);
    await t.engine.complete({ ...t.req('Pa', true), path: 'b.ts' }, live);
    expect(t.client.request).toHaveBeenCalledTimes(4);
    await t.engine.complete(t.req('P', true), live);
    await t.engine.complete(t.req('Pabc', true), live);
    expect(t.client.request).toHaveBeenCalledTimes(6);
  });

  it('re-applies the suffix dedupe to a cache hit', async () => {
    const t = setup([fimOk('abc;')]);
    await t.engine.complete(t.req('P', true), live);
    expect(await t.engine.complete(t.req('Pa', false, 'bc;'), live)).toBeUndefined();
    expect(t.client.request).toHaveBeenCalledTimes(1);
  });

  it('drops a restated line start on the chat path only', async () => {
    const t = setup([new Response(chatSse({ content: 'return a + b' }))]);
    t.state.model = chatModel;
    expect(await t.engine.complete(t.req('    return ', true), live)).toBe('a + b');
    const f = setup([fimOk('return a + b')]);
    expect(await f.engine.complete(f.req('    return ', true), live)).toBe('return a + b');
  });
});
