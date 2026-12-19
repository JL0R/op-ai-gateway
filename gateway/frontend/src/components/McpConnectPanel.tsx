// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import type { McpServerRef } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { CurlRow } from './shared/CurlRow';
import { mcpServerOptionLabel } from './shared/mcpLabels';
import { mcpSnippets } from './shared/mcpSnippets';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';

// Copyable client configurations for the gateway's MCP endpoint (spec 4.5): one
// block per client, for the aggregate endpoint or, picked from the dropdown, one
// server's. The gateway's public address is the connect manifest's gateway_url,
// else this page's origin. No snippet carries a token secret.
export function McpConnectPanel({
  t,
  api,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'connectBinaries' | 'myMcpServers'>;
}>) {
  const [base, setBase] = useState(window.location.origin);
  const [servers, setServers] = useState<McpServerRef[]>([]);
  const [slug, setSlug] = useState('');

  useEffect(() => {
    let live = true;
    api.connectBinaries().then(
      (m) => {
        if (live && m.gateway_url) setBase(m.gateway_url);
      },
      () => {
        // Keep the page origin.
      },
    );
    api.myMcpServers().then(
      (rows) => {
        if (live) setServers(rows);
      },
      () => {
        // Only the aggregate endpoint is offered.
      },
    );
    return () => {
      live = false;
    };
  }, [api]);

  const snippets = mcpSnippets(base, slug || undefined);
  const blocks: { id: string; label: string; text: string }[] = [
    { id: 'claude-cli', label: t.mcpConnectClaudeCli, text: snippets.claudeCli },
    { id: 'claude-json', label: t.mcpConnectClaudeJson, text: snippets.claudeJson },
    { id: 'codex', label: t.mcpConnectCodex, text: snippets.codexToml },
    { id: 'vscode', label: t.mcpConnectVscode, text: snippets.vscodeJson },
    { id: 'cursor', label: t.mcpConnectCursor, text: snippets.cursorJson },
  ];

  return (
    <Box sx={{ mt: 3 }}>
      <Panel titleId="mcp-connect-title" title={t.mcpConnectTitle} subtitle={t.mcpConnectIntro}>
        <Box sx={{ display: 'grid', gap: 1.5, gridTemplateColumns: 'minmax(0, 1fr)' }}>
          <SelectField
            id="mcp-connect-endpoint"
            label={t.mcpConnectEndpointLabel}
            value={slug}
            onChange={(e) => setSlug(e.target.value)}
          >
            <option value="">{t.mcpConnectAggregate}</option>
            {servers.map((s) => (
              <option key={s.id} value={s.slug}>
                {`${mcpServerOptionLabel(s)} (/mcp/${s.slug})`}
              </option>
            ))}
          </SelectField>
          {blocks.map((b) => (
            <Box key={b.id} sx={{ display: 'grid', gap: 0.5, minWidth: 0 }}>
              <Typography variant="caption" color="text.secondary">
                {b.label}
              </Typography>
              <CurlRow
                command={b.text}
                copyLabel={t.mcpConnectCopy(b.label)}
                testId={`mcp-connect-${b.id}`}
              />
            </Box>
          ))}
        </Box>
      </Panel>
    </Box>
  );
}
