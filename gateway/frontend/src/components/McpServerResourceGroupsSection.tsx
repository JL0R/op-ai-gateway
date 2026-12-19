// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Chip, Typography } from '@mui/material';
import type { McpServer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { MultiSelectField } from './shared/MultiSelectField';
import { Panel } from './shared/Panel';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';

// The resource groups an MCP server is linked into: whoever is provisioned in a
// linked group may call the server. A full replace of the linked set (the
// same shape as the resource-group member editors), edited locally until Save.
// Linking from the server side needs the admin scope (the backend's
// requireMcpAdmin), so a non-admin (a holder of the workload right editing a
// container server) sees the linked groups read-only, with the note that an
// administrator links the server.
export function McpServerResourceGroupsSection({
  t,
  api,
  server,
  readOnly = false,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'resourceGroups' | 'setMcpServerResourceGroups'>;
  server: McpServer;
  readOnly?: boolean;
}>) {
  const { showError, showSuccess } = useToast();
  const load = useLatestFetch(() => api.resourceGroups().then((r) => r.data), [api]);
  const groups = load.status === 'error' ? [] : (load.data ?? []);
  const [selected, setSelected] = useState<string[]>(server.resource_group_ids);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    setSelected(server.resource_group_ids);
  }, [server.id, server.resource_group_ids]);

  // A link to a group the viewer cannot list stays selectable-by-id so a save
  // does not silently drop it.
  const known = new Set(groups.map((g) => g.id));
  const options = [
    ...groups.map((g) => ({ value: g.id, label: g.name })),
    ...selected.filter((id) => !known.has(id)).map((id) => ({ value: id, label: id })),
  ];

  async function save() {
    setBusy(true);
    try {
      const updated = await api.setMcpServerResourceGroups(server.id, selected);
      setSelected(updated.resource_group_ids);
      showSuccess(t.mcpServerResourceGroupsSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  if (readOnly) {
    const names = new Map(groups.map((g) => [g.id, g.name]));
    return (
      <Panel titleId="mcp-server-rg-heading" title={t.mcpServerResourceGroupsLabel}>
        <Typography variant="body2" color="text.secondary">
          {t.mcpServerResourceGroupsHelp}
        </Typography>
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          {t.mcpServerResourceGroupsAdminOnly}
        </Typography>
        {selected.length === 0 ? (
          <Typography variant="body2">{t.mcpServerResourceGroupsNone}</Typography>
        ) : (
          <Box sx={{ display: 'flex', gap: 0.5, flexWrap: 'wrap' }}>
            {selected.map((id) => (
              <Chip key={id} size="small" label={names.get(id) ?? id} />
            ))}
          </Box>
        )}
      </Panel>
    );
  }

  return (
    <Panel titleId="mcp-server-rg-heading" title={t.mcpServerResourceGroupsLabel}>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        {t.mcpServerResourceGroupsHelp}
      </Typography>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}>
        <MultiSelectField
          id="mcp-server-rg"
          label={t.mcpServerResourceGroupsLabel}
          options={options}
          selected={selected}
          onChange={setSelected}
        />
        <Box>
          <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
            {t.mcpServerResourceGroupsSave}
          </Button>
        </Box>
      </Box>
    </Panel>
  );
}
