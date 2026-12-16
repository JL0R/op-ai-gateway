// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  LinearProgress,
  MenuItem,
  Stack,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import {
  STORAGE_MODEL_CATEGORIES,
  type HFListing,
  type StorageAgentStatus,
  type StorageModelCategory,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import {
  formatChatRunErrorCode,
  formatPortalError,
  formatPortalErrorWithDetail,
} from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { STORAGE_CATEGORY_LABEL, safeSegment, variantOk } from './storagePackageName';

// The listing is polled once a second for at most a minute.
export const HF_POLL_MS = 1000;
export const HF_POLL_MAX = 60;

type Phase = 'form' | 'listing' | 'ready' | 'failed' | 'timeout' | 'importing' | 'done';

// The refusal whose message names the field at fault.
const HF_DETAIL_CODES: ReadonlySet<string> = new Set(['storage.hf_import_invalid']);

export type HFImportDialogProps = Readonly<{
  serverId: string;
  status: StorageAgentStatus;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: Pick<PortalApi, 'requestHFListing' | 'getHFListing' | 'createHFImport'>;
  // Replaceable in tests (the 1 s poll wait); rejects when the signal aborts.
  sleep?: AbortableSleep;
}>;

// The repo's last path segment is the suggested package name.
function nameFromRepo(repo: string): string {
  const parts = repo.trim().split('/');
  return parts.at(-1) ?? '';
}

// The repository and revision to list, while no listing is shown.
function ListingForm({
  repo,
  revision,
  onRepo,
  onRevision,
  busy,
  modelsDir,
  t,
}: Readonly<{
  repo: string;
  revision: string;
  onRepo: (v: string) => void;
  onRevision: (v: string) => void;
  busy: boolean;
  modelsDir: boolean;
  t: Translation;
}>) {
  return (
    <>
      <TextField
        label={t.hfRepo}
        value={repo}
        onChange={(e) => onRepo(e.target.value)}
        disabled={busy}
        size="small"
      />
      <TextField
        label={t.hfRevision}
        value={revision}
        onChange={(e) => onRevision(e.target.value)}
        disabled={busy}
        size="small"
      />
      {!modelsDir && <Alert severity="warning">{t.storageUploadKindModelDisabled}</Alert>}
    </>
  );
}

// The listing's progress: running, timed out or failed with its code.
function ListingStatus({
  phase,
  listing,
  t,
}: Readonly<{ phase: Phase; listing: HFListing | null; t: Translation }>) {
  if (phase === 'listing') {
    return (
      <Box>
        <Typography variant="body2">{t.hfListing}</Typography>
        <LinearProgress />
      </Box>
    );
  }
  if (phase === 'timeout') return <Alert severity="warning">{t.hfListingTimeout}</Alert>;
  if (phase === 'failed' && listing) {
    return <Alert severity="error">{formatChatRunErrorCode(listing.error_code, t)}</Alert>;
  }
  return null;
}

// The listed files with a box each; an unimportable one is disabled.
function ListingFiles({
  listing,
  chosen,
  editable,
  onToggle,
  t,
}: Readonly<{
  listing: HFListing | null;
  chosen: string[];
  editable: boolean;
  onToggle: (path: string, on: boolean) => void;
  t: Translation;
}>) {
  return (
    <>
      <Typography variant="subtitle2">
        {listing?.repo}@{(listing?.commit ?? '').slice(0, 12)}
      </Typography>
      {listing?.truncated && <Alert severity="warning">{t.hfTruncated}</Alert>}
      <Box role="group" aria-label={t.hfFilesHeading}>
        {(listing?.files ?? []).map((f) => (
          <Tooltip key={f.path} title={f.importable ? '' : t.hfNotImportable}>
            <Box component="span" sx={{ display: 'block' }}>
              <FormControlLabel
                disabled={!f.importable || !editable}
                control={
                  <Checkbox
                    size="small"
                    checked={chosen.includes(f.path)}
                    onChange={(e) => onToggle(f.path, e.target.checked)}
                  />
                }
                label={`${f.path} (${formatBytes(f.size)})`}
              />
            </Box>
          </Tooltip>
        ))}
      </Box>
    </>
  );
}

// The version and variant of the import (an agent that keeps versions only).
// Emptying the version clears the variant: a variant needs a version.
function VersionFields({
  version,
  variant,
  onVersion,
  onVariant,
  editable,
  t,
}: Readonly<{
  version: string;
  variant: string;
  onVersion: (v: string) => void;
  onVariant: (v: string) => void;
  editable: boolean;
  t: Translation;
}>) {
  const versionValid = version === '' || safeSegment(version);
  const variantValid = variantOk(variant);
  return (
    <>
      <TextField
        label={t.hfVersion}
        value={version}
        onChange={(e) => {
          onVersion(e.target.value);
          if (e.target.value === '') onVariant('');
        }}
        disabled={!editable}
        size="small"
        error={!versionValid}
        helperText={versionValid ? undefined : t.storageUploadErrModelVersion}
      />
      <TextField
        label={t.hfVariant}
        value={variant}
        onChange={(e) => onVariant(e.target.value)}
        disabled={!editable || version === ''}
        size="small"
        error={!variantValid}
        helperText={variantValid ? undefined : t.storageUploadErrVariant}
      />
    </>
  );
}

// The import's coordinates: name, version and variant, category and the
// shared box (an agent that holds shared packages only).
function ImportFields({
  form,
  status,
  editable,
  t,
}: Readonly<{
  form: ImportForm;
  status: StorageAgentStatus;
  editable: boolean;
  t: Translation;
}>) {
  const nameOk = safeSegment(form.name);
  return (
    <>
      <TextField
        label={t.hfName}
        value={form.name}
        onChange={(e) => form.setName(e.target.value)}
        disabled={!editable}
        size="small"
        error={form.name !== '' && !nameOk}
        helperText={form.name !== '' && !nameOk ? t.storageUploadErrName : undefined}
      />
      {status.versions && (
        <VersionFields
          version={form.version}
          variant={form.variant}
          onVersion={form.setVersion}
          onVariant={form.setVariant}
          editable={editable}
          t={t}
        />
      )}
      <TextField
        select
        label={t.storageUploadCategory}
        value={form.category}
        onChange={(e) => form.setCategory(e.target.value as StorageModelCategory)}
        disabled={!editable}
        size="small"
      >
        {STORAGE_MODEL_CATEGORIES.map((c) => (
          <MenuItem key={c} value={c}>
            {t[STORAGE_CATEGORY_LABEL[c]]}
          </MenuItem>
        ))}
      </TextField>
      {status.shared_packages && (
        <FormControlLabel
          control={
            <Checkbox
              size="small"
              checked={form.shared}
              onChange={(e) => form.setShared(e.target.checked)}
              disabled={!editable}
            />
          }
          label={t.storageUploadShared}
        />
      )}
    </>
  );
}

// The import's coordinates as edited; closing the dialog unticks shared.
function useImportForm(open: boolean) {
  const [category, setCategory] = useState<StorageModelCategory>('chat');
  const [name, setName] = useState('');
  const [version, setVersion] = useState('');
  const [variant, setVariant] = useState('');
  const [shared, setShared] = useState(false);
  useEffect(() => {
    if (!open) setShared(false);
  }, [open]);
  return {
    category,
    setCategory,
    name,
    setName,
    version,
    setVersion,
    variant,
    setVariant,
    shared,
    setShared,
  };
}
type ImportForm = ReturnType<typeof useImportForm>;

// The coordinates pass the server's rules (the version and variant only
// count on an agent that keeps them).
function formValid(f: ImportForm, versions: boolean): boolean {
  if (!safeSegment(f.name)) return false;
  if (!versions) return true;
  return (f.version === '' || safeSegment(f.version)) && variantOk(f.variant);
}

// The dialog's buttons for the phase: cancel a listing, back or retry, close,
// list the files, start the import.
function HFActions({
  phase,
  canList,
  canImport,
  onCancelListing,
  onBack,
  onRetry,
  onClose,
  onList,
  onImport,
  t,
}: Readonly<{
  phase: Phase;
  canList: boolean;
  canImport: boolean;
  onCancelListing: () => void;
  onBack: () => void;
  onRetry: () => void;
  onClose: () => void;
  onList: () => void;
  onImport: () => void;
  t: Translation;
}>) {
  const ready = phase === 'ready';
  return (
    <DialogActions>
      {phase === 'listing' && (
        <Button color="warning" onClick={onCancelListing}>
          {t.storageUploadCancel}
        </Button>
      )}
      {(ready || phase === 'failed' || phase === 'timeout') && (
        <Button onClick={ready ? onBack : onRetry}>{ready ? t.hfBack : t.hfRetry}</Button>
      )}
      {phase !== 'listing' && (
        <Button onClick={onClose} disabled={phase === 'importing'}>
          {t.hfClose}
        </Button>
      )}
      {phase === 'form' && (
        <Button variant="contained" disabled={!canList} onClick={onList}>
          {t.hfListFiles}
        </Button>
      )}
      {(ready || phase === 'importing') && (
        <Button variant="contained" disabled={!ready || !canImport} onClick={onImport}>
          {t.hfImportStart}
        </Button>
      )}
    </DialogActions>
  );
}

export function HFImportDialog({
  serverId,
  status,
  open,
  onClose,
  onDone,
  t,
  api,
  sleep,
}: HFImportDialogProps) {
  const [repo, setRepo] = useState('');
  const [revision, setRevision] = useState('main');
  const [phase, setPhase] = useState<Phase>('form');
  const [listing, setListing] = useState<HFListing | null>(null);
  const [chosen, setChosen] = useState<string[]>([]);
  const form = useImportForm(open);
  const [error, setError] = useState('');
  // The poll loop's controller: aborted on unmount, on close and on a new request.
  const pollRef = useRef<AbortController | null>(null);

  const stopPolling = () => {
    pollRef.current?.abort();
    pollRef.current = null;
  };
  useEffect(() => stopPolling, []);
  // Closing the dialog ends the poll and forgets the request.
  useEffect(() => {
    if (open) return;
    stopPolling();
    setPhase('form');
    setListing(null);
    setChosen([]);
    setError('');
  }, [open]);

  const requestListing = async () => {
    stopPolling();
    const ctl = new AbortController();
    pollRef.current = ctl;
    setError('');
    setListing(null);
    setChosen([]);
    setPhase('listing');
    const wait = sleep ?? abortableSleep;
    try {
      let current = await api.requestHFListing(serverId, {
        repo: repo.trim(),
        revision: revision.trim() || 'main',
      });
      let polls = 0;
      while (current.state === 'pending') {
        if (polls >= HF_POLL_MAX) {
          setPhase('timeout');
          return;
        }
        await wait(HF_POLL_MS, ctl.signal);
        if (ctl.signal.aborted) return;
        current = await api.getHFListing(serverId, current.request_id);
        polls++;
      }
      if (ctl.signal.aborted) return;
      setListing(current);
      if (current.state === 'ready') {
        form.setName(nameFromRepo(current.repo || repo));
        // The short commit is the default version, so a later import of the
        // same repository at another commit sits next to this one. A server
        // that cannot hold versions imports unversioned.
        form.setVersion(status.versions ? current.commit.slice(0, 12) : '');
        form.setVariant('');
        setPhase('ready');
      } else {
        setPhase('failed');
      }
    } catch (err) {
      if (ctl.signal.aborted) return;
      setError(formatPortalError(err, t));
      setPhase('form');
    }
  };

  const startImport = async () => {
    if (!listing) return;
    setError('');
    setPhase('importing');
    try {
      await api.createHFImport(serverId, {
        request_id: listing.request_id,
        category: form.category,
        name: form.name,
        version: status.versions ? form.version : '',
        variant: status.versions ? form.variant : '',
        ...(status.shared_packages && form.shared ? { shared: true } : {}),
        // Never a path the storage layout cannot hold, whatever was ticked.
        paths: chosen.filter((p) => listing.files.some((f) => f.path === p && f.importable)),
      });
      setPhase('done');
      onDone();
    } catch (err) {
      // A message that names the field helps; the code is already in the label.
      setError(formatPortalErrorWithDetail(err, t, HF_DETAIL_CODES));
      setPhase('ready');
    }
  };

  const toggle = (path: string, on: boolean) =>
    setChosen((prev) => (on ? [...prev, path] : prev.filter((p) => p !== path)));

  const busy = phase === 'listing' || phase === 'importing';
  const showListing = phase === 'ready' || phase === 'importing' || phase === 'done';

  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.hfImportTitle}</DialogTitle>
      <DialogContent>
        <Stack spacing={2} sx={{ mt: 1 }}>
          {(phase === 'form' || phase === 'listing') && (
            <ListingForm
              repo={repo}
              revision={revision}
              onRepo={setRepo}
              onRevision={setRevision}
              busy={busy}
              modelsDir={status.models_dir}
              t={t}
            />
          )}
          <ListingStatus phase={phase} listing={listing} t={t} />
          {showListing && (
            <>
              <ListingFiles
                listing={listing}
                chosen={chosen}
                editable={phase === 'ready'}
                onToggle={toggle}
                t={t}
              />
              <ImportFields form={form} status={status} editable={phase === 'ready'} t={t} />
              {phase === 'ready' && chosen.length === 0 && (
                <Typography variant="caption">{t.hfNoFileChosen}</Typography>
              )}
            </>
          )}
          {error && <Alert severity="error">{error}</Alert>}
          {phase === 'done' && <Alert severity="success">{t.hfImportDone}</Alert>}
        </Stack>
      </DialogContent>
      <HFActions
        phase={phase}
        canList={repo.trim() !== '' && status.models_dir}
        canImport={chosen.length > 0 && formValid(form, status.versions)}
        onCancelListing={() => {
          stopPolling();
          setPhase('form');
        }}
        onBack={() => setPhase('form')}
        onRetry={() => void requestListing()}
        onClose={onClose}
        onList={() => void requestListing()}
        onImport={() => void startImport()}
        t={t}
      />
    </Dialog>
  );
}
