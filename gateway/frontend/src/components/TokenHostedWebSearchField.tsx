// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import type { McpServerRef } from '../api';
import type { Translation } from './shared/types';
import { mcpServerOptionLabel } from './shared/mcpLabels';
import { SelectField } from './shared/SelectField';

// The kind of server that can answer a hosted web search (mcpconf.KindWebSearch).
const WEB_SEARCH_KIND = 'builtin_web_search';

// The draft a token row opens with: the stored id ("" = off).
export function hostedWebSearchDraftFromToken(token: {
  hosted_web_search_server_id?: string;
}): string {
  return token.hosted_web_search_server_id ?? '';
}

// The per-token "Web search for local models" setting (MCP Gateway §10): off, or one
// of the web search servers the token's principal is granted. It is independent
// of the MCP access above it. A stored server that no longer counts (disabled,
// removed, no longer granted) stays selectable under its id and is marked, so a
// plain save sends it back unchanged.
export function TokenHostedWebSearchField({
  t,
  idPrefix,
  value,
  onChange,
  loadGranted,
  grantedKey,
  token,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  value: string;
  onChange: (next: string) => void;
  // The servers the principal is granted (myMcpServers or serviceMcpServers);
  // reloaded when grantedKey changes.
  loadGranted: () => Promise<McpServerRef[]>;
  grantedKey: string;
  // The stored token being edited; absent on the create form.
  token?: { hosted_web_search_server_id?: string; hosted_web_search_active?: boolean };
}>) {
  const [granted, setGranted] = useState<McpServerRef[]>([]);
  const loadRef = useRef(loadGranted);
  loadRef.current = loadGranted;
  useEffect(() => {
    let live = true;
    loadRef.current().then(
      (rows) => {
        if (live) setGranted(rows);
      },
      () => {
        // Best effort: only the stored value (if any) stays selectable.
        if (live) setGranted([]);
      },
    );
    return () => {
      live = false;
    };
  }, [grantedKey]);

  const options = granted
    .filter((s) => s.kind === WEB_SEARCH_KIND)
    .map((s) => ({ value: s.id, label: mcpServerOptionLabel(s) }));
  const storedId = token?.hosted_web_search_server_id ?? '';
  const lapsed = storedId !== '' && token?.hosted_web_search_active === false;
  const known = new Set(options.map((o) => o.value));
  // A value the list does not offer (a lapsed stored server) is kept visible.
  if (value !== '' && !known.has(value)) {
    options.push({
      value,
      label: value === storedId && lapsed ? `${value} · ${t.tokenHostedWebSearchLapsed}` : value,
    });
  }

  return (
    <SelectField
      id={`${idPrefix}-hosted-web-search`}
      label={t.tokenHostedWebSearchLabel}
      value={value}
      onChange={(e) => onChange(String(e.target.value))}
      helperText={
        lapsed && value === storedId
          ? `${t.tokenHostedWebSearchNote} ${t.tokenHostedWebSearchLapsedNote}`
          : t.tokenHostedWebSearchNote
      }
      fullWidth
    >
      <option value="">{t.tokenHostedWebSearchOff}</option>
      {options.map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </SelectField>
  );
}
