// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// A storage server's sync passes: the latest pass per source and peer, as
// the server's agent reported them. Shown only when the server serves a
// source with sync on.

import { useId } from 'react';
import {
  Alert,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type { StorageMirror } from '../../api';
import type { MessageKey, Translation } from '../shared/types';
import { formatDate } from '../shared/format';
import { formatBytes } from '../shared/formatBytes';
import { StatusChip } from '../shared/StatusChip';
import { mirrorCodeLabel, mirrorStateLabel, mirrorStateStatus } from './mirrorStates';

// Codes whose generic mirror label misreads a sync outcome: a pass stops at
// 90 % of the limit under any retention, and its unauthorized is the peer
// refusing this server's peer key, not a read key.
const syncCodeLabelKeys: Readonly<Record<string, MessageKey>> = {
  'mirror.space_exhausted': 'mirrorSyncCodeSpaceExhausted',
  'mirror.unauthorized': 'mirrorSyncCodeUnauthorized',
};

function syncCodeLabel(code: string, t: Translation): string {
  const key = syncCodeLabelKeys[code];
  return key ? t[key] : mirrorCodeLabel(code, t);
}

export function MirrorSyncStatus({
  t,
  mirror,
}: Readonly<{ t: Translation; mirror: StorageMirror }>) {
  const headingId = useId();
  if (!mirror.sources.some((s) => s.sync)) {
    return null;
  }
  const agentOld = mirror.agent.reported && !mirror.agent.sync_declared;
  return (
    <Stack spacing={1} data-testid="storage-mirror-sync">
      <Typography variant="subtitle2" id={headingId}>
        {t.mirrorSyncTitle}
      </Typography>
      {agentOld && <Alert severity="info">{t.mirrorSyncAgentOld}</Alert>}
      {mirror.sync.length === 0 ? (
        !agentOld && <Alert severity="info">{t.mirrorSyncNone}</Alert>
      ) : (
        <Table size="small" aria-labelledby={headingId}>
          <TableHead>
            <TableRow>
              <TableCell>{t.mirrorColName}</TableCell>
              <TableCell>{t.mirrorSyncColPeer}</TableCell>
              <TableCell>{t.mirrorColState}</TableCell>
              <TableCell>{t.mirrorSyncColLastPass}</TableCell>
              <TableCell>{t.mirrorSyncColPulled}</TableCell>
              <TableCell>{t.mirrorSyncColSkipped}</TableCell>
              <TableCell>{t.mirrorSyncColFailed}</TableCell>
              <TableCell>{t.mirrorSyncColCode}</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {mirror.sync.map((r, i) => {
              const peerKey = r.peer_server_id || `hidden-${i}`;
              return (
                <TableRow key={`${r.source}/${peerKey}`}>
                  <TableCell>{r.source}</TableCell>
                  <TableCell>
                    {r.peer_server_id ? r.peer_name || r.peer_server_id : t.mirrorServerHidden}
                  </TableCell>
                  <TableCell>
                    <StatusChip
                      status={mirrorStateStatus(r.state)}
                      label={mirrorStateLabel(r.state, t)}
                    />
                  </TableCell>
                  <TableCell>{formatDate(r.finished_at ?? r.started_at, '-')}</TableCell>
                  <TableCell>{`${r.pulled} (${formatBytes(r.pulled_bytes)})`}</TableCell>
                  <TableCell>{r.skipped}</TableCell>
                  <TableCell>{r.failed}</TableCell>
                  <TableCell>{syncCodeLabel(r.code, t) || '-'}</TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      )}
    </Stack>
  );
}
