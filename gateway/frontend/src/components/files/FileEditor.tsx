// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The preview and editor of one file of the chat file panel: an image is shown
// in place, text up to 1 MiB opens in a plain textarea. A save names the
// version the text was read at, so a change made meanwhile is never overwritten:
// the server keeps the writer's text as a conflict copy and this editor shows
// the file's current content again.

import { useCallback, useEffect, useState } from 'react';
import { Alert, Box, Button, Stack, TextField, Typography } from '@mui/material';
import type { FileNode, FileSaveResult } from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { formatPortalError } from '../shared/format';
import { useToast } from '../shared/ToastProvider';
import { PREVIEW_MAX_BYTES, chatScope, imageMime } from './filePaths';

export type FileEditorApi = Pick<PortalApi, 'readText' | 'uploadFile' | 'fileContentUrl'>;

type Loaded =
  | { kind: 'loading' }
  | { kind: 'image' }
  | { kind: 'none' }
  | { kind: 'toolarge' }
  | { kind: 'text'; text: string; version: string };

export function FileEditor({
  t,
  api,
  chatId,
  node,
  writable,
  onSaved,
}: Readonly<{
  t: Translation;
  api: FileEditorApi;
  chatId: string | null;
  node: FileNode;
  writable: boolean;
  onSaved: (result: FileSaveResult) => void;
}>) {
  const { showError, showInfo, showSuccess } = useToast();
  const [loaded, setLoaded] = useState<Loaded>({ kind: 'loading' });
  const [draft, setDraft] = useState('');
  const [saving, setSaving] = useState(false);
  const { path } = node;
  // The size the file had when it was opened decides the preview; a save (which
  // changes the node) must not reload the editor.
  const [size] = useState(node.size);

  const load = useCallback(async () => {
    if (imageMime(path)) {
      setLoaded({ kind: 'image' });
      return;
    }
    if (size > PREVIEW_MAX_BYTES) {
      setLoaded({ kind: 'toolarge' });
      return;
    }
    setLoaded({ kind: 'loading' });
    try {
      const { text, version } = await api.readText(path, chatScope(chatId));
      // A NUL byte marks a binary file: no preview.
      if (text.includes('\u0000')) {
        setLoaded({ kind: 'none' });
        return;
      }
      setLoaded({ kind: 'text', text, version });
      setDraft(text);
    } catch (err) {
      setLoaded({ kind: 'none' });
      showError(formatPortalError(err, t));
    }
  }, [api, chatId, path, size, showError, t]);

  useEffect(() => {
    void load();
  }, [load]);

  async function save() {
    if (loaded.kind !== 'text') return;
    setSaving(true);
    try {
      const res = await api.uploadFile(path, new Blob([draft], { type: 'text/plain' }), {
        ...chatScope(chatId),
        baseVersion: loaded.version,
      });
      if (res.conflict_path) {
        showInfo(t.filesEditorConflict(path, res.conflict_path));
        await load();
      } else {
        setLoaded({ kind: 'text', text: draft, version: res.node.version });
        showSuccess(t.filesEditorSaved);
      }
      onSaved(res);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setSaving(false);
    }
  }

  if (loaded.kind === 'loading') return <Typography variant="body2">{t.loading}</Typography>;
  if (loaded.kind === 'image') {
    return (
      <Box
        component="img"
        src={api.fileContentUrl(path, { ...chatScope(chatId), inline: true })}
        alt={path}
        sx={{ maxWidth: '100%', maxHeight: 320, objectFit: 'contain' }}
      />
    );
  }
  if (loaded.kind === 'toolarge') return <Alert severity="info">{t.filesEditorTooLarge}</Alert>;
  if (loaded.kind === 'none') return <Alert severity="info">{t.filesEditorNoPreview}</Alert>;
  return (
    <Stack spacing={1}>
      <TextField
        multiline
        minRows={6}
        maxRows={18}
        fullWidth
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        disabled={!writable || saving}
        slotProps={{
          htmlInput: {
            'aria-label': t.filesEditorTextLabel,
            style: { fontFamily: 'monospace', fontSize: 12 },
          },
        }}
      />
      {writable && (
        <Box>
          <Button
            variant="contained"
            size="small"
            onClick={() => void save()}
            disabled={saving || draft === loaded.text}
          >
            {t.filesEditorSave}
          </Button>
        </Box>
      )}
    </Stack>
  );
}
