// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Checkbox, Table, TableBody, TableCell, TableHead, TableRow } from '@mui/material';
import type { PortalServer, WorkloadImageImports } from '../api';
import { NO_STORAGE_SERVER } from './WorkloadImageImportPanel';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';

export type WorkloadImageStorageApi = Pick<
  PortalApi,
  'listStorageServers' | 'getStorageCatalog' | 'setStorageServerWorkloadImages'
>;

// The image storage servers of the Workload images view: each storage server
// the caller sees with its "workload images" toggle, the servers used by
// default, and the notice to choose one when the gateway has no default.
export function WorkloadImageStoragePanel({
  t,
  api,
  onChanged,
  imports,
}: Readonly<{
  t: Translation;
  api: WorkloadImageStorageApi;
  onChanged?: () => void;
  // The import state: its servers are the ones the gateway imports onto (the
  // backend's rule: marked, or the only storage server, with storage_images),
  // its problem says when there is no default. null while unknown.
  imports: WorkloadImageImports | null;
}>) {
  const { showError } = useToast();
  // The servers and the ones the caller may manage (the catalog's can_manage;
  // a catalog that cannot be read leaves the server read-only here).
  const { data, error, reload } = useResource(
    async () => {
      const list = (await api.listStorageServers()).data;
      const catalogs = await Promise.allSettled(list.map((s) => api.getStorageCatalog(s.id)));
      const manageable = new Set<string>();
      catalogs.forEach((c, i) => {
        if (c.status === 'fulfilled' && c.value.can_manage) manageable.add(list[i].id);
      });
      return { list, manageable };
    },
    [api, t],
    t,
  );
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const [busy, setBusy] = useState<string | null>(null);
  const servers = data?.list ?? [];
  const defaults = new Set((imports?.servers ?? []).map((s) => s.server_id));

  async function toggle(server: PortalServer, enabled: boolean) {
    setBusy(server.id);
    try {
      await api.setStorageServerWorkloadImages(server.id, enabled);
      await reload();
      onChanged?.();
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(null);
    }
  }

  // Nothing to choose from without a storage server the caller sees.
  if (data !== null && servers.length === 0) return null;

  return (
    <Panel
      titleId="workload-image-storage-heading"
      title={t.workloadImageStorageTitle}
      subtitle={t.workloadImageStorageIntro}
    >
      {imports?.problem === NO_STORAGE_SERVER && (
        <Alert severity="info" sx={{ mb: 2 }}>
          {t.workloadImageStorageChoose}
        </Alert>
      )}
      <Table size="small">
        <TableHead>
          <TableRow>
            <TableCell>{t.workloadImageStorageColServer}</TableCell>
            <TableCell>{t.workloadImageStorageColToggle}</TableCell>
            <TableCell>{t.workloadImageStorageColDefault}</TableCell>
          </TableRow>
        </TableHead>
        <TableBody>
          {servers.map((s) => (
            <TableRow key={s.id}>
              <TableCell>{s.name}</TableCell>
              <TableCell>
                <Checkbox
                  size="small"
                  checked={Boolean(s.storage_workload_images)}
                  disabled={busy !== null || !data?.manageable.has(s.id)}
                  onChange={(event) => void toggle(s, event.target.checked)}
                  slotProps={{ input: { 'aria-label': t.workloadImageStorageToggleLabel(s.name) } }}
                />
              </TableCell>
              <TableCell>
                {defaults.has(s.id) && (
                  <StatusChip status="active" label={t.workloadImageStorageDefault} />
                )}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </Panel>
  );
}
