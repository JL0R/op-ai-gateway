// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, Table, TableBody, TableCell, TableHead, TableRow } from '@mui/material';
import type { OAuthGrant } from '../api';
import type { Translation } from './shared/types';
import { formatDate } from './shared/format';

// The OAuth connections (grants) as a small table. `onDisconnect` adds the
// Disconnect action; without it the table is read-only. Client names and hosts
// are client-supplied text, rendered as text only.
export function OAuthGrantsTable({
  t,
  grants,
  showToken = true,
  onDisconnect,
}: Readonly<{
  t: Translation;
  grants: OAuthGrant[];
  showToken?: boolean;
  onDisconnect?: (grant: OAuthGrant) => void;
}>) {
  return (
    <Table size="small">
      <TableHead>
        <TableRow>
          <TableCell>{t.oauthAppsColApp}</TableCell>
          <TableCell>{t.oauthAppsColResource}</TableCell>
          {showToken && <TableCell>{t.oauthAppsColParent}</TableCell>}
          <TableCell>{t.oauthAppsColConnected}</TableCell>
          <TableCell>{t.oauthAppsColLastUsed}</TableCell>
          {onDisconnect && <TableCell />}
        </TableRow>
      </TableHead>
      <TableBody>
        {grants.map((g) => (
          <TableRow key={g.id}>
            <TableCell sx={{ overflowWrap: 'anywhere' }}>
              {g.client_name}
              <Box
                component="span"
                sx={{ display: 'block', fontSize: 12, color: 'text.secondary' }}
              >
                {g.redirect_host}
              </Box>
            </TableCell>
            <TableCell sx={{ overflowWrap: 'anywhere' }}>{g.resource}</TableCell>
            {showToken && <TableCell>{g.parent_token_name}</TableCell>}
            <TableCell>{formatDate(g.created_at, '')}</TableCell>
            <TableCell>{formatDate(g.last_used_at, '')}</TableCell>
            {onDisconnect && (
              <TableCell align="right">
                <Button size="small" color="error" onClick={() => onDisconnect(g)}>
                  {t.oauthAppsDisconnect}
                </Button>
              </TableCell>
            )}
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
