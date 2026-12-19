// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button } from '@mui/material';
import AutorenewIcon from '@mui/icons-material/Autorenew';
import type { McpSigningKey } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatDate, formatPortalError } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { Panel } from './shared/Panel';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';

export type McpSigningKeysApi = Pick<PortalApi, 'mcpSigningKeys' | 'rotateMcpSigningKey'>;

function keyState(t: Translation, k: McpSigningKey): string {
  if (k.active) return t.mcpSigningKeyActive;
  return k.rotated_at ? t.mcpSigningKeyRetired : t.mcpSigningKeyPending;
}

// The JWKS signing keys of the container MCP servers (admin): their ids and
// states, and the manual emergency rotation.
export function McpSigningKeysPanel({
  t,
  api,
}: Readonly<{ t: Translation; api: McpSigningKeysApi }>) {
  const { showSuccess, showError } = useToast();
  const { data, error, reload, loading } = useResource(() => api.mcpSigningKeys(), [api, t], t);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);

  async function rotate() {
    setBusy(true);
    try {
      await api.rotateMcpSigningKey();
      setConfirming(false);
      showSuccess(t.mcpSigningKeyRotated);
      await reload();
    } catch (err) {
      setConfirming(false);
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  const columns: ListColumn<McpSigningKey>[] = [
    {
      id: 'kid',
      label: t.mcpSigningKeyKid,
      value: (k) => k.kid,
      render: (k) => <Box sx={{ fontFamily: 'monospace' }}>{k.kid}</Box>,
    },
    {
      id: 'created',
      label: t.mcpSigningKeyCreated,
      value: (k) => k.created_at,
      render: (k) => formatDate(k.created_at, k.created_at),
    },
    {
      id: 'activate',
      label: t.mcpSigningKeyActivates,
      value: (k) => k.activate_at,
      render: (k) => formatDate(k.activate_at, k.activate_at),
    },
    { id: 'state', label: t.mcpSigningKeyState, value: (k) => keyState(t, k) },
  ];

  return (
    <Panel
      titleId="mcp-signing-keys-heading"
      title={t.mcpSigningKeysTitle}
      subtitle={t.mcpSigningKeysIntro}
      actions={
        <Button
          variant="outlined"
          size="small"
          type="button"
          startIcon={<AutorenewIcon />}
          disabled={busy}
          onClick={() => setConfirming(true)}
        >
          {t.mcpSigningKeyRotateNow}
        </Button>
      }
    >
      <ListTable
        rows={data ?? []}
        columns={columns}
        rowKey={(k) => k.kid}
        storageKey="op.mcpSigningKeys"
        labels={listTableLabels(t, { empty: t.mcpSigningKeysEmpty })}
        loading={loading && data === null}
      />
      <ConfirmDialog
        open={confirming}
        title={t.mcpSigningKeyRotateConfirmTitle}
        body={t.mcpSigningKeyRotateConfirmBody}
        confirmLabel={t.mcpSigningKeyRotateNow}
        cancelLabel={t.cancel}
        onConfirm={() => void rotate()}
        onCancel={() => setConfirming(false)}
      />
    </Panel>
  );
}
