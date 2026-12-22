// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { messages } from '../../i18n';
import { PlanBlock, keyedPlanEntries } from './AgentBlocks';

afterEach(cleanup);

describe('agent plan block', () => {
  it('keys the entries by content, keeping repeated steps apart', () => {
    const keys = keyedPlanEntries([
      { content: 'test' },
      { content: 'build' },
      { content: 'test', status: 'completed' },
    ]).map((k) => k.key);
    expect(keys).toEqual(['0:test', '0:build', '1:test']);
    expect(new Set(keys).size).toBe(keys.length);
  });

  it('shows every entry in order, a completed one checked', () => {
    const t = messages.en;
    render(
      <PlanBlock
        t={t}
        plan={[
          { content: 'read the code', status: 'completed' },
          { content: 'fix it', status: 'in_progress' },
          { content: 'fix it' },
        ]}
      />,
    );
    const items = within(screen.getByTestId('agent-plan')).getAllByRole('listitem');
    expect(items.map((li) => li.textContent?.trim())).toEqual([
      'read the code',
      'fix it',
      'fix it',
    ]);
    const boxes = within(screen.getByTestId('agent-plan')).getAllByRole('checkbox');
    expect(boxes.map((b) => (b as HTMLInputElement).checked)).toEqual([true, false, false]);
  });
});
