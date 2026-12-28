// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { messages } from '../../i18n';
import { AgentToolBlock, PlanBlock, keyedPlanEntries } from './AgentBlocks';
import { agentToolFiles } from './agentDoc';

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

describe('agent tool block files', () => {
  const id1 = 'blob_' + '1'.repeat(32);
  const id2 = 'blob_' + 'a'.repeat(32);
  const text = [
    'fetched',
    `[file ${id1} "report.pdf" application/pdf 2048 bytes]`,
    `[image ${id2}]`,
    `[file ${id1} "report.pdf" application/pdf 2048 bytes]`,
    'not a line: [file blob_x "a" b 1 bytes]',
  ].join('\n');

  it('reads the reference lines of kept files, each once, in order', () => {
    expect(agentToolFiles(text)).toEqual([
      {
        type: 'file',
        file: {
          url: `/api/portal/chat-blobs/${id1}`,
          name: 'report.pdf',
          mime_type: 'application/pdf',
          size: 2048,
        },
      },
      { type: 'file', file: { url: `/api/portal/chat-blobs/${id2}` } },
    ]);
    expect(agentToolFiles('plain text')).toEqual([]);
  });

  it('offers the kept files as download chips and keeps the text as it is', () => {
    const t = messages.en;
    render(
      <AgentToolBlock
        t={t}
        call={{
          id: 'tc1',
          title: 'web_fetch',
          status: 'completed',
          content: [{ type: 'content', content: { type: 'text', text } }],
        }}
      />,
    );
    const chips = screen.getByTestId('tool-result-files');
    expect(chips).toHaveTextContent('report.pdf');
    expect(within(chips).getAllByRole('button', { name: t.chatToolFileDownload })).toHaveLength(2);
    expect(screen.getByTestId('agent-tool')).toHaveTextContent(`[image ${id2}]`);
  });
});
