// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import StopCircleIcon from '@mui/icons-material/StopCircle';
import type { AgentSession } from '../api';
import { formatCost } from '../currency';
import type { MessageKey, Translation } from './shared/types';
import { formatDate, formatPortalError } from './shared/format';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import { formatEnergyWh } from './StatTiles';

const stateKeys: Record<string, MessageKey> = {
  starting: 'agentSessionStateStarting',
  ready: 'agentSessionStateReady',
  prompting: 'agentSessionStatePrompting',
  awaiting_permission: 'agentSessionStateAwaitingPermission',
  ended: 'agentSessionStateEnded',
  failed: 'agentSessionStateFailed',
};

const endReasonKeys: Record<string, MessageKey> = {
  user_stopped: 'agentEndReasonUserStopped',
  idle: 'agentEndReasonIdle',
  max_duration: 'agentEndReasonMaxDuration',
  instance_crashed: 'agentEndReasonInstanceCrashed',
  clone_failed: 'agentEndReasonCloneFailed',
  agent_error: 'agentEndReasonAgentError',
  module_disabled: 'agentEndReasonModuleDisabled',
  parent_locked: 'agentEndReasonParentLocked',
  gateway_restart_unrecoverable: 'agentEndReasonGatewayRestartUnrecoverable',
  instance_lost: 'agentEndReasonInstanceLost',
  document_full: 'agentEndReasonDocumentFull',
  task_done: 'agentEndReasonTaskDone',
  member_removed: 'agentEndReasonMemberRemoved',
  role_changed: 'agentEndReasonRoleChanged',
};

// The translated end reason of a session ("" while it lives; an unknown reason as is).
export function agentEndReasonLabel(t: Translation, reason: string | undefined): string {
  if (!reason) return '';
  const key = endReasonKeys[reason];
  return key ? t[key] : reason;
}

export function agentSessionStateLabel(t: Translation, state: string): string {
  const key = stateKeys[state];
  return key ? t[key] : state;
}

// A session's run time: from its start (its creation while it never got ready)
// to its end, or to `now` while it lives. "" when the timestamps do not parse.
export function sessionDurationSeconds(s: AgentSession, now: number): number | null {
  const start = Date.parse(s.started_at ?? s.created_at);
  const end = s.ended_at ? Date.parse(s.ended_at) : now;
  if (Number.isNaN(start) || Number.isNaN(end)) return null;
  return Math.max(0, Math.round((end - start) / 1000));
}

