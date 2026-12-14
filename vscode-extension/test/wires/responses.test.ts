// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { ChatTurn, OutEvent, ToolDef } from '../../src/wires/common';
import { buildRequest, parseStream } from '../../src/wires/responses';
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

const gpt = model({ id: 'gpt-x', wire: 'responses' });

describe('responses buildRequest', () => {
  it('sends a chosen effort as reasoning.effort', () => {
    const { body } = buildRequest(gpt, [user('hi')], [], { effort: 'low' });
    expect(body).toMatchObject({ reasoning: { effort: 'low' } });
    expect(buildRequest(gpt, [user('hi')], [], {}).body).not.toHaveProperty('reasoning');
  });

  it('builds a stateless text-only body', () => {
    expect(buildRequest(gpt, [user('hi')], [], { system: 'Be brief.' })).toEqual({
      path: '/v1/responses',
      body: {
        model: 'gpt-x',
        instructions: 'Be brief.',
        input: [{ type: 'message', role: 'user', content: [{ type: 'input_text', text: 'hi' }] }],
        stream: true,
        store: false,
      },
    });
  });

  it('sets max_output_tokens only when maxTokens is given', () => {
    const { body } = buildRequest(gpt, [user('hi')], [], { maxTokens: 100 });
    expect(body).toMatchObject({ max_output_tokens: 100 });
    expect(body).not.toHaveProperty('instructions');
    expect(body).not.toHaveProperty('tools');
  });

  it('never chains, requests or re-sends reasoning state', () => {
    const { body } = buildRequest(
      gpt,
      [
        user('q'),
        {
          role: 'assistant',
          parts: [
            { kind: 'thinking', text: 'secret', signature: 'x' },
            { kind: 'text', text: 'a' },
          ],
        },
      ],
      [],
      {},
    );
    expect(body).not.toHaveProperty('previous_response_id');
    expect(body).not.toHaveProperty('include');
    expect(JSON.stringify(body)).not.toContain('secret');
    expect((body as { input: unknown[] }).input[1]).toEqual({
      type: 'message',
      role: 'assistant',
      content: [{ type: 'output_text', text: 'a' }],
    });
  });

  it('matches the recorded Copilot CLI tool-result turn', () => {
    const rec = copilotRequest('responses') as {
      input: Record<string, unknown>[];
      tools: { type: string; name: string; description: string; parameters: object }[];
    };
    // The recording also carries a Copilot CLI grammar ("custom") tool, which the
    // VS Code tool API cannot express; compare the function tools.
    const fnTools = rec.tools.filter((t) => t.type === 'function');
    const tools: ToolDef[] = fnTools.map((t) => ({
      name: t.name,
      description: t.description,
      inputSchema: t.parameters,
    }));
    const [m1, m2, call, out] = rec.input;
    const text = (m: Record<string, unknown>) => (m.content as { text: string }[])[0].text;
    const turns: ChatTurn[] = [
      user(text(m1)),
      user(text(m2)),
      {
        role: 'assistant',
        parts: [
          {
            kind: 'toolCall',
            id: call.call_id as string,
            name: call.name as string,
            input: JSON.parse(call.arguments as string),
          },
        ],
      },
      {
        role: 'user',
        parts: [
          { kind: 'toolResult', callId: out.call_id as string, content: out.output as string },
        ],
      },
    ];
    const { body } = buildRequest(model({ id: 'gpt-5.5' }), turns, tools, {}) as {
      body: { input: Record<string, unknown>[]; tools: unknown[] };
    };
    // Every field we send matches the recorded request (which carries a few more);
    // the arguments string is compared parsed, the recording has other whitespace.
    const withoutArgs = (items: Record<string, unknown>[]) =>
      items.map(({ arguments: _a, ...rest }) => rest);
    expect(withoutArgs(rec.input)).toMatchObject(withoutArgs(body.input));
    expect(JSON.parse(body.input[2].arguments as string)).toEqual(
      JSON.parse(call.arguments as string),
    );
    expect(fnTools).toEqual(body.tools);
  });

  it('keeps the order of text, tool calls and tool results', () => {
    const { body } = buildRequest(
      gpt,
      [
        {
          role: 'assistant',
          parts: [
            { kind: 'text', text: 'Reading.' },
            { kind: 'toolCall', id: 'call_1', name: 'view', input: { path: '/a' } },
          ],
        },
        {
          role: 'user',
          parts: [
            { kind: 'toolResult', callId: 'call_1', content: 'A' },
            { kind: 'text', text: 'next' },
          ],
        },
      ],
      [],
      {},
    );
    expect((body as { input: unknown[] }).input).toEqual([
      { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'Reading.' }] },
      { type: 'function_call', call_id: 'call_1', name: 'view', arguments: '{"path":"/a"}' },
      { type: 'function_call_output', call_id: 'call_1', output: 'A' },
      { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'next' }] },
    ]);
  });

  it('sends images as data URLs only when the model has vision', () => {
    const turns: ChatTurn[] = [
      {
        role: 'user',
        parts: [
          { kind: 'text', text: 'what is this?' },
          { kind: 'image', mime: 'image/png', data: PNG },
        ],
      },
    ];
    const withVision = buildRequest(gpt, turns, [], {}).body as { input: unknown[] };
    expect(withVision.input).toEqual([
      {
        type: 'message',
        role: 'user',
        content: [
          { type: 'input_text', text: 'what is this?' },
          { type: 'input_image', image_url: `data:image/png;base64,${PNG_B64}` },
        ],
      },
    ]);
    const blind = buildRequest({ ...gpt, vision: false }, turns, [], {}).body as {
      input: unknown[];
    };
    expect(blind.input).toEqual([
      { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'what is this?' }] },
    ]);
  });
});

