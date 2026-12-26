// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { SearchableSelect } from '../shared/SearchableSelect';
import type { Translation } from '../shared/types';
import { Box, Checkbox, FormControlLabel, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';

// The server-override picker is hidden entirely when the caller
// manages zero servers AND the run-as token does not lock it —
// otherwise there would be nothing to override onto. A locked
// token still shows the control (read-only) even with zero
// manageable servers, so the operator can see what is in effect.
export function ChatServerOverrideSettings({
  t,
  c,
}: Readonly<{
  t: Translation;
  c: ChatStore;
}>) {
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <SearchableSelect
        id="chat-server-override"
        label={t.serverOverrideLabel}
        value={c.effectiveServerOverride}
        onChange={(value) => c.setServerOverride(value)}
        disabled={c.streaming || c.serverOverrideLocksChat}
        helperText={c.serverOverrideLocksChat ? t.serverOverrideLockedHint : t.serverOverrideNote}
        options={[
          { value: '', label: t.serverOverrideNone },
          ...c.manageableServers.map((server) => ({
            value: server.id,
            label:
              server.status === 'maintenance'
                ? `${server.name} (${t.statusMaintenance})`
                : server.name,
          })),
          // A locked override whose server is not among the caller's
          // manageable servers (known limit — the run-as token may
          // belong to a different owner) still needs an option so the
          // picker shows its id instead of rendering blank.
          ...(c.serverOverrideLocksChat &&
          !c.manageableServers.some((server) => server.id === c.effectiveServerOverride)
            ? [
                {
                  value: c.effectiveServerOverride,
                  label: c.effectiveServerOverride,
                },
              ]
            : []),
        ]}
      />
      {c.effectiveServerOverride !== '' && (
        <>
          <FormControlLabel
            control={
              <Checkbox
                checked={c.effectiveServerOverrideForce}
                onChange={(event) => c.setServerOverrideForceUnreachable(event.target.checked)}
                disabled={c.streaming || c.serverOverrideLocksChat}
              />
            }
            label={t.serverOverrideForceLabel}
          />
          <Typography variant="caption" color="text.secondary">
            {t.serverOverrideForceHelp}
          </Typography>
        </>
      )}
    </Box>
  );
}
