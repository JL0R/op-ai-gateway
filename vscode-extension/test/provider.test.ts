// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { GatewayClient, type GatewayModel } from '../src/gatewayClient';
import {
  GatewayChatProvider,
  toModelInfo,
  type PartClasses,
  type ProviderDeps,
} from '../src/provider';
import { bodyLines } from '../src/wires/common';
import { PNG, PNG_B64, fixture, model } from './wires/helpers';

const TOKEN = 'tok-secret-123';

// Plain stand-ins for the vscode part classes.
class Text {
  constructor(public value: string) {}
}
class ToolCall {
  constructor(
    public callId: string,
    public name: string,
    public input: object,
  ) {}
}
class ToolResult {
  constructor(
    public callId: string,
    public content: unknown[],
  ) {}
}
class Data {
  constructor(
    public data: Uint8Array,
    public mimeType: string,
  ) {}
}
class Thinking {
  constructor(
    public value: string | string[],
    public id?: string,
    public metadata?: { readonly [key: string]: unknown },
  ) {}
}
class PromptTsx {
  constructor(public value: unknown) {}
}

const ROLES = { user: 1, assistant: 2, system: 3 };
const withThinking: PartClasses = { Text, ToolCall, ToolResult, Data, Thinking };
const withoutThinking: PartClasses = { Text, ToolCall, ToolResult, Data };

interface Call {
  url: string;
  init: RequestInit & { headers: Record<string, string> };
}

/** A fetch that records the call and answers with the given SSE text. */
function sse(text: string, status = 200) {
  const calls: Call[] = [];
  const f = (async (url: string, init: Call['init']) => {
    calls.push({ url, init });
    return new Response(text, {
      status,
      headers: { 'Content-Type': status === 200 ? 'text/event-stream' : 'application/json' },
    });
  }) as unknown as typeof fetch;
  return { calls, f };
}

class Cancel {
  isCancellationRequested = false;
  private listeners: (() => void)[] = [];
  onCancellationRequested = (l: () => void) => {
    this.listeners.push(l);
    return { dispose: () => {} };
  };
  cancel() {
    this.isCancellationRequested = true;
    for (const l of this.listeners) l();
  }
}

function setup(
  f: typeof fetch,
  models: GatewayModel[],
  over: Partial<ProviderDeps> = {},
): { provider: GatewayChatProvider; reported: unknown[]; signIn: ReturnType<typeof vi.fn> } {
  const signIn = vi.fn();
  const provider = new GatewayChatProvider({
    parts: withThinking,
    roles: ROLES,
    client: async () => new GatewayClient({ url: 'https://gw', token: TOKEN }, f),
    onUnauthorized: signIn,
    onDidChange: () => ({ dispose: () => {} }),
    ...over,
  });
  provider.setModels(models);
  return { provider, reported: [], signIn };
}

async function run(
  provider: GatewayChatProvider,
  id: string,
  messages: { role: number; content: unknown[]; name?: string }[],
  token = new Cancel(),
  tools: { name: string; description: string; inputSchema?: object }[] = [],
): Promise<unknown[]> {
  const reported: unknown[] = [];
  const info = provider.provideLanguageModelChatInformation()[0];
  await provider.provideLanguageModelChatResponse(
    { ...info, id },
    messages.map((m) => ({ name: undefined, ...m })),
    { tools, toolMode: 1 },
    { report: (p: unknown) => reported.push(p) },
    token,
  );
  return reported;
}

// One assistant turn with a tool call, then a user turn mixing a tool result,
// text and an image.
const mixed = [
  { role: 3, content: [new Text('Be brief.')] },
  {
    role: 2,
    content: [new Text('Let me look.'), new ToolCall('call_1', 'read', { path: 'a.txt' })],
  },
  {
    role: 1,
    content: [
      new Text('What is this?'),
      new ToolResult('call_1', [new Text('line 1'), new PromptTsx({ node: 1 })]),
      new Data(PNG, 'image/png'),
      new Data(new Uint8Array([1]), 'application/octet-stream'),
    ],
  },
];