export function formatDuration(seconds: number | null): string {
  if (seconds === null) return '—';
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = seconds % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

// The agent sessions of one token with their usage drill-down. `load` must be
// stable (useCallback) because a new function reloads the table.
export function AgentSessionsTable({
  t,
  load,
  storageKey,
  onForceStop,
  note,
  empty,
}: Readonly<{
  t: Translation;
  load: () => Promise<AgentSession[]>;
  storageKey: string;
  // Adds the force-stop row action for a live session (a template manager's view).
  onForceStop?: (session: AgentSession) => Promise<unknown>;
  // Overrides the token-specific note and empty text.
  note?: string;
  empty?: string;
}>) {
  const { showError, showSuccess } = useToast();
  const { data, error, loading, reload } = useResource(() => load(), [load, t], t);
  const [stopping, setStopping] = useState<AgentSession | null>(null);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const now = Date.now();

  const columns: ListColumn<AgentSession>[] = [
    {
      id: 'template',
      label: t.agentSessionTemplate,
      value: (r) => r.template_name || r.template_slug || r.template_id,
      filter: 'enum',
    },
    {
      id: 'state',
      label: t.agentSessionState,
      value: (r) => r.state,
      filter: 'enum',
      enumLabel: (v) => agentSessionStateLabel(t, v),
      render: (r) => agentSessionStateLabel(t, r.state),
    },
    {
      id: 'user',
      label: t.agentSessionUser,
      value: (r) => r.user_id,
      defaultHidden: onForceStop === undefined,
    },
    {
      id: 'token',
      label: t.agentSessionParentToken,
      value: (r) => r.parent_token_name || r.parent_token_id,
      defaultHidden: onForceStop === undefined,
    },
    {
      id: 'endReason',
      label: t.agentSessionEndReason,
      value: (r) => r.end_reason ?? '',
      filter: 'enum',
      enumLabel: (v) => agentEndReasonLabel(t, v),
      render: (r) => (
        <Box data-testid={`agent-end-reason-${r.id}`}>
          {agentEndReasonLabel(t, r.end_reason)}
          {r.stop_reason && (
            <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
              {t.agentSessionStopReason(r.stop_reason)}
            </Typography>
          )}
        </Box>
      ),
    },
    {
      id: 'started',
      label: t.agentSessionStarted,
      value: (r) => r.started_at ?? r.created_at,
      render: (r) => formatDate(r.started_at ?? r.created_at, r.created_at),
    },
    {
      id: 'duration',
      label: t.agentSessionDuration,
      value: (r) => String(sessionDurationSeconds(r, now) ?? 0),
      render: (r) => formatDuration(sessionDurationSeconds(r, now)),
      numeric: true,
    },
    {
      id: 'requests',
      label: t.agentSessionRequests,
      value: (r) => String(r.usage?.requests ?? 0),
      numeric: true,
      defaultHidden: true,
    },
    {
      id: 'tokens',
      label: t.agentSessionTokens,
      value: (r) => String((r.usage?.prompt_tokens ?? 0) + (r.usage?.completion_tokens ?? 0)),
      render: (r) => (r.usage ? `${r.usage.prompt_tokens} / ${r.usage.completion_tokens}` : '—'),
      numeric: true,
    },
    {
      id: 'cost',
      label: t.agentSessionCost,
      value: (r) => String(r.usage?.cost_eur ?? 0),
      render: (r) => formatCost(r.usage?.cost_eur, 'eur', 1),
      numeric: true,
    },
    {
      id: 'mcp',
      label: t.agentSessionMcpCalls,
      value: (r) => String(r.usage?.mcp_calls ?? 0),
      numeric: true,
      defaultHidden: true,
    },
    {
      id: 'vault',
      label: t.agentSessionVaultAccesses,
      value: (r) => String(r.usage?.vault_accesses ?? 0),
      numeric: true,
      defaultHidden: true,
    },
    {
      id: 'energy',
      label: t.agentSessionEnergy,
      value: (r) => String(r.usage?.energy_wh ?? 0),
      render: (r) => formatEnergyWh(r.usage?.energy_wh ?? 0),
      numeric: true,
    },
  ];

  return (
    <Box data-testid="agent-sessions">
      <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mb: 1 }}>
        {note ?? t.agentSessionsNote}
      </Typography>
      <ListTable
        rows={data ?? []}
        columns={columns}
        rowKey={(r) => r.id}
        storageKey={storageKey}
        actions={
          onForceStop
            ? (r) => [
                {
                  key: 'stop',
                  label: t.agentSessionForceStop,
                  icon: <StopCircleIcon fontSize="small" />,
                  color: 'error',
                  disabled: r.state === 'ended' || r.state === 'failed',
                  onClick: () => setStopping(r),
                },
              ]
            : undefined
        }
        labels={listTableLabels(t, { empty: empty ?? t.agentSessionsEmpty })}
        loading={loading && data === null}
      />
      <ConfirmDialog
        open={stopping !== null}
        title={t.agentSessionForceStopConfirm}
        body={t.agentSessionForceStopNote}
        confirmLabel={t.agentSessionForceStop}
        cancelLabel={t.cancel}
        onConfirm={() => {
          const target = stopping;
          setStopping(null);
          if (!target || !onForceStop) return;
          onForceStop(target).then(
            () => {
              showSuccess(t.agentSessionStopped);
              void reload();
            },
            (err: unknown) => showError(formatPortalError(err, t)),
          );
        }}
        onCancel={() => setStopping(null)}
      />
    </Box>
  );
}
