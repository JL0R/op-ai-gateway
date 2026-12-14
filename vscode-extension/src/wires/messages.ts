// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Anthropic Messages wire (/v1/messages). Pure module: no `vscode` import.
import type { GatewayModel } from '../gatewayClient';
import {
  type ChatTurn,
  type OutEvent,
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
  // The effort alone: no thinking parameter, so the upstream decides whether
  // and how much the model thinks at that effort.
  if (opts.effort) body.output_config = { effort: opts.effort };
  body.stream = true;
  return { path: '/v1/messages', body };
}

// Anthropic wants tool results first in a user turn; an assistant turn keeps
// its order. Adjacent thinking parts (the live deltas of one block plus its
// closing signature) merge back into one block; a signature ends the block, so
// two signed blocks in a row stay two.
function toBlocks(model: GatewayModel, turn: ChatTurn): Block[] {
  const ordered =
    turn.role === 'user'
      ? [
          ...turn.parts.filter((p) => p.kind === 'toolResult'),
          ...turn.parts.filter((p) => p.kind !== 'toolResult'),
        ]
      : turn.parts;
  const blocks: Block[] = [];
  let thinking: { text: string; signature: string } | undefined;
  const closeThinking = () => {
    // Only a signed block can be re-sent; the signature covers the text verbatim.
    if (thinking?.signature) {
      blocks.push({ type: 'thinking', thinking: thinking.text, signature: thinking.signature });
    }
    thinking = undefined;
  };
  for (const p of ordered) {
    if (p.kind === 'thinking') {
      if (turn.role !== 'assistant') continue;
      thinking ??= { text: '', signature: '' };
      thinking.text += p.text;
      if (p.signature) {
        thinking.signature = p.signature;
        closeThinking();
      }
      continue;
    }
    closeThinking();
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
    }
  }
  closeThinking();
  return blocks;
}

interface OpenBlock {
  type: string;
  id: string;
  name: string;
  json: string;
  startInput: object;
  signature: string;
}

/**
 * Text and thinking arrive as deltas. A thinking block's signature follows at
 * its stop as an empty-text thinking event (only when one arrived); the caller
 * hands the parts back in order and buildRequest merges them. A tool_use block
 * is emitted once at its stop with the assembled input.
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
          signature: asString(cb.signature),
        });
        const text = asString(cb.text);
        if (cb.type === 'text' && text) yield { kind: 'text', text };
        const thought = asString(cb.thinking);
        if (cb.type === 'thinking' && thought) yield { kind: 'thinking', text: thought };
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
          case 'thinking_delta': {
            const text = asString(delta.thinking);
            if (text) yield { kind: 'thinking', text };
            break;
          }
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
        } else if (block?.type === 'thinking' && block.signature) {
          yield { kind: 'thinking', text: '', signature: block.signature };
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
