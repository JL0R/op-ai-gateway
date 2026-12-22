// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AgentSession } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  AgentSessionsTable,
  agentEndReasonLabel,
  formatDuration,
  sessionDurationSeconds,
} from './AgentSessionsTable';

afterEach(cleanup);

const session = (over: Partial<AgentSession>): AgentSession => ({
  id: 'ags_1',
  user_id: 'u1',
  template_id: 'agt_1',
  template_name: 'Codex reference',
  parent_token_id: 't1',
  origin: 'portal',
  state: 'ended',
  created_at: '2026-12-20T10:00:00Z',
  started_at: '2026-12-20T10:00:00Z',
  ended_at: '2026-12-20T11:30:00Z',
  last_activity_at: '2026-12-20T11:30:00Z',
  usage: {
    requests: 4,
    prompt_tokens: 1200,
    completion_tokens: 300,
    cost_eur: 0.1234,
    mcp_calls: 7,
    vault_accesses: 2,
    energy_wh: 12.5,
  },
  ...over,
});

describe.each(['de', 'en'] as const)('AgentSessionsTable [%s]', (locale) => {
  const t = messages[locale];
  const wrap = (rows: AgentSession[]) =>
    render(
      <ToastProvider>
        <AgentSessionsTable t={t} load={async () => rows} storageKey={`op.test.${locale}`} />
      </ToastProvider>,
    );

  it('shows state, duration, tokens, cost and energy under translated headers', async () => {
    wrap([session({})]);
    expect(await screen.findByText('Codex reference')).toBeInTheDocument();
    for (const header of [
      t.agentSessionState,
      t.agentSessionDuration,
      t.agentSessionTokens,
      t.agentSessionCost,
      t.agentSessionEnergy,
    ]) {
      expect(screen.getByText(header)).toBeInTheDocument();
    }
    expect(screen.getByText(t.agentSessionStateEnded)).toBeInTheDocument();
    expect(screen.getByText('1h 30m')).toBeInTheDocument();
    expect(screen.getByText('1200 / 300')).toBeInTheDocument();
    expect(screen.getByText('€ 0.1234')).toBeInTheDocument();
    expect(screen.getByText('12.5 Wh')).toBeInTheDocument();
  });

  it('shows dashes for a session without a usage summary and the empty note without rows', async () => {
    const view = wrap([session({ usage: null, state: 'prompting' })]);
    expect(await screen.findByText(t.agentSessionStatePrompting)).toBeInTheDocument();
    view.unmount();
    wrap([]);
    expect(await screen.findByText(t.agentSessionsEmpty)).toBeInTheDocument();
  });

  it('shows the translated end reason with the stop reason', async () => {
    wrap([session({ end_reason: 'agent_error', stop_reason: 'refusal' })]);
    const cell = await screen.findByTestId('agent-end-reason-ags_1');
    expect(cell).toHaveTextContent(t.agentEndReasonAgentError);
    expect(cell).toHaveTextContent(t.agentSessionStopReason('refusal'));
  });

  it('force stops a live session after confirmation and reloads', async () => {
    const load = vi.fn(async () => [session({ state: 'prompting', ended_at: undefined })]);
    const stop = vi.fn(async () => ({}));
    render(
      <ToastProvider>
        <AgentSessionsTable
          t={t}
          load={load}
          storageKey={`op.test.stop.${locale}`}
          onForceStop={stop}
        />
      </ToastProvider>,
    );
    fireEvent.click(await screen.findByRole('button', { name: t.agentSessionForceStop }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(
      Array.from(dialog.querySelectorAll('button')).find(
        (b) => b.textContent === t.agentSessionForceStop,
      )!,
    );
    await waitFor(() => expect(stop).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
  });
});

describe('end reasons', () => {
  it.each(['de', 'en'] as const)('translates every spec end reason [%s]', (locale) => {
    const t = messages[locale];
    for (const r of [
      'user_stopped',
      'idle',
      'max_duration',
      'instance_crashed',
      'clone_failed',
      'agent_error',
      'module_disabled',
      'parent_locked',
      'gateway_restart_unrecoverable',
      'instance_lost',
      'document_full',
      'task_done',
    ]) {
      expect(agentEndReasonLabel(t, r)).not.toBe(r);
    }
    expect(agentEndReasonLabel(t, '')).toBe('');
    expect(agentEndReasonLabel(t, 'future_reason')).toBe('future_reason');
  });
});

describe('session duration', () => {
  it('runs to now while the session lives and clamps a negative span', () => {
    const live = session({ ended_at: undefined });
    expect(sessionDurationSeconds(live, Date.parse('2026-12-20T10:00:45Z'))).toBe(45);
    expect(sessionDurationSeconds(live, Date.parse('2026-12-20T09:00:00Z'))).toBe(0);
    expect(sessionDurationSeconds(session({ started_at: 'nope' }), 0)).toBeNull();
    expect(formatDuration(null)).toBe('—');
    expect(formatDuration(59)).toBe('59s');
    expect(formatDuration(61)).toBe('1m 1s');
  });
});
