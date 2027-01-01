// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { messages } from '../../i18n';
import { workloadInstanceCountText } from './workloadContainerLabels';

describe.each(['de', 'en'] as const)('workloadInstanceCountText [%s]', (locale) => {
  const t = messages[locale];

  it('shows nothing when the count is not reported', () => {
    expect(workloadInstanceCountText(t, 'ready', undefined)).toBeNull();
    expect(workloadInstanceCountText(t, 'stopped', undefined)).toBeNull();
  });

  it('shows a ready definition even at zero, singular and plural', () => {
    expect(workloadInstanceCountText(t, 'ready', 0)).toBe(t.workloadContainerInstancesRunning(0));
    expect(workloadInstanceCountText(t, 'ready', 1)).toBe(t.workloadContainerInstancesRunning(1));
    expect(workloadInstanceCountText(t, 'ready', 3)).toBe(t.workloadContainerInstancesRunning(3));
  });

  it('shows a positive count for a non-ready state, but not zero', () => {
    expect(workloadInstanceCountText(t, 'running', 2)).toBe(t.workloadContainerInstancesRunning(2));
    expect(workloadInstanceCountText(t, 'stopped', 0)).toBeNull();
  });

  it('uses the singular form for one instance', () => {
    expect(t.workloadContainerInstancesRunning(1)).toBe(
      locale === 'de' ? '1 Instanz' : '1 instance',
    );
  });
});