describe('toModelInfo', () => {
  it('maps a gateway model per R12-1', () => {
    expect(toModelInfo(model({ id: 'm', name: 'M', contextLength: 200000 }))).toMatchObject({
      id: 'm',
      name: 'M',
      family: 'op-ai-gateway',
      version: '1',
      maxInputTokens: 200000,
      maxOutputTokens: 16384,
      capabilities: { toolCalling: true, imageInput: true },
    });
    const small = toModelInfo(model({ contextLength: 8192, vision: false }));
    expect(small.maxInputTokens).toBe(8192);
    expect(small.maxOutputTokens).toBe(8192);
    expect(small.capabilities.imageInput).toBe(false);
    const unknown = toModelInfo(model({ contextLength: undefined }));
    expect(unknown.maxInputTokens).toBe(128000);
    expect(unknown.maxOutputTokens).toBe(16384);
  });
});

describe('toModelInfo reasoning effort', () => {
  it('offers the levels as a per-model Effort Level setting with the gateway default', () => {
    const info = toModelInfo(
      model({ reasoningLevels: ['low', 'medium', 'high'], reasoningDefault: 'medium' }),
    );
    expect(info).toMatchObject({
      configurationSchema: {
        properties: {
          reasoningEffort: {
            type: 'string',
            title: 'Effort Level',
            enum: ['low', 'medium', 'high'],
            enumItemLabels: ['Low', 'Medium', 'High'],
            default: 'medium',
            group: 'navigation',
          },
        },
      },
    });
  });

  it('declares no default without a gateway default, so the upstream default applies', () => {
    const info = toModelInfo(model({ reasoningLevels: ['off', 'xhigh'] }));
    const schema = (info as { configurationSchema?: { properties: Record<string, object> } })
      .configurationSchema;
    expect(schema?.properties.reasoningEffort).toMatchObject({
      enum: ['off', 'xhigh'],
      enumItemLabels: ['Off', 'Xhigh'],
    });
    expect(schema?.properties.reasoningEffort).not.toHaveProperty('default');
  });

  it('offers no setting for a model without levels', () => {
    expect(toModelInfo(model({ reasoning: true }))).not.toHaveProperty('configurationSchema');
  });
});

describe('GatewayChatProvider model list', () => {
  it('reports a change only when the list changed', () => {
    const { provider } = setup(sse('').f, []);
    expect(provider.setModels([model({ id: 'a' })])).toBe(true);
    expect(provider.setModels([model({ id: 'a' })])).toBe(false);
    expect(provider.setModels([model({ id: 'a', wire: 'responses' })])).toBe(true);
    expect(provider.provideLanguageModelChatInformation().map((i) => i.id)).toEqual(['a']);
  });

  it('provider lists chat rows only', () => {
    const { provider } = setup(sse('').f, []);
    expect(
      provider.setModels([
        model({ id: 'a' }),
        model({ id: 'ghost', kind: 'completion', fim: true }),
      ]),
    ).toBe(true);
    expect(provider.provideLanguageModelChatInformation().map((i) => i.id)).toEqual(['a']);
    // A completion-only change does not count as a chat list change.
    expect(
      provider.setModels([model({ id: 'a' }), model({ id: 'other', kind: 'completion' })]),
    ).toBe(false);
  });
});

