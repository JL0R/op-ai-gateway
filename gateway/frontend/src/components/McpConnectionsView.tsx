// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Chip } from '@mui/material';
import type { McpConnection } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import { McpSecretField, secretValue, untouched, type SecretState } from './McpSecretField';

export type McpConnectionsApi = Pick<PortalApi, 'myMcpConnections' | 'setMyMcpCredentials'>;

// One per_user server: a write-only field per declared credential. The stored
// value never comes back; an untouched field is sent as null (keep), a cleared
// one as "" and a typed one as its value.
function McpConnectionCard({
  t,
  api,
  connection,
  onSaved,
}: Readonly<{
  t: Translation;
  api: McpConnectionsApi;
  connection: McpConnection;
  onSaved: (next: McpConnection) => void;
}>) {
  const { showSuccess, showError } = useToast();
  const [drafts, setDrafts] = useState<Record<string, SecretState>>({});
  const [busy, setBusy] = useState(false);
  const missing = connection.fields.some((f) => f.required && !f.set);

  async function save() {
    const values: Record<string, string | null> = {};
    for (const f of connection.fields) {
      values[f.name] = secretValue(drafts[f.name] ?? untouched) ?? null;
    }
    setBusy(true);
    try {
      const next = await api.setMyMcpCredentials(connection.server_id, values);
      setDrafts({});
      showSuccess(t.mcpConnectionSaved);
      onSaved(next);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel
      titleId={`mcp-connection-${connection.server_id}`}
      title={
        <>
          {connection.name} <Box component="code">{connection.slug}</Box>
        </>
      }
      actions={
        <Chip
          size="small"
          color={missing ? 'warning' : 'success'}
          label={missing ? t.mcpConnectionMissing : t.mcpConnectionComplete}
          data-testid={`mcp-connection-state-${connection.server_id}`}
        />
      }
    >
      <Box sx={{ display: 'grid', gap: 2 }}>
        {connection.fields.map((f) => (
          <McpSecretField
            key={f.name}
            t={t}
            id={`mcp-connection-${connection.server_id}-${f.name}`}
            label={f.required ? `${f.label} (${t.mcpConnectionRequiredMark})` : f.label}
            stored={f.set}
            state={drafts[f.name] ?? untouched}
            onChange={(next) => setDrafts((d) => ({ ...d, [f.name]: next }))}
          />
        ))}
        <Box>
          <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
            {t.mcpConnectionSave}
          </Button>
        </Box>
      </Box>
    </Panel>
  );
}

// "My MCP connections": the credentials of the per_user servers granted to the
// caller.
export function McpConnectionsView({
  t,
  api,
}: Readonly<{ t: Translation; api: McpConnectionsApi }>) {
  const { showError } = useToast();
  const { data, error } = useResource(() => api.myMcpConnections(), [api, t], t);
  // Saved cards replace their loaded entry; the list itself derives from `data`, so
  // there is no frame between its arrival and the first render of the cards.
  const [saved, setSaved] = useState<Record<string, McpConnection>>({});
  const connections = (data ?? []).map((c) => saved[c.server_id] ?? c);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  return (
    <>
      <PageTitle title={t.mcpConnections} subtitle={t.mcpConnectionsIntro} />
      {data === null && !error && (
        <Box role="status" sx={{ color: 'text.secondary' }}>
          {t.loading}
        </Box>
      )}
      {data !== null && connections.length === 0 && (
        <Box sx={{ color: 'text.secondary' }}>{t.mcpConnectionsEmpty}</Box>
      )}
      <Box sx={{ display: 'grid', gap: 3 }}>
        {connections.map((c) => (
          <McpConnectionCard
            key={c.server_id}
            t={t}
            api={api}
            connection={c}
            onSaved={(next) => setSaved((m) => ({ ...m, [next.server_id]: next }))}
          />
        ))}
      </Box>
    </>
  );
}
