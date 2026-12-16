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
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  PortalApiError,
  type GitHubListing,
  type GitHubRelease,
  type GitHubTrack,
  type StorageAgentStatus,
  type StoragePackage,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { GitHubAssetTable } from './GitHubAssetTable';
import { GitHubTrackTable } from './GitHubTrackTable';
import { trackOf } from './githubSourceRules';
import {
  assetDepIds,
  choiceOf,
  chosenAssets,
  editValid,
  initialEdits,
  sharedChosen,
  type AssetEdit,
  type AssetEdits,
} from './githubAssetEdits';

// The listing is polled once a second for at most a minute.
export const GITHUB_POLL_MS = 1000;
export const GITHUB_POLL_MAX = 60;

type Phase = 'idle' | 'listing' | 'ready' | 'failed' | 'timeout' | 'importing' | 'done';

type DialogApi = Pick<
  PortalApi,
  'requestGitHubListing' | 'getGitHubListing' | 'createGitHubImport'
>;

export type GitHubImportDialogProps = Readonly<{
  serverId: string;
  // The repository whose releases are listed (a source's).
  repo: string;
  status: StorageAgentStatus;
  // The server's catalog: the labels of suggested existing shared packages.
  packages: StoragePackage[];
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: DialogApi;
  // Replaceable in tests (the 1 s poll wait); rejects when the signal aborts.
  sleep?: AbortableSleep;
  // The release shown first (a notice's tag); the newest when absent or not
  // listed.
  initialTag?: string;
  // 'track' picks the assets a source tracks instead of importing: only a
  // complete, non-shared guess can be ticked, and the entries go to onTrack
  // (the dialog then closes). Default 'import'.
  mode?: 'import' | 'track';
  // Track mode: the patterns the source tracks already (shown ticked).
  trackedPatterns?: string[];
  onTrack?: (tracks: GitHubTrack[]) => void;
}>;

// Requests a listing and polls it until it is no longer pending: the final
// listing, 'timeout' after GITHUB_POLL_MAX polls, null once aborted.
async function pollListing(
  api: DialogApi,
  serverId: string,
  repo: string,
  wait: AbortableSleep,
  signal: AbortSignal,
): Promise<GitHubListing | 'timeout' | null> {
  let current = await api.requestGitHubListing(serverId, { repo });
  for (let polls = 0; current.state === 'pending'; polls++) {
    if (polls >= GITHUB_POLL_MAX) return 'timeout';
    await wait(GITHUB_POLL_MS, signal);
    if (signal.aborted) return null;
    current = await api.getGitHubListing(serverId, current.request_id);
  }
  return signal.aborted ? null : current;
}

type ListingRun = {
  api: DialogApi;
  serverId: string;
  repo: string;
  wait: AbortableSleep;
  signal: AbortSignal;
  t: Translation;
  setPhase: (p: Phase) => void;
  setListing: (l: GitHubListing) => void;
  setError: (msg: string) => void;
  onReady: (l: GitHubListing) => void;
};

// Runs one listing request to its end and records the outcome (nothing once
// aborted): ready (onReady first), failed, timed out, or the refusal.
async function runListing(r: ListingRun): Promise<void> {
  try {
    const res = await pollListing(r.api, r.serverId, r.repo, r.wait, r.signal);
    if (res === null) return;
    if (res === 'timeout') {
      r.setPhase('timeout');
      return;
    }
    r.setListing(res);
    if (res.state === 'ready') r.onReady(res);
    r.setPhase(res.state === 'ready' ? 'ready' : 'failed');
  } catch (err) {
    if (r.signal.aborted) return;
    r.setError(formatPortalError(err, r.t));
    r.setPhase('failed');
  }
}

