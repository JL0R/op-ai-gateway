// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Button, Checkbox, FormControlLabel, Popover, Stack, Typography } from '@mui/material';
import type { McpServerRef } from '../api';
import type { Translation } from './shared/types';
import { mcpKindLabel } from './shared/mcpLabels';

// The chat toolbar's MCP server picker and the chat's "always allow" toggle. The list is what the
// chat may use (the run-as token's effective set or the full grant); the selection is the chat's
// own and is kept as it is: a selected id the loaded list no longer offers is shown ticked and
// marked "no longer available" (as the token dialog marks a lapsed server), and unticking it
// drops it. The count names the servers the chat can use now. For a model that reports no tool
// support the picker is disabled, with the hint beside it. The popup is a popover holding a
// labelled group of checkboxes (not a menu: its items are checkboxes and a button).
export function McpServerPicker({
  t,
  servers,
  loaded,
  selected,
  onChange,
  toolsCapable,
  disabled,
  onSaveDefault,
  alwaysAllow,
  onAlwaysAllow,
}: Readonly<{
  t: Translation;
  servers: McpServerRef[];
  loaded: boolean;
  selected: string[];
  onChange: (ids: string[]) => void;
  toolsCapable: boolean;
  disabled: boolean;
  onSaveDefault: () => void;
  alwaysAllow: boolean;
  onAlwaysAllow: (on: boolean) => void;
}>) {
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const toggle = (id: string) =>
    onChange(selected.includes(id) ? selected.filter((s) => s !== id) : [...selected, id]);
  const offered = new Set(servers.map((server) => server.id));
  // Only a loaded list can tell that an id is gone; before that the selection counts as it is.
  const lapsed = loaded ? selected.filter((id) => !offered.has(id)) : [];
  const usable = loaded ? selected.filter((id) => offered.has(id)).length : selected.length;
  const open = anchor !== null;
  return (
    <Stack direction="row" sx={{ alignItems: 'center', flexWrap: 'wrap', gap: 1 }}>
      <Button
        variant="outlined"
        size="small"
        id="chat-mcp-servers"
        aria-haspopup="true"
        aria-expanded={open}
        aria-controls={open ? 'chat-mcp-servers-popup' : undefined}
        disabled={disabled || !toolsCapable}
        onClick={(event) => setAnchor(event.currentTarget)}
      >
        {usable > 0 ? t.chatToolsPickerCount(usable) : t.chatToolsPicker}
      </Button>
      {!toolsCapable && (
        <Typography role="note" sx={{ color: 'var(--muted)', fontSize: 12 }}>
          {t.chatToolsUnsupported}
        </Typography>
      )}
      {toolsCapable && selected.length > 0 && (
        <FormControlLabel
          sx={{ m: 0 }}
          control={
            <Checkbox
              size="small"
              checked={alwaysAllow}
              disabled={disabled}
              onChange={(_, on) => onAlwaysAllow(on)}
            />
          }
          label={t.chatToolsAlwaysAllow}
        />
      )}
      <Popover
        id="chat-mcp-servers-popup"
        open={open}
        anchorEl={anchor}
        onClose={() => setAnchor(null)}
        anchorOrigin={{ vertical: 'bottom', horizontal: 'left' }}
      >
        <Box
          role="group"
          aria-label={t.chatToolsPickerLabel}
          sx={{ px: 2, py: 1, display: 'grid', minWidth: 260 }}
        >
          {servers.length === 0 && (
            <Typography sx={{ color: 'var(--muted)', fontSize: 13 }}>
              {t.chatToolsNoServers}
            </Typography>
          )}
          {servers.map((server) => (
            <FormControlLabel
              key={server.id}
              control={
                <Checkbox
                  size="small"
                  checked={selected.includes(server.id)}
                  onChange={() => toggle(server.id)}
                />
              }
              label={`${server.name || server.slug} (${mcpKindLabel(t, server.kind)})`}
            />
          ))}
          {lapsed.map((id) => (
            <FormControlLabel
              key={id}
              control={<Checkbox size="small" checked onChange={() => toggle(id)} />}
              label={`${id} · ${t.chatToolsNoLongerAvailable}`}
            />
          ))}
          {servers.length > 0 && (
            <Button size="small" onClick={onSaveDefault} sx={{ mt: 1, justifySelf: 'start' }}>
              {t.chatToolsSetDefault}
            </Button>
          )}
        </Box>
      </Popover>
    </Stack>
  );
}
