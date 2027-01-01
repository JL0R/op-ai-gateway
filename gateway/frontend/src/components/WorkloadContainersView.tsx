// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState, type ReactNode } from 'react';
import { Box, Button, Chip, Tooltip, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import ArticleIcon from '@mui/icons-material/Article';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import DeleteIcon from '@mui/icons-material/Delete';
import EditIcon from '@mui/icons-material/Edit';
import PlayArrowIcon from '@mui/icons-material/PlayArrow';
import RestartAltIcon from '@mui/icons-material/RestartAlt';
import StopIcon from '@mui/icons-material/Stop';
import type { WorkloadContainer, WorkloadContainerMode, WorkloadContainerState } from '../api';
import type { BadgeStatus, PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { formatPortalError } from './shared/format';
import { IconAction } from './shared/IconAction';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import type { RowAction } from './shared/RowActionsMenu';
import { StatusChip } from './shared/StatusChip';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import {
  workloadContainerReasonKeys,
  workloadContainerStateHintKey,
  workloadContainerStateKeys,
  workloadInstanceCountText,
} from './shared/workloadContainerLabels';
import {
  WorkloadContainerEditor,
  type WorkloadContainerEditorApi,
} from './WorkloadContainerEditor';
import { WorkloadContainerEnergy } from './WorkloadContainerEnergy';
import { WorkloadContainerResourceGroupsSection } from './WorkloadContainerResourceGroupsSection';
import { WorkloadImageHintBadge, workloadImageOffer } from './WorkloadImageEditorSection';
import { WorkloadImageSwitchDialog } from './WorkloadImageSwitchDialog';

export type WorkloadContainersApi = WorkloadContainerEditorApi &
  Pick<
    PortalApi,
    | 'listWorkloadContainers'
    | 'deleteWorkloadContainer'
    | 'startWorkloadContainer'
    | 'stopWorkloadContainer'
    | 'resetWorkloadContainer'
    | 'connectBinaries'
    | 'resourceGroups'
    | 'setWorkloadContainerResourceGroups'
    | 'workloadContainerEnergy'
  >;

type Mode = 'list' | 'create' | { edit: WorkloadContainer };

const DEFAULT_POLL_MS = 10_000;

// The first 12 hex digits of the image's sha256 digest (Docker's short id);
// the whole reference when it carries no digest.
export function shortImageDigest(image: string): string {
  const m = /@sha256:([0-9a-f]{12})/.exec(image);
  return m ? m[1] : image;
}

// url without its trailing slashes ('https://gw.example/' -> 'https://gw.example').
export function trimTrailingSlashes(url: string): string {
  let end = url.length;
  while (end > 0 && url[end - 1] === '/') end--;
  return url.slice(0, end);
}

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

function modeLabel(t: Translation, mode: WorkloadContainerMode): string {
  switch (mode) {
    case 'on_demand':
      return t.workloadContainerModeOnDemand;
    case 'pinned':
      return t.workloadContainerModePinned;
    case 'manual':
      return t.workloadContainerModeManual;
  }
}

function reasonText(t: Translation, reason: string): string {
  const key = workloadContainerReasonKeys[reason];
  return key ? t[key] : t.workloadReasonUnknown(reason);
}

// A container-level sync code (the agent's, for its own volumes): a known one
// has its caption, an unknown one shows the area sync label.
function syncText(t: Translation, sync: string): string {
  return sync === 'sync.final_push_failed'
    ? t.workloadContainerSyncFinalPushFailed
    : t.agentSyncErrorLabel(sync);
}

// The caption of a volume_leased start's lease holder: a visible server
// (whose final push is pending), an admin restore, or a neutral holder (a
// server the caller may not see, or an unknown one, shown by its raw id to a
// system admin). Nothing when the agent named no holder.
function leaseHolderText(t: Translation, row: WorkloadContainer): string {
  switch (row.lease_holder_kind) {
    case 'server':
      return row.lease_holder_server_name
        ? t.workloadContainerVolumeLeasedBy(row.lease_holder_server_name)
        : t.workloadContainerVolumeLeasedByOther;
    case 'restore':
      return t.workloadContainerVolumeLeasedByRestore;
    case 'other':
      return row.lease_holder_server_name
        ? t.workloadContainerVolumeLeasedByUnknown(row.lease_holder_server_name)
        : t.workloadContainerVolumeLeasedByOther;
    default:
      return '';
  }
}

// The container's public address: the gateway root (the configured public
// gateway URL, else this page's origin) plus /containers/<slug>/.
function containerUrl(base: string, row: WorkloadContainer): string {
  return row.url_path ? `${base}${row.url_path}` : '';
}

// Docker containers defined in the portal and run on workload servers: the list
// with state, image and URL, the row actions, and the create/edit form.
// `renderLogs` is the slot of the container log panel; the logs action shows
// only when it is set.
export function WorkloadContainersView({
  t,
  api,
  renderLogs,
  pollIntervalMs = DEFAULT_POLL_MS,
}: Readonly<{
  t: Translation;
  api: WorkloadContainersApi;
  renderLogs?: (container: WorkloadContainer, onClose: () => void) => ReactNode;
  // List refresh cadence (ms) while the list shows; 0 turns polling off.
  pollIntervalMs?: number;
}>) {
  const { showSuccess, showError } = useToast();
  const { data, error, reload, loading } = useResource(
    () => api.listWorkloadContainers(),
    [api, t],
    t,
  );
  const containers = data ?? [];
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  const [mode, setMode] = useState<Mode>('list');
  // Remounts the form on every open, but not when a created container turns
  // the open create form into its edit form.
  const [formKey, setFormKey] = useState(0);
  const openForm = (next: Mode) => {
    setFormKey((k) => k + 1);
    setMode(next);
  };
  // The public gateway root the connect manifest reports (the same source the
  // connect-apps page uses); this page's origin until it arrives or without it.
  const [gatewayBase, setGatewayBase] = useState(window.location.origin);
  useEffect(() => {
    let live = true;
    api.connectBinaries().then(
      (m) => {
        if (live && m.gateway_url) setGatewayBase(trimTrailingSlashes(m.gateway_url));
      },
      () => {
        // Keep the page origin.
      },
    );
    return () => {
      live = false;
    };
  }, [api]);
  const [confirmingDelete, setConfirmingDelete] = useState<WorkloadContainer | null>(null);
  const [logsFor, setLogsFor] = useState<WorkloadContainer | null>(null);
  const [switching, setSwitching] = useState<WorkloadContainer | null>(null);
  const switchOffer = workloadImageOffer(switching ?? undefined);

  useEffect(() => {
    if (mode !== 'list' || pollIntervalMs <= 0) return;
    const id = window.setInterval(() => void reload(), pollIntervalMs);
    return () => window.clearInterval(id);
  }, [mode, pollIntervalMs, reload]);

  async function runAction(action: (id: string) => Promise<unknown>, row: WorkloadContainer) {
    try {
      await action(row.id);
      showSuccess(t.workloadContainerActionDone);
    } catch (err) {
      showError(formatPortalError(err, t));
    }
    await reload();
  }

  async function remove(row: WorkloadContainer) {
    try {
      await api.deleteWorkloadContainer(row.id);
      setConfirmingDelete(null);
      if (logsFor?.id === row.id) setLogsFor(null);
      showSuccess(t.workloadContainerDeleted);
      await reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    }
  }

  async function copyUrl(url: string) {
    try {
      await navigator.clipboard.writeText(url);
      showSuccess(t.copied);
    } catch {
      // No clipboard access (insecure context): the URL stays visible to copy by hand.
    }
  }

  const columns: ListColumn<WorkloadContainer>[] = [
    { id: 'name', label: t.workloadContainerNameLabel, value: (r) => r.name },
    {
      id: 'slug',
      label: t.workloadContainerSlugLabel,
      value: (r) => r.slug,
      render: (r) => <Box sx={{ fontFamily: 'monospace' }}>{r.slug}</Box>,
    },
    {
      id: 'server',
      label: t.workloadContainerServerLabel,
      value: (r) => r.server_name,
      filter: 'enum',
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
        return (
          <Box>
            <Tooltip title={t[workloadContainerStateHintKey(r.state, r.effective_isolation)]}>
              <span>
                <StatusChip status={stateBadge(r.state)} label={t[keys.label]} />
              </span>
            </Tooltip>
            {r.effective_isolation === 'vm' && (
              <Tooltip title={t.workloadContainerVmBadgeHint}>
                <Chip
                  size="small"
                  variant="outlined"
                  label={t.workloadContainerVmBadge}
                  data-testid="workload-container-vm-badge"
                  sx={{ ml: 0.5 }}
                />
              </Tooltip>
            )}
            {instanceCount !== null && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {instanceCount}
              </Typography>
            )}
            {r.reason && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {reasonText(t, r.reason)}
              </Typography>
            )}
            {r.sync && (
              <Typography variant="caption" color="warning.main" sx={{ display: 'block' }}>
                {syncText(t, r.sync)}
              </Typography>
            )}
            {r.reason === 'volume_leased' && leaseHolderText(t, r) && (
              <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                {leaseHolderText(t, r)}
              </Typography>
            )}
          </Box>
        );
      },
    },
    {
      id: 'mode',
      label: t.workloadContainerModeLabel,
      value: (r) => r.mode,
      filter: 'enum',
      enumLabel: (v) => modeLabel(t, v as WorkloadContainerMode),
      render: (r) => modeLabel(t, r.mode),
    },
    {
      id: 'image',
      label: t.workloadContainerImageLabel,
      value: (r) => r.image,
      render: (r) => (
        <>
          <Tooltip title={r.image}>
            <Box component="span" sx={{ fontFamily: 'monospace' }}>
              {shortImageDigest(r.image)}
            </Box>
          </Tooltip>
          <WorkloadImageHintBadge
            t={t}
            fields={r}
            definitionName={r.name}
            onSwitch={() => setSwitching(r)}
          />
        </>
      ),
    },
    {
      id: 'url',
      label: t.workloadContainerUrlLabel,
      value: (r) => containerUrl(gatewayBase, r),
      sortable: false,
      render: (r) => {
        const url = containerUrl(gatewayBase, r);
        if (!url) return null;
        return (
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.5 }}>
            <Box component="span" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
              {url}
            </Box>
            <IconAction
              label={t.workloadContainerCopyUrl}
              icon={<ContentCopyIcon fontSize="small" />}
              onClick={() => void copyUrl(url)}
            />
          </Box>
        );
      },
    },
  ];

  const rowActions = (row: WorkloadContainer): RowAction[] => [
    {
      key: 'edit',
      label: t.workloadContainerEdit,
      icon: <EditIcon fontSize="small" />,
      onClick: () => openForm({ edit: row }),
    },
    {
      key: 'start',
      label: t.workloadContainerStart,
      icon: <PlayArrowIcon fontSize="small" />,
      onClick: () => void runAction(api.startWorkloadContainer, row),
    },
    {
      key: 'stop',
      label: t.workloadContainerStop,
      icon: <StopIcon fontSize="small" />,
      onClick: () => void runAction(api.stopWorkloadContainer, row),
    },
    {
      key: 'reset',
      label: t.workloadContainerReset,
      icon: <RestartAltIcon fontSize="small" />,
      onClick: () => void runAction(api.resetWorkloadContainer, row),
    },
    ...(renderLogs
      ? [
          {
            key: 'logs',
            label: t.workloadContainerLogs,
            icon: <ArticleIcon fontSize="small" />,
            onClick: () => setLogsFor(row),
          },
        ]
      : []),
    {
      key: 'delete',
      label: t.workloadContainerDelete,
      color: 'error',
      icon: <DeleteIcon fontSize="small" />,
      onClick: () => setConfirmingDelete(row),
    },
  ];

  if (mode !== 'list') {
    const editing = mode === 'create' ? null : mode.edit;
    const title = editing ? t.workloadContainerEditTitle : t.workloadContainerCreate;
    return (
      <>
        <PageTitle title={t.workloadContainers} subtitle={t.workloadContainersIntro} />
        <Panel titleId="workload-container-form-heading" title={title}>
          <WorkloadContainerEditor
            key={formKey}
            t={t}
            api={api}
            container={editing}
            onDone={() => {
              showSuccess(t.workloadContainerSaved);
              setMode('list');
              void reload();
            }}
            onCreated={(created) => setMode({ edit: created })}
            onCancel={() => {
              setMode('list');
              void reload();
            }}
            onSwitched={() => {
              setMode('list');
              void reload();
            }}
          />
        </Panel>
        {/* Only a saved container has resource-group links and energy. */}
        {editing && (
          <>
            <Box sx={{ mt: 3 }}>
              <WorkloadContainerResourceGroupsSection
                key={editing.id}
                t={t}
                api={api}
                container={editing}
              />
            </Box>
            <Box sx={{ mt: 3 }}>
              <WorkloadContainerEnergy key={editing.id} t={t} api={api} containerId={editing.id} />
            </Box>
          </>
        )}
      </>
    );
  }

  return (
    <>
      <PageTitle title={t.workloadContainers} subtitle={t.workloadContainersIntro} />
      <Panel
        titleId="workload-containers-heading"
        title={t.workloadContainersListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<AddIcon />}
            type="button"
            onClick={() => openForm('create')}
          >
            {t.workloadContainerCreate}
          </Button>
        }
      >
        <ListTable
          rows={containers}
          columns={columns}
          rowKey={(r) => r.id}
          actions={rowActions}
          storageKey="op.workloadContainers"
          labels={listTableLabels(t, { empty: t.workloadContainersEmpty })}
          loading={loading && data === null}
        />
        <ConfirmDialog
          open={confirmingDelete !== null}
          title={t.workloadContainerDeleteConfirm}
          body={confirmingDelete ? `${confirmingDelete.name} (${confirmingDelete.slug})` : ''}
          confirmLabel={t.workloadContainerDelete}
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
          onDone={() => void reload()}
          t={t}
          api={api}
          name={switchOffer.name}
          toVersion={switchOffer.version}
          definitionIds={[switching.id]}
          definitionName={switching.name}
          offerAutoUpdate={switchOffer.move}
        />
      )}
      {logsFor && renderLogs && (
        <Box sx={{ mt: 2 }}>{renderLogs(logsFor, () => setLogsFor(null))}</Box>
      )}
    </>
  );
}
