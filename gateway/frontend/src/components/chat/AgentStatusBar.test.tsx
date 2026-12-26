// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import type { ChatSyncState } from '../../api';
import { messages } from '../../i18n';
import { emptySessionInfo } from './agentDoc';
import { AgentStatusBar } from './AgentStatusBar';

const t = messages.en;

function state(over: Partial<ChatSyncState>): ChatSyncState {
  return {
    root: '/me',
    mode: 'live',
    path: 'direct',
    rtt_ms: 0,
    pending_local: 0,
    last_push: null,
    last_pull: null,
    conflicts: 0,
    paused: false,
    error: '',
    ...over,
  };
}

function renderBar(sync: ChatSyncState[] | undefined) {
  return render(
    <AgentStatusBar
      t={t}
      session={{ state: 'ready', endReason: '', detail: '' }}
      info={emptySessionInfo}
      repo={null}
      turnActive={false}
      turnAnchor={null}
      sync={sync}
      onStop={() => {}}
      onCancelTurn={() => {}}
      onConfig={() => {}}
    />,
  );
}

describe('AgentStatusBar sync', () => {
  it('shows relay and paused sync per root', () => {
    renderBar([
      state({ root: '/me', mode: 'live', path: 'direct', rtt_ms: 4 }),
      state({
        root: '/chat',
        mode: 'interval',
        path: 'relay',
        rtt_ms: 38,
        pending_local: 3,
        conflicts: 2,
        // A paused copy reports the pause's own code, as the agent does.
        paused: true,
        error: 'sync.storage_unavailable',
      }),
    ]);
    const chips = screen.getAllByTestId('agent-sync-chip');
    expect(chips).toHaveLength(2);

    const me = within(chips[0]);
    expect(me.getByText('/me')).toBeInTheDocument();
    expect(me.getByText(t.agentTemplateSyncModeLive)).toBeInTheDocument();
    expect(me.getByText(t.agentSyncDirect)).toBeInTheDocument();
    expect(me.getByText(t.agentSyncRtt(4))).toBeInTheDocument();
    expect(me.queryByText(t.agentSyncPaused)).toBeNull();
    expect(me.queryByText(t.agentSyncRelay)).toBeNull();
    expect(chips[0]).toHaveAttribute('data-sync-state', 'ok');

    const chat = within(chips[1]);
    expect(chat.getByText('/chat')).toBeInTheDocument();
    expect(chat.getByText(t.agentTemplateSyncModeInterval)).toBeInTheDocument();
    expect(chat.getByText(t.agentSyncRelay)).toBeInTheDocument();
    expect(chat.getByText(t.agentSyncPaused)).toBeInTheDocument();
    expect(chat.getByText(t.agentSyncPending(3))).toBeInTheDocument();
    expect(chat.getByText(t.agentSyncConflicts(2))).toBeInTheDocument();
    expect(chat.queryByText(t.agentSyncErrorLabel('sync.storage_unavailable'))).toBeNull();
    expect(chips[1]).toHaveAttribute('data-sync-state', 'paused');
  });

  it('names a lost lease of the state area and shows no chips without sync state', () => {
    const { unmount } = renderBar([
      state({ root: '/me', paused: true, error: 'sync.quota_exceeded' }),
      state({ root: '', kind: 'state', mode: 'interval', pending_local: 2, error: 'lease_lost' }),
    ]);
    const chips = screen.getAllByTestId('agent-sync-chip');
    // A problem other than the pause's own outranks the pause.
    expect(chips.map((c) => c.getAttribute('data-sync-state'))).toEqual(['error', 'error']);
    expect(
      within(chips[0]).getByText(t.agentSyncErrorLabel('sync.quota_exceeded')),
    ).toBeInTheDocument();
    const st = within(chips[1]);
    expect(st.getByText(t.agentSyncStateArea)).toBeInTheDocument();
    expect(st.getByText(t.agentSyncErrorLabel('lease_lost'))).toBeInTheDocument();
    expect(st.getByText(t.agentSyncPending(2))).toBeInTheDocument();
    expect(chips[1]).toHaveAccessibleName(`${t.agentSyncTitle} ${t.agentSyncStateArea}`);
    unmount();
    renderBar([]);
    expect(screen.queryByTestId('agent-sync-chip')).toBeNull();
    renderBar(undefined);
    expect(screen.queryByTestId('agent-sync-chip')).toBeNull();
  });

  it('labels every error code in both languages', () => {
    for (const lang of [messages.de, messages.en]) {
      expect(lang.agentSyncErrorLabel('lease_lost')).not.toBe(
        lang.agentSyncErrorLabel('x.unknown'),
      );
      expect(lang.agentSyncErrorLabel('x.unknown')).toContain('x.unknown');
      // A code with a detail ("sync.local_io: <cause>") is labelled by its code.
      expect(lang.agentSyncErrorLabel('sync.local_io: permission denied')).toBe(
        lang.agentSyncErrorLabel('sync.local_io'),
      );
      for (const code of ['sync.git_conflict_dropped', 'sync.repo_gc_enabled', 'sync.local_io']) {
        expect(lang.agentSyncErrorLabel(code)).not.toContain(code);
      }
    }
  });
});
