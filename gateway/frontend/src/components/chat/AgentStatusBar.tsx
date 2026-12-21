// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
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
}: Readonly<{
  t: Translation;
  session: AgentSessionView;
  info: AgentSessionInfo;
  repo: { url: string; ref: string } | null;
  turnActive: boolean;
  turnAnchor: { ms: number; at: number } | null;
  onStop: () => void;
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
        <span key={o.id} data-testid="agent-config-option" title={t.agentStatusOptionsReadOnly}>
          {o.name}: {o.choices.find((c) => c.value === o.currentValue)?.name ?? o.currentValue}
        </span>
      ))}
      {info.usage && (
        <span data-testid="agent-usage">
          {t.agentStatusContext}: {info.usage.used}/{info.usage.size}
        </span>
      )}
      {session.detail && <span>{t.agentStateDetailLabel(session.detail)}</span>}
      {live && (
        <Button size="small" variant="outlined" onClick={onStop} sx={{ ml: 'auto' }}>
          {t.agentStatusStop}
        </Button>
      )}
    </Box>
  );
}
