// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The settings of one GitHub source: its mode, the check interval in hours,
// the versions kept per build (mode auto only) and the tracked assets, picked
// in the track mode of the download dialog. Saved as a whole with PUT; the
// fields are checked against the gateway's bounds before.

import { useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  PortalApiError,
  type GitHubSource,
  type GitHubTrack,
  type StorageAgentStatus,
  type StoragePackage,
} from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { errorLabelByCode, formatPortalError } from './shared/format';
import type { AbortableSleep } from './shared/abortableSleep';
import { GitHubImportDialog } from './GitHubImportDialog';
import {
  GITHUB_MAX_CHECK_INTERVAL_H,
  GITHUB_MAX_KEEP_VERSIONS,
  GITHUB_MIN_CHECK_INTERVAL_H,
  GITHUB_MIN_KEEP_VERSIONS,
  GITHUB_SOURCE_MODES,
  checkIntervalSeconds,
  hoursOf,
  keepVersionsOf,
} from './githubSourceRules';

export const GITHUB_MODE_LABEL: Record<string, MessageKey> = {
  manual: 'githubModeManual',
  notify: 'githubModeNotify',
  auto: 'githubModeAuto',
};

type SettingsApi = Pick<
  PortalApi,
  'updateGitHubSource' | 'requestGitHubListing' | 'getGitHubListing' | 'createGitHubImport'
>;

export type GitHubSourceSettingsDialogProps = Readonly<{
  serverId: string;
  // The source being edited, kept while the dialog closes (so its title
  // stays); null before the first opening.
  source: GitHubSource | null;
  open: boolean;
  status: StorageAgentStatus;
  packages: StoragePackage[];
  onClose: () => void;
  // The source as the gateway answered the change.
  onSaved: (src: GitHubSource) => void;
  t: Translation;
  api: SettingsApi;
  sleep?: AbortableSleep;
}>;

// A refusal: the code's label and the server's message, which names the
// field at fault (storage.github_source_invalid) or what is missing. A code
// without a label already shows its message (formatPortalError).
function saveErrorText(err: unknown, t: Translation): string {
  const msg = formatPortalError(err, t);
  if (err instanceof PortalApiError && errorLabelByCode[err.code] && err.message) {
    return `${msg} (${err.message})`;
  }
  return msg;
}

// The editable fields, filled from the source each time the dialog opens.
function useSettingsForm(source: GitHubSource | null, open: boolean) {
  const [mode, setMode] = useState('manual');
  const [hours, setHours] = useState('');
  const [keep, setKeep] = useState('');
  const [tracked, setTracked] = useState<GitHubTrack[]>([]);
  useEffect(() => {
    if (!open || !source) return;
    setMode(source.mode);
    setHours(hoursOf(source.check_interval_seconds));
    setKeep(String(source.keep_versions));
    setTracked(source.tracked);
  }, [open, source]);
  const addTracks = (add: GitHubTrack[]) =>
    setTracked((prev) => [
      ...prev,
      ...add.filter((a) => !prev.some((p) => p.pattern === a.pattern)),
    ]);
  const removeTrack = (pattern: string) =>
    setTracked((prev) => prev.filter((p) => p.pattern !== pattern));
  return { mode, setMode, hours, setHours, keep, setKeep, tracked, addTracks, removeTrack };
}

type Form = ReturnType<typeof useSettingsForm>;

// The tracked entries with their coordinates (variant and platform only on
// an agent that holds them), each removable.
function TrackedList({
  form,
  versions,
  t,
}: Readonly<{ form: Form; versions: boolean; t: Translation }>) {
  if (form.tracked.length === 0) {
    return <Typography variant="body2">{t.githubTrackedEmpty}</Typography>;
  }
  return (
    <Stack spacing={0.5}>
      {form.tracked.map((tr) => (
        <Stack key={tr.pattern} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <Box sx={{ flex: 1, minWidth: 0 }}>
            <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
              {tr.pattern}
            </Typography>
            <Typography variant="caption" color="text.secondary">
              {(versions ? [tr.name, tr.variant, tr.platform] : [tr.name])
                .filter((x) => x !== '')
                .join(' · ')}
            </Typography>
          </Box>
          <Button
            size="small"
            color="error"
            aria-label={`${t.githubTrackedRemove}: ${tr.pattern}`}
            onClick={() => form.removeTrack(tr.pattern)}
          >
            {t.githubTrackedRemove}
          </Button>
        </Stack>
      ))}
    </Stack>
  );
}

