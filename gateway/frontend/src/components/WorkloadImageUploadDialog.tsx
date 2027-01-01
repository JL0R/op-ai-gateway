// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  LinearProgress,
  MenuItem,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  isUploadAbort,
  uploadStorageFiles,
  type PortalServer,
  type StorageJob,
  type StorageImageUploadRequest,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { safeSegment } from './storagePackageName';

// The archive is stored under this name inside the upload.
const ARCHIVE_REL_PATH = 'image.tar';
// The image name rule of the gateway (routing image names).
const IMAGE_NAME = /^[a-z0-9][a-z0-9._-]{0,62}$/;
// How often the verifying job is read while it runs.
export const IMAGE_JOB_POLL_MS = 1000;
// The most jobs the storage jobs route returns (its cap).
const JOB_LIST_LIMIT = 500;
// The poll gives up after this many reads in a row that did not show the job
// (missing from the list, or the request failed), or this many reads in all.
export const IMAGE_JOB_MAX_MISSES = 30;
export const IMAGE_JOB_MAX_POLLS = 1800;
// The terminal states of a storage job.
const TERMINAL_JOB_STATES: ReadonlySet<string> = new Set(['done', 'failed', 'cancelled']);

type Phase = 'form' | 'uploading' | 'verifying' | 'done';

export type WorkloadImageUploadApi = Pick<
  PortalApi,
  | 'listStorageServers'
  | 'getStorageCatalog'
  | 'createStorageUpload'
  | 'cancelStorageJob'
  | 'listStorageJobs'
>;

export type WorkloadImageUploadDialogProps = Readonly<{
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: WorkloadImageUploadApi;
  // The fetcher the chunks go through; the page's fetch by default.
  fetcher?: typeof fetch;
  // Replaceable in tests (upload backoff waits and the job poll wait).
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  pollSleep?: AbortableSleep;
}>;

// The default version: the local time as YYYYMMDD-HHMM.
export function defaultImageVersion(now: Date = new Date()): string {
  const two = (n: number) => String(n).padStart(2, '0');
  return (
    `${now.getFullYear()}${two(now.getMonth() + 1)}${two(now.getDate())}` +
    `-${two(now.getHours())}${two(now.getMinutes())}`
  );
}

// The storage servers the caller manages whose agent declares storage_images.
// A server whose catalog cannot be read is left out.
async function loadImageServers(api: WorkloadImageUploadApi): Promise<PortalServer[]> {
  const list = (await api.listStorageServers()).data;
  const catalogs = await Promise.allSettled(list.map((s) => api.getStorageCatalog(s.id)));
  const out: PortalServer[] = [];
  catalogs.forEach((c, i) => {
    if (c.status === 'fulfilled' && c.value.can_manage && c.value.status.images) out.push(list[i]);
  });
  return out;
}

// The error line of a job the storage server or the gateway failed: the
// translated code, the server's message for image.duplicate (it names the
// identical version), and the code itself.
export function imageJobFailure(job: StorageJob, t: Translation): string {
  const code = job.error_code;
  if (!code) return t.workloadImageUploadFailed;
  let msg = formatChatRunErrorCode(code, t);
  if (code === 'image.duplicate' && job.error_message) msg += ` (${job.error_message})`;
  return `${msg} [${code}]`;
}

// Reads the job until it ends. null when the poll was aborted, 'unreadable'
// when the job could not be read for too long (it is left running).
async function waitForJob(
  api: WorkloadImageUploadApi,
  serverId: string,
  jobId: string,
  sleep: AbortableSleep,
  signal: AbortSignal,
): Promise<StorageJob | 'unreadable' | null> {
  let misses = 0;
  for (let polls = 0; polls < IMAGE_JOB_MAX_POLLS && misses < IMAGE_JOB_MAX_MISSES; polls++) {
    if (signal.aborted) return null;
    try {
      const jobs = await api.listStorageJobs(serverId, { limit: JOB_LIST_LIMIT });
      const job = jobs.find((j) => j.id === jobId);
      if (job) {
        misses = 0;
        if (TERMINAL_JOB_STATES.has(job.state)) return job;
      } else {
        misses++;
      }
    } catch {
      misses++;
    }
    try {
      await sleep(IMAGE_JOB_POLL_MS, signal);
    } catch {
      return null;
    }
  }
  return signal.aborted ? null : 'unreadable';
}

