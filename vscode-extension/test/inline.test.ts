// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createInlineProvider, isLanguageEnabled } from '../src/inline';

const DEFAULTS = { '*': true, plaintext: false, markdown: false, scminput: false };

describe('isLanguageEnabled', () => {
  it.each([
    [DEFAULTS, 'typescript', true],
    [DEFAULTS, 'plaintext', false],
    [DEFAULTS, 'markdown', false],
    [DEFAULTS, 'scminput', false],
    [{ '*': false, go: true }, 'go', true],
    [{ '*': false, go: true }, 'rust', false],
    [{ go: false }, 'rust', true],
    [{}, 'rust', true],
    [undefined, 'rust', true],
    [null, 'rust', true],
  ])('%j / %s -> %s', (enable, lang, want) => {
    expect(isLanguageEnabled(enable, lang)).toBe(want);
  });
});

describe('createInlineProvider', () => {
  const doc = (scheme = 'file', languageId = 'go') => ({
    uri: { scheme },
    languageId,
    getText: () => 'abc',
    offsetAt: () => 2,
  });
  const setup = (over: { model?: string; enable?: unknown; result?: string } = {}) => {
    const complete = vi.fn(async (_req: unknown, _signal: AbortSignal) => over.result ?? 'out');
    const provider = createInlineProvider({
      engine: { complete },
      modelId: () => over.model ?? 'm1',
      enable: () => over.enable ?? DEFAULTS,
      relativePath: () => 'src/a.go',
      makeItem: (text, position) => ({ text, position }),
      invokeKind: 0,
    });
    const dispose = vi.fn();
    const token = {
      isCancellationRequested: false,
      onCancellationRequested: vi.fn(() => ({ dispose })),
    };
    return { complete, provider, token, dispose };
  };
  const call = (
    s: ReturnType<typeof setup>,
    d: ReturnType<typeof doc>,
    kind = 1,
    token: unknown = s.token,
  ) =>
    s.provider.provideInlineCompletionItems(
      d as never,
      { line: 0 } as never,
      { triggerKind: kind },
      token as never,
    );

  it('builds the engine request and returns one item at the cursor', async () => {
    const s = setup();
    const items = await call(s, doc());
    expect(items).toEqual([{ text: 'out', position: { line: 0 } }]);
    expect(s.complete).toHaveBeenCalledWith(
      { text: 'abc', offset: 2, path: 'src/a.go', languageId: 'go', explicit: false },
      expect.any(AbortSignal),
    );
  });

  it('maps the invoke trigger to explicit', async () => {
    const s = setup();
    await call(s, doc(), 0);
    expect(s.complete.mock.calls[0]).toMatchObject([{ explicit: true }, expect.anything()]);
  });

  it.each([
    ['no model', { model: '' }, doc()],
    ['disabled language', { enable: { go: false } }, doc()],
    ['output scheme', {}, doc('output')],
    ['scm scheme', {}, doc('vscode-scm')],
  ])('returns nothing for %s', async (_n, over, d) => {
    const s = setup(over);
    expect(await call(s, d)).toBeUndefined();
    expect(s.complete).not.toHaveBeenCalled();
  });

  it('returns nothing when the engine has no completion', async () => {
    const s = setup();
    s.complete.mockResolvedValueOnce(undefined as unknown as string);
    expect(await call(s, doc())).toBeUndefined();
  });

  it('returns nothing, without listening, when already cancelled', async () => {
    const s = setup();
    const token = { ...s.token, isCancellationRequested: true };
    expect(await call(s, doc(), 1, token)).toBeUndefined();
    expect(s.complete).not.toHaveBeenCalled();
    expect(s.token.onCancellationRequested).not.toHaveBeenCalled();
  });

  it('aborts the engine signal on cancellation mid-request and disposes the listener', async () => {
    const s = setup();
    let cancel!: () => void;
    const dispose = vi.fn();
    const token = {
      isCancellationRequested: false,
      onCancellationRequested: (f: () => void) => {
        cancel = f;
        return { dispose };
      },
    };
    let signal!: AbortSignal;
    let finish!: () => void;
    s.complete.mockImplementationOnce(
      (_req: unknown, sig: AbortSignal) =>
        new Promise<string>((resolve) => {
          signal = sig;
          finish = () => resolve('out');
        }),
    );
    const p = call(s, doc(), 1, token);
    await Promise.resolve();
    expect(signal.aborted).toBe(false);
    cancel();
    expect(signal.aborted).toBe(true);
    expect(dispose).not.toHaveBeenCalled();
    finish();
    await p;
    expect(dispose).toHaveBeenCalledTimes(1);
  });
});
