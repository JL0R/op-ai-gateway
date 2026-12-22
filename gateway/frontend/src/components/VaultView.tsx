// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import { Alert, Box, Button } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import DeleteIcon from '@mui/icons-material/Delete';
import EditIcon from '@mui/icons-material/Edit';
import type { VaultEntry } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { isAgentsModuleDisabled } from './shared/agentsModule';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatPortalError } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';
import { VaultAccessLogTable } from './VaultAccessLogTable';
import { VaultEntryEditor, type VaultEntryEditorApi } from './VaultEntryEditor';
import { VaultEntryResourceGroupsSection } from './VaultEntryResourceGroupsSection';

export type VaultApi = VaultEntryEditorApi &
  Pick<
    PortalApi,
    | 'listVaultEntries'
    | 'deleteVaultEntry'
    | 'vaultEntryLog'
    | 'resourceGroups'
    | 'setVaultEntryResourceGroups'
  >;

type Mode = 'list' | 'create' | { edit: VaultEntry };

export function vaultKindLabel(t: Translation, kind: string): string {
  switch (kind) {
    case 'git':
      return t.vaultKindGit;
    case 'http':
      return t.vaultKindHttp;
    case 'secret':
      return t.vaultKindSecret;
    default:
      return kind;
  }
}

// What an entry targets, for the list: a git entry's host, an http entry's base URL,
// nothing for a secret.
export function vaultTarget(r: VaultEntry): string {
  if (r.kind === 'git') return r.host;
  if (r.kind === 'http') return r.base_url;
  return '';
}

// The release column's sort/filter value: off, on (on demand) or the env name.
export function vaultReleaseValue(r: VaultEntry): string {
  if (!r.release_allowed) return 'off';
  return r.release_env || 'on';
}

