// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Button, Checkbox, FormControlLabel, Menu, Stack, Typography } from '@mui/material';
import type { McpServerRef } from '../api';
import type { Translation } from './shared/types';
import { mcpKindLabel } from './shared/mcpLabels';

// The chat toolbar's MCP server picker and the chat's "always allow" toggle. The list is what the
// chat may use (the run-as token's effective set or the full grant); the selection is the chat's
// own. For a model that reports no tool support the picker is disabled, with the hint beside it.
export function McpServerPicker({
  t,
  servers,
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
  return (
    <Stack direction="row" sx={{ alignItems: 'center', flexWrap: 'wrap', gap: 1 }}>
      <Button
        variant="outlined"
        size="small"
        id="chat-mcp-servers"
        aria-haspopup="true"
        disabled={disabled || !toolsCapable}
        onClick={(event) => setAnchor(event.currentTarget)}
      >
        {selected.length > 0 ? t.chatToolsPickerCount(selected.length) : t.chatToolsPicker}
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
      <Menu
        open={anchor !== null}
        anchorEl={anchor}
        onClose={() => setAnchor(null)}
        slotProps={{ paper: { 'aria-label': t.chatToolsPickerLabel } }}
      >
        <Box sx={{ px: 2, py: 1, display: 'grid', minWidth: 260 }}>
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
          {servers.length > 0 && (
            <Button size="small" onClick={onSaveDefault} sx={{ mt: 1, justifySelf: 'start' }}>
              {t.chatToolsSetDefault}
            </Button>
          )}
        </Box>
      </Menu>
    </Stack>
  );
}
