// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type {
  ReferenceImageImport,
  ReferenceImageServerImport,
  WorkloadImageImports,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';

export type WorkloadImageImportApi = Pick<
  PortalApi,
  'getWorkloadImageImports' | 'importWorkloadImagesNow'
>;

export const NO_STORAGE_SERVER = 'image.no_storage_server';

// While an import runs the state is re-read on this interval.
const POLL_MS = 5000;
const WAIT_POLL_MS = 30000;

// The first 12 hex digits of an index digest (sha256:<hex>); '' when none.
function shortDigest(digest: string | undefined): string {
  if (!digest) return '';
  return (digest.startsWith('sha256:') ? digest.slice('sha256:'.length) : digest).slice(0, 12);
}

function ServerState({
  t,
  cell,
}: Readonly<{ t: Translation; cell: ReferenceImageServerImport | undefined }>) {
  if (!cell) return <>–</>;
  switch (cell.state) {
    case 'imported':
      return <StatusChip status="active" label={t.workloadImageImportStateImported} />;
    case 'importing':
      return <StatusChip status="standby" label={t.workloadImageImportStateImporting} />;
    case 'backoff':
      return (
        <Stack spacing={0.5} sx={{ alignItems: 'flex-start' }}>
          <StatusChip status="error" label={t.workloadImageImportStateFailed} />
          {cell.code && (
            <Typography variant="caption" component="div">
              {formatChatRunErrorCode(cell.code, t)}
            </Typography>
          )}
          {cell.retry_at && (
            <Typography variant="caption" component="div">
              {t.workloadImageImportNextAttempt(formatDate(cell.retry_at, cell.retry_at))}
            </Typography>
          )}
        </Stack>
      );
    default:
      return <StatusChip status="standby" label={t.workloadImageImportStatePending} />;
  }
}

function anyWaiting(images: ReferenceImageImport[], autoImport: boolean): boolean {
  return images.some((img) =>
    img.servers.some((s) => s.state === 'backoff' || (autoImport && s.state === 'pending')),
  );
}

function anyRunning(images: ReferenceImageImport[]): boolean {
  return images.some((img) => img.servers.some((s) => s.state === 'importing'));
}

// The import state of the reference images, re-read while an upload runs
// (5 s) or while a backoff or pending image waits for its next attempt (30 s).
// A failing read is toasted once, not on every poll, and stops the polling
// until the next manual reload.
export function useReferenceImports(
  t: Translation,
  api: WorkloadImageImportApi,
  reloadKey?: number,
) {
  const { showError } = useToast();
  const { data, error, reload } = useResource(
    () => api.getWorkloadImageImports(),
    [api, t, reloadKey],
    t,
  );
  const shown = useRef('');
  useEffect(() => {
    // A successful read forgets the last toast, so a later failure shows again.
    shown.current = '';
  }, [data]);
  useEffect(() => {
    if (error && error !== shown.current) {
      shown.current = error;
      showError(error);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const images = data?.images ?? [];
  let pollMs = 0;
  if (anyRunning(images)) {
    pollMs = POLL_MS;
  } else if (anyWaiting(images, data?.auto_import ?? false)) {
    pollMs = WAIT_POLL_MS;
  }
  const failing = error !== '';
  useEffect(() => {
    if (pollMs === 0 || failing) return;
    const id = setInterval(() => void reload(), pollMs);
    return () => clearInterval(id);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pollMs, failing]);
  return { data, reload };
}

// The reference image import of the Workload images view: the build the gateway
// last read, each of its images with the state on every image storage server,
// and "Import now". Without the right to read an image storage server the
// backend sends only the switch, and this section stays out.
export function WorkloadImageImportPanel({
  t,
  api,
  data,
  reload,
}: Readonly<{
  t: Translation;
  api: WorkloadImageImportApi;
  data: WorkloadImageImports | null;
  reload: () => unknown;
}>) {
  const { showError, showSuccess } = useToast();
  const [busy, setBusy] = useState(false);

  async function importNow() {
    setBusy(true);
    try {
      await api.importWorkloadImagesNow();
      showSuccess(t.workloadImageImportStarted);
      await reload();
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  // No build section for a caller without a read right on an image storage
  // server (only auto_import comes back), nor before the state is known. With
  // no image storage server at all the storage panel's notice says what to do.
  const servers = data?.servers ?? [];
  if (!data || (servers.length === 0 && (!data.problem || data.problem === NO_STORAGE_SERVER))) {
    return null;
  }
  const images = data.images ?? [];
  const hasBuild = Boolean(data.built_at);

  return (
    <Panel
      titleId="workload-image-import-heading"
      title={t.workloadImageImportTitle}
      subtitle={t.workloadImageImportIntro}
      actions={
        data.can_import ? (
          <Button
            variant="contained"
            size="small"
            type="button"
            disabled={busy || !hasBuild}
            onClick={() => void importNow()}
          >
            {t.workloadImageImportNow}
          </Button>
        ) : undefined
      }
    >
      {!data.auto_import && (
        <Alert severity="info" sx={{ mb: 2 }}>
          {t.workloadImageImportAutoOff}
        </Alert>
      )}
      {data.problem && (
        <Alert severity="warning" sx={{ mb: 2 }}>
          {formatChatRunErrorCode(data.problem, t)}
        </Alert>
      )}
      {data.manifest_error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {formatChatRunErrorCode(data.manifest_error, t)}
          {data.stale ? ` ${t.workloadImageImportStale}` : ''}
        </Alert>
      )}
      {hasBuild ? (
        <Box sx={{ mb: 2 }}>
          <Typography variant="body2">
            {t.workloadImageImportBuild(
              formatDate(data.built_at, data.built_at ?? ''),
              data.git_revision ?? '',
            )}
          </Typography>
        </Box>
      ) : (
        !data.problem && (
          <Typography variant="body2" sx={{ mb: 2 }}>
            {t.workloadImageImportNoBuild}
          </Typography>
        )
      )}
      {hasBuild && (
        <Table size="small">
          <TableHead>
            <TableRow>
              <TableCell>{t.workloadImagesColImage}</TableCell>
              <TableCell>{t.workloadImageImportColVersion}</TableCell>
              <TableCell>{t.workloadImageImportColDigest}</TableCell>
              {servers.map((s) => (
                <TableCell key={s.server_id}>{s.server_name}</TableCell>
              ))}
            </TableRow>
          </TableHead>
          <TableBody>
            {images.map((img) => (
              <TableRow key={img.name}>
                <TableCell>{img.name}</TableCell>
                <TableCell>{img.version ?? ''}</TableCell>
                <TableCell sx={{ fontFamily: 'monospace' }}>
                  {shortDigest(img.index_digest)}
                </TableCell>
                {img.error ? (
                  <TableCell colSpan={Math.max(1, servers.length)}>
                    <Typography variant="caption" color="error">
                      {t.workloadImageImportBuildFailed(formatChatRunErrorCode(img.error, t))}
                    </Typography>
                  </TableCell>
                ) : (
                  servers.map((s) => (
                    <TableCell key={s.server_id}>
                      <ServerState
                        t={t}
                        cell={img.servers.find((c) => c.server_id === s.server_id)}
                      />
                    </TableCell>
                  ))
                )}
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </Panel>
  );
}
