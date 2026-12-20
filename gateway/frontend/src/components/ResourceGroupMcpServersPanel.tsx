// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import type { McpServerRef, ResourceGroup } from '../api';
import { mcpServerOptionLabel } from './shared/mcpLabels';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { MultiSelectField } from './shared/MultiSelectField';
import { Panel } from './shared/Panel';
import { useToast } from './shared/ToastProvider';

// The MCP servers linked into a resource group, edited from the group side (the
// server side has its own section). Offered: every instance the candidates
// endpoint lists (administrators and the group's managers). A linked server the
// viewer cannot resolve, for example a manager who is no administrator, stays in
// the selection by its id, so a save never drops it. Adding needs the admin scope
// and dropping only the group right; the backend decides and a rejection is shown
// as a toast.
export function ResourceGroupMcpServersPanel({
  t,
  api,
  group,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Partial<Pick<PortalApi, 'resourceGroupMcpServerCandidates'>> &
    Pick<PortalApi, 'setResourceGroupMcpServers'>;
  group: ResourceGroup;
  onSaved: (updated: ResourceGroup) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const linkedKey = group.mcp_server_ids.join('\n');
  const [selected, setSelected] = useState<string[]>(group.mcp_server_ids);
  const [visible, setVisible] = useState<readonly McpServerRef[]>([]);
  const [busy, setBusy] = useState(false);
  const list = api.resourceGroupMcpServerCandidates;

  useEffect(() => {
    setSelected(group.mcp_server_ids);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [group.id, linkedKey]);

  useEffect(() => {
    if (!list) return;
    let live = true;
    list(group.id).then(
      (rows) => {
        if (live) setVisible(rows);
      },
      () => {
        // Unresolvable: linked servers are shown by id.
      },
    );
    return () => {
      live = false;
    };
  }, [list, group.id]);

  const known = new Set(visible.map((c) => c.id));
  const options = [
    ...visible.map((c) => ({ value: c.id, label: mcpServerOptionLabel(c) })),
    ...selected.filter((id) => !known.has(id)).map((id) => ({ value: id, label: id })),
  ];

  async function save() {
    setBusy(true);
    try {
      const updated = await api.setResourceGroupMcpServers(group.id, selected);
      onSaved(updated);
      setSelected(updated.mcp_server_ids);
      showSuccess(t.resourceGroupMcpServersSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box data-testid="resource-group-mcp-servers">
      <Panel
        titleId="resource-group-mcp-servers-heading"
        title={t.resourceGroupMcpServersSectionTitle}
      >
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          {t.resourceGroupMcpServersHelp}
        </Typography>
        {selected.length === 0 && (
          <Typography color="text.secondary" sx={{ mb: 2 }}>
            {t.resourceGroupMcpServersEmpty}
          </Typography>
        )}
        <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}>
          <MultiSelectField
            id="resource-group-mcp-servers-edit"
            label={t.resourceGroupMcpServersLabel}
            options={options}
            selected={selected}
            onChange={setSelected}
          />
          <Box>
            <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
              {t.resourceGroupMcpServersSave}
            </Button>
          </Box>
        </Box>
      </Panel>
    </Box>
  );
}
