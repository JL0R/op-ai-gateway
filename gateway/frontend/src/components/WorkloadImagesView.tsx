// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Box,
  Button,
  Chip,
  Link,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Stack,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import UploadIcon from '@mui/icons-material/Upload';
import VisibilityIcon from '@mui/icons-material/Visibility';
import type {
  WorkloadImage,
  WorkloadImageDetail,
  WorkloadImageServer,
  WorkloadImageSwitchRef,
  WorkloadImageVersion,
} from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { IconAction } from './shared/IconAction';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import {
  useReferenceImports,
  WorkloadImageImportPanel,
  type WorkloadImageImportApi,
} from './WorkloadImageImportPanel';
import {
  WorkloadImageProblemsPanel,
  type WorkloadImageProblemsApi,
} from './WorkloadImageProblemsPanel';
import {
  WorkloadImageRolloutDialog,
  type WorkloadImageRolloutApi,
} from './WorkloadImageRolloutDialog';
import {
  WorkloadImageStoragePanel,
  type WorkloadImageStorageApi,
} from './WorkloadImageStoragePanel';
import {
  WorkloadImageSwitchDialog,
  type WorkloadImageSwitchApi,
} from './WorkloadImageSwitchDialog';
import {
  WorkloadImageUploadDialog,
  type WorkloadImageUploadDialogProps,
} from './WorkloadImageUploadDialog';

export type WorkloadImagesApi = Pick<PortalApi, 'listWorkloadImages' | 'getWorkloadImage'> &
  WorkloadImageUploadDialogProps['api'] &
  WorkloadImageRolloutApi &
  WorkloadImageSwitchApi &
  WorkloadImageStorageApi &
  WorkloadImageImportApi &
  WorkloadImageProblemsApi;

// What the switch dialog of the detail panel is open for.
type SwitchTarget =
  | { kind: 'switch'; definitionIds: string[]; definitionName: string; toVersion: string }
  | {
      kind: 'rollback';
      definitionIds: string[];
      definitionName: string;
      ref: WorkloadImageSwitchRef;
    };

// How often the open image's matrix is read while a copy is still running, and
// how often the list is read while the view is shown.
export const IMAGE_DETAIL_POLL_MS = 5000;
export const IMAGE_LIST_POLL_MS = 30_000;
// The most definitions one switch request takes (the gateway's bound).
const SWITCH_BULK_LIMIT = 64;
// The states of a matrix cell that still change by themselves.
const RUNNING_STATES: ReadonlySet<string> = new Set([
  'queued',
  'copying',
  'verifying',
  'importing',
  'preparing',
]);

function hasRunningCell(detail: WorkloadImageDetail | null): boolean {
  return Boolean(detail?.versions.some((v) => v.servers.some((c) => RUNNING_STATES.has(c.state))));
}

// The first 12 hex digits of an index digest (sha256:<hex>); '' when none.
export function shortIndexDigest(digest: string): string {
  const hex = digest.startsWith('sha256:') ? digest.slice('sha256:'.length) : digest;
  return hex.slice(0, 12);
}

function stateBadge(state: string) {
  if (state === 'ready') return 'active';
  if (state === 'failed' || state === 'missing' || state === 'stalled') return 'error';
  return 'standby';
}

const STATE_LABEL: Record<string, MessageKey> = {
  queued: 'workloadImageStateQueued',
  copying: 'workloadImageStateCopying',
  verifying: 'workloadImageStateVerifying',
  importing: 'workloadImageStateImporting',
  preparing: 'workloadImageStatePreparing',
  ready: 'workloadImageStateReady',
  failed: 'workloadImageStateFailed',
  missing: 'workloadImageStateMissing',
  stalled: 'workloadImageStateStalled',
};

// The matrix cell's state text; an unknown state shows as it came.
function serverStateLabel(t: Translation, state: string): string {
  const key = STATE_LABEL[state];
  return key ? (t[key] as string) : state;
}

// The bytes of a cell: moved of total while a copy runs, the size once ready.
function cellBytes(c: WorkloadImageServer): string {
  if (c.bytes_total <= 0) return '';
  if (c.state === 'ready') return formatBytes(c.bytes_total);
  return `${formatBytes(c.bytes_done)} / ${formatBytes(c.bytes_total)}`;
}

