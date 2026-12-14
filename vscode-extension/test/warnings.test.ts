// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { createWarningReporter } from '../src/warnings';

describe('createWarningReporter', () => {
  it('logs the fallback warning once until the fallback rows change', () => {
    const lines: string[] = [];
    const report = createWarningReporter((m) => lines.push(m));
    const a = { warnings: ['w'], fallbackIds: ['x'] };
    report(a);
    report(a);
    report({ warnings: ['w'], fallbackIds: ['x'] });
    expect(lines).toEqual(['w']);
    report({ warnings: ['w'], fallbackIds: ['x', 'y'] });
    expect(lines).toEqual(['w', 'w']);
    report({ warnings: [], fallbackIds: [] });
    report({ warnings: ['w'], fallbackIds: ['x'] });
    expect(lines).toHaveLength(3);
  });
});
