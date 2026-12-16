// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  IconButton,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import type { InstalledDependency, InstalledPackage, InstalledPackages, PerfDisk } from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { formatBytes, formatDiskBytes } from './shared/formatBytes';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { Panel } from './shared/Panel';
import { storagePackageLabel } from './storagePackageName';

// While a delete or a verify is active the list is polled once a second.
export const INSTALLED_POLL_MS = 1000;
// After a failed fetch the wait doubles (1 s, 2 s, 4 s ...) up to this.
export const INSTALLED_POLL_MAX_MS = 5000;
// A finished delete leaves the row until the agent's next telemetry sample;
// wait for that this many polls at most.
export const INSTALLED_GONE_MAX_POLLS = 120;

export type InstalledPackagesSectionProps = Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    'listInstalledPackages' | 'deleteInstalledPackage' | 'verifyInstalledPackage'
  > &
    Partial<Pick<PortalApi, 'serverPerfHistory'>>;
  serverId: string;
  // Replaceable in tests (the poll wait); rejects when the signal aborts.
  sleep?: AbortableSleep;
}>;

// The agent may still report a delete as queued; it shows as running.
function deleteActive(p: InstalledPackage): boolean {
  const s = p.delete_job?.state;
  return s === 'queued' || s === 'running';
}

function deleteSettledBad(p: InstalledPackage): boolean {
  const s = p.delete_job?.state;
  return s === 'failed' || s === 'cancelled';
}

// The agent reports a running verify as verifying; the job is running.
function verifyActive(p: InstalledPackage): boolean {
  const s = p.verify_job?.state;
  return s === 'queued' || s === 'running';
}

// A delete or a verify of the package is active.
function jobActive(p: InstalledPackage): boolean {
  return deleteActive(p) || verifyActive(p);
}

// The verify line of the status cell: running, verified unchanged (with when
// it finished), cancelled (by an operator or by a delete of the package), a
// mismatch with the differing path relative to the package root, or another
// failure with its label; '' without a verify.
function verifyStatus(p: InstalledPackage, t: Translation): string {
  const j = p.verify_job;
  if (!j) return '';
  if (verifyActive(p)) return t.installedPackagesVerifying;
  if (j.state === 'done') return t.installedPackagesVerified(formatDate(j.finished_at ?? '', ''));
  if (j.state === 'cancelled') return t.installedPackagesVerifyCancelled;
  if (j.error_code === 'install.verify_mismatch') {
    return t.installedPackagesVerifyMismatch(j.error_message);
  }
  const msg = j.error_code ? formatChatRunErrorCode(j.error_code, t) : j.error_message;
  return msg ? `${t.installedPackagesVerifyFailed}: ${msg}` : t.installedPackagesVerifyFailed;
}

// A delete finished (done) whose row has not gone yet: the next telemetry
// sample removes it. The DTO drops a done delete_job, so a row whose delete
// was started in this view and that shows neither an active nor a failed
// delete is done too.
function deleteDone(p: InstalledPackage, startedHere: boolean): boolean {
  if (p.delete_job?.state === 'done') return true;
  return startedHere && !deleteActive(p) && !deleteSettledBad(p);
}

// Volumes of the newest perf point that carries any (a loop: the TS lib
// predates Array.prototype.findLast).
function latestInstallDisks(points: { disks?: PerfDisk[] }[]): PerfDisk[] {
  for (let i = points.length - 1; i >= 0; i--) {
    const disks = points[i].disks;
    if (disks && disks.length > 0) {
      return disks.filter((d) => d.dirs.some((k) => k.startsWith('install_')));
    }
  }
  return [];
}

type PollDeps = {
  api: InstalledPackagesSectionProps['api'];
  serverId: string;
  signal: AbortSignal;
  wait: AbortableSleep;
  setData: (res: InstalledPackages) => void;
  setError: (msg: string) => void;
  getT: () => Translation;
  deleted: Set<string>;
};
type PollState = { failures: number; goneWaits: number };
type PollStep = { stop: boolean; delay: number };

// Whether another poll is due after a successful fetch: while a delete or a
// verify is active (or a finished delete's row has not gone yet). Forgets the
// deleted ids whose row is gone.
function pollAgain(res: InstalledPackages, deleted: Set<string>, st: PollState): boolean {
  const listed = new Set(res.packages.map((p) => p.install_job_id));
  for (const id of deleted) if (!listed.has(id)) deleted.delete(id);
  const pending = res.packages.some(
    (p) => jobActive(p) || (deleted.has(p.install_job_id) && !deleteSettledBad(p)),
  );
  if (!pending) return false;
  // An active delete or verify polls without limit; only the wait for a
  // vanished row is bounded.
  return res.packages.some(jobActive) || ++st.goneWaits <= INSTALLED_GONE_MAX_POLLS;
}

