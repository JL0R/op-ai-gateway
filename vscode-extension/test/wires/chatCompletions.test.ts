// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { ChatTurn, OutEvent, ToolDef } from '../../src/wires/common';
import { buildRequest, parseStream } from '../../src/wires/chatCompletions';
import {
  PNG,
  PNG_B64,
  collect,
  copilotRequest,
  fixture,
  linesOf,
  model,
  never,
  stallAfter,
  user,
} from './helpers';

const qwen = model({ id: 'local-qwen', wire: 'chat_completions' });

describe('chat completions buildRequest', () => {
  it('sends a chosen effort as reasoning_effort', () => {
    const { body } = buildRequest(qwen, [user('hi')], [], { effort: 'medium' });
    expect(body).toMatchObject({ reasoning_effort: 'medium' });
    expect(buildRequest(qwen, [user('hi')], [], {}).body).not.toHaveProperty('reasoning_effort');
  });

  it('builds a text-only body', () => {
    expect(buildRequest(qwen, [user('hi')], [], { system: 'Be brief.' })).toEqual({
      path: '/v1/chat/completions',
      body: {
        model: 'local-qwen',
        messages: [
          { role: 'system', content: 'Be brief.' },
          { role: 'user', content: 'hi' },
        ],
        stream: true,
        stream_options: { include_usage: true },
      },
    });
  });

  it('sets max_tokens only when maxTokens is given', () => {
    expect(buildRequest(qwen, [user('hi')], [], { maxTokens: 100 }).body).toMatchObject({
      max_tokens: 100,
    });
    expect(buildRequest(qwen, [user('hi')], [], {}).body).not.toHaveProperty('max_tokens');
  });

  it('matches the recorded Copilot CLI tool-result turn', () => {
    const rec = copilotRequest('chat_completions') as {
      messages: Record<string, unknown>[];
      tools: { function: { name: string; description: string; parameters: object } }[];
    };
    const tools: ToolDef[] = rec.tools.map((t) => ({
      name: t.function.name,
      description: t.function.description,
      inputSchema: t.function.parameters,
    }));
    const [sys, m1, m2, asst, tool] = rec.messages;
    const tc = (
      asst.tool_calls as { id: string; function: { name: string; arguments: string } }[]
    )[0];
    const turns: ChatTurn[] = [
      user(m1.content as string),
      user(m2.content as string),
      {
        role: 'assistant',
        parts: [
          {
            kind: 'toolCall',
            id: tc.id,
            name: tc.function.name,
            input: JSON.parse(tc.function.arguments),
          },
        ],
      },
      {
        role: 'user',
        parts: [
          {
            kind: 'toolResult',
            callId: tool.tool_call_id as string,
            content: tool.content as string,
          },
        ],
      },
    ];
    const { body } = buildRequest(qwen, turns, tools, { system: sys.content as string }) as {
      body: { messages: Record<string, unknown>[]; tools: unknown[] };
    };
    // The recorded arguments string has other whitespace; compare it parsed.
    const sent = body.messages[3].tool_calls as { function: { arguments: string } }[];
    expect(JSON.parse(sent[0].function.arguments)).toEqual(JSON.parse(tc.function.arguments));
    sent[0].function.arguments = tc.function.arguments;
    expect(body).toMatchObject({
      stream: true,
      stream_options: { include_usage: true },
      messages: rec.messages,
      tools: rec.tools,
    });
  });

  it('sends tool results before the user text of the same turn', () => {
    const { body } = buildRequest(
      qwen,
      [
        {
          role: 'assistant',
          parts: [
            { kind: 'thinking', text: 'not re-sent' },
            { kind: 'text', text: 'Reading.' },
            { kind: 'toolCall', id: 'call_1', name: 'view', input: { path: '/a' } },
          ],
        },
        {
          role: 'user',
          parts: [
            { kind: 'text', text: 'next' },
            { kind: 'toolResult', callId: 'call_1', content: 'A' },
          ],
        },
      ],
      [],
      {},
    );
    expect((body as { messages: unknown[] }).messages).toEqual([
      {
        role: 'assistant',
        content: 'Reading.',
        tool_calls: [
          {
            id: 'call_1',
            type: 'function',
            function: { name: 'view', arguments: '{"path":"/a"}' },
          },
        ],
      },
      { role: 'tool', tool_call_id: 'call_1', content: 'A' },
      { role: 'user', content: 'next' },
    ]);
  });

  it('keeps several text parts apart', () => {
    const { body } = buildRequest(
      qwen,
      [
        {
          role: 'user',
          parts: [
            { kind: 'text', text: 'first' },
            { kind: 'text', text: 'second' },
          ],
        },
        {
          role: 'assistant',
          parts: [
            { kind: 'text', text: 'one' },
            { kind: 'text', text: 'two' },
          ],
        },
      ],
      [],
      {},
    );
    expect((body as { messages: unknown[] }).messages).toEqual([
      {
        role: 'user',
        content: [
          { type: 'text', text: 'first' },
          { type: 'text', text: 'second' },
        ],
      },
      { role: 'assistant', content: 'one\ntwo' },
    ]);
  });

  it('throws a string error of an error chunk', async () => {
    const sse = 'data: {"error":"Upstream gone."}\n\n';
    await expect(collect(parseStream(linesOf(sse), never))).rejects.toThrow('Upstream gone.');
  });

  it('sends images as image_url data URLs only when the model has vision', () => {
    const turns: ChatTurn[] = [
      {
        role: 'user',
        parts: [
          { kind: 'text', text: 'what is this?' },
          { kind: 'image', mime: 'image/png', data: PNG },
        ],
      },
    ];
    expect((buildRequest(qwen, turns, [], {}).body as { messages: unknown[] }).messages).toEqual([
      {
        role: 'user',
        content: [
          { type: 'text', text: 'what is this?' },
          { type: 'image_url', image_url: { url: `data:image/png;base64,${PNG_B64}` } },
        ],
      },
    ]);
    const blind = buildRequest({ ...qwen, vision: false }, turns, [], {}).body as {
      messages: unknown[];
    };
    expect(blind.messages).toEqual([{ role: 'user', content: 'what is this?' }]);
  });
});

