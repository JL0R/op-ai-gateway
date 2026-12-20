// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Typography } from '@mui/material';
import type { OAuthGrant } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { useLatestFetch } from './shared/useLatestFetch';
import { Panel } from './shared/Panel';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { useToast } from './shared/ToastProvider';
import { OAuthGrantsTable } from './OAuthGrantsTable';

// The user's connected applications (MCP Gateway §17.7): the OAuth connections of MCP
// clients, each with Disconnect (confirm, then DELETE).
export function ConnectedAppsSection({
  t,
  api,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'myOAuthGrants' | 'deleteMyOAuthGrant'>;
}>) {
  const { showError } = useToast();
  const grants = useLatestFetch(() => api.myOAuthGrants(), [api]);
  const [pending, setPending] = useState<OAuthGrant | null>(null);

  async function disconnect() {
    if (!pending) return;
    const target = pending;
    setPending(null);
    try {
      await api.deleteMyOAuthGrant(target.id);
    } catch (err) {
      showError(formatPortalError(err, t));
    }
    void grants.reload();
  }

  const list = grants.data ?? [];
  return (
    <Box sx={{ mt: 3 }}>
      <Panel titleId="oauth-apps-title" title={t.oauthAppsHeading} subtitle={t.oauthAppsIntro}>
        {grants.status === 'error' && (
          <Typography variant="body2" color="error">
            {formatPortalError(grants.error, t)}
          </Typography>
        )}
        {(grants.status === 'idle' || grants.status === 'loading') && grants.data === null && (
          <Typography variant="body2" color="text.secondary">
            {t.loading}
          </Typography>
        )}
        {grants.status === 'ok' && list.length === 0 && (
          <Typography variant="body2" color="text.secondary">
            {t.oauthAppsEmpty}
          </Typography>
        )}
        {list.length > 0 && <OAuthGrantsTable t={t} grants={list} onDisconnect={setPending} />}
      </Panel>
      <ConfirmDialog
        open={pending !== null}
        title={t.oauthAppsDisconnectTitle(pending?.client_name ?? '')}
        body={t.oauthAppsDisconnectBody}
        confirmLabel={t.oauthAppsDisconnect}
        cancelLabel={t.cancel}
        onConfirm={() => void disconnect()}
        onCancel={() => setPending(null)}
      />
    </Box>
  );
}