export function WorkloadImageUploadDialog({
  open,
  onClose,
  onDone,
  t,
  api,
  fetcher,
  sleep,
  pollSleep,
}: WorkloadImageUploadDialogProps) {
  const [servers, setServers] = useState<PortalServer[] | null>(null);
  const [serverId, setServerId] = useState('');
  const [name, setName] = useState('');
  const [version, setVersion] = useState(defaultImageVersion);
  const [file, setFile] = useState<File | null>(null);
  const [phase, setPhase] = useState<Phase>('form');
  const [sent, setSent] = useState(0);
  const [error, setError] = useState('');
  const abortRef = useRef<AbortController | null>(null);
  const jobRef = useRef('');
  // The phase the unmount cleanup reads: it cancels the job only while the
  // bytes are still going up, never once the server is verifying.
  const phaseRef = useRef<Phase>('form');
  phaseRef.current = phase;

  // Every opening starts a fresh form with a fresh default version and
  // reloads which storage servers can hold images.
  useEffect(() => {
    if (!open) return;
    setName('');
    setVersion(defaultImageVersion());
    setFile(null);
    setSent(0);
    setError('');
    setPhase('form');
    setServers(null);
    let live = true;
    loadImageServers(api).then(
      (list) => {
        if (!live) return;
        setServers(list);
        // A server marked as image storage first: that is where the images are used.
        setServerId((list.find((s) => s.storage_workload_images) ?? list[0])?.id ?? '');
      },
      (err: unknown) => {
        if (!live) return;
        setServers([]);
        setError(formatPortalError(err, t));
      },
    );
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, api]);

  // Closing the page aborts a running upload and cancels its job.
  useEffect(
    () => () => {
      const uploading = phaseRef.current === 'uploading';
      abortRef.current?.abort();
      if (uploading && jobRef.current) api.cancelStorageJob(jobRef.current).catch(() => {});
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const nameOk = IMAGE_NAME.test(name) && safeSegment(name);
  const versionOk = safeSegment(version);
  const fileOk = file !== null && file.size > 0;
  const ready = serverId !== '' && nameOk && versionOk && fileOk && phase === 'form';
  const busy = phase === 'uploading' || phase === 'verifying';

  const fail = (msg: string) => {
    setError(msg);
    setPhase('form');
  };

  const cancelJob = () => {
    if (jobRef.current) api.cancelStorageJob(jobRef.current).catch(() => {});
  };

  const start = async () => {
    if (!file) return;
    setError('');
    setSent(0);
    setPhase('uploading');
    jobRef.current = '';
    const ctl = new AbortController();
    abortRef.current = ctl;
    let uploaded = false;
    const req: StorageImageUploadRequest = {
      kind: 'image',
      name,
      version,
      archive_format: 'oci',
      files: [{ rel_path: ARCHIVE_REL_PATH, size: file.size }],
    };
    try {
      const upload = await api.createStorageUpload(serverId, req);
      jobRef.current = upload.job_id;
      await uploadStorageFiles(fetcher ?? fetch, serverId, upload, [file], {
        signal: ctl.signal,
        ...(sleep ? { sleep } : {}),
        onProgress: (p) => setSent(p.sent),
      });
      uploaded = true;
      setPhase('verifying');
      const job = await waitForJob(
        api,
        serverId,
        upload.job_id,
        pollSleep ?? abortableSleep,
        ctl.signal,
      );
      if (!job) return;
      if (job === 'unreadable') {
        // The job is left running: only the user's Cancel stops it.
        fail(t.workloadImageUploadJobUnknown);
      } else if (job.state === 'done') {
        setPhase('done');
        onDone();
      } else {
        fail(imageJobFailure(job, t));
      }
    } catch (err) {
      if (isUploadAbort(err)) {
        cancelJob();
        setPhase('form');
        return;
      }
      fail(formatPortalError(err, t));
      // The upload itself failed (a refusal or a chunk error): the job is of
      // no use any more. Nothing after the bytes are up reaches this catch.
      if (!uploaded) cancelJob();
    } finally {
      abortRef.current = null;
    }
  };

  const cancel = () => {
    abortRef.current?.abort();
    cancelJob();
    setPhase('form');
  };

  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.workloadImageUploadTitle}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          {servers !== null && servers.length === 0 && (
            <Alert severity="info">{t.workloadImageUploadNoServers}</Alert>
          )}
          <TextField
            select
            label={t.workloadImageUploadServer}
            value={serverId}
            onChange={(e) => setServerId(e.target.value)}
            disabled={busy || !servers || servers.length === 0}
            size="small"
          >
            {(servers ?? []).map((s) => (
              <MenuItem key={s.id} value={s.id}>
                {s.name}
              </MenuItem>
            ))}
          </TextField>
          <TextField
            label={t.workloadImageUploadName}
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={busy}
            size="small"
            error={name !== '' && !nameOk}
            helperText={name !== '' && !nameOk ? t.workloadImageUploadNameHelp : undefined}
          />
          <TextField
            label={t.workloadImageUploadVersion}
            value={version}
            onChange={(e) => setVersion(e.target.value)}
            disabled={busy}
            size="small"
            error={version !== '' && !versionOk}
            helperText={version !== '' && !versionOk ? t.workloadImageUploadErrVersion : undefined}
          />
          <Box>
            <Button component="label" variant="outlined" disabled={busy}>
              {t.workloadImageUploadChoose}
              <input
                hidden
                type="file"
                accept=".tar,application/x-tar"
                data-testid="workload-image-file-input"
                onChange={(e) => {
                  setFile(e.target.files?.[0] ?? null);
                  e.target.value = '';
                }}
              />
            </Button>
            <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 0.5 }}>
              {file ? `${file.name} (${formatBytes(file.size)})` : t.workloadImageUploadFileHelp}
            </Typography>
          </Box>
          {file && phase === 'uploading' && (
            <LinearProgress
              variant="determinate"
              value={file.size > 0 ? (100 * sent) / file.size : 100}
              aria-label={file.name}
            />
          )}
          {phase === 'verifying' && (
            <Alert severity="info">{t.workloadImageUploadProcessing}</Alert>
          )}
          {file && !fileOk && <Alert severity="warning">{t.workloadImageUploadErrFile}</Alert>}
          {error && <Alert severity="error">{error}</Alert>}
          {phase === 'done' && <Alert severity="success">{t.workloadImageUploadDone}</Alert>}
        </Stack>
      </DialogContent>
      <DialogActions>
        {busy ? (
          <Button color="warning" onClick={cancel}>
            {t.workloadImageUploadCancel}
          </Button>
        ) : (
          <Button onClick={onClose}>{t.workloadImageUploadClose}</Button>
        )}
        {phase !== 'done' && (
          <Button variant="contained" disabled={!ready} onClick={() => void start()}>
            {t.workloadImageUploadStart}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
