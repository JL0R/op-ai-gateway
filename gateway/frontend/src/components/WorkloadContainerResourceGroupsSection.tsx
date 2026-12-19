// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import type { WorkloadContainer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { MultiSelectField } from './shared/MultiSelectField';
import { Panel } from './shared/Panel';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';

type SectionProps = Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'resourceGroups' | 'setWorkloadContainerResourceGroups'>;
  container: WorkloadContainer;
}>;

// The resource groups a container is linked into: whoever is provisioned in a
// linked group may call the container. A full replace of the linked set (the
// same shape as the resource-group member editors), edited locally until Save.
// An MCP-type container cannot be linked (the backend refuses it with
// container.mcp_not_linkable: its MCP server is its only way in), so it gets a
// note instead of the editor.
export function WorkloadContainerResourceGroupsSection(props: SectionProps) {
  const { t, container } = props;
  if (container.workload_type === 'mcp') {
    return (
      <Panel titleId="workload-container-rg-heading" title={t.workloadContainerResourceGroupsLabel}>
        <Typography variant="body2" color="text.secondary">
          {t.workloadContainerResourceGroupsMcpNote}
        </Typography>
      </Panel>
    );
  }
  return <ResourceGroupsEditor {...props} />;
}

function ResourceGroupsEditor({ t, api, container }: SectionProps) {
  const { showError, showSuccess } = useToast();
  const load = useLatestFetch(() => api.resourceGroups().then((r) => r.data), [api]);
  const groups = load.status === 'error' ? [] : (load.data ?? []);
  const [selected, setSelected] = useState<string[]>(container.resource_group_ids);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    setSelected(container.resource_group_ids);
  }, [container.id, container.resource_group_ids]);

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
      const updated = await api.setWorkloadContainerResourceGroups(container.id, selected);
      setSelected(updated.resource_group_ids);
      showSuccess(t.workloadContainerResourceGroupsSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel titleId="workload-container-rg-heading" title={t.workloadContainerResourceGroupsLabel}>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        {t.workloadContainerResourceGroupsHelp}
      </Typography>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}>
        <MultiSelectField
          id="workload-container-rg"
          label={t.workloadContainerResourceGroupsLabel}
          options={options}
          selected={selected}
          onChange={setSelected}
        />
        <Box>
          <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
            {t.workloadContainerResourceGroupsSave}
          </Button>
        </Box>
      </Box>
    </Panel>
  );
}