describe('chat completions parseStream', () => {
  it('emits reasoning, text deltas and tool calls assembled by index', async () => {
    const events = await collect(parseStream(linesOf(fixture('chat-stream.sse')), never));
    expect(events).toEqual([
      { kind: 'thinking', text: 'Need the ' },
      { kind: 'thinking', text: 'file.' },
      { kind: 'text', text: 'Reading ' },
      { kind: 'text', text: 'hello.txt' },
      { kind: 'toolCall', id: 'call_1', name: 'view', input: { path: '/tmp/work/hello.txt' } },
      { kind: 'toolCall', id: 'call_2', name: 'bash', input: { command: 'ls' } },
    ]);
  });

  it('emits pending tool calls at [DONE] when no finish_reason came', async () => {
    const sse = [
      'data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{\\"command\\":\\"ls\\"}"}}]}}]}',
      '',
      'data: [DONE]',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'toolCall', id: 'c1', name: 'bash', input: { command: 'ls' } },
    ]);
  });

  it('emits malformed tool arguments as an empty input', async () => {
    const sse = [
      'data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{oops"}}]},"finish_reason":"tool_calls"}]}',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'toolCall', id: 'c1', name: 'bash', input: {} },
    ]);
  });

  it('throws the gateway message on an error chunk', async () => {
    const seen: OutEvent[] = [];
    const run = async () => {
      for await (const e of parseStream(linesOf(fixture('chat-error.sse')), never)) seen.push(e);
    };
    await expect(run()).rejects.toThrow('The upstream provider failed.');
    expect(seen).toEqual([{ kind: 'text', text: 'Partial' }]);
  });

  it('stops without throwing when aborted', async () => {
    const ctrl = new AbortController();
    const seen: OutEvent[] = [];
    for await (const e of parseStream(
      stallAfter(fixture('chat-stream.sse').split('\n')),
      ctrl.signal,
    )) {
      seen.push(e);
      ctrl.abort();
    }
    expect(seen).toEqual([{ kind: 'thinking', text: 'Need the ' }]);
  });

  it('does not emit half-streamed tool calls when aborted during a stall', async () => {
    const ctrl = new AbortController();
    setTimeout(() => ctrl.abort(), 10);
    const lines = fixture('chat-stream.sse').split('\n').slice(0, 20);
    const events = await collect(parseStream(stallAfter(lines), ctrl.signal));
    expect(events.map((e) => e.kind)).toEqual(['thinking', 'thinking', 'text', 'text']);
  });
});