// Mode, interval and (mode auto) the versions kept.
function ScheduleFields({
  form,
  intervalOk,
  keepOk,
  t,
}: Readonly<{ form: Form; intervalOk: boolean; keepOk: boolean; t: Translation }>) {
  return (
    <>
      <TextField
        select
        size="small"
        label={t.githubSourceMode}
        value={form.mode}
        onChange={(e) => form.setMode(e.target.value)}
        slotProps={{ select: { native: true }, inputLabel: { shrink: true } }}
      >
        {GITHUB_SOURCE_MODES.map((m) => (
          <option key={m} value={m}>
            {t[GITHUB_MODE_LABEL[m]]}
          </option>
        ))}
      </TextField>
      <TextField
        size="small"
        label={t.githubCheckIntervalHours}
        value={form.hours}
        error={!intervalOk}
        helperText={
          intervalOk
            ? undefined
            : t.githubCheckIntervalRange(GITHUB_MIN_CHECK_INTERVAL_H, GITHUB_MAX_CHECK_INTERVAL_H)
        }
        onChange={(e) => form.setHours(e.target.value)}
        slotProps={{ htmlInput: { inputMode: 'decimal' } }}
      />
      {form.mode === 'auto' && (
        <TextField
          size="small"
          label={t.githubKeepVersions}
          value={form.keep}
          error={!keepOk}
          helperText={
            keepOk
              ? t.githubKeepVersionsHelp
              : t.githubKeepVersionsRange(GITHUB_MIN_KEEP_VERSIONS, GITHUB_MAX_KEEP_VERSIONS)
          }
          onChange={(e) => form.setKeep(e.target.value)}
          slotProps={{ htmlInput: { inputMode: 'numeric' } }}
        />
      )}
    </>
  );
}

// Saves the form; the versions kept are sent as typed only in mode auto
// (otherwise the source's own stay).
function useSave(props: GitHubSourceSettingsDialogProps, form: Form) {
  const { serverId, source, open, onSaved, onClose, api, t } = props;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    if (open) setError('');
  }, [open, source]);
  const interval = checkIntervalSeconds(form.hours);
  const keep = form.mode === 'auto' ? keepVersionsOf(form.keep) : (source?.keep_versions ?? null);
  const save = async () => {
    if (!source || interval === null || keep === null) return;
    setBusy(true);
    setError('');
    try {
      const saved = await api.updateGitHubSource(serverId, source.id, {
        mode: form.mode,
        check_interval_seconds: interval,
        keep_versions: keep,
        tracked: form.tracked,
      });
      onSaved(saved);
      onClose();
    } catch (err) {
      setError(saveErrorText(err, t));
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, intervalOk: interval !== null, keepOk: keep !== null, save };
}

export function GitHubSourceSettingsDialog(props: GitHubSourceSettingsDialogProps) {
  const { serverId, source, open, status, packages, onClose, t, api, sleep } = props;
  const form = useSettingsForm(source, open);
  const sv = useSave(props, form);
  const [picking, setPicking] = useState(false);
  const repo = source?.repo ?? '';

  return (
    <>
      <Dialog
        open={open && source !== null}
        onClose={sv.busy ? undefined : onClose}
        fullWidth
        maxWidth="md"
      >
        <DialogTitle>{t.githubSourceSettingsTitle(repo)}</DialogTitle>
        <DialogContent>
          <Stack spacing={2} sx={{ mt: 1 }}>
            <ScheduleFields form={form} intervalOk={sv.intervalOk} keepOk={sv.keepOk} t={t} />
            <Typography variant="subtitle2">{t.githubTracked}</Typography>
            <TrackedList form={form} versions={status.versions} t={t} />
            {form.mode !== 'manual' && form.tracked.length === 0 && (
              <Alert severity="info">{t.githubSourceNoTracked}</Alert>
            )}
            <Box>
              <Button size="small" variant="outlined" onClick={() => setPicking(true)}>
                {t.githubTrackedChoose}
              </Button>
            </Box>
            {sv.error && <Alert severity="error">{sv.error}</Alert>}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button onClick={onClose} disabled={sv.busy}>
            {t.storageDeleteCancel}
          </Button>
          <Button
            variant="contained"
            disabled={sv.busy || !sv.intervalOk || !sv.keepOk}
            onClick={() => void sv.save()}
          >
            {t.githubSourceSave}
          </Button>
        </DialogActions>
      </Dialog>
      <GitHubImportDialog
        serverId={serverId}
        repo={repo}
        status={status}
        packages={packages}
        open={open && picking && source !== null}
        mode="track"
        trackedPatterns={form.tracked.map((tr) => tr.pattern)}
        onTrack={form.addTracks}
        onClose={() => setPicking(false)}
        onDone={() => undefined}
        t={t}
        api={api}
        sleep={sleep}
      />
    </>
  );
}
