// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import fixtures from './__fixtures__/agentUpdates.json';
import {
  agentMessagesOf,
  diffText,
  displayMessages,
  mapUpdate,
  newAgentTurn,
  permissionOf,
  elicitationOf,
  toolContentText,
} from './agentDoc';

// The golden cases are the backend's own (internal/acphub/testdata/agent_updates.json); the
// frontend mapping must produce the very same turn for the very same updates.
describe('agentDoc mapping against the backend golden fixtures', () => {
  for (const tc of fixtures as {
    name: string;
    updates: unknown[];
    changed: boolean[];
    turn: unknown;
  }[]) {
    it(tc.name, () => {
      const turn = newAgentTurn();
      tc.updates.forEach((u, i) => {
        expect(mapUpdate(turn, u), `update ${i}`).toBe(tc.changed[i]);
      });
      expect(turn).toEqual(tc.turn);
    });
  }
});

describe('agentMessagesOf', () => {
  it('reads stored agent messages and the session divider', () => {
    const list = agentMessagesOf({
      settings: {},
      messages: [
        { id: 'u1', role: 'user', turn_id: 'u1', agent: true, content: 'hi', origin: 'acp' },
        {
          id: 'u1_0',
          role: 'assistant',
          turn_id: 'u1',
          agent: true,
          content: 'ok',
          reasoning: 'think',
          status: 'complete',
          stop_reason: 'end_turn',
          agent_tool_calls: [{ id: 'c1', title: 'Read', kind: 'read', status: 'completed' }],
          plan: [{ content: 'a', status: 'pending' }],
        },
        { id: 'm', role: 'assistant', agent: true, content: '', agent_session_divider: 'ags_2' },
        { role: 'tool', content: 'ignored' },
      ],
    });
    expect(list).toHaveLength(3);
    expect(list[0]).toMatchObject({ id: 'u1', role: 'user', origin: 'acp', turnId: 'u1' });
    expect(list[1]).toMatchObject({
      stopReason: 'end_turn',
      reasoning: 'think',
      toolCalls: [{ id: 'c1', kind: 'read' }],
      plan: [{ content: 'a' }],
    });
    expect(list[2].divider).toBe('ags_2');
    expect(list[2].resume).toBeUndefined();
  });

  it('parses how a new session resumed, ignoring an unknown value', () => {
    const div = (agent_resume?: string) =>
      agentMessagesOf({
        messages: [
          { id: 'd', role: 'assistant', content: '', agent_session_divider: 'ags_2', agent_resume },
        ],
      })[0];
    expect(div('state').resume).toBe('state');
    expect(div('transcript').resume).toBe('transcript');
    expect(div('none').resume).toBe('none');
    expect(div('bogus').resume).toBeUndefined();
    expect(div().resume).toBeUndefined();
  });
});

describe('displayMessages', () => {
  const doc = agentMessagesOf({
    messages: [
      { id: 'u0', role: 'user', turn_id: 'u0', content: 'one' },
      { id: 'u0_0', role: 'assistant', turn_id: 'u0', content: 'done', status: 'complete' },
      { id: 'u1', role: 'user', turn_id: 'u1', content: 'two' },
      { id: 'u1_0', role: 'assistant', turn_id: 'u1', content: 'par', status: 'pending' },
    ],
  });
  it('replaces the checkpointed tail of the live turn by the live messages', () => {
    const live = newAgentTurn();
    mapUpdate(live, {
      sessionUpdate: 'agent_message_chunk',
      content: { type: 'text', text: 'partial more' },
    });
    const out = displayMessages(doc, live);
    expect(out.map((m) => m.content)).toEqual(['one', 'done', 'two', 'partial more']);
    expect(out[3].status).toBe('pending');
  });
  it('is the document without a live turn', () => {
    expect(displayMessages(doc, null)).toBe(doc);
  });
});

describe('request params', () => {
  it('reads a permission request, with the agent options', () => {
    const p = permissionOf({
      toolCall: { toolCallId: 't1', title: 'Run tests', kind: 'execute' },
      options: [
        { optionId: 'a', name: 'Allow', kind: 'allow_once' },
        { optionId: 'b', name: 'Nope', kind: 'weird' },
      ],
    });
    expect(p.toolCallId).toBe('t1');
    expect(p.title).toBe('Run tests');
    expect(p.options.map((o) => o.optionId)).toEqual(['a', 'b']);
    expect(p.mcp).toBe(false);
  });
  it('marks the gateway MCP approval', () => {
    const p = permissionOf({
      _meta: { 'op-ai-gateway': { source: 'mcp' } },
      toolCall: { toolCallId: 'gw_mcp_1', title: 'srv: tool' },
      options: [],
    });
    expect(p.mcp).toBe(true);
  });
  it('reads the fields of a form elicitation', () => {
    const e = elicitationOf({
      mode: 'form',
      message: 'Who?',
      requestedSchema: {
        type: 'object',
        required: ['name'],
        properties: {
          name: { type: 'string', title: 'Name' },
          age: { type: 'integer' },
          ok: { type: 'boolean' },
          color: { type: 'string', enum: ['red', 'blue'] },
          nested: { type: 'object' },
        },
      },
    });
    expect(e.message).toBe('Who?');
    expect(e.fields.map((f) => [f.key, f.type, f.required])).toEqual([
      ['name', 'string', true],
      ['age', 'number', false],
      ['ok', 'boolean', false],
      ['color', 'enum', false],
      ['nested', 'string', false],
    ]);
    expect(e.fields[3].options.map((o) => o.value)).toEqual(['red', 'blue']);
    const titled = elicitationOf({
      requestedSchema: {
        properties: { c: { oneOf: [{ const: 'r', title: 'Red' }, { const: 'b' }] } },
      },
    });
    expect(titled.fields[0].options).toEqual([
      { value: 'r', label: 'Red' },
      { value: 'b', label: 'b' },
    ]);
  });
});

describe('tool content', () => {
  it('renders text, diff and terminal content', () => {
    const text = toolContentText([
      { type: 'content', content: { type: 'text', text: 'out' } },
      { type: 'diff', path: '/w/a.go', oldText: 'a\nb', newText: 'a\nc' },
      { type: 'terminal', terminalId: 't' },
    ]);
    expect(text).toContain('out');
    expect(text).toContain('--- /w/a.go');
    expect(text).toContain('-b');
    expect(text).toContain('+c');
    expect(text).toContain(' a');
  });
  it('marks a terminal with its id, or bare without one, and skips empty items', () => {
    expect(toolContentText([{ type: 'terminal', terminalId: 't1' }])).toBe('[terminal: t1]');
    expect(toolContentText([{ type: 'terminal' }])).toBe('[terminal]');
    expect(
      toolContentText([
        'not an object',
        { type: 'content', content: { type: 'text', text: '' } },
        { type: 'text', text: 'bare block' },
      ]),
    ).toBe('bare block');
  });
  it('shows a diff of a new file as additions only', () => {
    expect(diffText({ path: 'n.txt', newText: 'x' })).toContain('+x');
  });
  it('is empty without content and passes a compacted marker through', () => {
    expect(toolContentText(undefined)).toBe('');
    expect(toolContentText('[compacted]')).toBe('[compacted]');
  });
});
