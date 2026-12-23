// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { ChatSuggestTurn } from '../../../api/chatSuggest';
import type { ModelOption } from '../../../api/models';
import type { ChatUiMessage } from '../chatDoc';

export const SUGGEST_MODEL_STORAGE_KEY = 'op-chat-suggest-model';

const MAX_HISTORY_TURNS = 6;
const MAX_TURN_CODE_POINTS = 1000;

// A model can drive suggestions when it is a local, non-group chat or FIM
// model. Alias rows (a token's generated name for another model) are excluded:
// the backend refuses a request a token override moves to a different model.
export function isSuggestEligible(m: ModelOption): boolean {
  if (!m.local || m.is_group) return false;
  if (m.original_model_id && m.original_model_id !== m.id) return false;
  return m.role === 'chat' || m.fim === true;
}

function textOf(content: ChatUiMessage['content']): string {
  if (typeof content === 'string') return content;
  const texts: string[] = [];
  for (const part of content) {
    if (part.type === 'text' && typeof part.text === 'string') texts.push(part.text);
  }
  return texts.join('\n');
}

// Cut to a code-point budget (Array.from iterates code points, so a surrogate
// pair is never split).
function clip(text: string): string {
  const points = Array.from(text);
  return points.length <= MAX_TURN_CODE_POINTS
    ? text
    : points.slice(0, MAX_TURN_CODE_POINTS).join('');
}

export function suggestHistory(messages: ChatUiMessage[]): ChatSuggestTurn[] {
  const turns: ChatSuggestTurn[] = [];
  for (const m of messages) {
    if (m.role !== 'user' && m.role !== 'assistant') continue;
    const text = textOf(m.content);
    if (text === '') continue;
    turns.push({ role: m.role, text: clip(text) });
  }
  return turns.slice(-MAX_HISTORY_TURNS);
}

export function readSuggestModel(): string {
  try {
    return window.localStorage?.getItem(SUGGEST_MODEL_STORAGE_KEY) ?? '';
  } catch {
    return '';
  }
}

export function writeSuggestModel(id: string): void {
  try {
    if (id === '') window.localStorage?.removeItem(SUGGEST_MODEL_STORAGE_KEY);
    else window.localStorage?.setItem(SUGGEST_MODEL_STORAGE_KEY, id);
  } catch {
    /* storage unavailable: the choice just isn't remembered */
  }
}