describe('responses parseStream', () => {
  it('emits reasoning, text deltas and one assembled tool call', async () => {
    const events = await collect(parseStream(linesOf(fixture('responses-stream.sse')), never));
    expect(events).toEqual([
      { kind: 'thinking', text: 'Need the ' },
      { kind: 'thinking', text: 'file.' },
      { kind: 'text', text: 'Reading ' },
      { kind: 'text', text: 'hello.txt' },
      { kind: 'toolCall', id: 'call_1', name: 'view', input: { path: '/tmp/work/hello.txt' } },
    ]);
  });

  it('assembles argument deltas when only output_item.done closes the call', async () => {
    const sse = [
      'data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"c1","name":"bash","arguments":""}}',
      '',
      'data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\\"command\\":"}',
      '',
      'data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":" \\"ls\\"}"}',
      '',
      'data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"c1","name":"bash"}}',
      '',
      'data: {"type":"response.completed","response":{"status":"completed"}}',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'toolCall', id: 'c1', name: 'bash', input: { command: 'ls' } },
    ]);
  });

  it('emits malformed tool arguments as an empty input', async () => {
    const sse = [
      'data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"c1","name":"bash","arguments":""}}',
      '',
      'data: {"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{oops"}',
      '',
    ].join('\n');
    expect(await collect(parseStream(linesOf(sse), never))).toEqual([
      { kind: 'toolCall', id: 'c1', name: 'bash', input: {} },
    ]);
  });

  it('throws the gateway message on response.failed', async () => {
    await expect(
      collect(parseStream(linesOf(fixture('responses-failed.sse')), never)),
    ).rejects.toThrow('The model stopped sending data.');
  });

  it('throws the gateway message on an error event', async () => {
    const sse = 'event: error\ndata: {"type":"error","code":"x","message":"Rate limited."}\n\n';
    await expect(collect(parseStream(linesOf(sse), never))).rejects.toThrow('Rate limited.');
  });

  it('stops without throwing when aborted', async () => {
    const ctrl = new AbortController();
    const seen: OutEvent[] = [];
    for await (const e of parseStream(
      stallAfter(fixture('responses-stream.sse').split('\n')),
      ctrl.signal,
    )) {
      seen.push(e);
      ctrl.abort();
    }
    expect(seen).toEqual([{ kind: 'thinking', text: 'Need the ' }]);
  });

  it('does not emit a half-streamed tool call when aborted during a stall', async () => {
    const ctrl = new AbortController();
    setTimeout(() => ctrl.abort(), 10);
    const lines = fixture('responses-stream.sse').split('\n').slice(0, 45);
    const events = await collect(parseStream(stallAfter(lines), ctrl.signal));
    expect(events.map((e) => e.kind)).toEqual(['thinking', 'thinking', 'text', 'text']);
  });
});
