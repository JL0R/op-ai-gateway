// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import AddPhotoAlternateIcon from '@mui/icons-material/AddPhotoAlternate';
import CloseIcon from '@mui/icons-material/Close';
import LayersIcon from '@mui/icons-material/Layers';
import { Box, IconButton, Stack, Tooltip } from '@mui/material';
import { MASK_THUMBNAIL_BACKGROUND } from '../shared/maskThumbnail';
import type { Translation } from '../shared/types';
import { keyedUrls } from '../shared/urlKeys';
import { IMAGE_EDIT_SOURCE_ACCEPT, type ChatStore } from './ChatStore';

// The small round close button on the corner of an attached image's (or mask's)
// thumbnail in the composer's attach strip.
const thumbnailRemoveSx = {
  position: 'absolute',
  top: -6,
  right: -6,
  width: 20,
  height: 20,
  bgcolor: 'var(--brand-accent)',
  color: 'var(--accent-text)',
} as const;

// The composer's attach strip: the thumbnails of the attached images and mask, and the attach
// image and attach mask controls.
export function ComposerAttachStrip({
  t,
  c,
  attachTooltip,
}: Readonly<{ t: Translation; c: ChatStore; attachTooltip: string }>) {
  return (
    <>
      {(c.images.length > 0 || c.mask !== null) && (
        <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mb: 1 }}>
          {keyedUrls(c.images).map(({ key, url, index }) => (
            // Keyed by the image itself, a repeat of it by a copy suffix
            // (keyedUrls), and removed by position: attaching the identical
            // file twice must not collapse to one key or remove both copies.
            <Box sx={{ position: 'relative', width: 72, height: 72 }} key={key}>
              <Box
                component="img"
                src={url}
                alt={t.chatAttachedImage}
                sx={{
                  display: 'block',
                  width: 72,
                  height: 72,
                  objectFit: 'cover',
                  border: '1px solid var(--line)',
                  borderRadius: '8px',
                }}
              />
              <IconButton
                size="small"
                aria-label={t.chatCancel}
                onClick={() => c.removeImage(index)}
                sx={thumbnailRemoveSx}
              >
                <CloseIcon fontSize="small" />
              </IconButton>
            </Box>
          ))}
          {c.mask !== null && (
            <Box sx={{ position: 'relative', width: 72, height: 72 }}>
              <Box
                component="img"
                src={c.mask}
                alt={t.chatAttachedMask}
                sx={{
                  display: 'block',
                  width: 72,
                  height: 72,
                  objectFit: 'cover',
                  border: '1px solid var(--line)',
                  borderRadius: '8px',
                  background: MASK_THUMBNAIL_BACKGROUND,
                }}
              />
              <IconButton
                size="small"
                aria-label={t.chatRemoveMask}
                onClick={c.removeMask}
                sx={thumbnailRemoveSx}
              >
                <CloseIcon fontSize="small" />
              </IconButton>
            </Box>
          )}
        </Box>
      )}
      <Stack direction="row" sx={{ flexWrap: 'wrap', alignItems: 'center', gap: 1, mb: 1.5 }}>
        {/* describeChild -> Tooltip uses aria-describedby (not aria-label), so it
    does not add a second element matching getByLabelText. The file input
    is named by the visually-hidden label text (like the old text button),
    so getByLabelText(chatAttachImage) still resolves to the input alone.
    The wrapping <span> lets the Tooltip work while the button is disabled
    (streaming) without an MUI warning. */}
        <Tooltip title={attachTooltip} describeChild>
          <span>
            <IconButton
              component="label"
              size="small"
              disabled={c.streaming || c.attachMode === 'none' || !c.activeChatCanWrite}
            >
              <AddPhotoAlternateIcon fontSize="small" />
              <Box
                component="span"
                sx={{
                  position: 'absolute',
                  width: 1,
                  height: 1,
                  p: 0,
                  m: '-1px',
                  overflow: 'hidden',
                  clip: 'rect(0 0 0 0)',
                  whiteSpace: 'nowrap',
                  border: 0,
                }}
              >
                {t.chatAttachImage}
              </Box>
              <input
                type="file"
                // An edit's source is png or jpeg (all the edit route of
                // sd-server reads); a text model reads any image.
                accept={c.attachMode === 'edit' ? IMAGE_EDIT_SOURCE_ACCEPT : 'image/*'}
                // An edit has one source image; a text model reads several.
                multiple={c.attachMode !== 'edit'}
                hidden
                onChange={(event) => {
                  void c.handleFiles(event.target.files);
                  event.target.value = '';
                }}
              />
            </IconButton>
          </span>
        </Tooltip>
        {/* The mask slot of an edit (inpainting): a PNG the size of the source
    image whose transparent area marks the region to change. Only an edit
    has one, and it needs the source first -- so it is disabled, and
    says why, until one is attached. Same structure as the attach
    button above: the file input is named by the hidden label text. */}
        {c.attachMode === 'edit' && (
          <Tooltip
            title={c.images.length === 0 ? t.chatMaskNeedsSource : t.chatAttachMaskTooltip}
            describeChild
          >
            <span>
              <IconButton
                component="label"
                size="small"
                disabled={c.streaming || c.images.length === 0}
              >
                <LayersIcon fontSize="small" />
                <Box
                  component="span"
                  sx={{
                    position: 'absolute',
                    width: 1,
                    height: 1,
                    p: 0,
                    m: '-1px',
                    overflow: 'hidden',
                    clip: 'rect(0 0 0 0)',
                    whiteSpace: 'nowrap',
                    border: 0,
                  }}
                >
                  {t.chatAttachMask}
                </Box>
                <input
                  type="file"
                  accept="image/png"
                  hidden
                  onChange={(event) => {
                    void c.handleMaskFile(event.target.files);
                    event.target.value = '';
                  }}
                />
              </IconButton>
            </span>
          </Tooltip>
        )}
      </Stack>
    </>
  );
}
