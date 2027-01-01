// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import { Alert, Box, Button, Tooltip, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import DeleteIcon from '@mui/icons-material/Delete';
import EditIcon from '@mui/icons-material/Edit';
import type { AgentTemplate, WorkloadContainerState } from '../api';
import type { BadgeStatus, PortalApi, Translation } from './shared/types';
import { isAgentsModuleDisabled } from './shared/agentsModule';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatPortalError } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useLatestFetch } from './shared/useLatestFetch';
import { useToast } from './shared/ToastProvider';
import {
  workloadContainerReasonKeys,
  workloadContainerStateHintKey,
  workloadContainerStateKeys,
  workloadInstanceCountText,
} from './shared/workloadContainerLabels';
import { AgentSessionsTable } from './AgentSessionsTable';
import { AgentTemplateEditor, type AgentTemplateEditorApi } from './AgentTemplateEditor';
import { AgentTemplateResourceGroupsSection } from './AgentTemplateResourceGroupsSection';
import { shortImageDigest } from './WorkloadContainersView';
import { WorkloadImageHintBadge, workloadImageOffer } from './WorkloadImageEditorSection';
import {
  WorkloadImageSwitchDialog,
  type WorkloadImageSwitchApi,
} from './WorkloadImageSwitchDialog';

export type AgentsApi = AgentTemplateEditorApi &
  Pick<
    PortalApi,
    | 'listAgentTemplates'
    | 'deleteAgentTemplate'
    | 'managedAgentSessions'
    | 'stopAgentSession'
    | 'resourceGroups'
    | 'setAgentTemplateResourceGroups'
  > &
  WorkloadImageSwitchApi;

type Mode = 'list' | 'create' | { edit: AgentTemplate };

function stateBadge(state: WorkloadContainerState): BadgeStatus {
  switch (state) {
    case 'running':
    case 'ready':
      return 'active';
    case 'stopped':
      return 'standby';
    case 'pulling':
    case 'starting':
    case 'stopping':
    case 'backoff':
    case 'agent_offline':
    case 'unknown':
      return 'watch';
    default:
      return 'error';
  }
}

