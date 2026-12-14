// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The two request shapes of a completion: FIM over /v1/completions, or a chat
// turn on the model's own wire. Pure module: no `vscode` import.
import type { GatewayModel } from '../gatewayClient';
import type { WireRequest } from '../wires/common';
import { WIRES } from '../wires';
import type { CompletionContext } from './context';

export const COMPLETION_SYSTEM_PROMPT =
  'You are a code completion engine. Return only the text to insert at the cursor marker <|CURSOR|>: no code fences, no explanation, no text that already follows the cursor.';

export const FIM_MAX_TOKENS = 128;
export const CHAT_MAX_TOKENS = 256;

const EFFORT_ORDER = ['off', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];

/** The lowest reasoning level the model offers; undefined when it has none. */
export function lowestEffort(model: GatewayModel): string | undefined {
  const levels = model.reasoningLevels;
  if (!levels) return undefined;
  return EFFORT_ORDER.find((l) => levels.includes(l));
}

export function fimRequest(model: GatewayModel, ctx: CompletionContext): WireRequest {
  return {
    path: '/v1/completions',
    body: {
      model: model.id,
      prompt: ctx.prefix,
      suffix: ctx.suffix,
      max_tokens: FIM_MAX_TOKENS,
      temperature: 0.2,
      stop: ctx.multiline ? ['\n\n'] : ['\n'],
      stream: false,
    },
  };
}

export function chatRequest(
  model: GatewayModel,
  ctx: CompletionContext,
  doc: { path: string; languageId: string },
): WireRequest {
  const mode = ctx.multiline
    ? 'Complete multiple lines if needed, stopping at a blank line.'
    : 'Complete the current line only, in a single line.';
  const text = `File: ${doc.path}\nLanguage: ${doc.languageId}\n\n${ctx.prefix}<|CURSOR|>${ctx.suffix}\n\n${mode}`;
  return WIRES[model.wire].buildRequest(
    model,
    [{ role: 'user', parts: [{ kind: 'text', text }] }],
    [],
    { system: COMPLETION_SYSTEM_PROMPT, maxTokens: CHAT_MAX_TOKENS, effort: lowestEffort(model) },
  );
}
