// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { renderHook, act } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { readStoredFlag, usePersistedFlag, writeStoredFlag } from './usePersistedFlag';

afterEach(() => vi.unstubAllGlobals());

function stubStorage(store: Map<string, string>) {
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, v),
    clear: () => store.clear(),
  });
}

describe('stored flag', () => {
  it('reads off for a missing key and on for "1"', () => {
    const store = new Map<string, string>();
    stubStorage(store);
    expect(readStoredFlag('k')).toBe(false);
    writeStoredFlag('k', true);
    expect(store.get('k')).toBe('1');
    expect(readStoredFlag('k')).toBe(true);
    writeStoredFlag('k', false);
    expect(store.get('k')).toBe('0');
  });

  it('survives a storage that throws', () => {
    vi.stubGlobal('localStorage', {
      getItem: () => {
        throw new Error('denied');
      },
      setItem: () => {
        throw new Error('denied');
      },
      clear: () => {},
    });
    expect(readStoredFlag('k')).toBe(false);
    expect(() => writeStoredFlag('k', true)).not.toThrow();
  });
});

describe('usePersistedFlag', () => {
  it('starts from the stored value and persists each toggle', () => {
    const store = new Map([['k', '1']]);
    stubStorage(store);
    const { result } = renderHook(() => usePersistedFlag('k'));
    expect(result.current[0]).toBe(true);
    act(() => result.current[1]());
    expect(result.current[0]).toBe(false);
    expect(store.get('k')).toBe('0');
    act(() => result.current[1]());
    expect(result.current[0]).toBe(true);
    expect(store.get('k')).toBe('1');
  });
});
