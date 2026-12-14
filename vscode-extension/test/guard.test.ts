// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { DIRECT_COPILOT_WARNING, checkDirectCopilot, createDirectCopilotGuard } from '../src/guard';

const lmWith = (...counts: number[]) => {
  const selectChatModels = vi.fn(async () => new Array(counts.shift() ?? 0).fill({}));
  return { selectChatModels } as unknown as Parameters<typeof checkDirectCopilot>[0] & {
    selectChatModels: typeof selectChatModels;
  };
};

const ui = () => ({ show: vi.fn(), hide: vi.fn(), notify: vi.fn() });

describe('checkDirectCopilot', () => {
  it('is true when a copilot-vendor model is selectable', async () => {
    const lm = lmWith(2);
    expect(await checkDirectCopilot(lm)).toBe(true);
    expect(lm.selectChatModels).toHaveBeenCalledWith({ vendor: 'copilot' });
  });

  it('is false when none is selectable', async () => {
    expect(await checkDirectCopilot(lmWith(0))).toBe(false);
  });
});

describe('createDirectCopilotGuard', () => {
  it('shows the item while true and notifies once per session', async () => {
    const u = ui();
    const check = createDirectCopilotGuard(lmWith(1, 1, 0, 1), u);
    await check();
    await check();
    expect(u.show).toHaveBeenCalledTimes(2);
    expect(u.notify).toHaveBeenCalledTimes(1);
    expect(u.notify).toHaveBeenCalledWith(DIRECT_COPILOT_WARNING);
    await check();
    expect(u.hide).toHaveBeenCalledTimes(1);
    await check();
    expect(u.show).toHaveBeenCalledTimes(3);
    expect(u.notify).toHaveBeenCalledTimes(1);
  });

  it('hides the item and stays quiet when false', async () => {
    const u = ui();
    await createDirectCopilotGuard(lmWith(0), u)();
    expect(u.hide).toHaveBeenCalledTimes(1);
    expect(u.show).not.toHaveBeenCalled();
    expect(u.notify).not.toHaveBeenCalled();
  });

  it('keeps the state when the lookup fails', async () => {
    const u = ui();
    const lm = {
      selectChatModels: vi.fn(async () => {
        throw new Error('boom');
      }),
    } as unknown as Parameters<typeof checkDirectCopilot>[0];
    await createDirectCopilotGuard(lm, u)();
    expect(u.show).not.toHaveBeenCalled();
    expect(u.hide).not.toHaveBeenCalled();
  });

  it('applies only the latest of overlapping checks', async () => {
    const u = ui();
    let release!: (v: unknown[]) => void;
    const answers = [new Promise<unknown[]>((r) => (release = r)), Promise.resolve([])];
    const lm = {
      selectChatModels: vi.fn(() => answers.shift()),
    } as unknown as Parameters<typeof checkDirectCopilot>[0];
    const check = createDirectCopilotGuard(lm, u);
    const first = check();
    await check(); // newer: false
    release([{}]); // stale: true
    await first;
    expect(u.show).not.toHaveBeenCalled();
    expect(u.notify).not.toHaveBeenCalled();
    expect(u.hide).toHaveBeenCalledTimes(1);
  });

  it('uses the exact German warning', () => {
    expect(DIRECT_COPILOT_WARNING).toBe(
      'GitHub Copilot ist direkt nutzbar – Anfragen laufen dann am Gateway vorbei. Melde VS Code bei GitHub Copilot ab.',
    );
  });
});
