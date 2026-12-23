// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type ChatSuggestArgs } from '../../../api';
import { useGhostSuggestion } from './useGhostSuggestion';

type Call = {
  args: ChatSuggestArgs;
  signal: AbortSignal;
  resolve: (v: string) => void;
  reject: (e: unknown) => void;
};

function setup(initial: Partial<Parameters<typeof useGhostSuggestion>[0]> = {}) {
  const calls: Call[] = [];
  const suggest = vi.fn((args: ChatSuggestArgs, signal: AbortSignal) => {
    return new Promise<string>((resolve, reject) => {
      calls.push({ args, signal, resolve, reject });
    });
  });
  let clock = 1_000_000;
  const base = {
    enabled: true,
    model: 'm',
    runAsTokenId: 't',
    contextKey: 'c1',
    history: [],
    suggest,
    now: () => clock,
  };
  const hook = renderHook(
    (p: Partial<Parameters<typeof useGhostSuggestion>[0]>) => useGhostSuggestion({ ...base, ...p }),
    { initialProps: initial },
  );
  return {
    ...hook,
    calls,
    suggest,
    advanceClock: (ms: number) => {
      clock += ms;
    },
  };
}

const type = (h: ReturnType<typeof setup>, text: string, caret = text.length) =>
  act(() => h.result.current.onDraftChange(text, caret, false, false));
const settle = async (call: Call, value: string) => {
  await act(async () => {
    call.resolve(value);
    await Promise.resolve();
  });
};
const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

