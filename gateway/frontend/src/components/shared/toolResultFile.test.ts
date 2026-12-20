// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { toolDownloadName, toolResultFile } from './toolResultFile';

describe('toolResultFile', () => {
  it.each([
    ['{"a":1}', 'json', 'application/json'],
    ['[1,2]', 'json', 'application/json'],
    ['42', 'txt', 'text/plain'],
    ['"hi"', 'txt', 'text/plain'],
    ['model: sd\ncount: 1', 'txt', 'text/plain'],
    ['', 'txt', 'text/plain'],
  ])('classifies %j as %s', (text, extension, mime) => {
    expect(toolResultFile(text)).toEqual({ extension, mime });
  });
});

describe('toolDownloadName', () => {
  it('names a result file after server, tool and call', () => {
    expect(toolDownloadName('image', 'generate_image', 'call_ab12', null, 'json')).toBe(
      'tool-image-generate_image-call_ab12.json',
    );
  });

  it('numbers an image from one', () => {
    expect(toolDownloadName('image', 'generate_image', 'call_ab12', 0, 'png')).toBe(
      'tool-image-generate_image-call_ab12-1.png',
    );
  });

  it('replaces characters a file name should not carry', () => {
    expect(toolDownloadName('my server', 'a/b', 'c d', null, 'txt')).toBe(
      'tool-my-server-a-b-c-d.txt',
    );
  });
});
