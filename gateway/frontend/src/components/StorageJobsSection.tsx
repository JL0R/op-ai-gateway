// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Fragment, useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Collapse,
  LinearProgress,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type { StorageJob, StorageJobProgress } from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';
import { storagePackageLabel } from './storagePackageName';

// Active jobs are polled once a second, only while any is active.
export const JOBS_POLL_MS = 1000;
// After a failed fetch the wait doubles (1 s, 2 s, 4 s ...) up to this.
export const JOBS_POLL_MAX_MS = 5000;
const PAGE = 50;

const KIND_LABEL: Record<string, MessageKey> = {
  upload: 'storageJobKindUpload',
  hf_import: 'storageJobKindHFImport',
  github_import: 'storageJobKindGitHubImport',
  storage_delete: 'storageJobKindStorageDelete',
  copy: 'storageJobKindCopy',
  storage_extract: 'storageJobKindExtract',
  delete_installed: 'storageJobKindInstalledDelete',
  installed_verify: 'storageJobKindInstalledVerify',
};
const STATE_LABEL: Record<string, MessageKey> = {
  queued: 'storageJobStateQueued',
  running: 'storageJobStateRunning',
  done: 'storageJobStateDone',
  failed: 'storageJobStateFailed',
  cancelled: 'storageJobStateCancelled',
};
// Why the gateway created a job by itself (the snapshot's reason).
const REASON_LABEL: Record<string, MessageKey> = {
  auto_download: 'storageJobReasonAutoDownload',
  retention: 'storageJobReasonRetention',
};
const PHASE_LABEL: Record<string, MessageKey> = {
  queued: 'storageJobPhaseQueued',
  transferring: 'storageJobPhaseTransferring',
  verifying: 'storageJobPhaseVerifying',
  extracting: 'storageJobPhaseExtracting',
  installing: 'storageJobPhaseInstalling',
  scripting: 'storageJobPhaseScripting',
  importing: 'storageJobPhaseImporting',
  preparing: 'storageJobPhasePreparing',
};

export type StorageJobsSectionProps = Readonly<{
  t: Translation;
  // 'storage' needs listStorageJobs, 'server' needs listServerStorageJobs.
  api: Pick<PortalApi, 'cancelStorageJob'> &
    Partial<Pick<PortalApi, 'listStorageJobs' | 'listServerStorageJobs' | 'getStorageCatalog'>>;
  serverId: string;
  // 'storage': the jobs of a storage server (manage gate). 'server': the
  // copy jobs onto an AI server, cancellable by everyone who can see them.
  scope: 'storage' | 'server';
  // Replaceable in tests (the poll wait); rejects when the signal aborts.
  sleep?: AbortableSleep;
  // Whether the caller may cancel jobs. Undefined: read can_manage from the
  // server's catalog (cancel stays hidden until known).
  canManage?: boolean;
}>;

// A snapshot field as a string ('' when absent or not a string).
function snapshotString(o: Record<string, unknown>, key: string): string {
  const v = o[key];
  return typeof v === 'string' ? v : '';
}

// The package a job works on, from its snapshot (opaque JSON on the wire):
// category, name, version, variant and platform, so the jobs of one name
// (a GitHub import's assets, copies of two variants) read apart.
function packageLabel(job: StorageJob): string {
  const p = job.package;
  if (!p || typeof p !== 'object') return job.package_id;
  const o = p as Record<string, unknown>;
  const name = snapshotString(o, 'name');
  if (name === '') return job.package_id;
  const category = snapshotString(o, 'category');
  const label = storagePackageLabel({
    name,
    version: snapshotString(o, 'version'),
    variant: snapshotString(o, 'variant'),
    platform: snapshotString(o, 'platform'),
  });
  return category ? `${category}/${label}` : label;
}

// The label of the reason the job's snapshot carries (a scheduled GitHub
// download, a retention delete); empty for a job an operator created.
function jobReason(job: StorageJob, t: Translation): string {
  const p = job.package;
  if (!p || typeof p !== 'object') return '';
  const reason = (p as { reason?: unknown }).reason;
  if (typeof reason !== 'string' || reason === '') return '';
  const key = REASON_LABEL[reason];
  return key ? t[key] : reason;
}

// The reason below a job's kind, when it has one.
function ReasonCaption({ job, t }: Readonly<{ job: StorageJob; t: Translation }>) {
  const text = jobReason(job, t);
  if (!text) return null;
  return (
    <Typography variant="caption" component="div" color="text.secondary">
      {text}
    </Typography>
  );
}

// A copy into a WSL distro names it after the package; native adds nothing.
function targetSuffix(job: StorageJob): string {
  const distro = job.install_target?.startsWith('wsl:') ? job.install_target.slice(4) : '';
  return distro ? ` · WSL ${distro}` : '';
}