describe('useGhostSuggestion', () => {
  it('asks after 300 ms of no typing', async () => {
    const h = setup();
    type(h, 'Hello wor');
    await tick(299);
    expect(h.calls).toHaveLength(0);
    await tick(1);
    expect(h.calls).toHaveLength(1);
    expect(h.calls[0].args).toMatchObject({
      model: 'm',
      prefix: 'Hello wor',
      suffix: '',
      runAsTokenId: 't',
    });
    await settle(h.calls[0], 'ld');
    expect(h.result.current.suggestion).toBe('ld');
  });

  it('passes text after the caret as suffix', async () => {
    const h = setup();
    type(h, 'Hello  there', 6);
    await tick(300);
    expect(h.calls[0].args).toMatchObject({ prefix: 'Hello ', suffix: ' there' });
  });

  it('never aborts the in-flight request on a keystroke; discards its stale answer and asks again once it settled', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    expect(h.calls).toHaveLength(1);
    type(h, 'Hello w');
    await tick(300);
    expect(h.calls[0].signal.aborted).toBe(false);
    expect(h.calls).toHaveLength(1); // still only one in flight
    await settle(h.calls[0], ' world');
    expect(h.result.current.suggestion).toBe('');
    expect(h.calls).toHaveLength(2);
    expect(h.calls[1].args.prefix).toBe('Hello w');
    await settle(h.calls[1], 'orld');
    expect(h.result.current.suggestion).toBe('orld');
  });

  it('does not ask again before the pause after the latest keystroke has passed', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    type(h, 'Hello w');
    await settle(h.calls[0], 'x');
    expect(h.calls).toHaveLength(1);
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it('aborts the in-flight request on unmount and clears timers', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    type(h, 'Hello w');
    h.unmount();
    expect(h.calls[0].signal.aborted).toBe(true);
    expect(vi.getTimerCount()).toBe(0);
    await act(async () => {
      h.calls[0].reject(new DOMException('aborted', 'AbortError'));
      await Promise.resolve();
    });
  });

  it('keeps the rest when the user types through the suggestion', async () => {
    const h = setup();
    type(h, 'Hello wor');
    await tick(300);
    await settle(h.calls[0], 'ld again');
    type(h, 'Hello worl');
    expect(h.result.current.suggestion).toBe('d again');
    type(h, 'Hello world');
    expect(h.result.current.suggestion).toBe(' again');
    await tick(1000);
    expect(h.calls).toHaveLength(1);
  });

  it('clears on a non-matching keystroke and restarts the pause', async () => {
    const h = setup();
    type(h, 'Hello wor');
    await tick(300);
    await settle(h.calls[0], 'ld');
    type(h, 'Hello worx');
    expect(h.result.current.suggestion).toBe('');
    await tick(299);
    expect(h.calls).toHaveLength(1);
    await tick(1);
    expect(h.calls).toHaveLength(2);
  });

  it('clears and restarts the pause when the whole suggestion was typed', async () => {
    const h = setup();
    type(h, 'Hello wor');
    await tick(300);
    await settle(h.calls[0], 'ld');
    type(h, 'Hello world');
    expect(h.result.current.suggestion).toBe('');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it.each([
    ['whitespace-only', (h: ReturnType<typeof setup>) => type(h, '   \n')],
    [
      'composing',
      (h: ReturnType<typeof setup>) =>
        act(() => h.result.current.onDraftChange('Hello', 5, false, true)),
    ],
    [
      'selection',
      (h: ReturnType<typeof setup>) =>
        act(() => h.result.current.onDraftChange('Hello', 5, true, false)),
    ],
  ])('asks nothing for %s drafts', async (_n, act1) => {
    const h = setup();
    act1(h);
    await tick(1000);
    expect(h.calls).toHaveLength(0);
  });

  it('asks nothing while disabled', async () => {
    const h = setup({ enabled: false });
    type(h, 'Hello');
    await tick(1000);
    expect(h.calls).toHaveLength(0);
  });

  it('stops asking after not_ready until the model is loaded again', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    await act(async () => {
      h.calls[0].reject(new PortalApiError(409, 'portal.chat_suggest_not_ready', 'not ready'));
      await Promise.resolve();
    });
    expect(h.result.current.status).toBe('not_ready');
    type(h, 'Hello w');
    await tick(1000);
    expect(h.calls).toHaveLength(1);
    h.rerender({ enabled: false });
    h.rerender({ enabled: true });
    expect(h.result.current.status).toBe('idle');
    type(h, 'Hello wo');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it('drops an answer that arrives after the context changed', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    h.rerender({ contextKey: 'c2' });
    await settle(h.calls[0], ' world');
    expect(h.result.current.suggestion).toBe('');
  });

  it('a context change inside the pause sends nothing for the old draft', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(100);
    h.rerender({ contextKey: 'c2' });
    await tick(300);
    expect(h.calls).toHaveLength(0);
  });

  it('a context change drops the request queued behind the in-flight one', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    type(h, 'Hello w');
    await tick(300); // the pause passed while the first request is in flight: queued
    h.rerender({ contextKey: 'c2' });
    await settle(h.calls[0], ' world');
    await tick(300);
    expect(h.calls).toHaveLength(1);
  });

  it('exposes the reported error itself beside its message', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    const err = new PortalApiError(400, 'portal.chat_suggest_unavailable', 'cannot');
    await act(async () => {
      h.calls[0].reject(err);
      await Promise.resolve();
    });
    expect(h.result.current.status).toBe('error');
    expect(h.result.current.error).toBe(err);
    expect(h.result.current.errorMessage).toBe('cannot');
  });

  it('reports an error at most once a minute per message', async () => {
    const h = setup();
    const fail = async (text: string) => {
      type(h, text);
      await tick(300);
      const call = h.calls[h.calls.length - 1];
      await act(async () => {
        call.reject(new PortalApiError(401, 'upstream', 'Upstream refused'));
        await Promise.resolve();
      });
    };
    await fail('Hello');
    expect(h.result.current.status).toBe('error');
    expect(h.result.current.errorMessage).toBe('Upstream refused');
    h.advanceClock(10_000);
    await fail('Hello w');
    expect(h.result.current.status).toBe('error');
    expect(h.result.current.errorMessage).toBeUndefined();
    h.advanceClock(60_000);
    await fail('Hello wo');
    expect(h.result.current.errorMessage).toBe('Upstream refused');
  });

  it('accept returns and clears; dismiss clears', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    await settle(h.calls[0], ' world');
    let got = '';
    act(() => {
      got = h.result.current.accept();
    });
    expect(got).toBe(' world');
    expect(h.result.current.suggestion).toBe('');
    type(h, 'Hello world');
    await tick(300);
    await settle(h.calls[1], '!');
    expect(h.result.current.suggestion).toBe('!');
    act(() => h.result.current.dismiss());
    expect(h.result.current.suggestion).toBe('');
  });

  it('ignores a not_ready that arrives after the model was disabled and enabled again', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    h.rerender({ enabled: false });
    h.rerender({ enabled: true });
    await act(async () => {
      h.calls[0].reject(new PortalApiError(409, 'portal.chat_suggest_not_ready', 'not ready'));
      await Promise.resolve();
    });
    expect(h.result.current.status).toBe('idle');
    type(h, 'Hello w');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it('ignores a not_ready or error for an old context', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    h.rerender({ contextKey: 'c2' });
    await act(async () => {
      h.calls[0].reject(new PortalApiError(409, 'portal.chat_suggest_not_ready', 'not ready'));
      await Promise.resolve();
    });
    expect(h.result.current.status).toBe('idle');
    type(h, 'Hello w');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it('keeps the suggestion and asks nothing when the draft did not change', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    await settle(h.calls[0], ' world');
    type(h, 'Hello');
    expect(h.result.current.suggestion).toBe(' world');
    await tick(1000);
    expect(h.calls).toHaveLength(1);
  });

  it('asks again for a keystroke after the context changed', async () => {
    const h = setup();
    type(h, 'Hello');
    await tick(300);
    await settle(h.calls[0], ' world');
    h.rerender({ contextKey: 'c2' });
    expect(h.result.current.suggestion).toBe('');
    type(h, 'Hello w');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  const notReady = async (call: Call) => {
    await act(async () => {
      call.reject(new PortalApiError(409, 'portal.chat_suggest_not_ready', 'not ready'));
      await Promise.resolve();
    });
  };

  it('a refreshed listing clears the not_ready latch and asks once more for the draft', async () => {
    const h = setup({ listingKey: 'listing-1' });
    type(h, 'Hello');
    await tick(300);
    await notReady(h.calls[0]);
    expect(h.result.current.status).toBe('not_ready');
    await tick(1000);
    expect(h.calls).toHaveLength(1);

    h.rerender({ listingKey: 'listing-2' });
    // The hint stays until the answer settles it.
    expect(h.result.current.status).toBe('not_ready');
    await tick(299);
    expect(h.calls).toHaveLength(1);
    await tick(1);
    expect(h.calls).toHaveLength(2);
    expect(h.calls[1].args).toMatchObject({ prefix: 'Hello', suffix: '' });
    await settle(h.calls[1], ' world');
    expect(h.result.current.status).toBe('idle');
    expect(h.result.current.suggestion).toBe(' world');
  });

  it('a 409 after the re-ask latches again until the next listing', async () => {
    const h = setup({ listingKey: 'listing-1' });
    type(h, 'Hello');
    await tick(300);
    await notReady(h.calls[0]);
    h.rerender({ listingKey: 'listing-2' });
    await tick(300);
    await notReady(h.calls[1]);
    expect(h.result.current.status).toBe('not_ready');
    type(h, 'Hello w');
    await tick(1000);
    expect(h.calls).toHaveLength(2);
    h.rerender({ listingKey: 'listing-3' });
    await tick(300);
    expect(h.calls).toHaveLength(3);
    expect(h.calls[2].args).toMatchObject({ prefix: 'Hello w' });
  });

  it('a refreshed listing asks nothing without a latch', async () => {
    const h = setup({ listingKey: 'listing-1' });
    type(h, 'Hello');
    await tick(300);
    await settle(h.calls[0], '');
    h.rerender({ listingKey: 'listing-2' });
    await tick(1000);
    expect(h.calls).toHaveLength(1);
  });

  it('a refreshed listing clears no latch for an ineligible draft and asks nothing', async () => {
    const h = setup({ listingKey: 'listing-1' });
    type(h, 'Hello');
    await tick(300);
    await notReady(h.calls[0]);
    act(() => h.result.current.onDraftChange('Hello', 5, true, false));
    h.rerender({ listingKey: 'listing-2' });
    await tick(1000);
    expect(h.calls).toHaveLength(1);
    // The latch is gone: the next eligible draft is asked for.
    type(h, 'Hello w');
    await tick(300);
    expect(h.calls).toHaveLength(2);
  });

  it('becoming enabled asks once for an eligible draft without a keystroke', async () => {
    const h = setup({ enabled: false });
    type(h, 'Hello');
    await tick(1000);
    expect(h.calls).toHaveLength(0);
    h.rerender({ enabled: true });
    await tick(300);
    expect(h.calls).toHaveLength(1);
    expect(h.calls[0].args).toMatchObject({ prefix: 'Hello' });
    await tick(1000);
    expect(h.calls).toHaveLength(1);
  });

  it('becoming enabled together with a context change asks nothing for the held draft', async () => {
    const h = setup({ enabled: false });
    type(h, 'Hello');
    h.rerender({ enabled: true, contextKey: 'c2' });
    await tick(1000);
    expect(h.calls).toHaveLength(0);
  });
});
