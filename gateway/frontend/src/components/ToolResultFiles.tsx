// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Chip, IconButton, Tooltip, Typography } from '@mui/material';
import DownloadIcon from '@mui/icons-material/Download';
import { File as FileIcon } from 'lucide-react';
import { AudioTurn } from './AudioTurn';
import { isInlineAudioType, type FilePart } from './shared/chatContent';
import { downloadBinary } from './shared/downloadBinary';
import { formatBytes } from './shared/formatBytes';
import type { Translation } from './shared/types';

// The tool supplies the name, so it is cleaned before it is shown or used as a download name:
// control characters and bidi controls (which could disguise an extension) are dropped and the
// length is capped at 255 characters.
const MAX_NAME_LENGTH = 255;

function isUnsafeNameChar(code: number): boolean {
  return (
    code <= 0x1f ||
    (code >= 0x7f && code <= 0x9f) ||
    code === 0x200e ||
    code === 0x200f ||
    (code >= 0x202a && code <= 0x202e) ||
    (code >= 0x2066 && code <= 0x2069)
  );
}

function cleanName(name: string | undefined): string {
  const kept = [...(name ?? '')].filter((ch) => !isUnsafeNameChar(ch.codePointAt(0) ?? 0));
  return kept.slice(0, MAX_NAME_LENGTH).join('');
}

// What the chip shows of a file: its name, media type and size, each only when the tool
// reported it, joined with a middle dot; a short constant when none was reported (never the
// url, which may be a large data: url).
function chipLabel(file: FilePart['file']): string {
  const size = typeof file.size === 'number' ? formatBytes(file.size) : '';
  const label = [cleanName(file.name), file.mime_type, size].filter(Boolean).join(' · ');
  return label === '' ? 'file' : label;
}

// The name a file is saved under: the one the tool gave (cleaned); without one, the blob id of a
// chat-blobs url (a data: url has none: `file`) with the extension left to the served media type.
function saveName(file: FilePart['file']): string | ((extension: string) => string) {
  const name = cleanName(file.name);
  if (name) return name;
  const id = file.url.startsWith('/api/portal/chat-blobs/') ? file.url.split('/').pop() : '';
  const base = id || 'file';
  return (extension) => `${base}.${extension}`;
}

// Whether a file is a clip the chat can play: an inline audio type (isInlineAudioType), stored
// as a chat blob or still inline. The part's type is only a hint: the player plays a stored blob
// only when the gateway served it as audio (AudioTurn's loadPart).
function playable(file: FilePart['file']): boolean {
  return (
    isInlineAudioType(file.mime_type) &&
    (file.url.startsWith('/api/portal/chat-blobs/') || file.url.startsWith('data:audio/'))
  );
}

// A stable React key per file: its url, with the occurrence number appended when the same url
// appears more than once in the list.
function fileKeys(files: FilePart[]): string[] {
  const seen = new Map<string, number>();
  return files.map(({ file }) => {
    const n = seen.get(file.url) ?? 0;
    seen.set(file.url, n + 1);
    return n === 0 ? file.url : `${file.url}#${n}`;
  });
}

// The files of a tool result as chips, each with a download button; an audio file of an
// inline type also gets a player (AudioTurn, without its own download: the chip has it).
// Every other type gets the chip only. A failed download is shown inline next to the chips (not a toast:
// this block renders without that provider in its standalone tests, like ToolResultImages).
export function ToolResultFiles({ t, files }: Readonly<{ t: Translation; files: FilePart[] }>) {
  // The key of the file whose download failed most recently; cleared by the next success.
  const [failedKey, setFailedKey] = useState<string | null>(null);
  if (files.length === 0) return null;
  const keys = fileKeys(files);
  const save = (file: FilePart['file'], key: string) => {
    void downloadBinary(saveName(file), file.url)
      .then((ok) => setFailedKey(ok ? null : key))
      .catch(() => setFailedKey(key));
  };
  return (
    <Box data-testid="tool-result-files" sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mt: 1 }}>
      {files.map(({ file }, i) => (
        <Box key={keys[i]} sx={{ display: 'inline-flex', flexDirection: 'column', gap: 0.5 }}>
          <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: 0.5 }}>
            <Chip
              icon={<FileIcon size={16} aria-hidden />}
              label={chipLabel(file)}
              variant="outlined"
              sx={{ maxWidth: '100%' }}
            />
            <Tooltip title={t.chatToolFileDownload}>
              <IconButton
                size="small"
                aria-label={t.chatToolFileDownload}
                onClick={() => save(file, keys[i])}
              >
                <DownloadIcon fontSize="small" />
              </IconButton>
            </Tooltip>
          </Box>
          {playable(file) && (
            <AudioTurn t={t} urls={[file.url]} turnId="" variant="tool" downloadable={false} />
          )}
          {failedKey === keys[i] && (
            <Typography role="alert" color="error" sx={{ fontSize: 12 }}>
              {t.chatToolFileDownloadError}
            </Typography>
          )}
        </Box>
      ))}
    </Box>
  );
}
