// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { ChatTurn, OutEvent, ToolDef } from '../../src/wires/common';
import { buildRequest, parseStream } from '../../src/wires/messages';
import {
  PNG,
  PNG_B64,
  collect,
  copilotRequest,
  fixture,
  linesOf,
  model,
  stallAfter,
} from './helpers';

const never = new AbortController().signal;
const claude = model({ id: 'claude-x', wire: 'messages' });
const user = (text: string): ChatTurn => ({ role: 'user', parts: [{ kind: 'text', text }] });

describe('messages buildRequest', () => {
  it('builds a text-only body', () => {
    expect(buildRequest(claude, [user('hi')], [], { system: 'Be brief.' })).toEqual({
      path: '/v1/messages',
      body: {
        model: 'claude-x',
        max_tokens: 8192,
        system: 'Be brief.',
        messages: [{ role: 'user', content: [{ type: 'text', text: 'hi' }] }],
        stream: true,
      },
    });
  });

  it('uses maxTokens and omits system and tools when not given', () => {
    const { body } = buildRequest(claude, [user('hi')], [], { maxTokens: 100 });
    expect(body).toEqual({
      model: 'claude-x',
      max_tokens: 100,
      messages: [{ role: 'user', content: [{ type: 'text', text: 'hi' }] }],
      stream: true,
    });
  });

  it('matches the recorded Copilot CLI tool-result turn', () => {
    const rec = copilotRequest('messages') as {
      messages: { role: string; content: Record<string, unknown>[] }[];
      tools: { name: string; description: string; input_schema: object }[];
    };
    const tools: ToolDef[] = rec.tools.map((t) => ({
      name: t.name,
      description: t.description,
      inputSchema: t.input_schema,
    }));
    const [first, call, result] = rec.messages;
    const turns: ChatTurn[] = [
      user(first.content[0].text as string),
      {
        role: 'assistant',
        parts: [
          {
            kind: 'toolCall',
            id: call.content[0].id as string,
            name: call.content[0].name as string,
            input: call.content[0].input as object,
          },
        ],
      },
      {
        role: 'user',
        parts: [
          {
            kind: 'toolResult',
            callId: result.content[0].tool_use_id as string,
            content: result.content[0].content as string,
          },
        ],
      },
    ];
    const { body } = buildRequest(model({ id: 'gh/claude-sonnet-5.5' }), turns, tools, {});
    expect(body).toMatchObject({
      model: 'gh/claude-sonnet-5.5',
      max_tokens: 8192,
      stream: true,
      messages: rec.messages,
      tools: rec.tools,
    });
  });

  it('puts tool results first in a user turn', () => {
    const { body } = buildRequest(
      claude,
      [
        {
          role: 'user',
          parts: [
            { kind: 'text', text: 'and now?' },
            { kind: 'toolResult', callId: 'toolu_1', content: 'ok' },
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
          { type: 'tool_result', tool_use_id: 'toolu_1', content: 'ok' },
          { type: 'text', text: 'and now?' },
        ],
      },
    ]);
  });

  it('sends images as base64 blocks only when the model has vision', () => {
    const turns: ChatTurn[] = [
      {
        role: 'user',
        parts: [
          { kind: 'text', text: 'what is this?' },
          { kind: 'image', mime: 'image/png', data: PNG },
        ],
      },
    ];
    const withVision = buildRequest(claude, turns, [], {}).body as { messages: unknown[] };
    expect(withVision.messages).toEqual([
      {
        role: 'user',
        content: [
          { type: 'text', text: 'what is this?' },
          { type: 'image', source: { type: 'base64', media_type: 'image/png', data: PNG_B64 } },
        ],
      },
    ]);
    const blind = buildRequest({ ...claude, vision: false }, turns, [], {}).body as {
      messages: unknown[];
    };
    expect(blind.messages).toEqual([
      { role: 'user', content: [{ type: 'text', text: 'what is this?' }] },
    ]);
  });

  it('drops turns left without content and empty text parts', () => {
    const turns: ChatTurn[] = [
      { role: 'user', parts: [{ kind: 'image', mime: 'image/png', data: PNG }] },
      { role: 'user', parts: [{ kind: 'text', text: '' }] },
      user('hi'),
    ];
    const { body } = buildRequest({ ...claude, vision: false }, turns, [], {});
    expect((body as { messages: unknown[] }).messages).toEqual([
      { role: 'user', content: [{ type: 'text', text: 'hi' }] },
    ]);
  });
});

