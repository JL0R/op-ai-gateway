// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Anthropic Messages wire (/v1/messages). Pure module: no `vscode` import.
import type { GatewayModel } from '../gatewayClient';
import {
  type ChatTurn,
  type OutEvent,
  type Part,
  type RequestOptions,
  type ToolDef,
  type WireRequest,
  asObject,
  asString,
  base64,
  errorMessage,
  parseArgs,
  parseEventData,
  sseEvents,
} from './common';

const DEFAULT_MAX_TOKENS = 8192;

type Block = Record<string, unknown>;

export function buildRequest(
  model: GatewayModel,
  turns: ChatTurn[],
  tools: ToolDef[],
  opts: RequestOptions,
): WireRequest {
  const messages = turns
    .map((t) => ({ role: t.role, content: toBlocks(model, t) }))
    .filter((m) => m.content.length > 0);
  const body: Record<string, unknown> = {
    model: model.id,
    max_tokens: opts.maxTokens ?? DEFAULT_MAX_TOKENS,
  };
  if (opts.system) body.system = opts.system;
  body.messages = messages;
  if (tools.length > 0) {
    body.tools = tools.map((t) => ({
      name: t.name,
      description: t.description,
      input_schema: t.inputSchema,
    }));
  }
  body.stream = true;
  return { path: '/v1/messages', body };
}

// Anthropic wants thinking first in an assistant turn and tool results first in
// a user turn; everything else keeps its order.
function toBlocks(model: GatewayModel, turn: ChatTurn): Block[] {
  const leads = (p: Part) =>
    turn.role === 'assistant' ? p.kind === 'thinking' : p.kind === 'toolResult';
  const ordered = [...turn.parts.filter(leads), ...turn.parts.filter((p) => !leads(p))];
  const blocks: Block[] = [];
  for (const p of ordered) {
    switch (p.kind) {
      case 'text':
        if (p.text) blocks.push({ type: 'text', text: p.text });
        break;
      case 'image':
        if (model.vision && turn.role === 'user') {
          blocks.push({
            type: 'image',
            source: { type: 'base64', media_type: p.mime, data: base64(p.data) },
          });
        }
        break;
      case 'toolCall':
        blocks.push({ type: 'tool_use', id: p.id, name: p.name, input: p.input });
        break;
      case 'toolResult':
        blocks.push({ type: 'tool_result', tool_use_id: p.callId, content: p.content });
        break;
      case 'thinking':
        // Only a signed block can be re-sent; the signature covers the text verbatim.
        if (turn.role === 'assistant' && p.signature) {
          blocks.push({ type: 'thinking', thinking: p.text, signature: p.signature });
        }
        break;
    }
  }
  return blocks;
}

interface OpenBlock {
  type: string;
  id: string;
  name: string;
  json: string;
  startInput: object;
  thinking: string;
  signature: string;
}

/**
 * Text arrives as deltas; a thinking block is emitted once at its stop with the
 * full text and signature (so it can be re-sent verbatim), a tool_use block once
 * at its stop with the assembled input.
 */
export async function* parseStream(
  lines: AsyncIterable<string>,
  signal: AbortSignal,
): AsyncGenerator<OutEvent> {
  const open = new Map<number, OpenBlock>();
  for await (const ev of sseEvents(lines, signal)) {
    if (ev.data === '[DONE]') return;
    const d = parseEventData(ev.data);
    const type = asString(d.type) || ev.event;
    const index = typeof d.index === 'number' ? d.index : -1;
    switch (type) {
      case 'content_block_start': {
        const cb = asObject(d.content_block);
        open.set(index, {
          type: asString(cb.type),
          id: asString(cb.id),
          name: asString(cb.name),
          json: '',
          startInput: asObject(cb.input),
          thinking: asString(cb.thinking),
          signature: asString(cb.signature),
        });
        const text = asString(cb.text);
        if (cb.type === 'text' && text) yield { kind: 'text', text };
        break;
      }
      case 'content_block_delta': {
        const delta = asObject(d.delta);
        const block = open.get(index);
        switch (delta.type) {
          case 'text_delta': {
            const text = asString(delta.text);
            if (text) yield { kind: 'text', text };
            break;
          }
          case 'input_json_delta':
            if (block) block.json += asString(delta.partial_json);
            break;
          case 'thinking_delta':
            if (block) block.thinking += asString(delta.thinking);
            break;
          case 'signature_delta':
            if (block) block.signature += asString(delta.signature);
            break;
        }
        break;
      }
      case 'content_block_stop': {
        const block = open.get(index);
        open.delete(index);
        if (block?.type === 'tool_use') {
          const input = block.json.trim() ? parseArgs(block.json) : block.startInput;
          yield { kind: 'toolCall', id: block.id, name: block.name, input };
        } else if (block?.type === 'thinking' && (block.thinking || block.signature)) {
          yield block.signature
            ? { kind: 'thinking', text: block.thinking, signature: block.signature }
            : { kind: 'thinking', text: block.thinking };
        }
        break;
      }
      case 'message_stop':
        return;
      case 'error':
        throw new Error(errorMessage(d));
    }
  }
}
