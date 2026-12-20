// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect } from 'react';
import { Box, Typography } from '@mui/material';
import type { McpCall } from '../api';
import type { Translation } from './shared/types';
import { formatDate } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { mcpOutcomeLabel } from './shared/mcpLabels';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';

// The newest recorded MCP calls of one server or one token, newest first. `load`
// must be stable (useCallback) because a new function reloads the table. Only
// metadata is stored, never arguments or results.
export function McpCallsTable({
  t,
  load,
  storageKey,
  showServer = true,
}: Readonly<{
  t: Translation;
  load: () => Promise<McpCall[]>;
  storageKey: string;
  // The server column is redundant on a server's own table.
  showServer?: boolean;
}>) {
  const { showError } = useToast();
  const { data, error, loading } = useResource(() => load(), [load, t], t);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  const columns: ListColumn<McpCall>[] = [
    {
      id: 'at',
      label: t.mcpCallAt,
      value: (r) => r.at,
      render: (r) => formatDate(r.at, r.at),
    },
    {
      id: 'server',
      label: t.mcpCallServer,
      value: (r) => r.server_slug,
      filter: 'enum',
      available: showServer,
      render: (r) => <Box sx={{ fontFamily: 'monospace' }}>{r.server_slug}</Box>,
    },
    { id: 'tool', label: t.mcpCallTool, value: (r) => r.tool, filter: 'enum' },
    {
      id: 'outcome',
      label: t.mcpCallOutcome,
      value: (r) => r.outcome,
      filter: 'enum',
      enumLabel: (v) => mcpOutcomeLabel(t, v),
      render: (r) => mcpOutcomeLabel(t, r.outcome),
    },
    {
      id: 'duration',
      label: t.mcpCallDuration,
      value: (r) => String(r.duration_ms),
      numeric: true,
    },
    {
      id: 'error',
      label: t.mcpCallError,
      value: (r) => r.error_code,
      render: (r) => <Box sx={{ fontFamily: 'monospace' }}>{r.error_code}</Box>,
    },
    {
      id: 'client',
      label: t.mcpCallClient,
      value: (r) => [r.client_name, r.client_version].filter(Boolean).join(' '),
    },
    { id: 'endpoint', label: t.mcpCallEndpoint, value: (r) => r.endpoint, defaultHidden: true },
  ];

  return (
    <Box data-testid="mcp-calls">
      <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mb: 1 }}>
        {t.mcpCallsNote}
      </Typography>
      <ListTable
        rows={data ?? []}
        columns={columns}
        rowKey={(r) => r.id}
        storageKey={storageKey}
        labels={listTableLabels(t, { empty: t.mcpCallsEmpty })}
        loading={loading && data === null}
      />
    </Box>
  );
}
