// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Checkbox, Table, TableBody, TableCell, TableHead, TableRow } from '@mui/material';
import type { PortalServer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';

export type WorkloadImageStorageApi = Pick<
  PortalApi,
  'listStorageServers' | 'setStorageServerWorkloadImages'
>;

// The storage servers the reference images go to by default, by the backend's
// rule (imageStorageServers): the servers marked as image storage servers, or,
// with none marked, the only storage server there is.
export function defaultImageStorageServers(servers: PortalServer[]): PortalServer[] {
  const marked = servers.filter((s) => s.storage_workload_images);
  if (marked.length > 0) return marked;
  return servers.length === 1 ? servers : [];
}

// The image storage servers of the Workload images view: each storage server
// the caller sees with its "workload images" toggle, the servers used by
// default, and the notice to choose one when the gateway has no default.
export function WorkloadImageStoragePanel({
  t,
  api,
  onChanged,
}: Readonly<{ t: Translation; api: WorkloadImageStorageApi; onChanged?: () => void }>) {
  const { showError } = useToast();
  const { data, error, reload } = useResource(
    async () => (await api.listStorageServers()).data,
    [api, t],
    t,
  );
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const [busy, setBusy] = useState<string | null>(null);
  const servers = data ?? [];
  const defaults = new Set(defaultImageStorageServers(servers).map((s) => s.id));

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
      {data !== null && defaults.size === 0 && (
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
                  disabled={busy !== null}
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