// The agent templates page: the operator templates (personal=false: the Agents
// page of managers and admins) or the caller's own (personal=true: "My agents").
export function AgentsView({
  t,
  api,
  personal,
}: Readonly<{ t: Translation; api: AgentsApi; personal: boolean }>) {
  const { showSuccess, showError } = useToast();
  const load = useLatestFetch(() => api.listAgentTemplates(), [api]);
  const templates = (load.data ?? []).filter((x) => x.personal === personal);
  const moduleOff = load.status === 'error' && isAgentsModuleDisabled(load.error);
  useEffect(() => {
    if (load.status === 'error' && !moduleOff) showError(formatPortalError(load.error, t));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [load.status, load.error]);

  const [mode, setMode] = useState<Mode>('list');
  // Remounts the form on every open and when a created template turns the create
  // form into its edit form.
  const [formKey, setFormKey] = useState(0);
  const openForm = (next: Mode) => {
    setFormKey((k) => k + 1);
    setMode(next);
  };
  const [confirmingDelete, setConfirmingDelete] = useState<AgentTemplate | null>(null);
  const [switching, setSwitching] = useState<AgentTemplate | null>(null);
  const switchOffer = workloadImageOffer(switching?.container);
  const editingId = typeof mode === 'object' ? mode.edit.id : '';
  const loadSessions = useCallback(
    () => api.managedAgentSessions().then((all) => all.filter((s) => s.template_id === editingId)),
    [api, editingId],
  );

  const title = personal ? t.myAgents : t.agentsAdminTitle;
  const intro = personal ? t.myAgentsIntro : t.agentsAdminIntro;

  async function remove(row: AgentTemplate) {
    try {
      await api.deleteAgentTemplate(row.id);
      setConfirmingDelete(null);
      showSuccess(t.agentTemplateDeleted);
      load.reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  const columns: ListColumn<AgentTemplate>[] = [
    { id: 'name', label: t.agentTemplateNameLabel, value: (r) => r.name },
    {
      id: 'slug',
      label: t.agentTemplateSlugLabel,
      value: (r) => r.slug,
      render: (r) => <Box sx={{ fontFamily: 'monospace' }}>{`/acp/${r.slug}`}</Box>,
    },
    {
      id: 'server',
      label: t.workloadContainerServerLabel,
      value: (r) => r.container?.server_name ?? '',
      filter: 'enum',
    },
    {
      id: 'image',
      label: t.workloadContainerImageLabel,
      value: (r) => r.container?.image ?? '',
      render: (r) =>
        r.container ? (
          <>
            <Tooltip title={r.container.image}>
              <Box component="span" sx={{ fontFamily: 'monospace' }}>
                {shortImageDigest(r.container.image)}
              </Box>
            </Tooltip>
            <WorkloadImageHintBadge
              t={t}
              fields={r.container}
              definitionName={r.name}
              onSwitch={() => setSwitching(r)}
            />
          </>
        ) : null,
    },
    {
      id: 'state',
      label: t.workloadContainerStateLabel,
      value: (r) => r.state,
      filter: 'enum',
      enumLabel: (v) => {
        const keys = workloadContainerStateKeys[v as WorkloadContainerState];
        return keys ? t[keys.label] : v;
      },
      render: (r) => {
        const keys = workloadContainerStateKeys[r.state] ?? workloadContainerStateKeys.unknown;
        const instanceCount = workloadInstanceCountText(t, r.state, r.instances_running);
        const reasonKey = r.reason ? workloadContainerReasonKeys[r.reason] : undefined;
        return (
          <Box data-testid={`agent-state-${r.id}`}>
            <Tooltip
              title={t[workloadContainerStateHintKey(r.state, r.container?.effective_isolation)]}
            >
              <span>
                <StatusChip status={stateBadge(r.state)} label={t[keys.label]} />
              </span>
            </Tooltip>
            {instanceCount !== null && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {instanceCount}
              </Typography>
            )}
            {r.state === 'agent_unsupported' && (
              <Typography variant="caption" color="warning.main" sx={{ display: 'block' }}>
                {t.agentTemplateUnsupported}
              </Typography>
            )}
            {r.reason && r.state !== 'agent_unsupported' && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {reasonKey ? t[reasonKey] : t.workloadReasonUnknown(r.reason)}
              </Typography>
            )}
          </Box>
        );
      },
    },
    {
      id: 'maxSessions',
      label: t.agentTemplateMaxSessionsLabel,
      value: (r) => String(r.max_sessions),
      numeric: true,
    },
    {
      id: 'groups',
      label: t.mcpServerGroupsLabel,
      value: (r) => String(r.resource_group_ids.length),
      numeric: true,
      defaultHidden: personal,
    },
  ];

  const rowActions = (row: AgentTemplate) => [
    {
      key: 'edit',
      label: t.agentTemplateEdit,
      icon: <EditIcon fontSize="small" />,
      onClick: () => openForm({ edit: row }),
    },
    {
      key: 'delete',
      label: t.agentTemplateDelete,
      color: 'error' as const,
      icon: <DeleteIcon fontSize="small" />,
      onClick: () => setConfirmingDelete(row),
    },
  ];

  if (moduleOff) {
    return (
      <>
        <PageTitle title={title} subtitle={intro} />
        <Alert severity="info" data-testid="agents-module-disabled">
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
        <Panel
          titleId="agent-template-form-heading"
          title={editing ? t.agentTemplateEditTitle : t.agentTemplateCreate}
        >
          <AgentTemplateEditor
            key={`${formKey}:${editing?.id ?? ''}`}
            t={t}
            api={api}
            template={editing}
            personal={personal}
            onCreated={(created) => {
              showSuccess(t.agentTemplateSaved);
              openForm({ edit: created });
            }}
            onDone={() => {
              showSuccess(t.agentTemplateSaved);
              backToList();
            }}
            onCancel={backToList}
            onSwitched={backToList}
          />
        </Panel>
        {/* Only a saved template has resource-group links and sessions. */}
        {editing && (
          <>
            {!personal && (
              <Box sx={{ mt: 3 }}>
                <AgentTemplateResourceGroupsSection
                  key={editing.id}
                  t={t}
                  api={api}
                  template={editing}
                />
              </Box>
            )}
            <Box sx={{ mt: 3 }}>
              <Panel titleId="agent-template-sessions-heading" title={t.agentTemplateSessionsTitle}>
                <AgentSessionsTable
                  key={editing.id}
                  t={t}
                  load={loadSessions}
                  storageKey="op.agentTemplateSessions"
                  note={t.agentTemplateSessionsNote}
                  empty={t.agentTemplateSessionsEmpty}
                  onForceStop={(s) => api.stopAgentSession(s.id)}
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
      <PageTitle title={title} subtitle={intro} />
      <Panel
        titleId="agent-templates-heading"
        title={t.agentTemplatesListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<AddIcon />}
            type="button"
            onClick={() => openForm('create')}
          >
            {t.agentTemplateCreate}
          </Button>
        }
      >
        <ListTable
          rows={templates}
          columns={columns}
          rowKey={(r) => r.id}
          actions={rowActions}
          storageKey={personal ? 'op.myAgents' : 'op.agentTemplates'}
          labels={listTableLabels(t, { empty: t.agentTemplatesEmpty })}
          loading={load.status === 'loading' && load.data === null}
        />
        <ConfirmDialog
          open={confirmingDelete !== null}
          title={t.agentTemplateDeleteConfirm}
          body={
            confirmingDelete
              ? `${confirmingDelete.name} (${confirmingDelete.slug}). ${t.agentTemplateDeleteNote}`
              : ''
          }
          confirmLabel={t.agentTemplateDelete}
          cancelLabel={t.cancel}
          onConfirm={() => {
            if (confirmingDelete) void remove(confirmingDelete);
          }}
          onCancel={() => setConfirmingDelete(null)}
        />
      </Panel>
      {switching && switchOffer && (
        <WorkloadImageSwitchDialog
          open
          onClose={() => setSwitching(null)}
          onDone={() => load.reload()}
          t={t}
          api={api}
          name={switchOffer.name}
          toVersion={switchOffer.version}
          definitionIds={[switching.container_id]}
          definitionName={switching.name}
          offerAutoUpdate={switchOffer.move}
        />
      )}
    </>
  );
}
