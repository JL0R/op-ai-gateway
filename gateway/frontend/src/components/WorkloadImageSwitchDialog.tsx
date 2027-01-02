// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Alert,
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
import {
  IMAGE_REGISTRY_HOST,
  type ImageSwitchPreview,
  type WorkloadImageSwitch,
  type WorkloadImageSwitchRef,
} from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { IconAction } from './shared/IconAction';
import { useToast } from './shared/ToastProvider';

// The refusal an operator fixes on the server's agent.
const NOT_ALLOWED = 'image.not_allowed';
const WAITING_IDLE = 'waiting_idle';

export type WorkloadImageSwitchApi = Pick<
  PortalApi,
  | 'previewWorkloadImageSwitch'
  | 'applyWorkloadImageSwitch'
  | 'rollbackWorkloadImageSwitch'
  | 'forceWorkloadImageSwitch'
>;

export type WorkloadImageSwitchDialogProps = Readonly<{
  open: boolean;
  onClose: () => void;
  // A switch, rollback or force was recorded: the list behind the dialog is stale.
  onDone: () => void;
  t: Translation;
  api: WorkloadImageSwitchApi;
  // The catalog image to switch to, and its version ('' is the latest).
  name: string;
  toVersion: string;
  // The definitions to switch (container ids; an agent template's container_id).
  definitionIds: string[];
  // Set: the dialog rolls this switch back instead of previewing a switch.
  rollback?: WorkloadImageSwitchRef;
  // The name of the rolled-back definition (rollback mode has no preview rows).
  definitionName?: string;
  // Set: the dialog offers to turn auto-update on with the switch (ticked by
  // default) and sends image_auto_update true when it stays ticked. A move
  // to the catalog image sets it: the definition then follows new versions.
  offerAutoUpdate?: boolean;
  // With offerAutoUpdate: whether the box starts ticked (default true). The
  // old-version row of the problems panel starts it unticked: it must not
  // turn the chain on for a definition the operator kept off.
  autoUpdateDefault?: boolean;
}>;

const STATE_LABEL: Record<string, MessageKey> = {
  applied: 'workloadImageSwitchStateApplied',
  queued: 'workloadImageSwitchStateQueued',
  waiting_idle: 'workloadImageSwitchStateWaitingIdle',
  failed: 'workloadImageSwitchStateFailed',
  rolled_back: 'workloadImageSwitchStateRolledBack',
  superseded: 'workloadImageSwitchStateSuperseded',
  cancelled: 'workloadImageSwitchStateCancelled',
};

function stateLabel(t: Translation, state: string): string {
  const key = STATE_LABEL[state];
  return key ? (t[key] as string) : state;
}

function versionText(t: Translation, version: string | undefined): string {
  return version || t.workloadImageSwitchUnknownVersion;
}

// What the switch does to the definition's live work: a confirmed switch
// applies at once, so an agent definition ends its live sessions and any other
// its live instances.
function liveText(t: Translation, r: ImageSwitchPreview): string {
  if (r.workload_type === 'agent') {
    return r.live_sessions > 0
      ? t.workloadImageSwitchLiveSessionsEnd(r.live_sessions)
      : t.workloadImageSwitchNoLive;
  }
  return r.live_instances > 0
    ? t.workloadImageSwitchLiveEnds(r.live_instances)
    : t.workloadImageSwitchNoLive;
}

