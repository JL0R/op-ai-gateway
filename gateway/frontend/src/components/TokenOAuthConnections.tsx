// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Typography } from '@mui/material';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { useLatestFetch } from './shared/useLatestFetch';
import { OAuthGrantsTable } from './OAuthGrantsTable';

// The OAuth connections inheriting from one token (token detail, spec 18.5).
export function TokenOAuthConnections({
  t,
  tokenId,
  load,
}: Readonly<{
  t: Translation;
  tokenId: string;
  load: PortalApi['tokenOAuthGrants'];
}>) {
  const grants = useLatestFetch(() => load(tokenId), [load, tokenId]);
  const list = grants.data ?? [];
  return (
    <Box sx={{ display: 'grid', gap: 1 }} data-testid="token-oauth-connections">
      <Typography component="h3" variant="subtitle2">
        {t.oauthTokenConnectionsHeading}
      </Typography>
      <Typography variant="caption" color="text.secondary">
        {t.oauthTokenConnectionsNote}
      </Typography>
      {grants.status === 'error' && (
        <Typography variant="body2" color="error">
          {formatPortalError(grants.error, t)}
        </Typography>
      )}
      {grants.status === 'ok' && list.length === 0 && (
        <Typography variant="body2" color="text.secondary">
          {t.oauthTokenConnectionsEmpty}
        </Typography>
      )}
      {list.length > 0 && <OAuthGrantsTable t={t} grants={list} showToken={false} />}
    </Box>
  );
}
