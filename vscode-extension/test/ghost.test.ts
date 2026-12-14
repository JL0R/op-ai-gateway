// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import type { Credentials } from '../src/auth';
import { createGhostState, ghostStatus, memoClient, type GhostView } from '../src/ghost';
import type { GatewayClient, GatewayModel } from '../src/gatewayClient';
import { model } from './wires/helpers';

describe('memoClient', () => {
  const setup = (initial: Credentials | undefined) => {
    let creds = initial;
    const make = vi.fn((c: Credentials) => ({ c }) as unknown as GatewayClient);
    const memo = memoClient(async () => creds, make);
    return { memo, make, set: (c: Credentials | undefined) => (creds = c) };
  };
  const a = { url: 'https://g', token: 't1' };

  it('returns the same instance for the same credentials', async () => {
    const t = setup(a);
    expect(await t.memo.get()).toBe(await t.memo.get());
    expect(t.make).toHaveBeenCalledTimes(1);
  });

  it('builds a new instance for a new token', async () => {
    const t = setup(a);
    const first = await t.memo.get();
    t.set({ ...a, token: 't2' });
    expect(await t.memo.get()).not.toBe(first);
  });

  it('returns undefined without credentials', async () => {
    expect(await setup(undefined).memo.get()).toBeUndefined();
  });

  it('reset builds a new instance for the same credentials', async () => {
    const t = setup(a);
    const first = await t.memo.get();
    t.memo.reset();
    expect(await t.memo.get()).not.toBe(first);
  });
});

describe('ghostStatus', () => {
  const m: GatewayModel = model({ id: 'm1', name: 'Model One' });
  it('is off without a selected model', () => {
    expect(
      ghostStatus({ id: '', model: undefined, list: 'loaded', error: undefined }),
    ).toMatchObject({
      text: '$(circle-slash) Ghost Text aus',
      warning: false,
    });
  });
  it('shows the model name', () => {
    expect(ghostStatus({ id: 'm1', model: m, list: 'loaded', error: undefined })).toMatchObject({
      text: '$(sparkle) Model One',
      warning: false,
    });
  });
  it('warns when the model is gone from a loaded list', () => {
    const v = ghostStatus({ id: 'x', model: undefined, list: 'loaded', error: undefined });
    expect(v.warning).toBe(true);
    expect(v.text).toBe('$(sparkle) x');
    expect(v.tooltip).toContain('"x"');
  });
  it('shows no false "gone" before the list is loaded or while signed out', () => {
    const pending = ghostStatus({ id: 'x', model: undefined, list: 'notLoaded', error: undefined });
    const out = ghostStatus({ id: 'x', model: undefined, list: 'signedOut', error: undefined });
    expect(pending).toMatchObject({
      warning: false,
      tooltip: 'Die Modellliste ist noch nicht geladen.',
    });
    expect(out).toMatchObject({ warning: false, tooltip: 'Nicht beim Gateway angemeldet.' });
  });
  it('shows an error as warning with the message', () => {
    expect(ghostStatus({ id: 'm1', model: m, list: 'loaded', error: 'boom' })).toMatchObject({
      warning: true,
      tooltip: 'boom',
    });
  });
});

describe('createGhostState', () => {
  const setup = () => {
    const views: GhostView[] = [];
    let id = 'm1';
    const s = createGhostState({ selectedId: () => id, show: (v) => views.push(v) });
    return { s, views, setId: (v: string) => (id = v) };
  };

  it('looks the selected model up in the full list', () => {
    const t = setup();
    const m = model({ id: 'm1' });
    t.s.setModels([m], 'loaded');
    expect(t.s.selectedModel()).toBe(m);
    t.setId('');
    expect(t.s.selectedModel()).toBeUndefined();
  });

  it('keeps an error until cleared and only re-renders when there was one', () => {
    const t = setup();
    t.s.setModels([model({ id: 'm1' })], 'loaded');
    t.s.clearError();
    const n = t.views.length;
    t.s.setError('boom');
    expect(t.views.at(-1)).toMatchObject({ warning: true, tooltip: 'boom' });
    t.s.clearError();
    expect(t.views.at(-1)?.warning).toBe(false);
    t.s.clearError();
    expect(t.views.length).toBe(n + 2);
  });
});