// Preview the switch of definitions to a catalog version and confirm it, or roll
// a switch back. After a confirm each recorded switch shows its state; one
// waiting for its definition to be idle offers "switch now", which ends the
// live work.
export function WorkloadImageSwitchDialog({
  open,
  onClose,
  onDone,
  t,
  api,
  name,
  toVersion,
  definitionIds,
  rollback,
  definitionName: givenName = '',
  offerAutoUpdate = false,
  autoUpdateDefault = true,
}: WorkloadImageSwitchDialogProps) {
  const { showSuccess, showError } = useToast();
  const [rows, setRows] = useState<ImageSwitchPreview[] | null>(null);
  const [results, setResults] = useState<WorkloadImageSwitch[] | null>(null);
  const [busy, setBusy] = useState(false);
  // The switch whose "switch now" awaits its confirmation.
  const [forcing, setForcing] = useState('');
  const [error, setError] = useState('');
  const [autoUpdate, setAutoUpdate] = useState(autoUpdateDefault);
  const idsKey = definitionIds.join('\n');

  useEffect(() => {
    if (!open) return;
    setRows(null);
    setResults(null);
    setError('');
    setAutoUpdate(autoUpdateDefault);
    if (rollback) return;
    let live = true;
    api
      .previewWorkloadImageSwitch({ definition_ids: definitionIds, name, to_version: toVersion })
      .then((res) => {
        if (live) setRows(res);
      })
      .catch((err: unknown) => {
        if (!live) return;
        setRows([]);
        setError(formatPortalError(err, t));
      });
    return () => {
      live = false;
    };
    // The language changes the error text only; it must not reset the dialog.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, api, name, toVersion, idsKey, rollback, autoUpdateDefault]);

  const allowEntry = `${IMAGE_REGISTRY_HOST}/${name}`;
  const switchable = (rows ?? []).filter((r) => !r.refusal && r.from_image !== r.to_image);

  async function confirm() {
    setBusy(true);
    setError('');
    try {
      if (rollback) {
        setResults([await api.rollbackWorkloadImageSwitch(rollback.id)]);
      } else {
        setResults(
          await api.applyWorkloadImageSwitch({
            definition_ids: switchable.map((r) => r.definition_id),
            name,
            to_version: toVersion,
            ...(offerAutoUpdate && autoUpdate ? { image_auto_update: true } : {}),
          }),
        );
      }
      onDone();
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function force(id: string) {
    setBusy(true);
    setError('');
    setForcing('');
    try {
      const next = await api.forceWorkloadImageSwitch(id);
      setResults((cur) => (cur ?? []).map((r) => (r.id === id ? next : r)));
      onDone();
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
      showError(t.copyFailed);
    }
  }

  function wait(r: ImageSwitchPreview) {
    if (r.refusal) {
      return (
        <>
          <div>{formatChatRunErrorCode(r.refusal, t)}</div>
          {r.refusal === NOT_ALLOWED && (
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
      <>
        <div>{r.ready_on_server ? t.workloadImageSwitchReady : t.workloadImageSwitchWaitsCopy}</div>
        <Typography variant="caption" color="text.secondary">
          {liveText(t, r)}
        </Typography>
      </>
    );
  }

  const title = rollback ? t.workloadImageRollbackTitle : t.workloadImageSwitchTitle(name);
  const definitionName = (id: string) =>
    (rows ?? []).find((r) => r.definition_id === id)?.definition_name || givenName;

  return (
    <Dialog
      open={open}
      onClose={busy ? undefined : onClose}
      fullWidth
      maxWidth="md"
      aria-labelledby="workload-image-switch-title"
    >
      <DialogTitle id="workload-image-switch-title">{title}</DialogTitle>
      <DialogContent>
        {error && (
          <Alert severity="error" sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}
        {rollback && !results && (
          <Typography variant="body2">
            {t.workloadImageRollbackIntro(
              versionText(t, rollback.from_version),
              versionText(t, rollback.to_version),
            )}
          </Typography>
        )}
        {!rollback && !results && rows !== null && (
          <>
            <Typography variant="body2" sx={{ mb: 1 }}>
              {t.workloadImageSwitchIntro}
            </Typography>
            {offerAutoUpdate && switchable.length > 0 && (
              <FormControlLabel
                sx={{ display: 'block', mb: 1 }}
                label={t.workloadImageSwitchAutoUpdate}
                control={
                  <Checkbox
                    checked={autoUpdate}
                    disabled={busy}
                    onChange={(e) => setAutoUpdate(e.target.checked)}
                  />
                }
              />
            )}
            {switchable.length === 0 && !error && (
              <Alert severity="warning" sx={{ mb: 2 }}>
                {t.workloadImageSwitchNothing}
              </Alert>
            )}
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t.workloadImageSwitchColDefinition}</TableCell>
                  <TableCell>{t.workloadImageSwitchColServer}</TableCell>
                  <TableCell>{t.workloadImageSwitchColChange}</TableCell>
                  <TableCell>{t.workloadImageSwitchColStatus}</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {rows.map((r) => (
                  <TableRow key={r.definition_id}>
                    <TableCell>{r.definition_name || r.definition_id}</TableCell>
                    <TableCell>{r.server_name || r.server_id}</TableCell>
                    <TableCell>
                      {`${versionText(t, r.from_version)} → ${versionText(t, r.to_version)}`}
                    </TableCell>
                    <TableCell>{wait(r)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </>
        )}
        {results && (
          <>
            <Alert severity={results.length > 0 ? 'success' : 'info'} sx={{ mb: 2 }}>
              {results.length > 0
                ? t.workloadImageSwitchDone(results.length)
                : t.workloadImageSwitchNoneRecorded}
            </Alert>
            <Table size="small">
              <TableBody>
                {results.map((r) => (
                  <TableRow key={r.id}>
                    <TableCell>{definitionName(r.container_id)}</TableCell>
                    <TableCell>
                      {`${versionText(t, r.from_version)} → ${versionText(t, r.to_version)}`}
                    </TableCell>
                    <TableCell>
                      <div>{stateLabel(t, r.state)}</div>
                      {r.error_code && (
                        <Typography variant="caption" color="error">
                          {formatChatRunErrorCode(r.error_code, t)}
                        </Typography>
                      )}
                    </TableCell>
                    <TableCell>
                      {r.state === WAITING_IDLE && (
                        <>
                          {forcing === r.id ? (
                            <Stack direction="row" spacing={1}>
                              <Button
                                size="small"
                                color="warning"
                                variant="contained"
                                type="button"
                                disabled={busy}
                                onClick={() => void force(r.id)}
                              >
                                {t.workloadImageSwitchForceConfirm}
                              </Button>
                              <Button size="small" type="button" onClick={() => setForcing('')}>
                                {t.cancel}
                              </Button>
                            </Stack>
                          ) : (
                            <Button
                              size="small"
                              color="warning"
                              type="button"
                              disabled={busy}
                              onClick={() => setForcing(r.id)}
                            >
                              {t.workloadImageSwitchForce}
                            </Button>
                          )}
                          <Typography variant="caption" color="text.secondary" component="div">
                            {t.workloadImageSwitchForceHint}
                          </Typography>
                        </>
                      )}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </>
        )}
      </DialogContent>
      <DialogActions>
        <Button type="button" disabled={busy} onClick={onClose}>
          {t.workloadImageSwitchClose}
        </Button>
        {!results && rollback && (
          <Button variant="contained" type="button" disabled={busy} onClick={() => void confirm()}>
            {t.workloadImageRollbackConfirm}
          </Button>
        )}
        {!results && !rollback && (
          <Button
            variant="contained"
            type="button"
            disabled={busy || switchable.length === 0}
            onClick={() => void confirm()}
          >
            {t.workloadImageSwitchConfirm}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
