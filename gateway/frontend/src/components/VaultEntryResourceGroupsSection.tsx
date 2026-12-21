// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import type { VaultEntry } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { MultiSelectField } from './shared/MultiSelectField';
import { Panel } from './shared/Panel';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';

// The resource groups a shared vault entry is linked into: whoever is provisioned in a
// linked group may use it. A full replace of the linked set, edited locally until Save.
export function VaultEntryResourceGroupsSection({
  t,
  api,
  entry,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'resourceGroups' | 'setVaultEntryResourceGroups'>;
  entry: VaultEntry;
}>) {
  const { showError, showSuccess } = useToast();
  const load = useLatestFetch(() => api.resourceGroups().then((r) => r.data), [api]);
  const groups = load.status === 'error' ? [] : (load.data ?? []);
  const [selected, setSelected] = useState<string[]>(entry.resource_group_ids);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    setSelected(entry.resource_group_ids);
  }, [entry.id, entry.resource_group_ids]);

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
      const updated = await api.setVaultEntryResourceGroups(entry.id, selected);
      setSelected(updated.resource_group_ids);
      showSuccess(t.vaultResourceGroupsSaved);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel titleId="vault-entry-rg-heading" title={t.vaultResourceGroupsLabel}>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        {t.vaultResourceGroupsHelp}
      </Typography>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}>
        <MultiSelectField
          id="vault-entry-rg"
          label={t.vaultResourceGroupsLabel}
          options={options}
          selected={selected}
          onChange={setSelected}
        />
        <Box>
          <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
            {t.vaultResourceGroupsSave}
          </Button>
        </Box>
      </Box>
    </Panel>
  );
}