// The listing of the open dialog's repository: requested when the dialog
// opens, polled until ready or failed, forgotten when it closes.
function useGitHubListing(p: GitHubImportDialogProps, onReady: (l: GitHubListing) => void) {
  const { serverId, repo, open, api, sleep, t } = p;
  const [phase, setPhase] = useState<Phase>('idle');
  const [listing, setListing] = useState<GitHubListing | null>(null);
  const [error, setError] = useState('');
  // The poll loop's controller: aborted on unmount, on close and on a new request.
  const pollRef = useRef<AbortController | null>(null);
  const readyRef = useRef(onReady);
  readyRef.current = onReady;

  const stop = () => {
    pollRef.current?.abort();
    pollRef.current = null;
  };

  const request = async () => {
    stop();
    const ctl = new AbortController();
    pollRef.current = ctl;
    setError('');
    setListing(null);
    setPhase('listing');
    await runListing({
      api,
      serverId,
      repo,
      wait: sleep ?? abortableSleep,
      signal: ctl.signal,
      t,
      setPhase,
      setListing,
      setError,
      onReady: (l) => readyRef.current(l),
    });
  };

  useEffect(() => {
    if (open) void request();
    else {
      setPhase('idle');
      setListing(null);
      setError('');
    }
    return stop;
    // The request is made once per opening of one repository.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, repo, serverId]);

  return { phase, setPhase, listing, error, setError, request };
}

// ids with id ticked (once) or unticked.
function toggled(ids: number[], id: number, on: boolean): number[] {
  const rest = ids.filter((x) => x !== id);
  return on ? [...rest, id] : rest;
}

// The release shown and the operator's choices in it.
function useAssetSelection(status: StorageAgentStatus) {
  const [tag, setTag] = useState('');
  const [chosen, setChosen] = useState<number[]>([]);
  const [edits, setEdits] = useState<AssetEdits>({});

  const show = (rel: GitHubRelease | undefined) => {
    setTag(rel?.tag ?? '');
    setChosen([]);
    setEdits(rel ? initialEdits(rel, status) : {});
  };
  const choose = (ids: number[]) => setChosen((prev) => Array.from(new Set([...prev, ...ids])));
  // Ticks or unticks one asset alone (the track mode has no dependencies).
  const toggleOnly = (id: number, on: boolean) => setChosen((prev) => toggled(prev, id, on));
  // Choosing a package chooses the assets of its ticked suggestions too.
  const toggleAsset = (id: number, on: boolean) => {
    if (!on) {
      setChosen((prev) => prev.filter((x) => x !== id));
      return;
    }
    const e = edits[id];
    choose([id, ...(e && !e.shared ? assetDepIds(e.deps) : [])]);
  };
  const toggleDep = (id: number, key: string, on: boolean) => {
    setEdits((prev) => {
      const deps = prev[id].deps.filter((k) => k !== key);
      return { ...prev, [id]: { ...prev[id], deps: on ? [...deps, key] : deps } };
    });
    if (on) choose(assetDepIds([key]));
  };
  const edit = (id: number, patch: Partial<AssetEdit>) =>
    setEdits((prev) => ({ ...prev, [id]: { ...prev[id], ...patch } }));

  return { tag, chosen, edits, show, toggleAsset, toggleOnly, toggleDep, edit };
}

// The release a ready listing shows first: the wanted tag when listed, else
// the newest.
function initialRelease(l: GitHubListing, tag: string | undefined): GitHubRelease | undefined {
  return l.releases.find((r) => r.tag === tag) ?? l.releases[0];
}

// The tracked entries of the ticked assets of release, the patterns tracked
// already left out.
function chosenTracks(
  release: GitHubRelease | undefined,
  chosen: number[],
  tracked: string[],
): GitHubTrack[] {
  const out: GitHubTrack[] = [];
  for (const a of release?.assets ?? []) {
    const entry = chosen.includes(a.id) ? trackOf(a, release?.tag ?? '') : null;
    if (entry && !tracked.includes(entry.pattern)) out.push(entry);
  }
  return out;
}

function releaseLabel(r: GitHubRelease, t: Translation): string {
  const pre = r.prerelease ? ` (${t.githubPrerelease})` : '';
  return `${r.tag}${pre} · ${formatDate(r.published_at, '')}`;
}

// Why a listing failed, with GitHub's rate-limit reset when it named one.
function ListingFailure({ listing, t }: Readonly<{ listing: GitHubListing; t: Translation }>) {
  const reset = formatDate(listing.rate_limit_reset, '');
  return (
    <Alert severity="error">
      <Box component="div">{formatChatRunErrorCode(listing.error_code, t)}</Box>
      {reset && <Box component="div">{t.githubRateLimitResetAt(reset)}</Box>}
    </Alert>
  );
}

// Refusals whose message names the field or the dependency at fault.
const DETAILED_IMPORT_CODES: ReadonlySet<string> = new Set([
  'storage.github_import_invalid',
  'storage.invalid_dependency',
  'storage.invalid_platform',
]);

// A refused import: the code's label, and the message where it names the field.
function importErrorText(err: unknown, t: Translation): string {
  const msg = formatPortalError(err, t);
  if (err instanceof PortalApiError && DETAILED_IMPORT_CODES.has(err.code) && err.message) {
    return `${msg} (${err.message})`;
  }
  return msg;
}

type Selection = ReturnType<typeof useAssetSelection>;

// The listing's progress: loading, timed out or failed.
function ListingState({
  phase,
  listing,
  t,
}: Readonly<{ phase: Phase; listing: GitHubListing | null; t: Translation }>) {
  if (phase === 'listing') {
    return (
      <Box>
        <Typography variant="body2">{t.githubListing}</Typography>
        <LinearProgress />
      </Box>
    );
  }
  if (phase === 'timeout') return <Alert severity="warning">{t.githubListingTimeout}</Alert>;
  if (phase === 'failed' && listing) return <ListingFailure listing={listing} t={t} />;
  return null;
}

// The release picker and the asset table of a ready listing.
function ReleaseView({
  listing,
  sel,
  editable,
  status,
  packages,
  tracked,
  t,
}: Readonly<{
  listing: GitHubListing;
  sel: Selection;
  editable: boolean;
  status: StorageAgentStatus;
  packages: StoragePackage[];
  // The tracked patterns in track mode; null when importing.
  tracked: string[] | null;
  t: Translation;
}>) {
  if (listing.releases.length === 0) {
    return <Typography variant="body2">{t.githubNoReleases}</Typography>;
  }
  const release = listing.releases.find((r) => r.tag === sel.tag);
  return (
    <>
      {listing.truncated && <Alert severity="warning">{t.githubTruncated}</Alert>}
      <TextField
        select
        size="small"
        label={t.githubRelease}
        value={sel.tag}
        disabled={!editable}
        onChange={(e) => sel.show(listing.releases.find((r) => r.tag === e.target.value))}
        slotProps={{ select: { native: true }, inputLabel: { shrink: true } }}
      >
        {listing.releases.map((r) => (
          <option key={r.tag} value={r.tag}>
            {releaseLabel(r, t)}
          </option>
        ))}
      </TextField>
      {release?.assets_truncated && <Alert severity="warning">{t.githubAssetsTruncated}</Alert>}
      {release && tracked && (
        <GitHubTrackTable
          release={release}
          chosen={sel.chosen}
          tracked={tracked}
          status={status}
          disabled={!editable}
          onToggle={sel.toggleOnly}
          t={t}
        />
      )}
      {release && !tracked && (
        <GitHubAssetTable
          release={release}
          chosen={sel.chosen}
          depTargets={sharedChosen(sel.chosen, sel.edits, status)}
          edits={sel.edits}
          status={status}
          packages={packages}
          disabled={!editable}
          onToggleAsset={sel.toggleAsset}
          onToggleDep={sel.toggleDep}
          onEdit={sel.edit}
          t={t}
        />
      )}
      {editable && sel.chosen.length === 0 && (
        <Typography variant="caption">{t.githubNoAssetChosen}</Typography>
      )}
    </>
  );
}

function ImportActions({
  phase,
  valid,
  startLabel,
  onRetry,
  onClose,
  onStart,
  t,
}: Readonly<{
  phase: Phase;
  valid: boolean;
  startLabel: string;
  onRetry: () => void;
  onClose: () => void;
  onStart: () => void;
  t: Translation;
}>) {
  const retry = phase === 'failed' || phase === 'timeout';
  const start = phase === 'ready' || phase === 'importing';
  return (
    <DialogActions>
      {retry && <Button onClick={onRetry}>{t.hfRetry}</Button>}
      <Button onClick={onClose} disabled={phase === 'importing'}>
        {t.hfClose}
      </Button>
      {start && (
        <Button variant="contained" disabled={phase === 'importing' || !valid} onClick={onStart}>
          {startLabel}
        </Button>
      )}
    </DialogActions>
  );
}

const SHOWS_RELEASE: ReadonlySet<Phase> = new Set<Phase>(['ready', 'importing', 'done']);

// What the dialog's start button does: its label, whether it can be
// pressed, and the action.
type StartAction = { label: string; valid: boolean; start: () => void };
type Listing = ReturnType<typeof useGitHubListing>;

// Import mode: the chosen assets with valid fields are imported as one
// request; done or the refusal is shown in the dialog.
function importAction(
  props: GitHubImportDialogProps,
  sel: Selection,
  lst: Listing,
  release: GitHubRelease | undefined,
): StartAction {
  const { serverId, status, onDone, t, api } = props;
  const picked = release ? chosenAssets(release, sel.chosen, sel.edits) : [];
  const run = async (listing: GitHubListing, rel: GitHubRelease) => {
    const targets = sharedChosen(sel.chosen, sel.edits, status);
    lst.setError('');
    lst.setPhase('importing');
    try {
      await api.createGitHubImport(serverId, {
        request_id: listing.request_id,
        tag: rel.tag,
        assets: picked.map((c) => choiceOf(c.asset, c.edit, targets, status)),
      });
      lst.setPhase('done');
      onDone();
    } catch (err) {
      lst.setError(importErrorText(err, t));
      lst.setPhase('ready');
    }
  };
  return {
    label: t.githubImportStart,
    valid: picked.length > 0 && picked.every((c) => editValid(c.asset, c.edit, status.versions)),
    start: () => {
      if (lst.listing && release) void run(lst.listing, release);
    },
  };
}

// Track mode: the ticked trackable assets go to onTrack and the dialog closes.
function trackAction(
  props: GitHubImportDialogProps,
  sel: Selection,
  release: GitHubRelease | undefined,
  tracked: string[],
): StartAction {
  const tracks = chosenTracks(release, sel.chosen, tracked);
  return {
    label: props.t.githubTrackStart,
    valid: tracks.length > 0,
    start: () => {
      props.onTrack?.(tracks);
      props.onClose();
    },
  };
}

export function GitHubImportDialog(props: GitHubImportDialogProps) {
  const { repo, status, packages, open, onClose, t } = props;
  const tracked = props.mode === 'track' ? (props.trackedPatterns ?? []) : null;
  const sel = useAssetSelection(status);
  const lst = useGitHubListing(props, (l) => sel.show(initialRelease(l, props.initialTag)));
  const { phase, listing } = lst;
  const release = listing?.releases.find((r) => r.tag === sel.tag);
  const action = tracked
    ? trackAction(props, sel, release, tracked)
    : importAction(props, sel, lst, release);
  const busy = phase === 'listing' || phase === 'importing';

  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="lg">
      <DialogTitle>{tracked ? t.githubTrackTitle(repo) : t.githubImportTitle(repo)}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          <ListingState phase={phase} listing={listing} t={t} />
          {SHOWS_RELEASE.has(phase) && listing && (
            <ReleaseView
              listing={listing}
              sel={sel}
              editable={phase === 'ready'}
              status={status}
              packages={packages}
              tracked={tracked}
              t={t}
            />
          )}
          {lst.error && <Alert severity="error">{lst.error}</Alert>}
          {phase === 'done' && <Alert severity="success">{t.githubImportDone}</Alert>}
        </Stack>
      </DialogContent>
      <ImportActions
        phase={phase}
        valid={action.valid}
        startLabel={action.label}
        onRetry={() => void lst.request()}
        onClose={onClose}
        onStart={action.start}
        t={t}
      />
    </Dialog>
  );
}