describe('GatewayChatProvider request mapping', () => {
  it('maps a mixed message to the Messages wire', async () => {
    const { calls, f } = sse(fixture('messages-stream.sse'));
    const { provider } = setup(f, [model({ id: 'claude', wire: 'messages' })]);
    await run(provider, 'claude', mixed);
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe('https://gw/v1/messages');
    expect(calls[0].init.method).toBe('POST');
    expect(calls[0].init.headers).toMatchObject({
      Authorization: `Bearer ${TOKEN}`,
      'Content-Type': 'application/json',
      Accept: 'text/event-stream',
    });
    const body = JSON.parse(calls[0].init.body as string);
    expect(body.system).toBe('Be brief.');
    expect(body.messages).toEqual([
      {
        role: 'assistant',
        content: [
          { type: 'text', text: 'Let me look.' },
          { type: 'tool_use', id: 'call_1', name: 'read', input: { path: 'a.txt' } },
        ],
      },
      {
        role: 'user',
        content: [
          { type: 'tool_result', tool_use_id: 'call_1', content: 'line 1{"node":1}' },
          { type: 'text', text: 'What is this?' },
          { type: 'image', source: { type: 'base64', media_type: 'image/png', data: PNG_B64 } },
        ],
      },
    ]);
  });

  it('maps a mixed message to the Responses wire', async () => {
    const { calls, f } = sse(fixture('responses-stream.sse'));
    const { provider } = setup(f, [model({ id: 'gpt', wire: 'responses' })]);
    await run(provider, 'gpt', mixed, new Cancel(), [
      { name: 'read', description: 'Read a file', inputSchema: { type: 'object' } },
      { name: 'noschema', description: 'No schema' },
    ]);
    expect(calls[0].url).toBe('https://gw/v1/responses');
    const body = JSON.parse(calls[0].init.body as string);
    expect(body.instructions).toBe('Be brief.');
    expect(body.input).toEqual([
      {
        type: 'message',
        role: 'assistant',
        content: [{ type: 'output_text', text: 'Let me look.' }],
      },
      { type: 'function_call', call_id: 'call_1', name: 'read', arguments: '{"path":"a.txt"}' },
      { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'What is this?' }] },
      { type: 'function_call_output', call_id: 'call_1', output: 'line 1{"node":1}' },
      {
        type: 'message',
        role: 'user',
        content: [{ type: 'input_image', image_url: `data:image/png;base64,${PNG_B64}` }],
      },
    ]);
    expect(body.tools.map((t: { name: string; parameters: object }) => t.parameters)).toEqual([
      { type: 'object' },
      { type: 'object', properties: {} },
    ]);
  });

  it('maps a mixed message to the chat completions wire and drops images without vision', async () => {
    const { calls, f } = sse(fixture('chat-stream.sse'));
    const { provider } = setup(f, [
      model({ id: 'llama', wire: 'chat_completions', vision: false }),
    ]);
    await run(provider, 'llama', mixed);
    expect(calls[0].url).toBe('https://gw/v1/chat/completions');
    const body = JSON.parse(calls[0].init.body as string);
    expect(body.messages).toEqual([
      { role: 'system', content: 'Be brief.' },
      {
        role: 'assistant',
        content: 'Let me look.',
        tool_calls: [
          {
            id: 'call_1',
            type: 'function',
            function: { name: 'read', arguments: '{"path":"a.txt"}' },
          },
        ],
      },
      { role: 'tool', tool_call_id: 'call_1', content: 'line 1{"node":1}' },
      { role: 'user', content: 'What is this?' },
    ]);
  });

  it('sends a model without a native wire over chat completions', async () => {
    const listing = (async () =>
      new Response(
        JSON.stringify({
          data: [{ id: 'plain', api: ['chat_completions', 'messages'] }, { id: 'bare' }],
        }),
      )) as unknown as typeof fetch;
    const models = await new GatewayClient(
      { url: 'https://gw', token: TOKEN },
      listing,
    ).listModels();
    const { calls, f } = sse(fixture('chat-stream.sse'));
    const { provider } = setup(f, models);
    await run(provider, 'plain', [{ role: 1, content: [new Text('hi')] }]);
    await run(provider, 'bare', [{ role: 1, content: [new Text('hi')] }]);
    expect(calls.map((c) => c.url)).toEqual([
      'https://gw/v1/chat/completions',
      'https://gw/v1/chat/completions',
    ]);
  });

  it('forwards the chosen effort on each wire, and only a level the model lists', async () => {
    const cases: [GatewayModel['wire'], string, Record<string, unknown>][] = [
      ['messages', 'messages-stream.sse', { output_config: { effort: 'high' } }],
      ['responses', 'responses-stream.sse', { reasoning: { effort: 'high' } }],
      ['chat_completions', 'chat-stream.sse', { reasoning_effort: 'high' }],
    ];
    for (const [wire, sseFile, want] of cases) {
      const levels = ['low', 'high'];
      const send = async (modelConfiguration?: Record<string, unknown>) => {
        const { calls, f } = sse(fixture(sseFile));
        const { provider } = setup(f, [model({ id: 'm', wire, reasoningLevels: levels })]);
        const info = provider.provideLanguageModelChatInformation()[0];
        await provider.provideLanguageModelChatResponse(
          info,
          [{ role: 1, content: [new Text('hi')], name: undefined }],
          { toolMode: 1, modelConfiguration },
          { report: () => {} },
          new Cancel(),
        );
        return JSON.parse(calls[0].init.body as string) as Record<string, unknown>;
      };
      expect(await send({ reasoningEffort: 'high' })).toMatchObject(want);
      for (const none of [undefined, {}, { reasoningEffort: 'max' }, { reasoningEffort: 3 }]) {
        const body = await send(none);
        for (const key of Object.keys(want)) expect(body).not.toHaveProperty(key);
      }
    }
  });

  it('hands thinking parts back in order so a signed block is re-sent', async () => {
    const { calls, f } = sse(fixture('messages-stream.sse'));
    const { provider } = setup(f, [model({ id: 'claude', wire: 'messages' })]);
    await run(provider, 'claude', [
      { role: 1, content: [new Text('q')] },
      {
        role: 2,
        content: [
          new Thinking('Let me '),
          new Thinking(['think', '.']),
          new Thinking('', undefined, { signature: 'sig-1' }),
          new Text('Answer'),
        ],
      },
      { role: 1, content: [new Text('more')] },
    ]);
    const body = JSON.parse(calls[0].init.body as string);
    expect(body.messages[1].content).toEqual([
      { type: 'thinking', thinking: 'Let me think.', signature: 'sig-1' },
      { type: 'text', text: 'Answer' },
    ]);
  });
});

