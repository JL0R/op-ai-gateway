// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MirrorSyncStatus } from './MirrorSyncStatus';
import { messages } from '../../i18n';
import type { StorageMirror, StorageMirrorSync } from '../../api';

const t = messages.en;
afterEach(cleanup);

function row(over: Partial<StorageMirrorSync> = {}): StorageMirrorSync {
  return {
    source: 'pypi',
    peer_server_id: 'st2',
    peer_name: 'Store B',
    state: 'done',
    code: '',
    started_at: '2026-12-12T10:00:00Z',
    finished_at: '2026-12-12T10:05:00Z',
    listed: 10,
    pulled: 4,
    pulled_bytes: 2048,
    skipped: 6,
    failed: 0,
    received_at: '2026-12-12T10:05:01Z',
    ...over,
  };
}

function mirror(over: Partial<StorageMirror> = {}, syncSource = true): StorageMirror {
  return {
    server_id: 'st1',
    internet: true,
    effective_internet: true,
    retention: 'lru',
    max_bytes: 0,
    sources: [
      {
        source_id: 's1',
        name: 'pypi',
        type: 'pypi',
        priority: 1,
        credential_env: '',
        sync: syncSource,
      },
    ],
    sync: [],
    agent: {
      declared: true,
      reported: true,
      sync_declared: true,
      local_internet: true,
      local_max_bytes: 0,
      tools: null,
      listening: true,
      usage: null,
      used_bytes: 0,
      space_exhausted: false,
    },
    peer_key_created_at: null,
    can_manage: false,
    ...over,
  };
}

describe('MirrorSyncStatus', () => {
  it('lists each pass row with its state, hidden peer and code label', () => {
    render(
      <MirrorSyncStatus
        t={t}
        mirror={mirror({
          sync: [
            row({ state: 'partial', failed: 2 }),
            row({
              peer_server_id: '',
              peer_name: '',
              state: 'failed',
              code: 'mirror.peer_unreachable',
              finished_at: null,
            }),
          ],
        })}
      />,
    );
    const table = screen.getByRole('table', { name: t.mirrorSyncTitle });
    expect(within(table).getByText('Partial')).toBeInTheDocument();
    expect(within(table).getByText('Store B')).toBeInTheDocument();
    expect(within(table).getAllByText('4 (2.00 KiB)')).toHaveLength(2);
    expect(within(table).getByText(t.mirrorServerHidden)).toBeInTheDocument();
    expect(within(table).getByText(t.errorMirrorPeerUnreachable)).toBeInTheDocument();
  });

  it('renders two hidden peers of one source as separate rows', () => {
    const errors = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const hidden = { peer_server_id: '', peer_name: '' };
      render(<MirrorSyncStatus t={t} mirror={mirror({ sync: [row(hidden), row(hidden)] })} />);
      const table = screen.getByRole('table', { name: t.mirrorSyncTitle });
      expect(within(table).getAllByText(t.mirrorServerHidden)).toHaveLength(2);
      const duplicateKey = errors.mock.calls.filter((args) =>
        args.some((a) => typeof a === 'string' && /same key/.test(a)),
      );
      expect(duplicateKey).toEqual([]);
    } finally {
      errors.mockRestore();
    }
  });

  it('labels the sync outcomes that differ from the generic mirror codes', () => {
    render(
      <MirrorSyncStatus
        t={t}
        mirror={mirror({
          sync: [
            row({ state: 'partial', code: 'mirror.space_exhausted' }),
            row({ peer_server_id: 'st3', state: 'failed', code: 'mirror.unauthorized' }),
          ],
        })}
      />,
    );
    const table = screen.getByRole('table', { name: t.mirrorSyncTitle });
    expect(within(table).getByText(t.mirrorSyncCodeSpaceExhausted)).toBeInTheDocument();
    expect(within(table).getByText(t.mirrorSyncCodeUnauthorized)).toBeInTheDocument();
    expect(within(table).queryByText(t.errorMirrorSpaceExhausted)).toBeNull();
    expect(within(table).queryByText(t.errorMirrorUnauthorized)).toBeNull();
  });

  it('shows a visible heading that names the table', () => {
    render(<MirrorSyncStatus t={t} mirror={mirror({ sync: [row()] })} />);
    const heading = screen.getByText(t.mirrorSyncTitle);
    const table = screen.getByRole('table', { name: t.mirrorSyncTitle });
    expect(table).toHaveAttribute('aria-labelledby', heading.id);
  });

  it('shows the old-agent alert together with existing rows', () => {
    render(
      <MirrorSyncStatus
        t={t}
        mirror={mirror({ sync: [row()], agent: { ...mirror().agent, sync_declared: false } })}
      />,
    );
    expect(screen.getByText(t.mirrorSyncAgentOld)).toBeInTheDocument();
    expect(screen.getByRole('table', { name: t.mirrorSyncTitle })).toBeInTheDocument();
  });

  it('shows the old-agent alert when the agent does not declare sync', () => {
    render(
      <MirrorSyncStatus
        t={t}
        mirror={mirror({ agent: { ...mirror().agent, sync_declared: false } })}
      />,
    );
    expect(screen.getByText(t.mirrorSyncAgentOld)).toBeInTheDocument();
    expect(screen.queryByText(t.mirrorSyncNone)).toBeNull();
  });

  it('says no pass was reported for a sync source without rows', () => {
    render(<MirrorSyncStatus t={t} mirror={mirror()} />);
    expect(screen.getByText('No sync pass reported yet.')).toBeInTheDocument();
  });

  it('renders nothing without a sync source', () => {
    const { container } = render(<MirrorSyncStatus t={t} mirror={mirror({}, false)} />);
    expect(container).toBeEmptyDOMElement();
  });
});