// Terminal escape sequences (CSI, OSC, and the two-byte ESC sequences) in a
// script's output; built from a string so no control character sits in a
// regex literal.
const ESC = '\u001b';
const ANSI_ESCAPES = new RegExp(
  `${ESC}(?:\\[[0-?]*[ -/]*[@-~]|\\][^\u0007${ESC}]*(?:\u0007|${ESC}\\\\)|[0-~])`,
  'g',
);

// The script log as display text: escape sequences removed. It stays plain
// text (rendered as a React text node, never as HTML).
function scriptLogText(log: string): string {
  return log.replace(ANSI_ESCAPES, '');
}

// A job's install-script log, collapsed until opened, in a monospace block.
function ScriptLog({ job, t }: Readonly<{ job: StorageJob; t: Translation }>) {
  const [open, setOpen] = useState(false);
  if (!job.script_log) return null;
  return (
    <Box>
      <Button size="small" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        {open ? t.storageJobHideScriptLog : t.storageJobShowScriptLog}
      </Button>
      <Collapse in={open} unmountOnExit>
        <Box
          component="pre"
          data-testid={`script-log-${job.id}`}
          sx={{
            fontFamily: 'monospace',
            fontSize: '0.75rem',
            whiteSpace: 'pre-wrap',
            wordBreak: 'break-all',
            maxHeight: 320,
            overflow: 'auto',
            m: 0,
            p: 1,
            bgcolor: 'action.hover',
            borderRadius: 1,
          }}
        >
          {scriptLogText(job.script_log)}
        </Box>
      </Collapse>
    </Box>
  );
}

function label(map: Record<string, MessageKey>, key: string, t: Translation): string {
  const k = map[key];
  return k ? t[k] : key;
}

// The reason a GitHub import waits for GitHub's rate-limit reset.
const REASON_GITHUB_RATE_LIMITED = 'github.rate_limited';

// The phase as shown: a GitHub import waiting for a rate-limit reset reads as
// that wait, not as a job that has not started.
function phaseText(pr: StorageJobProgress, t: Translation): string {
  if (pr.reason === REASON_GITHUB_RATE_LIMITED) return t.storageJobWaitingGitHubRateLimit;
  return label(PHASE_LABEL, pr.phase, t);
}

// Why a queued job waits: the reason's label, or for a rate-limit wait (whose
// phase already says so) the reset time when GitHub named one.
function WaitReason({ pr, t }: Readonly<{ pr: StorageJobProgress; t: Translation }>) {
  let text = '';
  if (pr.reason === REASON_GITHUB_RATE_LIMITED) {
    const at = formatDate(pr.reset_at, '');
    if (at) text = t.githubRateLimitResetAt(at);
  } else if (pr.reason) {
    text = formatChatRunErrorCode(pr.reason, t);
  }
  if (!text) return null;
  return (
    <Typography variant="caption" component="div" color="text.secondary">
      {text}
    </Typography>
  );
}