describe('GatewayChatProvider response', () => {
  it('reports text, tool calls and thinking parts in emission order', async () => {
    const { f } = sse(fixture('messages-stream.sse'));
    const { provider } = setup(f, [model({ id: 'claude', wire: 'messages' })]);
    const reported = await run(provider, 'claude', [{ role: 1, content: [new Text('q')] }]);
    expect(reported).toEqual([
      new Thinking('Let me ', undefined, undefined),
      new Thinking('read the file.', undefined, undefined),
      new Thinking('', undefined, { signature: 'sig-abc==' }),
      new Text('Reading '),
      new Text('hello.txt'),
      new ToolCall('toolu_1', 'view', { path: '/tmp/work/hello.txt' }),
    ]);
    // toEqual ignores classes; check them in order too.
    expect(reported.map((p) => (p as object).constructor.name)).toEqual([
      'Thinking',
      'Thinking',
      'Thinking',
      'Text',
      'Text',
      'ToolCall',
    ]);
  });

  it('drops thinking silently when the API has no thinking part', async () => {
    const { f } = sse(fixture('messages-stream.sse'));
    const { provider } = setup(f, [model({ id: 'claude', wire: 'messages' })], {
      parts: withoutThinking,
    });
    const reported = await run(provider, 'claude', [
      { role: 2, content: [new Thinking('ignored'), new Text('a')] },
      { role: 1, content: [new Text('q')] },
    ]);
    expect(reported.some((p) => p instanceof Thinking)).toBe(false);
    expect(reported.some((p) => p instanceof Text)).toBe(true);
  });

  it('aborts the fetch on cancellation and returns quietly', async () => {
    let seen: AbortSignal | undefined;
    const f = (async (_url: string, init: RequestInit) => {
      seen = init.signal ?? undefined;
      const stream = new ReadableStream<Uint8Array>({
        start(c) {
          c.enqueue(new TextEncoder().encode('data: {"choices":[{"delta":{"content":"Hi"}}]}\n\n'));
          // never closes: a stalled connection
          init.signal?.addEventListener('abort', () =>
            c.error(new DOMException('aborted', 'AbortError')),
          );
        },
      });
      return new Response(stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }) as unknown as typeof fetch;
    const { provider } = setup(f, [model({ id: 'llama', wire: 'chat_completions' })]);
    const token = new Cancel();
    const reported: unknown[] = [];
    const info = provider.provideLanguageModelChatInformation()[0];
    const done = provider.provideLanguageModelChatResponse(
      info,
      [{ role: 1, content: [new Text('q')], name: undefined }],
      { toolMode: 1 },
      {
        report: (p: unknown) => {
          reported.push(p);
          token.cancel();
        },
      },
      token,
    );
    await expect(done).resolves.toBeUndefined();
    expect(seen?.aborted).toBe(true);
    expect(reported).toHaveLength(1);
  });

  it('does not fetch when already cancelled', async () => {
    const { calls, f } = sse(fixture('chat-stream.sse'));
    const { provider } = setup(f, [model({ id: 'llama', wire: 'chat_completions' })]);
    const token = new Cancel();
    token.cancel();
    await run(provider, 'llama', [{ role: 1, content: [new Text('q')] }], token);
    expect(calls).toHaveLength(0);
  });

  it('on 401 offers sign-in and throws the gateway message without the token', async () => {
    const { f } = sse(JSON.stringify({ error: { message: `bad token ${TOKEN}` } }), 401);
    const { provider, signIn } = setup(f, [model({ id: 'claude' })]);
    const err = await run(provider, 'claude', [{ role: 1, content: [new Text('q')] }]).catch(
      (e: Error) => e,
    );
    expect(signIn).toHaveBeenCalledTimes(1);
    expect(signIn).toHaveBeenCalledWith('rejected');
    expect(err).toBeInstanceOf(Error);
    expect((err as Error).message).toContain('bad token');
    expect((err as Error).message).not.toContain(TOKEN);
  });

  it('on 429 throws the gateway error text', async () => {
    const { f } = sse(JSON.stringify({ error: { message: 'Rate limit: try again in 20s' } }), 429);
    const { provider, signIn } = setup(f, [model({ id: 'claude' })]);
    await expect(run(provider, 'claude', [{ role: 1, content: [new Text('q')] }])).rejects.toThrow(
      'Rate limit: try again in 20s',
    );
    expect(signIn).not.toHaveBeenCalled();
  });

  it('falls back to the HTTP status for a non-JSON error and never echoes the request body', async () => {
    const { f } = sse('<html>bad gateway</html>', 502);
    const { provider } = setup(f, [model({ id: 'claude' })]);
    const err = (await run(provider, 'claude', [
      { role: 1, content: [new Text('SECRET PROMPT')] },
    ]).catch((e: Error) => e)) as Error;
    expect(err.message).toContain('502');
    expect(err.message).not.toContain('SECRET PROMPT');
  });

  it('throws a stream error from the wire', async () => {
    const { f } = sse(fixture('messages-error.sse'));
    const { provider } = setup(f, [model({ id: 'claude' })]);
    await expect(
      run(provider, 'claude', [{ role: 1, content: [new Text('q')] }]),
    ).rejects.toThrow();
  });

  it('asks for sign-in when not signed in', async () => {
    const { calls, f } = sse('');
    const { provider, signIn } = setup(f, [model({ id: 'claude' })], {
      client: async () => undefined,
    });
    await expect(
      run(provider, 'claude', [{ role: 1, content: [new Text('q')] }]),
    ).rejects.toThrow();
    expect(signIn).toHaveBeenCalledTimes(1);
    expect(signIn).toHaveBeenCalledWith('signedOut');
    expect(calls).toHaveLength(0);
  });

  it('rejects an unknown model', async () => {
    const { provider } = setup(sse('').f, [model({ id: 'claude' })]);
    await expect(run(provider, 'gone', [{ role: 1, content: [new Text('q')] }])).rejects.toThrow(
      /gone/,
    );
  });
});

describe('provideTokenCount', () => {
  it('counts ceil(chars / 4) over text and JSON-stringified tool parts', async () => {
    const { provider } = setup(sse('').f, [model()]);
    const info = provider.provideLanguageModelChatInformation()[0];
    const t = new Cancel();
    expect(await provider.provideTokenCount(info, 'abcde', t)).toBe(2);
    expect(await provider.provideTokenCount(info, '', t)).toBe(0);
    const call = new ToolCall('c', 'read', { p: 1 });
    const msg = {
      role: 1,
      name: undefined,
      content: [new Text('abcd'), call, new ToolResult('c', [new Text('xyz')])],
    };
    const chars = 4 + JSON.stringify({ name: 'read', input: { p: 1 } }).length + 3;
    expect(await provider.provideTokenCount(info, msg, t)).toBe(Math.ceil(chars / 4));
  });
});

describe('bodyLines', () => {
  it('splits UTF-8 chunks into lines, tolerating CRLF and split code points', async () => {
    const bytes = new TextEncoder().encode('data: ä\r\n\r\ndata: b\nlast');
    const stream = new ReadableStream<Uint8Array>({
      start(c) {
        for (const b of bytes) c.enqueue(new Uint8Array([b]));
        c.close();
      },
    });
    const out: string[] = [];
    for await (const l of bodyLines(stream)) out.push(l);
    expect(out).toEqual(['data: ä', '', 'data: b', 'last']);
  });
});