// The vault page: the caller's personal entries (My account) or, with shared, the
// shared entries of the system admins.
export function VaultView({
  t,
  api,
  shared,
  systemAdminMode,
}: Readonly<{
  t: Translation;
  api: VaultApi;
  shared: boolean;
  systemAdminMode: boolean;
}>) {
  const { showSuccess, showError } = useToast();
  const load = useLatestFetch(() => api.listVaultEntries(shared), [api, shared]);
  const entries = load.data ?? [];
  const moduleOff = load.status === 'error' && isAgentsModuleDisabled(load.error);
  useEffect(() => {
    if (load.status === 'error' && !moduleOff) showError(formatPortalError(load.error, t));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [load.status, load.error]);

  const [mode, setMode] = useState<Mode>('list');
  const [formKey, setFormKey] = useState(0);
  const openForm = (next: Mode) => {
    setFormKey((k) => k + 1);
    setMode(next);
  };
  const [confirmingDelete, setConfirmingDelete] = useState<VaultEntry | null>(null);
  const editingId = typeof mode === 'object' ? mode.edit.id : '';
  const loadLog = useCallback(
    () => api.vaultEntryLog(shared, editingId, 100),
    [api, shared, editingId],
  );

  const title = shared ? t.vaultSharedTitle : t.vaultTitle;
  const intro = shared ? t.vaultSharedIntro : t.vaultIntro;

  async function remove(row: VaultEntry) {
    try {
      await api.deleteVaultEntry(shared, row.id);
      setConfirmingDelete(null);
      showSuccess(t.vaultDeleted);
      load.reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  const columns: ListColumn<VaultEntry>[] = [
    { id: 'name', label: t.vaultNameLabel, value: (r) => r.name },
    {
      id: 'kind',
      label: t.vaultKindLabel,
      value: (r) => r.kind,
      filter: 'enum',
      enumLabel: (v) => vaultKindLabel(t, v),
      render: (r) => vaultKindLabel(t, r.kind),
    },
    {
      id: 'target',
      label: t.vaultTargetLabel,
      value: vaultTarget,
    },
    {
      id: 'value',
      label: t.vaultValueLabel,
      value: (r) => (r.value_set ? 'set' : 'unset'),
      render: (r) => (r.value_set ? t.vaultValueSet : t.vaultValueNotSet),
    },
    {
      id: 'release',
      label: t.vaultReleaseColumn,
      value: vaultReleaseValue,
      render: (r) =>
        r.release_allowed ? r.release_env || t.vaultReleaseOnDemand : t.vaultReleaseOff,
    },
    {
      id: 'agents',
      label: t.vaultGrantsTitle,
      value: (r) => String(r.agent_template_ids.length),
      numeric: true,
    },
    ...(shared
      ? [
          {
            id: 'groups',
            label: t.mcpServerGroupsLabel,
            value: (r: VaultEntry) => String(r.resource_group_ids.length),
            numeric: true,
          } satisfies ListColumn<VaultEntry>,
        ]
      : []),
  ];

  const rowActions = (row: VaultEntry) => [
    {
      key: 'edit',
      label: t.vaultEdit,
      icon: <EditIcon fontSize="small" />,
      onClick: () => openForm({ edit: row }),
    },
    {
      key: 'delete',
      label: t.vaultDelete,
      color: 'error' as const,
      icon: <DeleteIcon fontSize="small" />,
      onClick: () => setConfirmingDelete(row),
    },
  ];

  if (moduleOff) {
    return (
      <>
        <PageTitle title={title} subtitle={intro} />
        <Alert severity="info" data-testid="vault-module-disabled">
          {t.agentsModuleDisabledHint}
        </Alert>
      </>
    );
  }

  if (mode !== 'list') {
    const editing = mode === 'create' ? null : mode.edit;
    const backToList = () => {
      setMode('list');
      load.reload();
    };
    return (
      <>
        <PageTitle title={title} subtitle={intro} />
        <Panel titleId="vault-form-heading" title={editing ? t.vaultEditTitle : t.vaultCreate}>
          <VaultEntryEditor
            key={`${formKey}:${editing?.id ?? ''}`}
            t={t}
            api={api}
            entry={editing}
            shared={shared}
            systemAdminMode={systemAdminMode}
            onCreated={(created) => {
              showSuccess(t.vaultSaved);
              openForm({ edit: created });
            }}
            onDone={() => {
              showSuccess(t.vaultSaved);
              backToList();
            }}
            onCancel={backToList}
          />
        </Panel>
        {editing && (
          <>
            {shared && (
              <Box sx={{ mt: 3 }}>
                <VaultEntryResourceGroupsSection key={editing.id} t={t} api={api} entry={editing} />
              </Box>
            )}
            <Box sx={{ mt: 3 }}>
              <Panel titleId="vault-log-heading" title={t.vaultLogTitle}>
                <VaultAccessLogTable key={editing.id} t={t} load={loadLog} />
              </Panel>
            </Box>
          </>
        )}
      </>
    );
  }

  return (
    <>
      <PageTitle title={title} subtitle={intro} />
      <Panel
        titleId="vault-heading"
        title={t.vaultListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<AddIcon />}
            type="button"
            onClick={() => openForm('create')}
          >
            {t.vaultCreate}
          </Button>
        }
      >
        <ListTable
          rows={entries}
          columns={columns}
          rowKey={(r) => r.id}
          actions={rowActions}
          storageKey={shared ? 'op.vaultShared' : 'op.vault'}
          labels={listTableLabels(t, { empty: t.vaultEmpty })}
          loading={load.status === 'loading' && load.data === null}
        />
        <ConfirmDialog
          open={confirmingDelete !== null}
          title={t.vaultDeleteConfirm}
          body={confirmingDelete ? `${confirmingDelete.name}. ${t.vaultDeleteNote}` : ''}
          confirmLabel={t.vaultDelete}
          cancelLabel={t.cancel}
          onConfirm={() => {
            if (confirmingDelete) void remove(confirmingDelete);
          }}
          onCancel={() => setConfirmingDelete(null)}
        />
      </Panel>
    </>
  );
}