// One fetch of the poll loop: stop, or the wait before the next fetch (a
// failed fetch shows its error and backs off).
async function pollStep(d: PollDeps, st: PollState): Promise<PollStep> {
  try {
    const res = await d.api.listInstalledPackages(d.serverId);
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setData(res);
    d.setError('');
    st.failures = 0;
    return { stop: !pollAgain(res, d.deleted, st), delay: INSTALLED_POLL_MS };
  } catch (err) {
    if (d.signal.aborted) return { stop: true, delay: 0 };
    d.setError(formatPortalError(err, d.getT()));
    st.failures++;
    const delay = Math.min(INSTALLED_POLL_MAX_MS, INSTALLED_POLL_MS * 2 ** (st.failures - 1));
    return { stop: false, delay };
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

async function pollInstalledPackages(d: PollDeps): Promise<void> {
  const st: PollState = { failures: 0, goneWaits: 0 };
  for (;;) {
    const step = await pollStep(d, st);
    if (step.stop || !(await waitUnlessAborted(d, step.delay))) return;
  }
}

// The kind column: the localized kind, an unknown kind as sent.
function kindLabel(t: Translation, kind: string): string {
  if (kind === 'binary') return t.installedPackagesKindBinary;
  if (kind === 'model') return t.installedPackagesKindModel;
  return kind;
}

// Where the package is installed: native, or the distro of a WSL target.
function targetLabel(t: Translation, target: string): string {
  if (target.startsWith('wsl:')) return `WSL ${target.slice(4)}`;
  return t.installedPackagesTargetNative;
}

// The agent's fixed verification failure classes; another one shows as sent.
const VERIFY_CLASS_LABEL: Record<string, MessageKey> = {
  'file missing': 'installedPackagesVerifyClassFileMissing',
  'file changed': 'installedPackagesVerifyClassFileChanged',
  'unexpected file': 'installedPackagesVerifyClassUnexpectedFile',
  'link changed': 'installedPackagesVerifyClassLinkChanged',
  'verification error': 'installedPackagesVerifyClassVerificationError',
};

// The "state changed" tooltip: that the digests differ (when they do), the
// verification result with since when it holds, and that the witness is
// display only.
function StateChangedHint({ p, t }: Readonly<{ p: InstalledPackage; t: Translation }>) {
  const v = p.verification;
  const digestsDiffer =
    p.snapshot_digest !== '' &&
    p.install_snapshot_digest !== '' &&
    p.snapshot_digest !== p.install_snapshot_digest;
  let verification = '';
  if (v) {
    const since = formatDate(v.at, '');
    if (v.state === 'failed') {
      const key = VERIFY_CLASS_LABEL[v.class ?? ''];
      verification = t.installedPackagesVerificationFailed(key ? t[key] : (v.class ?? ''), since);
    } else if (v.state === 'ok') {
      verification = t.installedPackagesVerificationOk(since);
    }
  }
  return (
    <>
      {digestsDiffer && <div>{t.installedPackagesStateDiffers}</div>}
      {verification && <div>{verification}</div>}
      <div>{t.installedPackagesWitnessHint}</div>
    </>
  );
}

// The category (when set) in front of the label the other storage views show.
function packageName(p: InstalledPackage | InstalledDependency): string {
  const category = p.category ? `${p.category}/` : '';
  return `${category}${storagePackageLabel(p)}`;
}

// Shared state under the name: the shared badge, how a shared package is held
// (only as a dependency, or kept because it was copied explicitly) and the
// shared packages the package depends on.
function SharedInfo({ p, t }: Readonly<{ p: InstalledPackage; t: Translation }>) {
  const deps = p.dependencies ?? [];
  return (
    <>
      {p.shared && (
        <Stack direction="row" spacing={0.5} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
          <Chip size="small" color="info" label={t.installedPackagesShared} />
          {p.as_dependency ? (
            <Tooltip title={t.installedPackagesAsDependencyHint}>
              <Chip size="small" variant="outlined" label={t.installedPackagesAsDependency} />
            </Tooltip>
          ) : (
            <Tooltip title={t.installedPackagesKeptHint}>
              <Chip size="small" variant="outlined" label={t.installedPackagesKept} />
            </Tooltip>
          )}
        </Stack>
      )}
      {deps.length > 0 && (
        <Typography variant="caption" component="div" sx={{ wordBreak: 'break-all' }}>
          {`${t.installedPackagesDependsOn}: ${deps.map(packageName).join(', ')}`}
        </Typography>
      )}
    </>
  );
}

// The row's actions: Verify (only for an agent that can verify) and Delete,
// both disabled while a delete is active or a finished one's row waits to
// vanish (busy), and while a verify of the package runs (Delete is held until
// the verify stopped, so it never races the agent's reading of the files).
function RowActions({
  p,
  t,
  busy,
  canVerify,
  onVerify,
  onDelete,
}: Readonly<{
  p: InstalledPackage;
  t: Translation;
  busy: boolean;
  canVerify: boolean;
  onVerify: () => void;
  onDelete: () => void;
}>) {
  const name = packageName(p);
  return (
    <>
      {canVerify && (
        <Tooltip title={t.installedPackagesVerifyHint}>
          <span>
            <Button
              size="small"
              disabled={busy || verifyActive(p)}
              aria-label={`${t.installedPackagesVerify}: ${name}`}
              onClick={onVerify}
            >
              {t.installedPackagesVerify}
            </Button>
          </span>
        </Tooltip>
      )}
      <Button
        size="small"
        color="error"
        disabled={busy || verifyActive(p)}
        aria-label={`${t.installedPackagesDelete}: ${name}`}
        onClick={onDelete}
      >
        {t.installedPackagesDelete}
      </Button>
    </>
  );
}

export function InstalledPackagesSection({
  t,
  api,
  serverId,
  sleep,
}: InstalledPackagesSectionProps) {
  const [data, setData] = useState<InstalledPackages | null>(null);
  const [error, setError] = useState('');
  const [actionError, setActionError] = useState('');
  const [copied, setCopied] = useState('');
  const [deleting, setDeleting] = useState<InstalledPackage | null>(null);
  const [disks, setDisks] = useState<PerfDisk[]>([]);
  // Bumped to restart the poll loop (refresh, delete).
  const [kick, setKick] = useState(0);
  // Install job ids a delete was started for in this view: their row is
  // expected to vanish with the next telemetry sample.
  const deletedRef = useRef(new Set<string>());
  const tRef = useRef(t);
  tRef.current = t;

  // The poll loop: one fetch, then another second only while a delete is
  // active (or a finished delete's row has not gone yet). A failed fetch shows
  // its error and is retried with a growing wait.
  useEffect(() => {
    const ctl = new AbortController();
    const wait = sleep ?? abortableSleep;
    void pollInstalledPackages({
      api,
      serverId,
      signal: ctl.signal,
      wait,
      setData,
      setError,
      getT: () => tRef.current,
      deleted: deletedRef.current,
    });
    return () => ctl.abort();
  }, [api, serverId, sleep, kick]);

  // Disk usage from the Phase 1 performance data; best effort.
  const perf = api.serverPerfHistory;
  useEffect(() => {
    if (!perf) return;
    let live = true;
    perf(serverId, '5m')
      .then((h) => live && setDisks(latestInstallDisks(h.points ?? [])))
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [perf, serverId]);

  const copyPath = async (p: InstalledPackage) => {
    setActionError('');
    try {
      await navigator.clipboard.writeText(p.path);
      setCopied(p.install_job_id);
    } catch {
      setCopied('');
      setActionError(t.installedPackagesCopyFailed);
    }
  };

  const confirmDelete = useCallback(async () => {
    const target = deleting;
    setDeleting(null);
    if (!target) return;
    setActionError('');
    try {
      await api.deleteInstalledPackage(serverId, target.install_job_id);
      deletedRef.current.add(target.install_job_id);
    } catch (err) {
      setActionError(formatPortalError(err, tRef.current));
    }
    setKick((k) => k + 1);
  }, [api, deleting, serverId]);

  const startVerify = useCallback(
    async (p: InstalledPackage) => {
      setActionError('');
      try {
        await api.verifyInstalledPackage(serverId, p.install_job_id);
      } catch (err) {
        setActionError(formatPortalError(err, tRef.current));
      }
      setKick((k) => k + 1);
    },
    [api, serverId],
  );

  const pkgName = packageName;

  const status = (p: InstalledPackage) => {
    if (deleteActive(p)) return t.installedPackagesDeleting;
    if (deleteDone(p, deletedRef.current.has(p.install_job_id))) return t.installedPackagesDeleted;
    if (deleteSettledBad(p) && p.delete_job) {
      const j = p.delete_job;
      const msg = j.error_code ? formatChatRunErrorCode(j.error_code, t) : j.error_message;
      const detail = msg ? `: ${msg}` : '';
      return `${t.installedPackagesDeleteFailed}${detail}`;
    }
    return '';
  };

  return (
    <>
      <Panel
        titleId="installed-packages-heading"
        title={t.installedPackagesTitle}
        actions={
          <Button size="small" onClick={() => setKick((k) => k + 1)}>
            {t.installedPackagesRefresh}
          </Button>
        }
      >
        {error && <Alert severity="error">{error}</Alert>}
        {actionError && <Alert severity="error">{actionError}</Alert>}
        {data && !data.supported && <Alert severity="info">{t.installedPackagesUnsupported}</Alert>}
        {data?.supported && !data.allow_installed_binaries && (
          <Alert severity="warning">{t.installedPackagesOptInBanner}</Alert>
        )}
        {disks.length > 0 && (
          <Stack spacing={0.5} sx={{ mb: 1 }}>
            {disks.map((d) => (
              <Typography key={d.volume} variant="body2" data-testid="installed-disk">
                {t.installedPackagesDisk(
                  formatDiskBytes(d.free_bytes),
                  formatDiskBytes(d.total_bytes),
                )}
              </Typography>
            ))}
          </Stack>
        )}
        {data?.supported &&
          (data.packages.length === 0 ? (
            <Typography variant="body2">{t.installedPackagesNone}</Typography>
          ) : (
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t.installedPackagesColKind}</TableCell>
                  <TableCell>{t.installedPackagesColCategory}</TableCell>
                  <TableCell>{t.installedPackagesColName}</TableCell>
                  <TableCell>{t.installedPackagesColVersion}</TableCell>
                  <TableCell>{t.installedPackagesColSize}</TableCell>
                  <TableCell>{t.installedPackagesColInstalled}</TableCell>
                  <TableCell>{t.installedPackagesColTarget}</TableCell>
                  <TableCell>{t.installedPackagesColPath}</TableCell>
                  <TableCell>{t.installedPackagesColStatus}</TableCell>
                  <TableCell />
                </TableRow>
              </TableHead>
              <TableBody>
                {data.packages.map((p) => {
                  // No second delete while one runs or a finished one's row
                  // waits to vanish (it would only answer not-found).
                  const busy =
                    deleteActive(p) || deleteDone(p, deletedRef.current.has(p.install_job_id));
                  const verifyLine = verifyStatus(p, t);
                  return (
                    <TableRow key={p.install_job_id} data-testid={`installed-${p.install_job_id}`}>
                      <TableCell>{kindLabel(t, p.kind)}</TableCell>
                      <TableCell>{p.category}</TableCell>
                      <TableCell>
                        {p.name}
                        <SharedInfo p={p} t={t} />
                      </TableCell>
                      <TableCell>{p.variant ? `${p.version} (${p.variant})` : p.version}</TableCell>
                      <TableCell>{formatBytes(p.bytes)}</TableCell>
                      <TableCell>{formatDate(p.installed_at, '')}</TableCell>
                      <TableCell>{targetLabel(t, p.target)}</TableCell>
                      <TableCell>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.5 }}>
                          <Typography
                            variant="body2"
                            component="code"
                            sx={{ wordBreak: 'break-all' }}
                          >
                            {p.path}
                          </Typography>
                          <Tooltip
                            title={
                              copied === p.install_job_id
                                ? t.installedPackagesCopied
                                : t.installedPackagesCopyPath
                            }
                          >
                            <IconButton
                              size="small"
                              aria-label={`${t.installedPackagesCopyPath}: ${pkgName(p)}`}
                              onClick={() => void copyPath(p)}
                            >
                              <ContentCopyIcon fontSize="small" />
                            </IconButton>
                          </Tooltip>
                        </Box>
                      </TableCell>
                      <TableCell>
                        <Stack spacing={0.5} sx={{ alignItems: 'flex-start' }}>
                          {p.state_changed && (
                            <Tooltip title={<StateChangedHint p={p} t={t} />}>
                              <Chip
                                size="small"
                                color="warning"
                                variant="outlined"
                                label={t.installedPackagesStateChanged}
                              />
                            </Tooltip>
                          )}
                          {p.installed_earlier && (
                            <Tooltip title={t.installedPackagesEarlierContentHint}>
                              <Chip
                                size="small"
                                color="info"
                                variant="outlined"
                                label={t.installedPackagesEarlierContent}
                              />
                            </Tooltip>
                          )}
                          {status(p)}
                          {verifyLine && (
                            <Typography variant="body2" sx={{ wordBreak: 'break-all' }}>
                              {verifyLine}
                            </Typography>
                          )}
                        </Stack>
                      </TableCell>
                      <TableCell>
                        <RowActions
                          p={p}
                          t={t}
                          busy={busy}
                          canVerify={data.verify_supported === true}
                          onVerify={() => void startVerify(p)}
                          onDelete={() => setDeleting(p)}
                        />
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          ))}
      </Panel>
      <ConfirmDialog
        open={deleting !== null}
        title={t.installedPackagesDeleteConfirmTitle}
        body={deleting ? t.installedPackagesDeleteConfirmBody(pkgName(deleting)) : ''}
        confirmLabel={t.installedPackagesDelete}
        cancelLabel={t.installedPackagesDeleteCancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
    </>
  );
}
