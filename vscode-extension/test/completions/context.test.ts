// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { extractContext } from '../../src/completions/context';

const limits = { maxPrefixChars: 6000, maxSuffixChars: 2000 };
const lines = (n: number, w = 49) =>
  Array.from({ length: n }, (_, i) => `${i}`.padEnd(w, 'x') + '\n').join('');

describe('extractContext', () => {
  it('keeps short text whole', () => {
    const ctx = extractContext('abc\ndef', 5, limits);
    expect(ctx).toEqual({ prefix: 'abc\nd', suffix: 'ef', multiline: false });
  });

  it('cuts the prefix at a line start when it is over the limit', () => {
    const text = lines(200) + 'cur';
    const ctx = extractContext(text, text.length, limits);
    expect(ctx.prefix.length).toBeLessThanOrEqual(6000);
    expect(ctx.prefix.length).toBeGreaterThan(5800);
    expect(text.endsWith(ctx.prefix)).toBe(true);
    expect(text[text.length - ctx.prefix.length - 1]).toBe('\n');
  });

  it('cuts the suffix at a line end when it is over the limit', () => {
    const text = lines(100);
    const ctx = extractContext(text, 0, limits);
    expect(ctx.suffix.length).toBeLessThanOrEqual(2000);
    expect(ctx.suffix.length).toBeGreaterThan(1800);
    expect(text.slice(ctx.suffix.length, ctx.suffix.length + 1)).toBe('\n');
  });

  it('shrinks the prefix first for maxPromptChars', () => {
    const text = lines(100) + 'cur';
    const ctx = extractContext(text, text.length, { ...limits, maxPromptChars: 1000 });
    expect(ctx.prefix.length).toBeLessThanOrEqual(1000);
    expect(ctx.prefix.endsWith('cur')).toBe(true);
  });

  it('shrinks the suffix once the prefix is gone', () => {
    const text = 'a\n' + lines(100);
    const ctx = extractContext(text, 2, { ...limits, maxPromptChars: 500 });
    expect(ctx.prefix.length + ctx.suffix.length).toBeLessThanOrEqual(500);
  });

  it('caps an overlong cursor line by characters, keeping the chars nearest the cursor', () => {
    const text = 'a\n' + 'p'.repeat(7000) + 'CUR' + 'S' + 'q'.repeat(3000) + '\nnext';
    const offset = 2 + 7000 + 3;
    const ctx = extractContext(text, offset, limits);
    expect(ctx.prefix).toBe(('p'.repeat(7000) + 'CUR').slice(-6000));
    expect(ctx.suffix).toBe(('S' + 'q'.repeat(3000)).slice(0, 2000));
    const small = extractContext('x'.repeat(5000) + '|' + 'y'.repeat(5000), 5000, {
      ...limits,
      maxPromptChars: 1000,
    });
    expect(small.prefix.length + small.suffix.length).toBeLessThanOrEqual(1000);
  });

  it('cuts at CRLF line boundaries', () => {
    const text = Array.from({ length: 300 }, (_, i) => `${i}`.padEnd(48, 'x') + '\r\n').join('');
    const mid = text.length / 2;
    const ctx = extractContext(text, mid, limits);
    expect(ctx.prefix.length).toBeLessThanOrEqual(6000);
    expect(ctx.prefix.startsWith('\n')).toBe(false);
    expect(text[mid - ctx.prefix.length - 1]).toBe('\n');
    expect(ctx.suffix.endsWith('\r')).toBe(false);
    expect(ctx.suffix.length).toBeLessThanOrEqual(2000);
    expect(extractContext('a\r\n\r\nb', 3, limits).multiline).toBe(true);
  });

  it('is multiline on a blank line and single-line after text', () => {
    expect(extractContext('a\n\nb', 2, limits).multiline).toBe(true);
    expect(extractContext('a\n    \nb', 6, limits).multiline).toBe(true);
    expect(extractContext('  return ', 9, limits).multiline).toBe(false);
  });
});
