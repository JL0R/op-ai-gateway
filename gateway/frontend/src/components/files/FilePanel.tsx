// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The file panel beside the chat: the roots the caller sees in this chat, a lazy
// tree below them, and for the selected entry its actions (upload, new folder,
// rename, move, delete, download, versions, attach) and the preview or editor.
// Every call runs as the signed-in user on the server; this component keeps no
// file content beyond the one file open in the editor.

import { useCallback, useEffect, useRef, useState } from 'react';
import {
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Link,
  Paper,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import type { FileNode, FileRoot, FileSaveResult } from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { ConfirmDialog } from '../shared/ConfirmDialog';
import { formatPortalError } from '../shared/format';
import { useToast } from '../shared/ToastProvider';
import { FileEditor } from './FileEditor';
import { FileTree } from './FileTree';
import { FileVersionsDialog } from './FileVersionsDialog';
import {
  ATTACH_TEXT_MAX_BYTES,
  baseName,
  chatScope,
  imageMime,
  joinPath,
  noteAttachment,
  parentPath,
  textAttachment,
} from './filePaths';

export type FilePanelApi = Pick<
  PortalApi,
  | 'listRoots'
  | 'listFiles'
  | 'statFile'
  | 'readText'
  | 'readBlob'
  | 'uploadFile'
  | 'makeDir'
  | 'moveFile'
  | 'deleteFile'
  | 'fileContentUrl'
  | 'listSnapshots'
  | 'listVersions'
  | 'restoreFiles'
>;

type Prompt = { mode: 'mkdir' | 'rename' | 'move'; node: FileNode } | null;

function compareNodes(a: FileNode, b: FileNode): number {
  if (a.type !== b.type) return a.type === 'dir' ? -1 : 1;
  return baseName(a.path).localeCompare(baseName(b.path));
}

export function FilePanel({
  t,
  api,
  chatId,
  attachEnabled,
  visionCapable,
  onAttachText,
  onAttachImage,
}: Readonly<{
  t: Translation;
  api: FilePanelApi;
  // The chat the chat-bound roots belong to; null while no chat exists yet.
  chatId: string | null;
  // Whether the composer can take an attachment (a text chat).
  attachEnabled: boolean;
  // Whether the model reads images: only then is an image attached as one.
  visionCapable: boolean;
  onAttachText: (text: string) => void;
  onAttachImage: (file: File) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [roots, setRoots] = useState<FileRoot[]>([]);
  const [rootsLoaded, setRootsLoaded] = useState(false);
  const [listing, setListing] = useState<Record<string, FileNode[] | undefined>>({});
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set());
  const [selected, setSelected] = useState<FileNode | null>(null);
  const [prompt, setPrompt] = useState<Prompt>(null);
  const [promptValue, setPromptValue] = useState('');
  const [deleting, setDeleting] = useState<FileNode | null>(null);
  const [history, setHistory] = useState<FileNode | null>(null);
  const uploadInput = useRef<HTMLInputElement | null>(null);
  const listingRef = useRef(listing);
  listingRef.current = listing;

  const fail = useCallback((err: unknown) => showError(formatPortalError(err, t)), [showError, t]);

  const loadDir = useCallback(
    async (dir: string) => {
      try {
        const nodes = await api.listFiles(dir, { depth: 1, ...chatScope(chatId) });
        const children = nodes.filter((n) => n.path !== dir).sort(compareNodes);
        setListing((prev) => ({ ...prev, [dir]: children }));
      } catch (err) {
        fail(err);
      }
    },
    [api, chatId, fail],
  );

  // Another chat has other chat-bound roots: start again.
  useEffect(() => {
    let cancelled = false;
    setRoots([]);
    setRootsLoaded(false);
    setListing({});
    setExpanded(new Set());
    setSelected(null);
    api
      .listRoots(chatId ?? undefined)
      .then((r) => {
        if (!cancelled) setRoots(r);
      })
      .catch((err) => {
        if (!cancelled) fail(err);
      })
      .finally(() => {
        if (!cancelled) setRootsLoaded(true);
      });
    return () => {
      cancelled = true;
    };
    // fail changes with the toast api only; a new chat is the trigger.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [api, chatId]);

  const rootOf = useCallback(
    (path: string): FileRoot | undefined =>
      roots.find((r) => path === r.path || path.startsWith(`${r.path}/`)),
    [roots],
  );

  // Lists the folders again that were listed before (and still are on screen).
  const refresh = useCallback(
    async (dirs: string[]) => {
      const seen = new Set<string>();
      for (const dir of dirs) {
        if (seen.has(dir) || listingRef.current[dir] === undefined) continue;
        seen.add(dir);
        await loadDir(dir);
      }
    },
    [loadDir],
  );

  const refreshAll = useCallback(() => refresh(Object.keys(listingRef.current)), [refresh]);

  function select(node: FileNode) {
    setSelected(node);
    if (node.type !== 'dir') return;
    const open = expanded.has(node.path);
    setExpanded((prev) => {
      const next = new Set(prev);
      if (open) next.delete(node.path);
      else next.add(node.path);
      return next;
    });
    if (!open && listing[node.path] === undefined) void loadDir(node.path);
  }

  async function uploadInto(dir: FileNode, files: File[]) {
    const root = rootOf(dir.path);
    if (!root?.writable) {
      showError(t.errorFilesReadOnly);
      return;
    }
    let uploaded = 0;
    for (const file of files) {
      try {
        // An empty base version creates: an existing name is files.exists.
        await api.uploadFile(joinPath(dir.path, file.name), file, {
          ...chatScope(chatId),
          baseVersion: '',
        });
        uploaded += 1;
      } catch (err) {
        showError(`${file.name}: ${formatPortalError(err, t)}`);
      }
    }
    if (uploaded > 0) {
      showSuccess(t.filesPanelUploaded);
      setExpanded((prev) => new Set(prev).add(dir.path));
      await loadDir(dir.path);
    }
  }

  function openPrompt(mode: 'mkdir' | 'rename' | 'move', node: FileNode) {
    setPrompt({ mode, node });
    if (mode === 'mkdir') setPromptValue('');
    else if (mode === 'rename') setPromptValue(baseName(node.path));
    else setPromptValue(node.path);
  }

  async function submitPrompt() {
    if (!prompt) return;
    const { mode, node } = prompt;
    const value = promptValue.trim();
    setPrompt(null);
    if (value === '') return;
    const scope = chatScope(chatId);
    try {
      if (mode === 'mkdir') {
        await api.makeDir(joinPath(node.path, value), scope);
        setExpanded((prev) => new Set(prev).add(node.path));
        await loadDir(node.path);
        return;
      }
      const to = mode === 'rename' ? joinPath(parentPath(node.path), value) : value;
      await api.moveFile(node.path, to, scope);
      setSelected(null);
      await refresh([parentPath(node.path), parentPath(to)]);
    } catch (err) {
      fail(err);
    }
  }

  async function confirmDelete() {
    const node = deleting;
    setDeleting(null);
    if (!node) return;
    try {
      await api.deleteFile(node.path, {
        ...chatScope(chatId),
        ...(node.type === 'dir' ? {} : { baseVersion: node.version }),
      });
      setSelected(null);
      await refresh([parentPath(node.path)]);
    } catch (err) {
      fail(err);
    }
  }

  // A save moves the file to a new version: the selection takes it over, or a later
  // delete would name the old one and be refused as stale.
  async function afterSave(path: string, res: FileSaveResult) {
    try {
      // A conflict leaves the file at the other writer's version: read it.
      const fresh =
        res.conflict_path === '' ? res.node : await api.statFile(path, chatScope(chatId));
      setSelected((cur) => (cur?.path === path ? fresh : cur));
    } catch (err) {
      fail(err);
    }
    await refresh([parentPath(path)]);
  }

  async function attach(node: FileNode) {
    const scope = chatScope(chatId);
    try {
      if (imageMime(node.path)) {
        if (visionCapable) {
          const blob = await api.readBlob(node.path, scope);
          const type = blob.type || imageMime(node.path);
          onAttachImage(new File([blob], baseName(node.path), { type }));
          showSuccess(t.filesPanelAttached);
          return;
        }
      } else if (node.size <= ATTACH_TEXT_MAX_BYTES) {
        const { text, version } = await api.readText(node.path, scope);
        // A NUL byte marks a binary file: it is not inlined.
        if (!text.includes('\u0000')) {
          onAttachText(textAttachment(node.path, version, text));
          showSuccess(t.filesPanelAttached);
          return;
        }
      }
      onAttachText(noteAttachment(node.path, node.size));
      showSuccess(t.filesPanelAttached);
    } catch (err) {
      fail(err);
    }
  }

  const selectedRoot = selected ? rootOf(selected.path) : undefined;
  const writable = selectedRoot?.writable ?? false;
  const isRoot = selected !== null && selectedRoot?.path === selected.path;
  const isDir = selected?.type === 'dir';

  return (
    <Paper
      component="aside"
      variant="outlined"
      aria-label={t.filesPanelTitle}
      sx={{ p: 2, display: 'flex', flexDirection: 'column', gap: 1.5, minWidth: 0 }}
    >
      <Typography variant="subtitle1" component="h2">
        {t.filesPanelTitle}
      </Typography>
      {rootsLoaded && roots.length === 0 && (
        <Typography variant="body2">{t.filesPanelRootsEmpty}</Typography>
      )}
      {roots.length > 0 && (
        <>
          <Box sx={{ maxHeight: '40vh', overflow: 'auto' }}>
            <FileTree
              t={t}
              roots={roots}
              listing={listing}
              expanded={expanded}
              selectedPath={selected?.path ?? null}
              onSelect={select}
              onDropFiles={(dir, files) => void uploadInto(dir, files)}
            />
          </Box>
          <Typography variant="caption" color="text.secondary">
            {selected ? selected.path : t.filesPanelSelectHint}
          </Typography>
          {selected && (
            <Stack direction="row" sx={{ flexWrap: 'wrap', gap: 0.5 }}>
              {isDir && writable && (
                <>
                  <Button size="small" onClick={() => uploadInput.current?.click()}>
                    {t.filesPanelUpload}
                  </Button>
                  <Button size="small" onClick={() => openPrompt('mkdir', selected)}>
                    {t.filesPanelNewFolder}
                  </Button>
                </>
              )}
              {!isDir && (
                <Button
                  size="small"
                  component={Link}
                  href={api.fileContentUrl(selected.path, chatScope(chatId))}
                  download={baseName(selected.path)}
                >
                  {t.filesPanelDownload}
                </Button>
              )}
              {!isRoot && writable && (
                <>
                  <Button size="small" onClick={() => openPrompt('rename', selected)}>
                    {t.filesPanelRename}
                  </Button>
                  <Button size="small" onClick={() => openPrompt('move', selected)}>
                    {t.filesPanelMove}
                  </Button>
                  <Button size="small" color="error" onClick={() => setDeleting(selected)}>
                    {t.filesPanelDelete}
                  </Button>
                </>
              )}
              {(writable || !isDir) && (
                <Button size="small" onClick={() => setHistory(selected)}>
                  {isDir ? t.filesPanelRestore : t.filesPanelVersions}
                </Button>
              )}
              {!isDir && attachEnabled && (
                <Button size="small" onClick={() => void attach(selected)}>
                  {t.filesPanelAttach}
                </Button>
              )}
            </Stack>
          )}
          <input
            ref={uploadInput}
            type="file"
            multiple
            hidden
            data-testid="files-upload-input"
            onChange={(e) => {
              const files = Array.from(e.target.files ?? []);
              e.target.value = '';
              if (selected && files.length > 0) void uploadInto(selected, files);
            }}
          />
          <Typography variant="caption" color="text.secondary">
            {t.filesPanelDropHint}
          </Typography>
          {selected && !isDir && (
            <FileEditor
              key={selected.path}
              t={t}
              api={api}
              chatId={chatId}
              node={selected}
              writable={writable}
              onSaved={(res) => void afterSave(selected.path, res)}
            />
          )}
        </>
      )}
      <Dialog open={prompt !== null} onClose={() => setPrompt(null)} fullWidth maxWidth="xs">
        <DialogTitle>
          {prompt?.mode === 'mkdir' && t.filesPanelNewFolder}
          {prompt?.mode === 'rename' && t.filesPanelRename}
          {prompt?.mode === 'move' && t.filesPanelMove}
        </DialogTitle>
        <DialogContent>
          <TextField
            autoFocus
            fullWidth
            margin="dense"
            label={prompt?.mode === 'move' ? t.filesPanelTargetLabel : t.filesPanelNameLabel}
            value={promptValue}
            onChange={(e) => setPromptValue(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') void submitPrompt();
            }}
          />
        </DialogContent>
        <DialogActions>
          <Button color="secondary" onClick={() => setPrompt(null)}>
            {t.cancel}
          </Button>
          <Button variant="contained" onClick={() => void submitPrompt()}>
            {t.save}
          </Button>
        </DialogActions>
      </Dialog>
      <ConfirmDialog
        open={deleting !== null}
        title={t.filesPanelDeleteTitle(deleting?.path ?? '')}
        body={t.filesPanelDeleteBody}
        confirmLabel={t.filesPanelDelete}
        cancelLabel={t.cancel}
        onConfirm={() => void confirmDelete()}
        onCancel={() => setDeleting(null)}
      />
      {history && (
        <FileVersionsDialog
          t={t}
          api={api}
          chatId={chatId}
          path={history.path}
          rootPath={rootOf(history.path)?.path ?? history.path}
          isDir={history.type === 'dir'}
          onClose={() => setHistory(null)}
          onRestored={() => void refreshAll()}
        />
      )}
    </Paper>
  );
}
