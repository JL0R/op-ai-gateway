// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// OpenAI Responses wire (/v1/responses), stateless: store false, no
// previous_response_id, and reasoning is shown but never requested back or
// re-sent (local Responses backends reject Codex-only items).
// Pure module: no `vscode` import.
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

type Item = Record<string, unknown>;

export function buildRequest(
  model: GatewayModel,
  turns: ChatTurn[],
  tools: ToolDef[],
  opts: RequestOptions,
): WireRequest {
  const body: Record<string, unknown> = { model: model.id };
  if (opts.system) body.instructions = opts.system;
  body.input = turns.flatMap((t) => toItems(model, t));
  if (tools.length > 0) {
    // strict false as Copilot sends it: the Responses default (strict) rejects
    // most real tool schemas.
    body.tools = tools.map((t) => ({
      type: 'function',
      name: t.name,
      description: t.description,
      parameters: t.inputSchema,
      strict: false,
    }));
  }
  if (opts.maxTokens !== undefined) body.max_output_tokens = opts.maxTokens;
  if (opts.effort) body.reasoning = { effort: opts.effort };
  body.stream = true;
  body.store = false;
  return { path: '/v1/responses', body };
}

// A turn becomes message items interleaved with function items, in part order.
function toItems(model: GatewayModel, turn: ChatTurn): Item[] {
  const items: Item[] = [];
  let content: Item[] = [];
  const flush = () => {
    if (content.length > 0) items.push({ type: 'message', role: turn.role, content });
    content = [];
  };
  for (const p of turn.parts) {
    switch (p.kind) {
      case 'text':
        if (p.text) {
          content.push({ type: turn.role === 'user' ? 'input_text' : 'output_text', text: p.text });
        }
        break;
      case 'image':
        if (model.vision && turn.role === 'user') {
          content.push({ type: 'input_image', image_url: dataUrl(p.mime, p.data) });
        }
        break;
      case 'toolCall':
        flush();
        items.push({
          type: 'function_call',
          call_id: p.id,
          name: p.name,
          arguments: JSON.stringify(p.input),
        });
        break;
      case 'toolResult':
        flush();
        items.push({ type: 'function_call_output', call_id: p.callId, output: p.content });
        break;
      case 'thinking':
        break; // never re-sent on this wire
    }
  }
  flush();
  return items;
}

interface PendingCall {
  callId: string;
  name: string;
  args: string;
  emitted: boolean;
}

/**
 * Text and reasoning arrive as deltas; a function call is emitted once, at its
 * arguments.done or output_item.done, whichever comes first.
 */
export async function* parseStream(
  lines: AsyncIterable<string>,
  signal: AbortSignal,
): AsyncGenerator<OutEvent> {
  const calls = new Map<number, PendingCall>();
  const emit = (c: PendingCall): OutEvent => {
    c.emitted = true;
    return { kind: 'toolCall', id: c.callId, name: c.name, input: parseArgs(c.args) };
  };
  for await (const ev of sseEvents(lines, signal)) {
    if (ev.data === '[DONE]') break;
    const d = parseEventData(ev.data);
    const type = asString(d.type) || ev.event;
    const index = typeof d.output_index === 'number' ? d.output_index : -1;
    switch (type) {
      case 'response.output_text.delta': {
        const text = asString(d.delta);
        if (text) yield { kind: 'text', text };
        break;
      }
      case 'response.reasoning_text.delta':
      case 'response.reasoning_summary_text.delta': {
        const text = asString(d.delta);
        if (text) yield { kind: 'thinking', text };
        break;
      }
      case 'response.output_item.added': {
        const item = asObject(d.item);
        if (item.type === 'function_call') {
          calls.set(index, {
            callId: asString(item.call_id),
            name: asString(item.name),
            args: asString(item.arguments),
            emitted: false,
          });
        }
        break;
      }
      case 'response.function_call_arguments.delta': {
        const c = calls.get(index);
        if (c) c.args += asString(d.delta);
        break;
      }
      case 'response.function_call_arguments.done': {
        const c = calls.get(index);
        if (c && !c.emitted) {
          if (typeof d.arguments === 'string') c.args = d.arguments;
          if (!c.name) c.name = asString(d.name);
          yield emit(c);
        }
        break;
      }
      case 'response.output_item.done': {
        const item = asObject(d.item);
        if (item.type !== 'function_call') break;
        const c = calls.get(index) ?? { callId: '', name: '', args: '', emitted: false };
        if (c.emitted) break;
        c.callId = asString(item.call_id) || c.callId;
        c.name = asString(item.name) || c.name;
        if (typeof item.arguments === 'string' && item.arguments) c.args = item.arguments;
        yield emit(c);
        break;
      }
      case 'response.completed':
      case 'response.incomplete':
        return;
      case 'response.failed':
        throw new Error(errorMessage(asObject(d.response)));
      case 'error':
        throw new Error(errorMessage(d));
    }
  }
  if (signal.aborted) return;
  // A stream that ended without closing its calls: emit what was assembled.
  for (const c of calls.values()) if (!c.emitted) yield emit(c);
}
