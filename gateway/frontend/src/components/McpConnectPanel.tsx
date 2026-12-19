// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import type { McpServerRef } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { CurlRow } from './shared/CurlRow';
import { mcpServerOptionLabel } from './shared/mcpLabels';
import { mcpSnippets } from './shared/mcpSnippets';
import { SelectField } from './shared/SelectField';

// Copyable client configurations for the gateway's MCP endpoint (spec 4.5) of one
// token: one block per client, for the aggregate endpoint or, picked from the
// dropdown, one of the token's effective servers. The gateway's public address is
// the connect manifest's gateway_url, else this page's origin. No snippet carries
// a token secret.
export function McpConnectPanel({
  t,
  api,
  servers,
  idPrefix = 'mcp-connect',
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'connectBinaries'>;
  // The token's effective servers (mcp_effective_servers).
  servers: McpServerRef[];
  idPrefix?: string;
}>) {
  const [base, setBase] = useState(window.location.origin);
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
    return () => {
      live = false;
    };
  }, [api]);

  // A server that dropped out of the effective set no longer has an endpoint.
  const selectedSlug = servers.some((s) => s.slug === slug) ? slug : '';
  const snippets = mcpSnippets(base, selectedSlug || undefined);
  const blocks: { id: string; label: string; text: string }[] = [
    { id: 'claude-cli', label: t.mcpConnectClaudeCli, text: snippets.claudeCli },
    { id: 'claude-json', label: t.mcpConnectClaudeJson, text: snippets.claudeJson },
    { id: 'codex', label: t.mcpConnectCodex, text: snippets.codexToml },
    { id: 'vscode', label: t.mcpConnectVscode, text: snippets.vscodeJson },
    { id: 'cursor', label: t.mcpConnectCursor, text: snippets.cursorJson },
  ];

  return (
    <Box sx={{ display: 'grid', gap: 1.5, gridTemplateColumns: 'minmax(0, 1fr)' }}>
      <Typography variant="subtitle2">{t.mcpConnectTitle}</Typography>
      <Typography variant="caption" color="text.secondary">
        {t.mcpConnectIntro}
      </Typography>
      <SelectField
        id={`${idPrefix}-endpoint`}
        label={t.mcpConnectEndpointLabel}
        value={selectedSlug}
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
  );
}