describe('messages parseStream', () => {
  it('emits the signed thinking block, text deltas and one assembled tool call', async () => {
    const events = await collect(parseStream(linesOf(fixture('messages-stream.sse')), never));
    expect(events).toEqual([
      { kind: 'thinking', text: 'Let me read the file.', signature: 'sig-abc==' },
      { kind: 'text', text: 'Reading ' },
      { kind: 'text', text: 'hello.txt' },
      { kind: 'toolCall', id: 'toolu_1', name: 'view', input: { path: '/tmp/work/hello.txt' } },
    ]);
  });

  it('re-sends the signed thinking block verbatim on the next turn', async () => {
    const events = await collect(parseStream(linesOf(fixture('messages-stream.sse')), never));
    const parts = events.map((e: OutEvent) => ({ ...e }));
    const turns: ChatTurn[] = [
      user('read hello.txt'),
      // The provider may hand parts back in any order; thinking must lead.
      { role: 'assistant', parts: [parts[1], parts[2], parts[3], parts[0]] },
      { role: 'user', parts: [{ kind: 'toolResult', callId: 'toolu_1', content: 'hi\n' }] },
    ];
    const { body } = buildRequest(claude, turns, [], {});
    expect((body as { messages: unknown[] }).messages[1]).toEqual({
      role: 'assistant',
      content: [
        { type: 'thinking', thinking: 'Let me read the file.', signature: 'sig-abc==' },
        { type: 'text', text: 'Reading ' },
        { type: 'text', text: 'hello.txt' },
        { type: 'tool_use', id: 'toolu_1', name: 'view', input: { path: '/tmp/work/hello.txt' } },
      ],
    });
  });

  it('drops thinking without a signature when re-sending', () => {
    const { body } = buildRequest(
      claude,
      [
        user('q'),
        {
          role: 'assistant',
          parts: [
            { kind: 'thinking', text: 'unsigned' },
            { kind: 'thinking', text: 'empty', signature: '' },
            { kind: 'text', text: 'a' },
          ],
        },
      ],
      [],
      {},
    );
    expect((body as { messages: unknown[] }).messages[1]).toEqual({
      role: 'assistant',
      content: [{ type: 'text', text: 'a' }],
    });
  });

  it('emits an unsigned thinking block without a signature', async () => {
    const sse = [
      'event: content_block_start',
      'data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}',
      '',
      'event: content_block_delta',
      'data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}',
      '',
      'event: content_block_delta',
      'data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":""}}',
      '',
      'event: content_block_stop',
      'data: {"type":"content_block_stop","index":0}',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'thinking', text: 'hm' },
    ]);
  });

  it('emits malformed tool arguments as an empty input', async () => {
    const sse = [
      'data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"view","input":{}}}',
      '',
      'data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\\"path\\":"}}',
      '',
      'data: {"type":"content_block_stop","index":0}',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'toolCall', id: 't1', name: 'view', input: {} },
    ]);
  });

  it('throws the gateway message on an error event', async () => {
    const seen: OutEvent[] = [];
    const run = async () => {
      for await (const e of parseStream(linesOf(fixture('messages-error.sse')), never)) {
        seen.push(e);
      }
    };
    await expect(run()).rejects.toThrow('The upstream provider failed.');
    expect(seen).toEqual([{ kind: 'text', text: 'Partial' }]);
  });

  it('throws on invalid JSON in a data line', async () => {
    await expect(collect(parseStream(linesOf('data: {nope\n\n'), never))).rejects.toThrow(
      /unreadable stream event/,
    );
  });

  it('stops without throwing when aborted', async () => {
    const ctrl = new AbortController();
    const seen: OutEvent[] = [];
    const lines = fixture('messages-stream.sse').split('\n').slice(0, 21);
    for await (const e of parseStream(stallAfter(lines), ctrl.signal)) {
      seen.push(e);
      ctrl.abort();
    }
    expect(seen).toEqual([
      { kind: 'thinking', text: 'Let me read the file.', signature: 'sig-abc==' },
    ]);
  });

  it('stops without throwing when aborted while the stream stalls', async () => {
    const ctrl = new AbortController();
    setTimeout(() => ctrl.abort(), 10);
    const lines = fixture('messages-stream.sse').split('\n').slice(0, 40);
    // The stall leaves the tool_use block open; its partial call is not emitted.
    const events = await collect(parseStream(stallAfter(lines), ctrl.signal));
    expect(events.map((e) => e.kind)).toEqual(['thinking', 'text', 'text']);
  });
});
