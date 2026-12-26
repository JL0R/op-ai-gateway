// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, MenuItem, TextField, Typography } from '@mui/material';
import type { ChatSyncState } from '../../api';
import type { Translation } from '../shared/types';
import { agentSessionStateLabel, formatDuration } from '../AgentSessionsTable';
import type { AgentSessionInfo } from './agentDoc';
import type { AgentSessionView } from './useAgentChat';

export function AgentStatusBar({
  t,
  session,
  info,
  repo,
  turnActive,
  turnAnchor,
  onStop,
  onCancelTurn,
  sync,
  onConfig,
}: Readonly<{
  t: Translation;
  session: AgentSessionView;
  info: AgentSessionInfo;
  repo: { url: string; ref: string } | null;
  turnActive: boolean;
  turnAnchor: { ms: number; at: number } | null;
  // The sync state per file root of the live instance (one chip each); none without areas.
  sync?: ChatSyncState[];
  onStop: () => void;
  // Stops the running turn only; the session, its instance and working tree stay.
  onCancelTurn: () => void;
  onConfig: (configId: string, value: string) => void;
}>) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!turnActive) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [turnActive]);
  const live = session.state !== '' && session.state !== 'ended' && session.state !== 'failed';
  const elapsed =
    turnActive && turnAnchor
      ? Math.round((turnAnchor.ms + Math.max(0, now - turnAnchor.at)) / 1000)
      : null;
  return (
    <Box
      data-testid="agent-status-bar"
      sx={{
        display: 'flex',
        flexWrap: 'wrap',
        alignItems: 'center',
        gap: 1.5,
        mb: 1.5,
        fontSize: 13,
      }}
    >
      {session.state !== '' && (
        <Typography
          component="span"
          data-testid="agent-state-chip"
          sx={{
            border: '1px solid var(--line)',
            borderRadius: '12px',
            px: 1,
            fontWeight: 700,
            fontSize: 12,
          }}
        >
          {agentSessionStateLabel(t, session.state)}
        </Typography>
      )}
      {elapsed !== null && (
        <span data-testid="agent-elapsed">
          {t.agentStatusElapsed}: {formatDuration(elapsed)}
        </span>
      )}
      {repo && repo.url !== '' && (
        <span data-testid="agent-repo">
          {repo.url}
          {repo.ref ? `@${repo.ref}` : ''}
        </span>
      )}
      {info.configOptions.map((o) => (
        <TextField
          key={o.id}
          select
          size="small"
          label={o.name}
          value={o.currentValue}
          disabled={!live || turnActive || o.choices.length === 0}
          onChange={(e) => onConfig(o.id, e.target.value)}
          data-testid="agent-config-option"
          sx={{ minWidth: 140 }}
        >
          {o.choices.map((c) => (
            <MenuItem key={c.value} value={c.value}>
              {c.name}
            </MenuItem>
          ))}
        </TextField>
      ))}
      {info.usage && (
        <span data-testid="agent-usage">
          {t.agentStatusContext}: {info.usage.used}/{info.usage.size}
        </span>
      )}
      {(sync ?? []).map((st) => (
        <SyncChip key={st.kind ? `kind:${st.kind}` : st.root} t={t} state={st} />
      ))}
      {session.detail && <span>{t.agentStateDetailLabel(session.detail)}</span>}
      {live && turnActive && (
        <Button size="small" variant="outlined" onClick={onCancelTurn} sx={{ ml: 'auto' }}>
          {t.agentStatusCancelTurn}
        </Button>
      )}
      {live && (
        <Button
          size="small"
          variant="outlined"
          color="error"
          onClick={onStop}
          sx={turnActive ? undefined : { ml: 'auto' }}
        >
          {t.agentStatusStop}
        </Button>
      )}
    </Box>
  );
}

function syncModeLabel(t: Translation, mode: string): string {
  switch (mode) {
    case 'live':
      return t.agentTemplateSyncModeLive;
    case 'interval':
      return t.agentTemplateSyncModeInterval;
    case 'start_end':
      return t.agentTemplateSyncModeStartEnd;
    case 'auto':
      return t.agentTemplateSyncModeAuto;
    default:
      return mode;
  }
}

const syncChipColor = { ok: 'var(--line)', paused: 'var(--muted)', error: 'error.main' } as const;

// The code of a pause: every target unreachable (areasync's paused copy reports it too).
const PAUSE_CODE = 'sync.storage_unavailable';

// One file root's sync -- or the session's state area ("Agent state", listed only while it
// has a problem): its root and mode, direct or via the gateway's relay, the round trip, the
// local changes not pushed yet, conflicts, paused and the last error. The last push and pull
// are its tooltip.
function SyncChip({ t, state }: Readonly<{ t: Translation; state: ChatSyncState }>) {
  // A paused copy carries the pause's own code: it reads as paused, not as an error.
  const pauseOnly = state.paused && state.error === PAUSE_CODE;
  let kind: keyof typeof syncChipColor = 'ok';
  if (state.error !== '' && !pauseOnly) kind = 'error';
  else if (state.paused) kind = 'paused';
  const when = (at: string | null) => (at ? new Date(at).toLocaleString() : t.agentSyncNever);
  const name = state.kind === 'state' ? t.agentSyncStateArea : state.root;
  const parts: string[] = [syncModeLabel(t, state.mode)];
  parts.push(state.path === 'relay' ? t.agentSyncRelay : t.agentSyncDirect);
  if (state.rtt_ms > 0) parts.push(t.agentSyncRtt(state.rtt_ms));
  if (state.paused) parts.push(t.agentSyncPaused);
  if (state.pending_local > 0) parts.push(t.agentSyncPending(state.pending_local));
  if (state.conflicts > 0) parts.push(t.agentSyncConflicts(state.conflicts));
  if (state.error !== '' && !pauseOnly) parts.push(t.agentSyncErrorLabel(state.error));
  return (
    <Box
      component="span"
      data-testid="agent-sync-chip"
      data-sync-state={kind}
      aria-label={`${t.agentSyncTitle} ${name}`}
      title={`${t.agentSyncLastPush(when(state.last_push))}\n${t.agentSyncLastPull(when(state.last_pull))}`}
      sx={{
        display: 'inline-flex',
        flexWrap: 'wrap',
        gap: 0.75,
        border: '1px solid',
        borderColor: syncChipColor[kind],
        color: kind === 'error' ? 'error.main' : undefined,
        borderRadius: '12px',
        px: 1,
        fontSize: 12,
      }}
    >
      <Box component="span" sx={{ fontWeight: 700 }}>
        {name}
      </Box>
      {parts.map((p) => (
        <span key={p}>{p}</span>
      ))}
    </Box>
  );
}
