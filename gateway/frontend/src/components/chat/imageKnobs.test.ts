// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { clampImageN, imageChoices, sizePresetFits } from './imageKnobs';

describe('clampImageN', () => {
  it('rounds into [1, max] and falls back to 1 for a non-number', () => {
    expect(clampImageN(Number.NaN, 4)).toBe(1);
    expect(clampImageN(0, 4)).toBe(1);
    expect(clampImageN(2.6, 4)).toBe(3);
    expect(clampImageN(99, 4)).toBe(4);
  });
});

describe('sizePresetFits', () => {
  const limits = { min_width: 256, max_width: 1024, min_height: 256 };

  it('keeps everything without limits or a WxH shape', () => {
    expect(sizePresetFits('4096x4096', undefined)).toBe(true);
    expect(sizePresetFits('', limits)).toBe(true);
    expect(sizePresetFits('auto', limits)).toBe(true);
  });

  it('drops a preset outside a stated bound, ignoring an unstated one', () => {
    expect(sizePresetFits('512x512', limits)).toBe(true);
    expect(sizePresetFits('2048x512', limits)).toBe(false);
    expect(sizePresetFits('512x128', limits)).toBe(false);
    expect(sizePresetFits('512x9999', limits)).toBe(true);
  });
});

describe('imageChoices', () => {
  const label = (v: string) => (v === '' ? 'default' : v);

  it('puts the default entry first and keeps a saved value the list omits', () => {
    expect(imageChoices(['a', 'b'], 'c', label)).toEqual([
      { value: '', label: 'default' },
      { value: 'a', label: 'a' },
      { value: 'b', label: 'b' },
      { value: 'c', label: 'c' },
    ]);
  });

  it('does not duplicate a default entry or a present value', () => {
    expect(imageChoices(['', 'a'], 'a', label).map((o) => o.value)).toEqual(['', 'a']);
    expect(imageChoices(['a'], '', label).map((o) => o.value)).toEqual(['', 'a']);
  });
});
