// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import { Box, Button, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import DeleteIcon from '@mui/icons-material/Delete';
import EditIcon from '@mui/icons-material/Edit';
import FactCheckIcon from '@mui/icons-material/FactCheck';
import type { McpServer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatDate, formatPortalError } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { mcpKindLabel, mcpTestErrorLabel } from './shared/mcpLabels';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import type { RowAction } from './shared/RowActionsMenu';
import { StatusChip } from './shared/StatusChip';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import { McpCallsTable } from './McpCallsTable';
import { McpServerEditor, type McpServerEditorApi } from './McpServerEditor';
import { McpServerResourceGroupsSection } from './McpServerResourceGroupsSection';
import { McpSigningKeysPanel, type McpSigningKeysApi } from './McpSigningKeysPanel';

export type McpServersApi = McpServerEditorApi &
  McpSigningKeysApi &
  Pick<
    PortalApi,
    | 'listMcpServers'
    | 'deleteMcpServer'
    | 'mcpServerCalls'
    | 'resourceGroups'
    | 'setMcpServerResourceGroups'
  >;

type Mode = 'list' | 'create' | { edit: McpServer };

// The MCP servers admin page: the instance list with its row actions, the
// create/edit form, the resource-group links and the recent calls.
export function McpServersView({
  t,
  api,
  isAdmin = true,
}: Readonly<{
  t: Translation;
  api: McpServersApi;
  // Admins also manage the built-in servers and the signing keys; a holder of
  // the workload right sees and creates container servers only.
  isAdmin?: boolean;
}>) {
  const { showSuccess, showError } = useToast();
  const { data, error, reload, loading } = useResource(() => api.listMcpServers(), [api, t], t);
  const servers = data ?? [];
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  const [mode, setMode] = useState<Mode>('list');
  // Remounts the form on every open and when a created server turns the create
  // form into its edit form.
  const [formKey, setFormKey] = useState(0);
  const openForm = (next: Mode) => {
    setFormKey((k) => k + 1);
    setMode(next);
  };
  const [confirmingDelete, setConfirmingDelete] = useState<McpServer | null>(null);
  const editingId = typeof mode === 'object' ? mode.edit.id : '';
  const loadCalls = useCallback(() => api.mcpServerCalls(editingId), [api, editingId]);

  async function remove(row: McpServer) {
    try {
      await api.deleteMcpServer(row.id);
      setConfirmingDelete(null);
      showSuccess(t.mcpServerDeleted);
      await reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  // The list-row test runs the stored settings.
  async function testRow(row: McpServer) {
    try {
      const result = await api.testMcpServer(row.id);
      if (result.ok) showSuccess(t.mcpTestOk);
      else showError(t.mcpTestFailed(mcpTestErrorLabel(t, result.error_code)));
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  const columns: ListColumn<McpServer>[] = [
    { id: 'name', label: t.mcpServerNameLabel, value: (r) => r.name },
    {
      id: 'slug',
      label: t.mcpServerSlugLabel,
      value: (r) => r.slug,
      render: (r) => <Box sx={{ fontFamily: 'monospace' }}>{r.slug}</Box>,
    },
    {
      id: 'kind',
      label: t.mcpServerKindLabel,
      value: (r) => r.kind,
      filter: 'enum',
      enumLabel: (v) => mcpKindLabel(t, v),
      render: (r) => mcpKindLabel(t, r.kind),
    },
    {
      id: 'enabled',
      label: t.mcpServerEnabledLabel,
      value: (r) => (r.enabled ? 'on' : 'off'),
      filter: 'enum',
      enumLabel: (v) => (v === 'on' ? t.statusActive : t.statusDisabled),
      render: (r) => (
        <StatusChip
          status={r.enabled ? 'active' : 'disabled'}
          label={r.enabled ? t.statusActive : t.statusDisabled}
        />
      ),
    },
    {
      id: 'notes',
      label: t.mcpServerNotesLabel,
      value: (r) =>
        r.kind === 'builtin_web_search' && r.settings.provider === 'duckduckgo'
          ? t.mcpDuckDuckGoListNote
          : '',
      render: (r) =>
        r.kind === 'builtin_web_search' && r.settings.provider === 'duckduckgo' ? (
          <Box data-testid={`mcp-ddg-note-${r.id}`}>
            <Typography variant="caption" color="warning.main" sx={{ display: 'block' }}>
              {t.mcpDuckDuckGoListNote}
            </Typography>
            {r.provider_blocked_at && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {t.mcpProviderBlockedAt(formatDate(r.provider_blocked_at, r.provider_blocked_at))}
              </Typography>
            )}
          </Box>
        ) : null,
    },
    {
      id: 'groups',
      label: t.mcpServerGroupsLabel,
      value: (r) => String(r.resource_group_ids.length),
      numeric: true,
    },
  ];

  const rowActions = (row: McpServer): RowAction[] => [
    {
      key: 'edit',
      label: t.mcpServerEdit,
      icon: <EditIcon fontSize="small" />,
      onClick: () => openForm({ edit: row }),
    },
    ...(row.kind === 'builtin_web_search'
      ? [
          {
            key: 'test',
            label: t.mcpTestButton,
            icon: <FactCheckIcon fontSize="small" />,
            onClick: () => void testRow(row),
          },
        ]
      : []),
    {
      key: 'delete',
      label: t.mcpServerDelete,
      color: 'error',
      icon: <DeleteIcon fontSize="small" />,
      onClick: () => setConfirmingDelete(row),
    },
  ];

  if (mode !== 'list') {
    const editing = mode === 'create' ? null : mode.edit;
    return (
      <>
        <PageTitle title={t.mcpServers} subtitle={t.mcpServersIntro} />
        <Panel
          titleId="mcp-server-form-heading"
          title={editing ? t.mcpServerEditTitle : t.mcpServerCreate}
        >
          <McpServerEditor
            key={`${formKey}:${editing?.id ?? ''}`}
            t={t}
            api={api}
            server={editing}
            isAdmin={isAdmin}
            onCreated={(created) => {
              showSuccess(t.mcpServerSaved);
              setFormKey((k) => k + 1);
              setMode({ edit: created });
            }}
            onDone={() => {
              showSuccess(t.mcpServerSaved);
              setMode('list');
              void reload();
            }}
            onCancel={() => {
              setMode('list');
              void reload();
            }}
          />
        </Panel>
        {/* Only a saved server has resource-group links and calls. */}
        {editing && (
          <>
            <Box sx={{ mt: 3 }}>
              <McpServerResourceGroupsSection
                key={editing.id}
                t={t}
                api={api}
                server={editing}
                readOnly={!isAdmin}
              />
            </Box>
            <Box sx={{ mt: 3 }}>
              <Panel titleId="mcp-server-calls-heading" title={t.mcpCallsTitle}>
                <McpCallsTable
                  key={editing.id}
                  t={t}
                  load={loadCalls}
                  storageKey="op.mcpServerCalls"
                  showServer={false}
                />
              </Panel>
            </Box>
          </>
        )}
      </>
    );
  }

  return (
    <>
      <PageTitle title={t.mcpServers} subtitle={t.mcpServersIntro} />
      <Panel
        titleId="mcp-servers-heading"
        title={t.mcpServersListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<AddIcon />}
            type="button"
            onClick={() => openForm('create')}
          >
            {t.mcpServerCreate}
          </Button>
        }
      >
        <ListTable
          rows={servers}
          columns={columns}
          rowKey={(r) => r.id}
          actions={rowActions}
          storageKey="op.mcpServers"
          labels={listTableLabels(t, { empty: t.mcpServersEmpty })}
          loading={loading && data === null}
        />
        <ConfirmDialog
          open={confirmingDelete !== null}
          title={t.mcpServerDeleteConfirm}
          body={
            confirmingDelete
              ? `${confirmingDelete.name} (${confirmingDelete.slug}). ${t.mcpServerDeleteNote}`
              : ''
          }
          confirmLabel={t.mcpServerDelete}
          cancelLabel={t.cancel}
          onConfirm={() => {
            if (confirmingDelete) void remove(confirmingDelete);
          }}
          onCancel={() => setConfirmingDelete(null)}
        />
      </Panel>
      {isAdmin && (
        <Box sx={{ mt: 3 }}>
          <McpSigningKeysPanel t={t} api={api} />
        </Box>
      )}
    </>
  );
}
