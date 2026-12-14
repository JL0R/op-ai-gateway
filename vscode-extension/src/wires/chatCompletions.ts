// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// OpenAI chat completions wire (/v1/chat/completions). Reasoning is shown but
// never re-sent. Pure module: no `vscode` import.
import type { GatewayModel } from '../gatewayClient';
import {
  type ChatTurn,
  type OutEvent,
  type RequestOptions,
  type ToolDef,
  type WireRequest,
  asObject,
  asString,
  dataUrl,
  errorMessage,
  parseArgs,
  parseEventData,
  sseEvents,
} from './common';

type Message = Record<string, unknown>;

export function buildRequest(
  model: GatewayModel,
  turns: ChatTurn[],
  tools: ToolDef[],
  opts: RequestOptions,
): WireRequest {
  const messages: Message[] = [];
  if (opts.system) messages.push({ role: 'system', content: opts.system });
  for (const t of turns) {
    messages.push(...(t.role === 'assistant' ? assistantMessages(t) : userMessages(model, t)));
  }
  const body: Record<string, unknown> = { model: model.id, messages };
  if (tools.length > 0) {
    body.tools = tools.map((t) => ({
      type: 'function',
      function: { name: t.name, description: t.description, parameters: t.inputSchema },
    }));
  }
  if (opts.maxTokens !== undefined) body.max_tokens = opts.maxTokens;
  if (opts.effort) body.reasoning_effort = opts.effort;
  body.stream = true;
  body.stream_options = { include_usage: true };
  return { path: '/v1/chat/completions', body };
}

function assistantMessages(turn: ChatTurn): Message[] {
  const texts: string[] = [];
  const toolCalls: Message[] = [];
  for (const p of turn.parts) {
    if (p.kind === 'text' && p.text) texts.push(p.text);
    else if (p.kind === 'toolCall') {
      toolCalls.push({
        id: p.id,
        type: 'function',
        function: { name: p.name, arguments: JSON.stringify(p.input) },
      });
    }
  }
  // Separate parts stay apart; a string keeps the widest backend support.
  const text = texts.join('\n');
  if (!text && toolCalls.length === 0) return [];
  const msg: Message = { role: 'assistant', content: text || null };
  if (toolCalls.length > 0) msg.tool_calls = toolCalls;
  return [msg];
}

// Tool results go first: they must directly follow the assistant's tool_calls.
// A single text part is sent as a plain string, anything more as parts.
function userMessages(model: GatewayModel, turn: ChatTurn): Message[] {
  const out: Message[] = [];
  const parts: Message[] = [];
  for (const p of turn.parts) {
    if (p.kind === 'toolResult') {
      out.push({ role: 'tool', tool_call_id: p.callId, content: p.content });
    } else if (p.kind === 'text' && p.text) {
      parts.push({ type: 'text', text: p.text });
    } else if (p.kind === 'image' && model.vision) {
      parts.push({ type: 'image_url', image_url: { url: dataUrl(p.mime, p.data) } });
    }
  }
  if (parts.length > 0) {
    const content = parts.length === 1 && parts[0].type === 'text' ? parts[0].text : parts;
    out.push({ role: 'user', content });
  }
  return out;
}

interface PendingCall {
  id: string;
  name: string;
  args: string;
}

/**
 * Text and reasoning arrive as deltas; tool calls are assembled by index and
 * emitted once, at finish_reason or at the end of the stream.
 */
export async function* parseStream(
  lines: AsyncIterable<string>,
  signal: AbortSignal,
): AsyncGenerator<OutEvent> {
  let calls = new Map<number, PendingCall>();
  function* flush(): Generator<OutEvent> {
    const pending = [...calls.entries()].sort(([a], [b]) => a - b);
    calls = new Map();
    for (const [, c] of pending) {
      yield { kind: 'toolCall', id: c.id, name: c.name, input: parseArgs(c.args) };
    }
  }
  for await (const ev of sseEvents(lines, signal)) {
    if (ev.data === '[DONE]') break;
    const d = parseEventData(ev.data);
    if (d.error !== undefined && d.error !== null) throw new Error(errorMessage(d));
    const choice = asObject(Array.isArray(d.choices) ? d.choices[0] : undefined);
    const delta = asObject(choice.delta);
    const reasoning = asString(delta.reasoning_content) || asString(delta.reasoning);
    if (reasoning) yield { kind: 'thinking', text: reasoning };
    const text = asString(delta.content);
    if (text) yield { kind: 'text', text };
    if (Array.isArray(delta.tool_calls)) {
      for (const raw of delta.tool_calls) {
        const tc = asObject(raw);
        const fn = asObject(tc.function);
        const index = typeof tc.index === 'number' ? tc.index : 0;
        const c = calls.get(index) ?? { id: '', name: '', args: '' };
        calls.set(index, c);
        if (!c.id) c.id = asString(tc.id);
        if (!c.name) c.name = asString(fn.name);
        c.args += asString(fn.arguments);
      }
    }
    if (choice.finish_reason) yield* flush();
  }
  if (signal.aborted) return;
  yield* flush();
}
