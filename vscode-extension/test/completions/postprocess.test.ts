// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { cleanCompletion } from '../../src/completions/postprocess';

const ctx = (over: Partial<{ prefix: string; suffix: string; multiline: boolean }> = {}) => ({
  prefix: '',
  suffix: '',
  multiline: false,
  ...over,
});

describe('cleanCompletion', () => {
  it('cuts the tail that the suffix already has', () => {
    expect(cleanCompletion(' a + b;\n}', ctx({ suffix: '\n}', multiline: false }))).toBe(' a + b;');
    expect(cleanCompletion(' a + b;\n}', ctx({ suffix: '\n}', multiline: true }))).toBe(' a + b;');
  });

  it('returns undefined when the completion only repeats the suffix', () => {
    expect(cleanCompletion('x)', ctx({ prefix: 'foo(', suffix: 'x)\n' }))).toBeUndefined();
  });

  it('strips code fences', () => {
    expect(cleanCompletion('```ts\nconst a = 1;\n```', ctx({ multiline: true }))).toBe(
      'const a = 1;',
    );
    expect(cleanCompletion('```\nfoo\n', ctx({ multiline: true }))).toBe('foo');
  });

  it('returns undefined for empty or whitespace-only answers', () => {
    expect(cleanCompletion('', ctx())).toBeUndefined();
    expect(cleanCompletion(' \n\t ', ctx({ multiline: true }))).toBeUndefined();
  });

  it('trims trailing whitespace', () => {
    expect(cleanCompletion('foo()  \n\n', ctx({ multiline: true }))).toBe('foo()');
  });

  it('drops a completion that only repeats the last prefix line', () => {
    expect(
      cleanCompletion('  const a = 1;', ctx({ prefix: 'x\n  const a = 1;', multiline: false })),
    ).toBeUndefined();
  });

  it('keeps only the first line in single-line mode', () => {
    expect(cleanCompletion('a\nb\nc', ctx({ multiline: false }))).toBe('a');
    expect(cleanCompletion('a\nb', ctx({ multiline: true }))).toBe('a\nb');
  });

  it('cuts only whole lines of the suffix', () => {
    expect(cleanCompletion('foo()', ctx({ prefix: 'console.log(', suffix: ');' }))).toBe('foo()');
    expect(cleanCompletion('foo();', ctx({ prefix: 'console.log(', suffix: ');' }))).toBe('foo(');
    expect(cleanCompletion('a;\nb;\n}\n}', ctx({ suffix: '\n}\n}\nrest', multiline: true }))).toBe(
      'a;\nb;',
    );
    expect(cleanCompletion('a;\n)', ctx({ suffix: '\n}', multiline: true }))).toBe('a;\n)');
  });

  it('drops a repeated last non-blank line in multiline mode too', () => {
    expect(
      cleanCompletion('const a = 1;', ctx({ prefix: 'const a = 1;\n', multiline: true })),
    ).toBeUndefined();
  });

  it('strips a lone closing fence', () => {
    expect(cleanCompletion('foo\n```', ctx({ multiline: true }))).toBe('foo');
  });

  describe('chat restating the cursor line', () => {
    const chat = (raw: string, prefix: string, suffix = '') =>
      cleanCompletion(raw, ctx({ prefix, suffix }), { chat: true });

    it('drops the restated line start', () => {
      expect(chat('return a + b', '    return ')).toBe('a + b');
      expect(chat('return a + b', '    ret')).toBe('urn a + b');
      expect(chat('x = foo(a, b)', '    x = foo(')).toBe('a, b)');
      expect(chat('x = foo(a, b)', '    x = foo(', ')')).toBe('a, b');
      expect(chat('    return a + b', '    return ')).toBe('a + b');
    });

    it('leaves a plain continuation and mid-token overlaps alone', () => {
      expect(chat('a + b', '    return ')).toBe('a + b');
      expect(chat('al + 1', '    total')).toBe('al + 1');
    });

    it('is not applied to FIM answers', () => {
      expect(cleanCompletion('return a + b', ctx({ prefix: '    return ' }))).toBe('return a + b');
    });
  });
});
