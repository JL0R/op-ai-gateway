// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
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
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import type { ImageRolloutTarget, PortalServer } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { IconAction } from './shared/IconAction';
import { useToast } from './shared/ToastProvider';

// The most servers one rollout takes (the gateway's bound).
export const MAX_ROLLOUT_SERVERS = 32;
// The host of a storage-delivered image reference; the allowlist entry of an
// image name is "<host>/<name>" (Workload Containers §3.2).
const IMAGE_REGISTRY_HOST = 'op-images.invalid';
// The refusal an operator fixes on the server's agent.
const NOT_ALLOWED = 'image.not_allowed';

export type WorkloadImageRolloutApi = Pick<
  PortalApi,
  'listWorkloadServers' | 'rolloutWorkloadImage'
>;

export type WorkloadImageRolloutDialogProps = Readonly<{
  open: boolean;
  onClose: () => void;
  // A rollout was queued: the matrix behind the dialog is stale.
  onDone: () => void;
  t: Translation;
  api: WorkloadImageRolloutApi;
  name: string;
  version: string;
}>;

type Step = 'pick' | 'preview' | 'done';

// Pick the workload servers, preview the per-server verdicts, roll out.
export function WorkloadImageRolloutDialog({
  open,
  onClose,
  onDone,
  t,
  api,
  name,
  version,
}: WorkloadImageRolloutDialogProps) {
  const { showSuccess } = useToast();
  const [servers, setServers] = useState<PortalServer[] | null>(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [step, setStep] = useState<Step>('pick');
  const [rows, setRows] = useState<ImageRolloutTarget[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    if (!open) return;
    setStep('pick');
    setRows([]);
    setError('');
    let live = true;
    api
      .listWorkloadServers()
      .then((res) => {
        if (!live) return;
        setServers(res.data);
        setSelected(res.data.slice(0, MAX_ROLLOUT_SERVERS).map((s) => s.id));
      })
      .catch((err: unknown) => {
        if (!live) return;
        setServers([]);
        setError(formatPortalError(err, t));
      });
    return () => {
      live = false;
    };
    // The language changes the error text only; it must not reset the dialog.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, api]);

  const allowEntry = `${IMAGE_REGISTRY_HOST}/${name}`;

  function toggle(id: string, on: boolean) {
    setSelected((cur) => (on ? [...cur, id] : cur.filter((x) => x !== id)));
  }

  async function run(ids: string[], confirm: boolean) {
    setBusy(true);
    setError('');
    try {
      const res = await api.rolloutWorkloadImage(name, version, ids, confirm);
      setRows(res);
      if (confirm) {
        setStep('done');
        if (res.some((r) => r.job_id)) onDone();
      } else {
        setStep('preview');
      }
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function copyEntry() {
    try {
      await navigator.clipboard.writeText(allowEntry);
      showSuccess(t.copied);
    } catch {
      // No clipboard access (insecure context): the entry stays visible to copy by hand.
    }
  }

  const eligible = rows.filter((r) => r.eligible).map((r) => r.server_id);
  const queued = rows.filter((r) => r.job_id).length;
  const atLimit = selected.length >= MAX_ROLLOUT_SERVERS;

  function verdict(r: ImageRolloutTarget) {
    if (step === 'done' && r.job_id) return t.workloadImageRolloutQueued;
    if (r.eligible) return t.workloadImageRolloutEligible;
    const code = r.reason ?? '';
    return (
      <>
        <div>{code ? formatChatRunErrorCode(code, t) : ''}</div>
        {code === NOT_ALLOWED && (
          <Stack direction="row" sx={{ alignItems: 'center' }}>
            <Typography variant="caption" color="text.secondary">
              {t.workloadImageRolloutRemedyAllow(allowEntry)}
            </Typography>
            <IconAction
              label={t.workloadImageRolloutCopyEntry}
              icon={<ContentCopyIcon fontSize="small" />}
              onClick={() => void copyEntry()}
            />
          </Stack>
        )}
      </>
    );
  }

  return (
    <Dialog
      open={open}
      onClose={busy ? undefined : onClose}
      fullWidth
      maxWidth="md"
      aria-labelledby="workload-image-rollout-title"
    >
      <DialogTitle id="workload-image-rollout-title">
        {t.workloadImageRolloutTitle(name, version)}
      </DialogTitle>
      <DialogContent>
        {error && (
          <Alert severity="error" sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}
        {step === 'pick' && (
          <>
            <Typography variant="body2" sx={{ mb: 1 }}>
              {t.workloadImageRolloutIntro}
            </Typography>
            {servers !== null && servers.length === 0 && !error && (
              <Typography variant="body2">{t.workloadImageRolloutNoServers}</Typography>
            )}
            <Box role="group" aria-label={t.workloadImageRolloutServers}>
              <Stack>
                {(servers ?? []).map((s) => {
                  const on = selected.includes(s.id);
                  return (
                    <FormControlLabel
                      key={s.id}
                      label={s.name}
                      control={
                        <Checkbox
                          checked={on}
                          disabled={!on && atLimit}
                          onChange={(e) => toggle(s.id, e.target.checked)}
                        />
                      }
                    />
                  );
                })}
              </Stack>
            </Box>
            {atLimit && (
              <Typography variant="caption" color="text.secondary">
                {t.workloadImageRolloutLimit(MAX_ROLLOUT_SERVERS)}
              </Typography>
            )}
          </>
        )}
        {step !== 'pick' && (
          <>
            {step === 'done' && (
              <Alert severity={queued > 0 ? 'success' : 'info'} sx={{ mb: 2 }}>
                {t.workloadImageRolloutQueuedCount(queued)}
              </Alert>
            )}
            {step === 'preview' && eligible.length === 0 && (
              <Alert severity="warning" sx={{ mb: 2 }}>
                {t.workloadImageRolloutNothingEligible}
              </Alert>
            )}
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t.workloadImageRolloutColServer}</TableCell>
                  <TableCell>{t.workloadImageRolloutColPlatform}</TableCell>
                  <TableCell>{t.workloadImageRolloutColSize}</TableCell>
                  <TableCell>{t.workloadImageRolloutColVerdict}</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {rows.map((r) => (
                  <TableRow key={r.server_id}>
                    <TableCell>{r.server_name || r.server_id}</TableCell>
                    <TableCell>{r.platform || t.workloadImageRolloutUnknownPlatform}</TableCell>
                    <TableCell>{r.bytes > 0 ? formatBytes(r.bytes) : ''}</TableCell>
                    <TableCell>{verdict(r)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </>
        )}
      </DialogContent>
      <DialogActions>
        {step === 'preview' && (
          <Button type="button" disabled={busy} onClick={() => setStep('pick')}>
            {t.workloadImageRolloutBack}
          </Button>
        )}
        <Button type="button" disabled={busy} onClick={onClose}>
          {t.workloadImageRolloutClose}
        </Button>
        {step === 'pick' && (
          <Button
            variant="contained"
            type="button"
            disabled={busy || selected.length === 0}
            onClick={() => void run(selected, false)}
          >
            {t.workloadImageRolloutPreview}
          </Button>
        )}
        {step === 'preview' && (
          <Button
            variant="contained"
            type="button"
            disabled={busy || eligible.length === 0}
            onClick={() => void run(eligible, true)}
          >
            {t.workloadImageRolloutConfirm}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
