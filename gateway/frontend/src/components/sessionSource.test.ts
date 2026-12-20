// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { sessionSourceLabel } from './sessionSource';
import type { Translation } from './shared/types';

const t = { activitySourceMcp: 'MCP' } as unknown as Translation;

describe('sessionSourceLabel', () => {
  it('names the mcp source and shows every other one as it is', () => {
    expect(sessionSourceLabel('mcp', t)).toBe('MCP');
    expect(sessionSourceLabel('codex', t)).toBe('codex');
    expect(sessionSourceLabel('', t)).toBe('?');
    expect(sessionSourceLabel(undefined, t)).toBe('?');
  });
});
