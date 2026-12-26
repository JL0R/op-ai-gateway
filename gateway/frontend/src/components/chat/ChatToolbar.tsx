// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Button, Stack } from '@mui/material';
import { McpServerPicker } from '../McpServerPicker';
import type { FilePanelApi } from '../files/FilePanel';
import type { Translation } from '../shared/types';
import type { ChatStore } from './ChatStore';
import { threadKindFlags } from './chatDerivations';

// The row under the pickers: the settings toggle, the MCP server picker of a text thread,
// the files panel toggle (while the files module is on), and Stop while a run goes.
export function ChatToolbar({
  t,
  c,
  filesApi,
  filesPanelOpen,
  onToggleFilesPanel,
  onToggleSettings,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  filesApi?: FilePanelApi;
  filesPanelOpen: boolean;
  onToggleFilesPanel: () => void;
  onToggleSettings: () => void;
}>) {
  const { isTextThread } = threadKindFlags(c.chatKind);
  return (
    <Stack direction="row" sx={{ flexWrap: 'wrap', alignItems: 'center', gap: 1, mb: 1.5 }}>
      <Button variant="outlined" size="small" onClick={onToggleSettings}>
        {t.chatSettings}
      </Button>
      {isTextThread && (c.mcpServers.length > 0 || c.mcpServerIds.length > 0) && (
        <McpServerPicker
          t={t}
          servers={c.mcpServers}
          loaded={c.mcpServersLoaded}
          selected={c.mcpServerIds}
          onChange={c.setMcpServerIds}
          toolsCapable={c.toolsCapable}
          disabled={c.streaming}
          onSaveDefault={c.saveMcpServersAsDefault}
          alwaysAllow={c.toolsAlwaysAllow}
          onAlwaysAllow={c.setToolsAlwaysAllow}
        />
      )}
      {filesApi && (
        <Button
          variant="outlined"
          size="small"
          aria-pressed={filesPanelOpen}
          onClick={onToggleFilesPanel}
        >
          {t.filesPanelToggle}
        </Button>
      )}
      {c.streaming && (
        <Button variant="outlined" size="small" onClick={c.stop}>
          {t.chatStop}
        </Button>
      )}
    </Stack>
  );
}