function MatrixCell({
  t,
  version,
  cell,
}: Readonly<{ t: Translation; version: string; cell?: WorkloadImageServer }>) {
  if (!cell) return <TableCell>–</TableCell>;
  const state = serverStateLabel(t, cell.state);
  // The job is listed on its source storage server: no link when the caller
  // may not read that server.
  const href =
    cell.job_id && cell.source_server_id
      ? `/storage-servers?server=${encodeURIComponent(cell.source_server_id)}&job=${encodeURIComponent(cell.job_id)}`
      : '';
  const bytes = cellBytes(cell);
  return (
    <TableCell>
      {href ? (
        <Link
          href={href}
          underline="none"
          aria-label={`${version}, ${cell.server_name || cell.server_id}: ${state}`}
        >
          <StatusChip status={stateBadge(cell.state)} label={state} />
        </Link>
      ) : (
        <StatusChip status={stateBadge(cell.state)} label={state} />
      )}
      {cell.code && (
        <Typography variant="caption" component="div" color="error">
          {formatChatRunErrorCode(cell.code, t)}
        </Typography>
      )}
      {bytes && (
        <Typography variant="caption" component="div" color="text.secondary">
          {bytes}
        </Typography>
      )}
    </TableCell>
  );
}

// Versions (newest first, as delivered) by the workload servers any of them
// has a state on.
function VersionMatrix({
  t,
  versions,
}: Readonly<{ t: Translation; versions: WorkloadImageVersion[] }>) {
  const columns = new Map<string, string>();
  for (const v of versions) {
    for (const c of v.servers) {
      if (!columns.has(c.server_id)) columns.set(c.server_id, c.server_name);
    }
  }
  if (columns.size === 0) {
    return (
      <Typography variant="body2" sx={{ mb: 2 }}>
        {t.workloadImageMatrixNoServers}
      </Typography>
    );
  }
  return (
    <Box sx={{ mb: 2, overflowX: 'auto' }}>
      <Table size="small" aria-label={t.workloadImageMatrixTitle}>
        <TableHead>
          <TableRow>
            <TableCell>{t.workloadImageMatrixVersion}</TableCell>
            {[...columns].map(([id, serverName]) => (
              <TableCell key={id}>{serverName || id}</TableCell>
            ))}
          </TableRow>
        </TableHead>
        <TableBody>
          {versions.map((v) => (
            <TableRow key={v.version}>
              <TableCell>{v.version}</TableCell>
              {[...columns.keys()].map((id) => (
                <MatrixCell
                  key={id}
                  t={t}
                  version={v.version}
                  cell={v.servers.find((c) => c.server_id === id)}
                />
              ))}
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </Box>
  );
}

function originLabel(t: Translation, origin: string): string {
  if (origin === 'upload') return t.workloadImageOriginUpload;
  if (origin === 'reference_build') return t.workloadImageOriginBuild;
  return origin;
}

// A digest in its short form with a button that copies the whole.
function DigestLine({
  t,
  label,
  digest,
  onCopy,
}: Readonly<{ t: Translation; label: string; digest: string; onCopy: (text: string) => void }>) {
  if (!digest) return null;
  return (
    <Stack direction="row" spacing={0.5} sx={{ alignItems: 'center' }}>
      <Typography variant="caption" color="text.secondary">
        {label}
      </Typography>
      <Box component="code" sx={{ fontFamily: 'monospace', fontSize: '0.8rem' }} title={digest}>
        {shortIndexDigest(digest)}
      </Box>
      <IconAction
        label={`${t.workloadImageCopyReference}: ${label}`}
        icon={<ContentCopyIcon fontSize="small" />}
        onClick={() => onCopy(digest)}
      />
    </Stack>
  );
}

function VersionCard({
  t,
  imageName,
  version,
  latestVersion,
  busy,
  onCopy,
  onRollout,
  onSwitch,
  onRollback,
  onToggleAutoUpdate,
}: Readonly<{
  t: Translation;
  imageName: string;
  version: WorkloadImageVersion;
  latestVersion: string;
  busy: boolean;
  onCopy: (reference: string) => void;
  onRollout: (version: string) => void;
  onSwitch: (definitionIds: string[], definitionName: string) => void;
  onRollback: (definitionId: string, definitionName: string, ref: WorkloadImageSwitchRef) => void;
  onToggleAutoUpdate: (definitionId: string, version: string, on: boolean) => void;
}>) {
  const { image } = version;
  const hasMeta = version.reference !== '';
  const label = image.version_label;
  return (
    <Box
      component="article"
      aria-label={version.version}
      sx={{ border: 1, borderColor: 'divider', borderRadius: 1, p: 2, mb: 2 }}
    >
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
        <Typography variant="subtitle1" component="h3">
          {version.version}
        </Typography>
        {hasMeta && label && label !== version.version && (
          <Chip size="small" label={`${t.workloadImageLabelLabel}: ${label}`} />
        )}
        {hasMeta && (
          <Chip
            size="small"
            variant="outlined"
            label={`${t.workloadImageOriginLabel}: ${originLabel(t, image.origin)}`}
          />
        )}
        <Typography variant="caption" color="text.secondary">
          {formatDate(version.created_at, '')}
        </Typography>
        {hasMeta && image.built_at && (
          <Typography variant="caption" color="text.secondary">
            {`${t.workloadImageBuiltAt}: ${formatDate(image.built_at, '')}`}
          </Typography>
        )}
        {hasMeta && image.git_revision && (
          <Typography variant="caption" color="text.secondary">
            {`${t.workloadImageGitRevision}: ${image.git_revision.slice(0, 12)}`}
          </Typography>
        )}
        {hasMeta && (
          <Button
            size="small"
            type="button"
            sx={{ ml: 'auto !important' }}
            onClick={() => onRollout(version.version)}
          >
            {t.workloadImageRolloutAction}
          </Button>
        )}
      </Stack>
      {hasMeta ? (
        <Stack direction="row" sx={{ alignItems: 'center', mt: 1 }}>
          <Box component="code" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
            {version.reference}
          </Box>
          <IconAction
            label={t.workloadImageCopyReference}
            icon={<ContentCopyIcon fontSize="small" />}
            onClick={() => onCopy(version.reference)}
          />
        </Stack>
      ) : (
        <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
          {t.workloadImageVersionPending}
        </Typography>
      )}
      {image.platforms.length > 0 && (
        <Box sx={{ mt: 1 }}>
          <Typography variant="caption" color="text.secondary">
            {t.workloadImagePlatformsLabel}
          </Typography>
          {image.platforms.map((p) => (
            <Box key={p.manifest_digest}>
              <Typography variant="body2">
                {`${p.platform}: ${formatBytes(p.bytes)}, ${t.workloadImageLayers(p.layers)}`}
              </Typography>
              <Stack direction="row" spacing={2} sx={{ flexWrap: 'wrap' }}>
                <DigestLine
                  t={t}
                  label={t.workloadImageManifestDigest}
                  digest={p.manifest_digest}
                  onCopy={onCopy}
                />
                <DigestLine
                  t={t}
                  label={t.workloadImageConfigDigest}
                  digest={p.config_digest}
                  onCopy={onCopy}
                />
              </Stack>
            </Box>
          ))}
        </Box>
      )}
      <Box sx={{ mt: 1 }}>
        <Typography variant="caption" color="text.secondary">
          {t.workloadImageStorageLabel}
        </Typography>
        <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap' }}>
          {version.storage.map((c) => (
            <Stack key={c.package_id} direction="row" spacing={0.5} sx={{ alignItems: 'center' }}>
              <Typography variant="body2">{c.server_name}</Typography>
              <StatusChip status={stateBadge(c.state)} label={c.state} />
            </Stack>
          ))}
        </Stack>
      </Box>
      <Box sx={{ mt: 1 }}>
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
          <Typography variant="caption" color="text.secondary">
            {t.workloadImageUsedByLabel}
          </Typography>
          {version.version !== latestVersion && version.used_by.length > 1 && (
            <Button
              size="small"
              type="button"
              aria-label={t.workloadImageSwitchAllLabel(imageName, version.version)}
              onClick={() =>
                onSwitch(
                  version.used_by.slice(0, SWITCH_BULK_LIMIT).map((u) => u.container_id),
                  '',
                )
              }
            >
              {t.workloadImageSwitchAll(latestVersion)}
            </Button>
          )}
        </Stack>
        {version.used_by.length === 0 ? (
          <Typography variant="body2">{t.workloadImageNotUsed}</Typography>
        ) : (
          version.used_by.map((u) => {
            const last = u.latest_applied_switch;
            return (
              <Stack
                key={u.container_id}
                direction="row"
                spacing={1}
                sx={{ alignItems: 'center', flexWrap: 'wrap' }}
              >
                <Typography variant="body2">{`${u.name} (${u.server_name})`}</Typography>
                <Chip
                  size="small"
                  variant="outlined"
                  color={u.image_auto_update ? 'primary' : 'default'}
                  clickable
                  disabled={busy}
                  aria-label={`${t.workloadImageAutoUpdateToggle(u.name)}: ${
                    u.image_auto_update ? t.workloadImageAutoUpdateOn : t.workloadImageAutoUpdateOff
                  }`}
                  onClick={() =>
                    onToggleAutoUpdate(u.container_id, version.version, !u.image_auto_update)
                  }
                  label={
                    u.image_auto_update ? t.workloadImageAutoUpdateOn : t.workloadImageAutoUpdateOff
                  }
                />
                {version.version !== latestVersion && (
                  <Button
                    size="small"
                    type="button"
                    aria-label={`${t.workloadImageSwitchAction}: ${u.name}`}
                    onClick={() => onSwitch([u.container_id], u.name)}
                  >
                    {t.workloadImageSwitchAction}
                  </Button>
                )}
                {last && (
                  <Button
                    size="small"
                    type="button"
                    aria-label={`${t.workloadImageRollbackAction}: ${u.name}`}
                    onClick={() => onRollback(u.container_id, u.name, last)}
                  >
                    {t.workloadImageRollbackAction}
                  </Button>
                )}
              </Stack>
            );
          })
        )}
      </Box>
    </Box>
  );
}

function ImageDetail({
  t,
  api,
  name,
  onBack,
  onChanged,
  onSettled,
}: Readonly<{
  t: Translation;
  api: WorkloadImagesApi;
  name: string;
  onBack: () => void;
  // A switch, rollout or auto-update change was made: problems and the list may differ.
  onChanged: () => void;
  // The copies of this image stopped running: the list's latest and in-use figures may differ.
  onSettled: () => void;
}>) {
  const { showSuccess, showError } = useToast();
  const [rolloutVersion, setRolloutVersion] = useState<string | null>(null);
  const [switchTarget, setSwitchTarget] = useState<SwitchTarget | null>(null);
  const [busy, setBusy] = useState(false);
  const { data, error, reload } = useResource<WorkloadImageDetail>(
    () => api.getWorkloadImage(name),
    [api, name, t],
    t,
  );
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  // While a copy runs the matrix re-reads by itself; when the last one ends
  // the list behind it is told.
  const running = hasRunningCell(data);
  const reloadRef = useRef(reload);
  reloadRef.current = reload;
  const settledRef = useRef(onSettled);
  settledRef.current = onSettled;
  const wasRunning = useRef(false);
  useEffect(() => {
    if (wasRunning.current && !running) settledRef.current();
    wasRunning.current = running;
    if (!running) return;
    const id = setInterval(() => void reloadRef.current(), IMAGE_DETAIL_POLL_MS);
    return () => clearInterval(id);
  }, [running]);

  async function copy(reference: string) {
    try {
      await navigator.clipboard.writeText(reference);
      showSuccess(t.copied);
    } catch {
      showError(t.copyFailed);
    }
  }

  // Turns a definition's auto-update on or off through the switch route, whose
  // request carries image_auto_update; the definition stays on its own version.
  async function toggleAutoUpdate(definitionId: string, version: string, on: boolean) {
    setBusy(true);
    try {
      await api.applyWorkloadImageSwitch({
        definition_ids: [definitionId],
        name,
        to_version: version,
        image_auto_update: on,
      });
      // A row the request skipped or refused keeps its flag: read it back
      // and say so instead of toasting success.
      const fresh = await api.getWorkloadImage(name);
      const row = fresh.versions
        .flatMap((v) => v.used_by)
        .find((u) => u.container_id === definitionId);
      if (row && row.image_auto_update !== on) {
        showError(t.workloadImageAutoUpdateNotChanged);
      } else {
        showSuccess(on ? t.workloadImageAutoUpdateOn : t.workloadImageAutoUpdateOff);
      }
      await reload();
      onChanged();
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel
      titleId="workload-image-detail-heading"
      title={t.workloadImageDetailTitle(name)}
      actions={
        <Button size="small" type="button" onClick={onBack}>
          {t.workloadImagesBack}
        </Button>
      }
    >
      {data?.versions.length === 0 && (
        <Typography variant="body2">{t.workloadImageNoVersions}</Typography>
      )}
      {data && data.versions.length > 0 && <VersionMatrix t={t} versions={data.versions} />}
      {data?.versions.map((v) => (
        <VersionCard
          key={v.version}
          t={t}
          imageName={name}
          version={v}
          latestVersion={data.latest_version}
          busy={busy}
          onCopy={(r) => void copy(r)}
          onRollout={setRolloutVersion}
          onSwitch={(definitionIds, definitionName) =>
            setSwitchTarget({
              kind: 'switch',
              definitionIds,
              definitionName,
              toVersion: data.latest_version,
            })
          }
          onRollback={(definitionId, definitionName, ref) =>
            setSwitchTarget({
              kind: 'rollback',
              definitionIds: [definitionId],
              definitionName,
              ref,
            })
          }
          onToggleAutoUpdate={(id, version, on) => void toggleAutoUpdate(id, version, on)}
        />
      ))}
      {switchTarget && (
        <WorkloadImageSwitchDialog
          open
          onClose={() => setSwitchTarget(null)}
          onDone={() => {
            void reload();
            onChanged();
          }}
          t={t}
          api={api}
          name={name}
          toVersion={switchTarget.kind === 'switch' ? switchTarget.toVersion : ''}
          definitionIds={switchTarget.definitionIds}
          definitionName={switchTarget.definitionName}
          rollback={switchTarget.kind === 'rollback' ? switchTarget.ref : undefined}
        />
      )}
      {rolloutVersion !== null && (
        <WorkloadImageRolloutDialog
          open
          onClose={() => setRolloutVersion(null)}
          onDone={() => {
            void reload();
            onChanged();
          }}
          t={t}
          api={api}
          name={name}
          version={rolloutVersion}
        />
      )}
    </Panel>
  );
}

// The Workload images catalog: the images on the storage servers, merged by
// name, with a detail panel per image and the upload dialog.
export function WorkloadImagesView({
  t,
  api,
  uploadFetcher,
  uploadSleep,
  pollSleep,
  onProblemsChanged,
}: Readonly<{
  t: Translation;
  api: WorkloadImagesApi;
  // Called after an action in the problems panel (the nav badge re-reads).
  onProblemsChanged?: () => void;
  uploadFetcher?: NonNullable<WorkloadImageUploadDialogProps['fetcher']>;
  uploadSleep?: NonNullable<WorkloadImageUploadDialogProps['sleep']>;
  pollSleep?: NonNullable<WorkloadImageUploadDialogProps['pollSleep']>;
}>) {
  const { showError } = useToast();
  const { data, error, reload, loading } = useResource(() => api.listWorkloadImages(), [api, t], t);
  const images = data ?? [];
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const [selected, setSelected] = useState<string | null>(null);
  const [uploadOpen, setUploadOpen] = useState(false);
  // The import state feeds both the storage panel (default servers, the
  // choose-a-server notice) and the import section.
  const imports = useReferenceImports(t, api);
  // Bumped after an action that can open or close problems (a switch, a
  // rollout, an upload, a storage toggle): the problems panel re-reads and the
  // nav badge follows.
  const [problemsToken, setProblemsToken] = useState(0);
  const problemsChanged = () => {
    setProblemsToken((n) => n + 1);
    onProblemsChanged?.();
  };

  // The list re-reads on its own: a freshly imported or uploaded image shows
  // without a page reload.
  const reloadRef = useRef(reload);
  reloadRef.current = reload;
  useEffect(() => {
    const id = setInterval(() => void reloadRef.current(), IMAGE_LIST_POLL_MS);
    return () => clearInterval(id);
  }, []);
  // An import row that turned imported (the import panel polls) brings its
  // image into the list.
  const importedCount = (imports.data?.images ?? []).reduce(
    (n, img) => n + img.servers.filter((sv) => sv.state === 'imported').length,
    0,
  );
  const seenImported = useRef<number | null>(null);
  useEffect(() => {
    if (imports.data === null) return;
    if (seenImported.current !== null && seenImported.current !== importedCount) {
      void reloadRef.current();
    }
    seenImported.current = importedCount;
  }, [imports.data, importedCount]);
  // The detail panel opens below the panels above it: bring it into view.
  const detailRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (selected) detailRef.current?.scrollIntoView?.({ block: 'start', behavior: 'smooth' });
  }, [selected]);

  const columns: ListColumn<WorkloadImage>[] = [
    {
      id: 'name',
      label: t.workloadImagesColImage,
      value: (r) => r.name,
      render: (r) => (
        <Button size="small" type="button" onClick={() => setSelected(r.name)}>
          {r.name}
        </Button>
      ),
    },
    {
      id: 'latest',
      label: t.workloadImagesColLatest,
      value: (r) => r.latest_version,
      render: (r) => {
        if (!r.latest_version) return t.workloadImagesNoLatest;
        const digest = shortIndexDigest(r.latest_index_digest);
        return (
          <>
            {r.latest_version}
            {digest && (
              <Box component="span" sx={{ fontFamily: 'monospace', ml: 1 }}>
                {digest}
              </Box>
            )}
          </>
        );
      },
    },
    {
      id: 'platforms',
      label: t.workloadImagesColPlatforms,
      value: (r) => r.platforms.join(', '),
    },
    {
      id: 'in_use',
      label: t.workloadImagesColInUse,
      value: (r) => String(r.in_use),
      numeric: true,
    },
    {
      id: 'versions',
      label: t.workloadImagesColVersions,
      value: (r) => String(r.versions),
      numeric: true,
    },
    {
      id: 'status',
      label: t.workloadImagesColStatus,
      value: (r) => String(r.problems ?? 0),
      numeric: true,
      render: (r) =>
        r.problems ? (
          <StatusChip status="error" label={t.workloadImageProblemsCount(r.problems)} />
        ) : (
          t.workloadImageNoProblems
        ),
    },
  ];

  return (
    <>
      <PageTitle title={t.workloadImages} subtitle={t.workloadImagesIntro} />
      <Box sx={{ mb: 3 }}>
        <WorkloadImageProblemsPanel
          t={t}
          api={api}
          refreshToken={problemsToken}
          onChanged={() => {
            void reload();
            onProblemsChanged?.();
          }}
        />
      </Box>
      <Panel
        titleId="workload-images-heading"
        title={t.workloadImagesListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<UploadIcon />}
            type="button"
            onClick={() => setUploadOpen(true)}
          >
            {t.workloadImageUploadAction}
          </Button>
        }
      >
        <ListTable
          rows={images}
          columns={columns}
          rowKey={(r) => r.name}
          actions={(r) => [
            {
              key: 'open',
              label: t.workloadImagesOpen,
              icon: <VisibilityIcon fontSize="small" />,
              onClick: () => setSelected(r.name),
            },
          ]}
          storageKey="op.workloadImages"
          labels={listTableLabels(t, { empty: t.workloadImagesEmpty })}
          loading={loading && data === null}
        />
      </Panel>
      <Box sx={{ mt: 3 }}>
        <WorkloadImageStoragePanel
          t={t}
          api={api}
          imports={imports.data}
          onChanged={() => {
            void imports.reload();
            problemsChanged();
          }}
        />
      </Box>
      <Box sx={{ mt: 3 }}>
        <WorkloadImageImportPanel t={t} api={api} data={imports.data} reload={imports.reload} />
      </Box>
      {selected && (
        <Box sx={{ mt: 3 }} ref={detailRef}>
          <ImageDetail
            key={selected}
            t={t}
            api={api}
            name={selected}
            onBack={() => setSelected(null)}
            onChanged={problemsChanged}
            onSettled={() => {
              void reload();
              problemsChanged();
            }}
          />
        </Box>
      )}
      <WorkloadImageUploadDialog
        open={uploadOpen}
        onClose={() => setUploadOpen(false)}
        onDone={() => {
          void reload();
          problemsChanged();
        }}
        t={t}
        api={api}
        fetcher={uploadFetcher}
        sleep={uploadSleep}
        pollSleep={pollSleep}
      />
    </>
  );
}
