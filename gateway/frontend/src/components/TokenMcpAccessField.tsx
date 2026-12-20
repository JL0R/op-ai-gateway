// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState } from 'react';
import { Box, Button, Chip, FormHelperText, Typography } from '@mui/material';
import type { McpAccess, McpCall, McpServerRef } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { mcpServerOptionLabel } from './shared/mcpLabels';
import { MultiSelectField } from './shared/MultiSelectField';
import { SelectField } from './shared/SelectField';
import { McpCallsTable } from './McpCallsTable';
import { McpConnectPanel } from './McpConnectPanel';

// The MCP access state of a token form.
export type McpAccessDraft = { access: McpAccess; serverIds: string[] };

export const emptyMcpAccessDraft: McpAccessDraft = { access: 'none', serverIds: [] };

// The draft a token row opens with. A stored selection is kept whatever the
// access, so a plain save sends it back unchanged.
export function mcpAccessDraftFromToken(token: {
  mcp_access?: McpAccess;
  mcp_server_ids?: string[];
}): McpAccessDraft {
  return { access: token.mcp_access ?? 'none', serverIds: token.mcp_server_ids ?? [] };
}

// The request fields of a draft. Only the selected mode sends the list; for the
// other two the stored selection is left alone.
export function mcpAccessRequest(draft: McpAccessDraft): {
  mcp_access: McpAccess;
  mcp_server_ids?: string[];
} {
  return draft.access === 'selected'
    ? { mcp_access: 'selected', mcp_server_ids: draft.serverIds }
    : { mcp_access: draft.access };
}

// The token's MCP access (MCP Gateway §5): none, every granted server, or a selection
// from the servers the token's principal is granted. A server selected earlier
// that the principal is no longer granted is kept in the list (so a plain save
// sends it back unchanged) and marked "no longer granted". Edit mode also shows
// the live effective servers and the recent calls of the token.
export function TokenMcpAccessField({
  t,
  idPrefix,
  value,
  onChange,
  loadGranted,
  grantedKey,
  token,
  loadCalls,
  connectApi,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  value: McpAccessDraft;
  onChange: (next: McpAccessDraft) => void;
  // The servers the principal is granted (myMcpServers or serviceMcpServers);
  // reloaded when grantedKey changes.
  loadGranted: () => Promise<McpServerRef[]>;
  grantedKey: string;
  // The stored token being edited; absent on the create form.
  token?: {
    id: string;
    mcp_access?: McpAccess;
    mcp_server_ids?: string[];
    mcp_effective_servers?: McpServerRef[];
  };
  // The recent calls of the token being edited.
  loadCalls?: (tokenId: string) => Promise<McpCall[]>;
  // Offers the client snippets of the token (built from its effective servers).
  connectApi?: Pick<PortalApi, 'connectBinaries'>;
}>) {
  const [granted, setGranted] = useState<McpServerRef[] | null>(null);
  const loadRef = useRef(loadGranted);
  loadRef.current = loadGranted;
  // The granted list feeds only the picker, so it loads once the selected mode is
  // (or has been) chosen.
  const needsGranted = value.access === 'selected';
  useEffect(() => {
    if (!needsGranted) return;
    let live = true;
    setGranted(null);
    loadRef.current().then(
      (rows) => {
        if (live) setGranted(rows);
      },
      () => {
        // Best effort: the selection is then shown by id and nothing can be added.
        if (live) setGranted([]);
      },
    );
    return () => {
      live = false;
    };
  }, [grantedKey, needsGranted]);

  const [showCalls, setShowCalls] = useState(false);
  const [showConnect, setShowConnect] = useState(false);
  const callsRef = useRef(loadCalls);
  callsRef.current = loadCalls;
  const tokenId = token?.id ?? '';
  const stableLoadCalls = useCallback(
    () => (callsRef.current ? callsRef.current(tokenId) : Promise.resolve([])),
    [tokenId],
  );

  // "No longer granted": a stored selection of a token whose effective set no
  // longer contains it. Only a token that is in the selected mode is judged: a
  // stored list behind none or all is not in force.
  const effective = token?.mcp_effective_servers ?? [];
  const storedSelected = token?.mcp_access === 'selected' ? (token.mcp_server_ids ?? []) : [];
  const effectiveIds = new Set(effective.map((s) => s.id));
  const lapsed = new Set(storedSelected.filter((id) => !effectiveIds.has(id)));

  const grantedList = granted ?? [];
  const known = new Set(grantedList.map((s) => s.id));
  const options = [
    ...grantedList.map((s) => ({ value: s.id, label: mcpServerOptionLabel(s) })),
    ...value.serverIds
      .filter((id) => !known.has(id))
      .map((id) => ({
        value: id,
        label: lapsed.has(id) ? `${id} · ${t.tokenMcpNoLongerGranted}` : id,
      })),
  ];

  return (
    <Box sx={{ display: 'grid', gap: 1.5 }} data-testid={`${idPrefix}-mcp-access`}>
      <SelectField
        id={`${idPrefix}-mcp-access`}
        label={t.tokenMcpAccessLabel}
        value={value.access}
        onChange={(e) => onChange({ ...value, access: e.target.value as McpAccess })}
        helperText={t.tokenMcpAccessNote}
        fullWidth
      >
        <option value="none">{t.tokenMcpAccessNone}</option>
        <option value="all">{t.tokenMcpAccessAll}</option>
        <option value="selected">{t.tokenMcpAccessSelected}</option>
      </SelectField>
      {value.access === 'selected' && (
        <Box>
          <MultiSelectField
            id={`${idPrefix}-mcp-servers`}
            label={t.tokenMcpServersLabel}
            options={options}
            selected={value.serverIds}
            onChange={(ids) => onChange({ ...value, serverIds: ids })}
          />
          {granted !== null && grantedList.length === 0 && (
            <FormHelperText>{t.tokenMcpNoneGranted}</FormHelperText>
          )}
        </Box>
      )}
      {token && (
        <Box sx={{ display: 'grid', gap: 0.5 }}>
          <Typography variant="caption" color="text.secondary">
            {t.tokenMcpEffectiveTitle}
          </Typography>
          {effective.length === 0 ? (
            <Typography variant="body2" color="text.secondary">
              {t.tokenMcpEffectiveEmpty}
            </Typography>
          ) : (
            <Box sx={{ display: 'flex', gap: 0.5, flexWrap: 'wrap' }}>
              {effective.map((s) => (
                <Chip key={s.id} size="small" label={mcpServerOptionLabel(s)} />
              ))}
            </Box>
          )}
          {connectApi && effective.length > 0 && (
            <>
              <Box>
                <Button
                  type="button"
                  size="small"
                  variant="text"
                  onClick={() => setShowConnect((v) => !v)}
                >
                  {showConnect ? t.mcpConnectHide : t.mcpConnectShow}
                </Button>
              </Box>
              {showConnect && (
                <McpConnectPanel
                  t={t}
                  api={connectApi}
                  servers={effective}
                  idPrefix={`${idPrefix}-mcp-connect`}
                />
              )}
            </>
          )}
          {loadCalls && (
            <>
              <Box>
                <Button
                  type="button"
                  size="small"
                  variant="text"
                  onClick={() => setShowCalls((v) => !v)}
                >
                  {showCalls ? t.tokenMcpCallsHide : t.tokenMcpCallsShow}
                </Button>
              </Box>
              {showCalls && (
                <McpCallsTable t={t} load={stableLoadCalls} storageKey="op.mcpTokenCalls" />
              )}
            </>
          )}
        </Box>
      )}
    </Box>
  );
}
