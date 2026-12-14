// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { errorMessage, parseArgs, parseEventData, sseEvents } from '../../src/wires/common';
import { collect, linesOf, never, stallAfter } from './helpers';

describe('sseEvents', () => {
  it('splits events on blank lines, tolerates CRLF and skips comments', async () => {
    const lines = [
      ': keep-alive\r',
      'event: one\r',
      'data: {"a":1}\r',
      '\r',
      'data:{"b":2}',
      'data: {"c":3}',
      '',
      'id: 7',
      '',
    ];
    expect(await collect(sseEvents(linesOf(lines.join('\n')), never))).toEqual([
      { event: 'one', data: '{"a":1}' },
      { event: '', data: '{"b":2}\n{"c":3}' },
    ]);
  });

  it('flushes a last event that has no trailing blank line', async () => {
    expect(await collect(sseEvents(linesOf('data: [DONE]'), never))).toEqual([
      { event: '', data: '[DONE]' },
    ]);
  });

  it('yields nothing when the signal is already aborted', async () => {
    const ctrl = new AbortController();
    ctrl.abort();
    expect(await collect(sseEvents(linesOf('data: x\n\n'), ctrl.signal))).toEqual([]);
  });

  it('returns quietly when aborted while the source is stalled', async () => {
    const ctrl = new AbortController();
    setTimeout(() => ctrl.abort(), 10);
    expect(await collect(sseEvents(stallAfter(['data: x', '']), ctrl.signal))).toEqual([
      { event: '', data: 'x' },
    ]);
  });

  it('returns quietly when the source rejects because of the abort', async () => {
    const ctrl = new AbortController();
    async function* source(): AsyncGenerator<string> {
      yield 'data: x';
      yield '';
      ctrl.abort();
      throw new DOMException('The operation was aborted.', 'AbortError');
    }
    expect(await collect(sseEvents(source(), ctrl.signal))).toEqual([{ event: '', data: 'x' }]);
  });

  it('propagates a source error when not aborted', async () => {
    async function* source(): AsyncGenerator<string> {
      yield 'data: x';
      throw new Error('socket hang up');
    }
    await expect(collect(sseEvents(source(), never))).rejects.toThrow('socket hang up');
  });
});

describe('parseEventData', () => {
  it('parses a JSON object', () => {
    expect(parseEventData('{"a":1}')).toEqual({ a: 1 });
  });

  it('throws a short message without echoing more than 200 characters', () => {
    const body = `{${'x'.repeat(500)}`;
    let msg = '';
    try {
      parseEventData(body);
    } catch (e) {
      msg = (e as Error).message;
    }
    expect(msg).toMatch(/^Gateway sent an unreadable stream event/);
    expect(msg).toContain('x'.repeat(199));
    expect(msg).not.toContain('x'.repeat(201));
  });
});

describe('parseArgs', () => {
  it('parses assembled tool arguments', () => {
    expect(parseArgs('{"path":"/a"}')).toEqual({ path: '/a' });
  });

  it('maps empty, malformed and non-object arguments to {}', () => {
    expect(parseArgs('')).toEqual({});
    expect(parseArgs('{"path":')).toEqual({});
    expect(parseArgs('[1,2]')).toEqual({});
    expect(parseArgs('"s"')).toEqual({});
  });
});

describe('errorMessage', () => {
  it('reads error.message, a string error, or a top-level message', () => {
    expect(errorMessage({ error: { code: 'x', message: 'Rate limited.' } })).toBe('Rate limited.');
    expect(errorMessage({ error: 'Upstream gone.' })).toBe('Upstream gone.');
    expect(errorMessage({ type: 'error', message: 'Bad request.' })).toBe('Bad request.');
    expect(errorMessage({})).toBe('The gateway reported a stream error.');
  });
});
