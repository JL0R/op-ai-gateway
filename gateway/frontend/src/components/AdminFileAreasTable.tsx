// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
} from '@mui/material';
import EditIcon from '@mui/icons-material/Edit';
import HistoryIcon from '@mui/icons-material/History';
import LinkOffIcon from '@mui/icons-material/LinkOff';
import type { AdminFileArea } from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { formatDate, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { bytesToGibInput, gibToBytes } from './shared/quotaGiB';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';
import { AdminVolumeSnapshotsDialog } from './AdminVolumeSnapshotsDialog';

const scopeKeys: Record<string, MessageKey> = {
  all: 'filesAreaScopeAll',
  group: 'filesAreaScopeGroup',
  chat: 'filesAreaScopeChat',
  volume: 'filesAreaScopeVolume',
};

function scopeLabel(t: Translation, scope: string): string {
  const key = scopeKeys[scope];
  return key ? t[key] : scope;
}

export type AdminFileAreasApi = Pick<
  PortalApi,
  | 'listAdminAreas'
  | 'setAdminAreaQuota'
  | 'listAdminAreaSnapshots'
  | 'restoreAdminArea'
  | 'breakAdminAreaLease'
>;

// The owner kind of a workload volume area, the only kind with snapshot,
// restore and break-lease actions.
const OWNER_WORKLOAD = 'workload';
const SCOPE_VOLUME = 'volume';

// Every file area with its owner, storage server and usage, and a quota editor.
// The list carries no group or chat title and no file name, and shows none.
// A workload volume area also has its snapshots (restore, behind a
// confirmation) and a break-lease action (confirmed too).
export function AdminFileAreasTable({
  t,
  api,
}: Readonly<{ t: Translation; api: AdminFileAreasApi }>) {
  const { showError, showSuccess } = useToast();
  const { data, error, loading, reload } = useResource(() => api.listAdminAreas(), [api, t], t);
  const [editing, setEditing] = useState<AdminFileArea | null>(null);
  const [quotaInput, setQuotaInput] = useState('');
  const [busy, setBusy] = useState(false);
  const [snapshotsOf, setSnapshotsOf] = useState<AdminFileArea | null>(null);
  const [breaking, setBreaking] = useState<AdminFileArea | null>(null);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  const quotaBytes = gibToBytes(quotaInput);

  function open(row: AdminFileArea) {
    setEditing(row);
    setQuotaInput(bytesToGibInput(row.quota_bytes));
  }

  async function save() {
    if (!editing || quotaBytes === null) return;
    setBusy(true);
    try {
      await api.setAdminAreaQuota(editing.id, quotaBytes);
      showSuccess(t.filesAreaQuotaSaved);
      setEditing(null);
      reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function breakLease() {
    if (!breaking) return;
    setBusy(true);
    try {
      await api.breakAdminAreaLease(breaking.id);
      showSuccess(t.filesAreaBreakLeaseDone);
      setBreaking(null);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  const columns: ListColumn<AdminFileArea>[] = [
    {
      id: 'owner',
      label: t.filesAreaColOwner,
      value: (r) =>
        r.scope_ref ? `${r.owner_name || r.owner_id} · ${r.scope_ref}` : r.owner_name || r.owner_id,
    },
    {
      id: 'scope',
      label: t.filesAreaColScope,
      value: (r) => r.scope,
      filter: 'enum',
      enumLabel: (v) => scopeLabel(t, v),
      render: (r) => scopeLabel(t, r.scope),
    },
    {
      id: 'server',
      label: t.filesAreaColServer,
      value: (r) => r.storage_server_name || r.storage_server_id,
      filter: 'enum',
    },
    {
      id: 'used',
      label: t.filesAreaColUsed,
      value: (r) => String(r.used_bytes),
      render: (r) => formatBytes(r.used_bytes),
      numeric: true,
    },
    {
      id: 'quota',
      label: t.filesAreaColQuota,
      value: (r) => String(r.quota_bytes),
      render: (r) => (r.quota_bytes === 0 ? t.filesAreaUnlimited : formatBytes(r.quota_bytes)),
      numeric: true,
    },
    {
      id: 'deleted',
      label: t.filesAreaColDeleted,
      value: (r) => r.deleted_at ?? '',
      render: (r) => (r.deleted_at ? formatDate(r.deleted_at, '') : ''),
      defaultHidden: true,
    },
  ];

  return (
    <>
      <ListTable
        rows={data?.data ?? []}
        columns={columns}
        rowKey={(r) => r.id}
        labels={listTableLabels(t, { empty: t.filesAreasEmpty })}
        storageKey="adminFileAreas"
        loading={loading}
        actions={(row) => [
          {
            key: 'quota',
            label: t.filesAreaEditQuota,
            icon: <EditIcon fontSize="small" />,
            onClick: () => open(row),
          },
          ...(row.owner_kind === OWNER_WORKLOAD && row.scope === SCOPE_VOLUME && !row.deleted_at
            ? [
                {
                  key: 'snapshots',
                  label: t.filesAreaSnapshots,
                  icon: <HistoryIcon fontSize="small" />,
                  onClick: () => setSnapshotsOf(row),
                },
                {
                  key: 'break-lease',
                  label: t.filesAreaBreakLease,
                  icon: <LinkOffIcon fontSize="small" />,
                  onClick: () => setBreaking(row),
                },
              ]
            : []),
        ]}
      />
      {snapshotsOf && (
        <AdminVolumeSnapshotsDialog
          t={t}
          api={api}
          area={snapshotsOf}
          onClose={() => setSnapshotsOf(null)}
          onRestored={reload}
        />
      )}
      <Dialog open={breaking !== null} onClose={() => !busy && setBreaking(null)}>
        <DialogTitle>{t.filesAreaBreakLeaseTitle}</DialogTitle>
        <DialogContent>
          <DialogContentText>{t.filesAreaBreakLeaseText}</DialogContentText>
        </DialogContent>
        <DialogActions>
          <Button disabled={busy} onClick={() => setBreaking(null)}>
            {t.cancel}
          </Button>
          <Button
            variant="contained"
            color="warning"
            disabled={busy}
            onClick={() => void breakLease()}
          >
            {t.filesAreaBreakLeaseConfirm}
          </Button>
        </DialogActions>
      </Dialog>
      <Dialog open={editing !== null} onClose={() => setEditing(null)}>
        <DialogTitle>{t.filesAreaQuotaDialogTitle}</DialogTitle>
        <DialogContent sx={{ pt: 1 }}>
          <Field
            id="files-area-quota"
            label={t.filesQuotaLabel}
            value={quotaInput}
            onChange={(e) => setQuotaInput(e.target.value)}
            helperText={quotaBytes === null ? t.filesQuotaInvalid : t.filesQuotaNote}
            error={quotaBytes === null}
            margin="dense"
          />
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setEditing(null)}>{t.cancel}</Button>
          <Button variant="contained" disabled={busy || quotaBytes === null} onClick={save}>
            {t.save}
          </Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
