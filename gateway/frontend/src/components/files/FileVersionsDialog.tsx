// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The history of one entry of the chat file panel: for a file the list of its
// versions with a restore per version, for a folder the points in time of its
// root with one restore of the folder to the picked state. A restore writes in
// place; what changed meanwhile is kept as conflict copies the result names.

import { useEffect, useState } from 'react';
import {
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
import type { FileRestoreResult, FileSnapshot, FileVersion } from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { formatBytes } from '../shared/formatBytes';
import { formatPortalError } from '../shared/format';
import { useToast } from '../shared/ToastProvider';
import { chatScope } from './filePaths';

export type FileVersionsApi = Pick<PortalApi, 'listVersions' | 'listSnapshots' | 'restoreFiles'>;

function when(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

export function FileVersionsDialog({
  t,
  api,
  chatId,
  path,
  rootPath,
  isDir,
  onClose,
  onRestored,
}: Readonly<{
  t: Translation;
  api: FileVersionsApi;
  chatId: string | null;
  path: string;
  // The root the path lives in: a folder is restored to a state of its root.
  rootPath: string;
  isDir: boolean;
  onClose: () => void;
  onRestored: (result: FileRestoreResult) => void;
}>) {
  const { showError, showInfo, showSuccess } = useToast();
  const [versions, setVersions] = useState<FileVersion[] | null>(null);
  const [snapshots, setSnapshots] = useState<FileSnapshot[] | null>(null);
  const [seq, setSeq] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const scope = chatScope(chatId);
    const loading = isDir
      ? api.listSnapshots(rootPath, scope).then((r) => !cancelled && setSnapshots(r))
      : api.listVersions(path, scope).then((r) => !cancelled && setVersions(r));
    loading.catch((err) => {
      if (cancelled) return;
      if (isDir) setSnapshots([]);
      else setVersions([]);
      showError(formatPortalError(err, t));
    });
    return () => {
      cancelled = true;
    };
  }, [api, chatId, isDir, path, rootPath, showError, t]);

  async function restore(at: number) {
    setBusy(true);
    try {
      const res = await api.restoreFiles({ path, seq: at, to: '', ...chatScope(chatId) });
      showSuccess(t.filesRestoreDone(res.restored, res.deleted));
      if (res.conflict_paths.length > 0) {
        showInfo(t.filesRestoreConflict(res.conflict_paths.join(', ')));
      }
      onRestored(res);
      onClose();
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog open onClose={onClose} fullWidth maxWidth="sm">
      <DialogTitle>{t.filesVersionsTitle(path)}</DialogTitle>
      <DialogContent>
        {isDir && snapshots !== null && (
          <Stack spacing={1} sx={{ pt: 1 }}>
            {snapshots.length === 0 && (
              <Typography variant="body2">{t.filesSnapshotEmpty}</Typography>
            )}
            {snapshots.length > 0 && (
              <TextField
                select
                label={t.filesSnapshotLabel}
                value={seq}
                onChange={(e) => setSeq(e.target.value)}
                slotProps={{ select: { native: true }, inputLabel: { shrink: true } }}
              >
                <option value="" />
                {snapshots.map((s) => (
                  <option key={s.seq} value={String(s.seq)}>
                    {when(s.time)}
                  </option>
                ))}
              </TextField>
            )}
          </Stack>
        )}
        {!isDir && versions !== null && (
          <Stack spacing={1} sx={{ pt: 1 }}>
            {versions.length === 0 && (
              <Typography variant="body2">{t.filesVersionsEmpty}</Typography>
            )}
            {versions.map((v) => (
              <Box
                key={`${v.seq}-${v.version}`}
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 1,
                  justifyContent: 'space-between',
                }}
              >
                <Typography variant="body2">
                  {when(v.time)} · {v.writer} · {formatBytes(v.size)}
                  {v.deleted ? ` · ${t.filesVersionsDeleted}` : ''}
                </Typography>
                <Button size="small" disabled={busy} onClick={() => void restore(v.seq)}>
                  {t.filesPanelRestore}
                </Button>
              </Box>
            ))}
          </Stack>
        )}
      </DialogContent>
      <DialogActions>
        <Button color="secondary" onClick={onClose}>
          {t.cancel}
        </Button>
        {isDir && (
          <Button
            variant="contained"
            disabled={busy || seq === ''}
            onClick={() => void restore(Number(seq))}
          >
            {t.filesPanelRestore}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
