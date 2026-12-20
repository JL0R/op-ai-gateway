// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import type { ResourceGroup, WorkloadContainer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { MultiSelectField } from './shared/MultiSelectField';
import { Panel } from './shared/Panel';
import { useToast } from './shared/ToastProvider';

// The workload containers linked into a resource group, edited from the group
// side (the container side has its own editor). Offered for adding: the
// containers the viewer can list, except MCP-type ones. A linked container the viewer cannot list
// stays in the selection by its id, so a save never drops it. Adding needs the
// workload right on the container's server and dropping only the group right;
// the backend decides and a rejection is shown as a toast.
export function ResourceGroupContainersPanel({
  t,
  api,
  group,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Partial<Pick<PortalApi, 'listWorkloadContainers'>> &
    Pick<PortalApi, 'setResourceGroupContainers'>;
  group: ResourceGroup;
  onSaved: (updated: ResourceGroup) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const linkedKey = group.container_ids.join('\n');
  const [selected, setSelected] = useState<string[]>(group.container_ids);
  const [visible, setVisible] = useState<readonly WorkloadContainer[]>([]);
  const [busy, setBusy] = useState(false);
  const list = api.listWorkloadContainers;

  useEffect(() => {
    setSelected(group.container_ids);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [group.id, linkedKey]);

  useEffect(() => {
    if (!list) return;
    let live = true;
    list().then(
      (rows) => {
        if (live) setVisible(rows);
      },
      () => {
        // Unresolvable: linked containers are shown by id.
      },
    );
    return () => {
      live = false;
    };
  }, [list]);

  // An MCP-type container cannot be linked (container.mcp_not_linkable), so it is
  // not offered; a linked one (there should be none) would still show by id.
  const linkable = visible.filter((c) => c.workload_type !== 'mcp');
  const known = new Set(linkable.map((c) => c.id));
  const options = [
    ...linkable.map((c) => ({ value: c.id, label: `${c.name} (${c.slug})` })),
    ...selected.filter((id) => !known.has(id)).map((id) => ({ value: id, label: id })),
  ];

  async function save() {
    setBusy(true);
    try {
      const updated = await api.setResourceGroupContainers(group.id, selected);
      onSaved(updated);
      setSelected(updated.container_ids);
      showSuccess(t.resourceGroupContainersSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box data-testid="resource-group-containers">
      <Panel
        titleId="resource-group-containers-heading"
        title={t.resourceGroupContainersSectionTitle}
      >
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          {t.resourceGroupContainersHelp}
        </Typography>
        {selected.length === 0 && (
          <Typography color="text.secondary" sx={{ mb: 2 }}>
            {t.resourceGroupContainersEmpty}
          </Typography>
        )}
        <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}>
          <MultiSelectField
            id="resource-group-containers-edit"
            label={t.resourceGroupContainersLabel}
            options={options}
            selected={selected}
            onChange={setSelected}
          />
          <Box>
            <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
              {t.resourceGroupContainersSave}
            </Button>
          </Box>
        </Box>
      </Panel>
    </Box>
  );
}
