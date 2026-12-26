// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import { PortalApiError, type AdminAreaMark, type AdminFileArea } from '../api';
import type { MessageKey, PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { formatDate, formatPortalError } from './shared/format';
import { useToast } from './shared/ToastProvider';

export type AdminVolumeSnapshotsApi = Pick<
  PortalApi,
  'listAdminAreaSnapshots' | 'restoreAdminArea'
>;

const stateKeys: Record<string, MessageKey> = {
  clean: 'filesAreaMarkStateClean',
  paused: 'filesAreaMarkStatePaused',
  torn: 'filesAreaMarkStateTorn',
  restored: 'filesAreaMarkStateRestored',
};
const kindKeys: Record<string, MessageKey> = {
  auto: 'filesAreaMarkKindAuto',
  named: 'filesAreaMarkKindNamed',
};

function label(t: Translation, keys: Record<string, MessageKey>, value: string): string {
  const key = keys[value];
  return key ? (t[key] as string) : value;
}

// The newest clean or paused mark at or before seq (the marks are newest first).
function soundMarkBefore(marks: readonly AdminAreaMark[], seq: number): AdminAreaMark | undefined {
  return marks.find((m) => m.seq <= seq && m.state !== 'torn');
}

// The snapshot marks of one workload volume area and the restore of one of
// them, behind a confirmation. A state marked torn warns first and offers the
// newest clean or paused one before it; the restore of a torn one is sent with
// accept_torn only after that warning. Marks carry no label here: only the
// area's owner reads one.
export function AdminVolumeSnapshotsDialog({
  t,
  api,
  area,
  onClose,
  onRestored,
}: Readonly<{
  t: Translation;
  api: AdminVolumeSnapshotsApi;
  area: AdminFileArea;
  onClose: () => void;
  onRestored: () => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [marks, setMarks] = useState<AdminAreaMark[] | null>(null);
  const [selected, setSelected] = useState<AdminAreaMark | null>(null);
  // The server's torn warning for the selected state, with its suggestion.
  const [serverWarned, setServerWarned] = useState(false);
  const [into, setInto] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let live = true;
    api.listAdminAreaSnapshots(area.id).then(
      (r) => {
        if (live) setMarks(r.data);
      },
      (err: unknown) => {
        if (!live) return;
        setMarks([]);
        showError(formatPortalError(err, t));
      },
    );
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [api, area.id]);

  function pick(mark: AdminAreaMark | null) {
    setSelected(mark);
    setServerWarned(false);
  }

  const torn = selected !== null && (selected.state === 'torn' || serverWarned);
  const suggested = selected && torn ? soundMarkBefore(marks ?? [], selected.seq) : undefined;

  async function restore() {
    if (!selected) return;
    setBusy(true);
    try {
      const res = await api.restoreAdminArea(area.id, {
        seq: selected.seq,
        into: into.trim(),
        accept_torn: torn,
      });
      if (!res.restored) {
        // Nothing ran: the server found the state torn after all.
        setServerWarned(true);
        return;
      }
      showSuccess(res.into ? t.filesAreaRestoreDoneNew(res.into) : t.filesAreaRestoreDone);
      if (res.mark_failed) showError(t.filesAreaRestoreMarkFailed);
      onRestored();
      onClose();
    } catch (err) {
      // A new volume of this name may exist from an earlier restore that
      // finished after the request was lost.
      if (into.trim() !== '' && err instanceof PortalApiError && err.code === 'files.conflict') {
        showError(t.filesAreaRestoreNameTaken(into.trim()));
      } else {
        showError(formatPortalError(err, t));
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <Dialog open={selected === null} onClose={onClose} fullWidth maxWidth="md">
        <DialogTitle>{t.filesAreaSnapshotsTitle}</DialogTitle>
        <DialogContent>
          {marks !== null && marks.length === 0 && (
            <Typography color="text.secondary">{t.filesAreaSnapshotsEmpty}</Typography>
          )}
          {marks !== null && marks.length > 0 && (
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>{t.filesAreaSnapshotColTime}</TableCell>
                  <TableCell>{t.filesAreaSnapshotColKind}</TableCell>
                  <TableCell>{t.filesAreaSnapshotColState}</TableCell>
                  <TableCell />
                </TableRow>
              </TableHead>
              <TableBody>
                {marks.map((m) => (
                  <TableRow key={m.seq} data-testid={`volume-mark-${m.seq}`}>
                    <TableCell>{formatDate(m.time, '')}</TableCell>
                    <TableCell>{label(t, kindKeys, m.kind)}</TableCell>
                    <TableCell>{label(t, stateKeys, m.state)}</TableCell>
                    <TableCell align="right">
                      <Button size="small" onClick={() => pick(m)}>
                        {t.filesAreaRestore}
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </DialogContent>
        <DialogActions>
          <Button onClick={onClose}>{t.cancel}</Button>
        </DialogActions>
      </Dialog>
      <Dialog open={selected !== null} onClose={() => !busy && pick(null)}>
        <DialogTitle>{t.filesAreaRestoreTitle}</DialogTitle>
        <DialogContent sx={{ display: 'grid', gap: 2, pt: 1 }}>
          {selected && (
            <DialogContentText>
              {into.trim() === ''
                ? t.filesAreaRestoreInPlace(formatDate(selected.time, String(selected.seq)))
                : t.filesAreaRestoreIntoNew(
                    formatDate(selected.time, String(selected.seq)),
                    into.trim(),
                  )}
            </DialogContentText>
          )}
          {torn && (
            <Alert severity="warning">
              {t.filesAreaTornWarning}
              {suggested ? '' : ` ${t.filesAreaTornNoSuggestion}`}
            </Alert>
          )}
          <Field
            id="files-area-restore-into"
            label={t.filesAreaRestoreIntoLabel}
            value={into}
            onChange={(e) => setInto(e.target.value)}
            helperText={t.filesAreaRestoreIntoHelp}
            margin="dense"
          />
        </DialogContent>
        <DialogActions>
          <Button disabled={busy} onClick={() => pick(null)}>
            {t.cancel}
          </Button>
          {suggested && (
            <Button disabled={busy} onClick={() => pick(suggested)}>
              {t.filesAreaTornUseSuggested(formatDate(suggested.time, String(suggested.seq)))}
            </Button>
          )}
          <Button
            variant="contained"
            color="warning"
            disabled={busy}
            onClick={() => void restore()}
          >
            {torn ? t.filesAreaTornRestoreAnyway : t.filesAreaRestoreConfirm}
          </Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
