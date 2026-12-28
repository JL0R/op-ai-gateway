// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Chip, IconButton, Tooltip, Typography } from '@mui/material';
import DownloadIcon from '@mui/icons-material/Download';
import { File as FileIcon } from 'lucide-react';
import type { FilePart } from './shared/chatContent';
import { downloadBinary } from './shared/downloadBinary';
import { formatBytes } from './shared/formatBytes';
import type { Translation } from './shared/types';

// What the chip shows of a file: its name, media type and size, each only when the tool
// reported it, joined with a middle dot.
function chipLabel(file: FilePart['file']): string {
  const size = typeof file.size === 'number' ? formatBytes(file.size) : '';
  const label = [file.name, file.mime_type, size].filter((part) => part).join(' · ');
  return label === '' ? file.url : label;
}

// The name a file is saved under: the one the tool gave, as it is; without one, the last
// segment of its url (a blob id) with the extension left to the served media type.
function saveName(file: FilePart['file']): string | ((extension: string) => string) {
  if (file.name) return file.name;
  const id = file.url.split('/').pop() || 'file';
  return (extension) => `${id}.${extension}`;
}

// The files of a tool result as chips, each with a download button. Audio and every other
// type get the chip only. A failed download is shown inline next to the chips (not a toast:
// this block renders without that provider in its standalone tests, like ToolResultImages).
export function ToolResultFiles({ t, files }: Readonly<{ t: Translation; files: FilePart[] }>) {
  // The index of the file whose download failed most recently; cleared by the next success.
  const [failedIndex, setFailedIndex] = useState<number | null>(null);
  if (files.length === 0) return null;
  const save = (file: FilePart['file'], index: number) => {
    void downloadBinary(saveName(file), file.url)
      .then((ok) => setFailedIndex(ok ? null : index))
      .catch(() => setFailedIndex(index));
  };
  return (
    <Box data-testid="tool-result-files" sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mt: 1 }}>
      {files.map(({ file }, index) => (
        <Box key={file.url} sx={{ display: 'inline-flex', flexDirection: 'column', gap: 0.5 }}>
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
                onClick={() => save(file, index)}
              >
                <DownloadIcon fontSize="small" />
              </IconButton>
            </Tooltip>
          </Box>
          {failedIndex === index && (
            <Typography role="alert" color="error" sx={{ fontSize: 12 }}>
              {t.chatToolFileDownloadError}
            </Typography>
          )}
        </Box>
      ))}
    </Box>
  );
}
