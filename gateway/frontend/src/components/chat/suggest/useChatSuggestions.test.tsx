// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest';
import { PortalApiError, type ModelOption } from '../../../api';
import { messages } from '../../../i18n';
import { SUGGEST_MODEL_STORAGE_KEY } from './suggestModels';
import { SUGGEST_LISTING_POLL_MS, useChatSuggestions } from './useChatSuggestions';

const t = messages.en;

function suggestModel(loaded: boolean): ModelOption {
  return {
    id: 'small',
    display_name: 'Small',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'chat',
    loaded,
  };
}

type Props = { modelOptions: ModelOption[] };

let storage: Map<string, string>;
let refreshModels: Mock<() => void>;
let chatSuggest: Mock<(...args: unknown[]) => Promise<string>>;
let textarea: HTMLTextAreaElement;

function setup(initial: ModelOption[]) {
  const promptRef = { current: textarea };
  return renderHook(
    ({ modelOptions }: Props) =>
      useChatSuggestions({
        t,
        modelOptions,
        modelsLoading: false,
        messages: [],
        chatSuggest,
        runAsTokenId: '',
        chatId: 'chat_1',
        active: true,
        promptRef,
        refreshModels,
      }),
    { initialProps: { modelOptions: initial } },
  );
}

const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
const notReady = () => new PortalApiError(409, 'portal.chat_suggest_not_ready', 'not ready');

// Focuses the composer holding draft with the caret at its end.
function focusDraft(h: ReturnType<typeof setup>, draft: string) {
  textarea.value = draft;
  textarea.setSelectionRange(draft.length, draft.length);
  act(() => h.result.current.field.onFocus());
}

beforeEach(() => {
  vi.useFakeTimers();
  storage = new Map([[SUGGEST_MODEL_STORAGE_KEY, 'small']]);
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => (storage.has(k) ? storage.get(k)! : null),
    setItem: (k: string, v: string) => storage.set(k, String(v)),
    removeItem: (k: string) => storage.delete(k),
    clear: () => storage.clear(),
    key: () => null,
    get length() {
      return storage.size;
    },
  });
  refreshModels = vi.fn();
  chatSuggest = vi.fn(async () => ' world');
  textarea = document.createElement('textarea');
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('useChatSuggestions listing poll', () => {
  it('polls the listing while the chosen model is not loaded and stops once it is', async () => {
    const h = setup([suggestModel(false)]);
    expect(h.result.current.picker.helperText).toBe(t.chatSuggestNotLoaded);
    await tick(SUGGEST_LISTING_POLL_MS - 1);
    expect(refreshModels).not.toHaveBeenCalled();
    await tick(1);
    expect(refreshModels).toHaveBeenCalledTimes(1);
    await tick(SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(2);

    h.rerender({ modelOptions: [suggestModel(true)] });
    expect(h.result.current.picker.helperText).toBeUndefined();
    await tick(3 * SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(2);
  });

  it('asks once for the focused draft when the listing reports the model loaded', async () => {
    const h = setup([suggestModel(false)]);
    focusDraft(h, 'Hello');
    await tick(1000);
    expect(chatSuggest).not.toHaveBeenCalled();
    h.rerender({ modelOptions: [suggestModel(true)] });
    await tick(300);
    expect(chatSuggest).toHaveBeenCalledTimes(1);
    expect(chatSuggest.mock.calls[0][0]).toMatchObject({ model: 'small', prefix: 'Hello' });
    expect(h.result.current.field.suggestion).toBe(' world');
  });

  it('polls after a 409, clears the latch with the refreshed listing and re-asks once', async () => {
    chatSuggest.mockRejectedValueOnce(notReady());
    const h = setup([suggestModel(true)]);
    await tick(SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).not.toHaveBeenCalled();

    focusDraft(h, 'Hello');
    await tick(300);
    expect(chatSuggest).toHaveBeenCalledTimes(1);
    expect(h.result.current.picker.helperText).toBe(t.chatSuggestNotReady);
    await tick(SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(1);
    expect(chatSuggest).toHaveBeenCalledTimes(1);

    // The refreshed listing: a new row, still loaded.
    h.rerender({ modelOptions: [suggestModel(true)] });
    await tick(300);
    expect(chatSuggest).toHaveBeenCalledTimes(2);
    expect(h.result.current.field.suggestion).toBe(' world');
    expect(h.result.current.picker.helperText).toBeUndefined();
    await tick(3 * SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(1);
    expect(chatSuggest).toHaveBeenCalledTimes(2);
  });

  it('polls nothing with suggestions off and stops on unmount', async () => {
    storage.delete(SUGGEST_MODEL_STORAGE_KEY);
    const off = setup([suggestModel(false)]);
    await tick(2 * SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).not.toHaveBeenCalled();
    off.unmount();

    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'small');
    const h = setup([suggestModel(false)]);
    await tick(SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(1);
    h.unmount();
    await tick(3 * SUGGEST_LISTING_POLL_MS);
    expect(refreshModels).toHaveBeenCalledTimes(1);
  });
});
