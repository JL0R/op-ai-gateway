// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ModelOption } from '../../../api/models';
import type { ChatUiMessage } from '../chatDoc';
import {
  SUGGEST_MODEL_STORAGE_KEY,
  isSuggestEligible,
  readSuggestModel,
  suggestHistory,
  writeSuggestModel,
} from './suggestModels';

function model(over: Partial<ModelOption>): ModelOption {
  return {
    id: 'm',
    display_name: 'm',
    flavors: [],
    loading_on_count: 0,
    ...over,
  } as ModelOption;
}

describe('isSuggestEligible', () => {
  it.each([
    ['vendor (not local)', { local: false, role: 'chat' }, false],
    ['local group', { local: true, is_group: true, role: 'chat' }, false],
    ['local speech role', { local: true, role: 'speech' }, false],
    ['local fim-only', { local: true, fim: true, role: 'speech' }, true],
    ['local chat', { local: true, role: 'chat' }, true],
    ['local, no role, no fim', { local: true }, false],
    ['alias row', { id: 'alias', original_model_id: 'real', local: true, role: 'chat' }, false],
    [
      'self-referencing original',
      { id: 'a', original_model_id: 'a', local: true, role: 'chat' },
      true,
    ],
  ] as [string, Partial<ModelOption>, boolean][])('%s', (_n, over, want) => {
    expect(isSuggestEligible(model(over))).toBe(want);
  });
});

function msg(role: ChatUiMessage['role'], content: ChatUiMessage['content']): ChatUiMessage {
  return { id: Math.random().toString(), role, content } as ChatUiMessage;
}

describe('suggestHistory', () => {
  it('keeps the last 6 user/assistant turns and skips tool turns', () => {
    const msgs: ChatUiMessage[] = [];
    for (let i = 0; i < 5; i++) {
      msgs.push(msg('user', `u${i}`), msg('tool', 'tool out'), msg('assistant', `a${i}`));
    }
    const h = suggestHistory(msgs);
    expect(h).toHaveLength(6);
    expect(h.map((t) => t.text)).toEqual(['u2', 'a2', 'u3', 'a3', 'u4', 'a4']);
    expect(h[0]).toEqual({ role: 'user', text: 'u2' });
  });

  it('cuts each turn to 1000 code points without splitting a surrogate pair', () => {
    const long = '😀'.repeat(1500);
    const [t] = suggestHistory([msg('user', long)]);
    expect(Array.from(t.text)).toHaveLength(1000);
    expect(t.text).toBe('😀'.repeat(1000));
    const [u] = suggestHistory([msg('user', 'a'.repeat(1001))]);
    expect(u.text).toHaveLength(1000);
  });

  it('joins text parts and ignores image/audio parts', () => {
    const parts = [
      { type: 'text', text: 'one' },
      { type: 'image_url', image_url: { url: 'x' } },
      { type: 'text', text: 'two' },
      { type: 'audio_removed' },
    ] as unknown as ChatUiMessage['content'];
    expect(suggestHistory([msg('assistant', parts)])).toEqual([
      { role: 'assistant', text: 'one\ntwo' },
    ]);
  });

  it('skips turns with no text', () => {
    const parts = [
      { type: 'image_url', image_url: { url: 'x' } },
    ] as unknown as ChatUiMessage['content'];
    expect(suggestHistory([msg('user', parts), msg('user', '')])).toEqual([]);
  });
});

describe('stored suggestion model', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    window.localStorage?.removeItem(SUGGEST_MODEL_STORAGE_KEY);
  });

  it('round-trips', () => {
    expect(readSuggestModel()).toBe('');
    writeSuggestModel('qwen');
    expect(readSuggestModel()).toBe('qwen');
    writeSuggestModel('');
    expect(readSuggestModel()).toBe('');
  });

  it('returns empty and does not throw when storage throws', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('denied');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('denied');
    });
    expect(readSuggestModel()).toBe('');
    expect(() => writeSuggestModel('x')).not.toThrow();
  });
});