function formatEta(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = s % 60;
  if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(r).padStart(2, '0')}`;
  return `${m}:${String(r).padStart(2, '0')}`;
}

type PollDeps = {
  listJobs: (id: string, opts: { active?: boolean; limit?: number }) => Promise<StorageJob[]>;
  loadHistory: (n: number) => Promise<void>;
  serverId: string;
  signal: AbortSignal;
  wait: AbortableSleep;
  limitRef: { current: number };
  setActive: (rows: StorageJob[]) => void;
  setError: (msg: string) => void;
  getT: () => Translation;
};
type PollState = { hadActive: boolean; historyLoaded: boolean; failures: number };
type PollStep = { stop: boolean; delay: number };

// One fetch of the poll loop: stop (nothing active any more, or aborted), or
// the wait before the next fetch (a failed fetch shows its error and backs off).
async function pollStep(d: PollDeps, st: PollState): Promise<PollStep> {
  try {
    if (!st.historyLoaded) {
      await d.loadHistory(d.limitRef.current);
      st.historyLoaded = true;
    }
    const rows = await d.listJobs(d.serverId, { active: true });
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setActive(rows);
    d.setError('');
    st.failures = 0;
    if (rows.length === 0) {
      // A job that just finished moves into the history.
      if (st.hadActive) await d.loadHistory(d.limitRef.current);
      return { stop: true, delay: 0 };
    }
    st.hadActive = true;
    return { stop: false, delay: JOBS_POLL_MS };
  } catch (err) {
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setError(formatPortalError(err, d.getT()));
    st.failures++;
    return {
      stop: false,
      delay: Math.min(JOBS_POLL_MAX_MS, JOBS_POLL_MS * 2 ** (st.failures - 1)),
    };
  }
}

// Waits out the delay; false when the wait was aborted.
async function waitUnlessAborted(d: PollDeps, delay: number): Promise<boolean> {
  try {
    await d.wait(delay, d.signal);
  } catch {
    return false;
  }
  return !d.signal.aborted;
}

async function pollStorageJobs(d: PollDeps): Promise<void> {
  const st: PollState = { hadActive: false, historyLoaded: false, failures: 0 };
  for (;;) {
    const step = await pollStep(d, st);
    if (step.stop || !(await waitUnlessAborted(d, step.delay))) return;
  }
}

// The job the page was opened for (?job=<id>, the matrix's link), '' when none.
function highlightedJobId(): string {
  return new URLSearchParams(window.location.search).get('job') ?? '';
}

// Marks the row of the linked job for assistive technology and the eye.
function highlightProps(job: StorageJob, highlighted: string) {
  return job.id === highlighted && highlighted !== ''
    ? { 'aria-current': 'true' as const, selected: true }
    : {};
}

export function StorageJobsSection({
  t,
  api,
  serverId,
  scope,
  sleep,
  canManage: canManageProp,
}: StorageJobsSectionProps) {
  // Follows the address bar: the link may change ?job= without a remount.
  const [highlighted, setHighlighted] = useState(highlightedJobId);
  useEffect(() => {
    const sync = () => setHighlighted(highlightedJobId());
    window.addEventListener('popstate', sync);
    return () => window.removeEventListener('popstate', sync);
  }, []);
  const [active, setActive] = useState<StorageJob[]>([]);
  const [history, setHistory] = useState<StorageJob[]>([]);
  const [limit, setLimit] = useState(PAGE);
  // The last fetch filled its limit, so older jobs may exist.
  const [more, setMore] = useState(false);
  const [error, setError] = useState('');
  const [cancelError, setCancelError] = useState('');
  const [cancelling, setCancelling] = useState<string[]>([]);
  // The ref guards a double click within one render; the state disables the button.
  const cancellingRef = useRef(new Set<string>());
  const [fetchedCanManage, setFetchedCanManage] = useState(false);
  // Bumped to restart the poll loop (refresh, cancel).
  const [kick, setKick] = useState(0);
  const limitRef = useRef(limit);
  limitRef.current = limit;
  // The loop reads the current messages without restarting on a language change.
  const tRef = useRef(t);
  tRef.current = t;
  // In the server scope whoever sees the list may cancel (the backend gate
  // is the same); in the storage scope the catalog's can_manage decides.
  const canManage = canManageProp ?? (scope === 'server' ? true : fetchedCanManage);

  const listJobs = useCallback(
    (id: string, opts: { active?: boolean; limit?: number }) => {
      const list = scope === 'server' ? api.listServerStorageJobs : api.listStorageJobs;
      if (!list) return Promise.reject(new Error(`no job list for scope ${scope}`));
      return list(id, opts);
    },
    [api, scope],
  );

  const getCatalog = api.getStorageCatalog;
  useEffect(() => {
    if (canManageProp !== undefined || scope === 'server' || !getCatalog) return;
    let live = true;
    getCatalog(serverId)
      .then((c) => live && setFetchedCanManage(c.can_manage))
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [canManageProp, scope, getCatalog, serverId]);

  const loadHistory = useCallback(
    async (n: number) => {
      const rows = await listJobs(serverId, { limit: n });
      setHistory(rows.filter((j) => j.state !== 'queued' && j.state !== 'running'));
      setMore(rows.length >= n);
    },
    [listJobs, serverId],
  );

  // The poll loop: one fetch, then another second only while a job is active.
  // A failed fetch shows its error inline and is retried with a growing wait.
  useEffect(() => {
    const ctl = new AbortController();
    const wait = sleep ?? abortableSleep;
    void pollStorageJobs({
      listJobs,
      loadHistory,
      serverId,
      signal: ctl.signal,
      wait,
      limitRef,
      setActive,
      setError,
      getT: () => tRef.current,
    });
    return () => ctl.abort();
  }, [listJobs, serverId, sleep, kick, loadHistory]);

  const loadMore = async () => {
    const next = limit + PAGE;
    setLimit(next);
    try {
      await loadHistory(next);
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  const cancel = async (id: string) => {
    // One cancel per job at a time: a double click sends one request.
    if (cancellingRef.current.has(id)) return;
    cancellingRef.current.add(id);
    setCancelling((prev) => [...prev, id]);
    setCancelError('');
    try {
      await api.cancelStorageJob(id);
    } catch (err) {
      setCancelError(formatPortalError(err, t));
    } finally {
      cancellingRef.current.delete(id);
      setCancelling((prev) => prev.filter((x) => x !== id));
    }
    setKick((k) => k + 1);
  };

  const jobError = (j: StorageJob) =>
    j.error_code ? formatChatRunErrorCode(j.error_code, t) : j.error_message;

  return (
    <>
      <Panel
        titleId="storage-jobs-active-heading"
        title={t.storageJobsActive}
        actions={
          <Button size="small" onClick={() => setKick((k) => k + 1)}>
            {t.storageCatalogRefresh}
          </Button>
        }
      >
        {error && <Alert severity="error">{error}</Alert>}
        {cancelError && <Alert severity="error">{cancelError}</Alert>}
        {active.length === 0 ? (
          <Typography variant="body2">{t.storageJobsNoneActive}</Typography>
        ) : (
          <Stack spacing={2}>
            {active.map((j) => {
              const pr = j.progress;
              const pct =
                pr && pr.bytes_total > 0
                  ? Math.min(100, (100 * pr.bytes_done) / pr.bytes_total)
                  : 0;
              return (
                <Box
                  key={j.id}
                  data-testid={`storage-active-job-${j.id}`}
                  aria-current={j.id === highlighted ? 'true' : undefined}
                  sx={j.id === highlighted ? { bgcolor: 'action.selected', p: 1 } : undefined}
                >
                  <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
                    <Typography variant="subtitle2" sx={{ flex: 1 }}>
                      {label(KIND_LABEL, j.kind, t)}: {packageLabel(j)}
                      {targetSuffix(j)}
                    </Typography>
                    <Typography variant="caption">{label(STATE_LABEL, j.state, t)}</Typography>
                    {canManage && (
                      <Button
                        size="small"
                        color="warning"
                        disabled={cancelling.includes(j.id)}
                        onClick={() => void cancel(j.id)}
                      >
                        {t.storageJobsCancel}
                      </Button>
                    )}
                  </Stack>
                  <LinearProgress
                    variant={pr && pr.bytes_total > 0 ? 'determinate' : 'indeterminate'}
                    value={pct}
                    aria-label={packageLabel(j)}
                  />
                  {pr && (
                    <Typography variant="caption" component="div">
                      {phaseText(pr, t)} · {formatBytes(pr.bytes_done)} /{' '}
                      {formatBytes(pr.bytes_total)}
                      {pr.rate_bps > 0 ? ` · ${formatBytes(pr.rate_bps)}/s` : ''}
                      {pr.eta_seconds != null
                        ? ` · ${t.storageJobEta} ${formatEta(pr.eta_seconds)}`
                        : ''}
                      {pr.current_file ? ` · ${pr.current_file}` : ''}
                    </Typography>
                  )}
                  <ReasonCaption job={j} t={t} />
                  {pr && <WaitReason pr={pr} t={t} />}
                  {canManage && <ScriptLog job={j} t={t} />}
                </Box>
              );
            })}
          </Stack>
        )}
      </Panel>
      <Panel titleId="storage-jobs-history-heading" title={t.storageJobsHistory}>
        {history.length === 0 ? (
          <Typography variant="body2">{t.storageJobsNoHistory}</Typography>
        ) : (
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>{t.storageJobColKind}</TableCell>
                <TableCell>{t.storageJobColPackage}</TableCell>
                <TableCell>{t.storageJobColUser}</TableCell>
                <TableCell>{t.storageJobColResult}</TableCell>
                <TableCell>{t.storageJobColError}</TableCell>
                <TableCell>{t.storageJobColStarted}</TableCell>
                <TableCell>{t.storageJobColFinished}</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {history.map((j) => (
                <Fragment key={j.id}>
                  <TableRow
                    data-testid={`storage-history-job-${j.id}`}
                    {...highlightProps(j, highlighted)}
                  >
                    <TableCell>
                      {label(KIND_LABEL, j.kind, t)}
                      <ReasonCaption job={j} t={t} />
                    </TableCell>
                    <TableCell>
                      {packageLabel(j)}
                      {targetSuffix(j)}
                    </TableCell>
                    <TableCell>{j.initiated_by_name || j.initiated_by}</TableCell>
                    <TableCell>{label(STATE_LABEL, j.state, t)}</TableCell>
                    <TableCell>{jobError(j)}</TableCell>
                    <TableCell>{formatDate(j.started_at ?? j.created_at, '')}</TableCell>
                    <TableCell>{formatDate(j.finished_at, '')}</TableCell>
                  </TableRow>
                  {canManage && j.script_log && (
                    <TableRow>
                      <TableCell colSpan={7}>
                        <ScriptLog job={j} t={t} />
                      </TableCell>
                    </TableRow>
                  )}
                </Fragment>
              ))}
            </TableBody>
          </Table>
        )}
        {more && <Button onClick={() => void loadMore()}>{t.storageJobsLoadMore}</Button>}
      </Panel>
    </>
  );
}
