// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { RefObject, SubmitEvent } from 'react';
import { TranscriptionComposer } from '../TranscriptionComposer';
import { MASK_THUMBNAIL_BACKGROUND } from '../shared/maskThumbnail';
import type { Translation } from '../shared/types';
import { keyedUrls } from '../shared/urlKeys';
import { IMAGE_EDIT_SOURCE_ACCEPT } from './ChatStore';
import { GhostTextField } from './suggest/GhostTextField';
import type { useChatSuggestions } from './suggest/useChatSuggestions';
import { attachTooltipOf, promptTextsOf, threadKindFlags } from './chatDerivations';
import AddPhotoAlternateIcon from '@mui/icons-material/AddPhotoAlternate';
import CloseIcon from '@mui/icons-material/Close';
import LayersIcon from '@mui/icons-material/Layers';
import { Box, Button, IconButton, Stack, Tooltip, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';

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

// The composer: the reader note of a chat the caller cannot write to, a transcription
// thread's audio composer, or the text composer (prompt field, attach strip, Send).
export function ChatComposer({
  t,
  c,
  suggestions,
  promptRef,
  voiceChatOn,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  suggestions: ReturnType<typeof useChatSuggestions>;
  promptRef: RefObject<HTMLTextAreaElement | null>;
  voiceChatOn: boolean;
}>) {
  const { isImageThread, isSpeechThread, isTranscriptionThread } = threadKindFlags(c.chatKind);
  const attachTooltip = attachTooltipOf({ ...c, isSpeechThread }, t);
  const { promptLabel, promptHelperText } = promptTextsOf(
    { ...c, isImageThread, isSpeechThread },
    t,
  );

  function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    sendDraft();
  }

  // Sending clears the draft without an input event the composer would report, so the
  // suggestion for the old draft is dropped here.
  function sendDraft() {
    suggestions.dismiss();
    c.send();
  }

  return (
    <>
      {/* A transcription thread's turn is an audio clip, not text: its composer is a
  component of its own (the attach and record controls, the clip, Send). Every other
  thread keeps the text composer below, unchanged. */}
      {!c.activeChatCanWrite && (
        <Typography role="note" sx={{ color: 'var(--muted)' }}>
          {t.chatReaderNote}
        </Typography>
      )}
      {isTranscriptionThread && c.activeChatCanWrite && <TranscriptionComposer t={t} />}
      {(!isTranscriptionThread || !c.activeChatCanWrite) && (
        <Box
          component="form"
          sx={{
            display: 'grid',
            gridTemplateColumns: 'minmax(0, 1fr) auto',
            alignItems: 'end',
            gap: 1,
          }}
          onSubmit={submit}
        >
          <GhostTextField
            id="chat-message"
            label={promptLabel}
            helperText={promptHelperText}
            multiline
            minRows={4}
            fullWidth
            // Keep the floating label + its outline notch in sync. MUI derives the
            // notch from the OutlinedInput's own filled/focused state, which does
            // not track a controlled multiline value here — so the label shrinks
            // but the notch stays closed and the label sits ON the border. Pin the
            // label shrunk and the notch open so they always match.
            slotProps={{ inputLabel: { shrink: true }, input: { notched: true } }}
            inputRef={promptRef}
            value={c.input}
            onChange={(event) => c.setInput(event.target.value)}
            {...suggestions.field}
            onKeyDown={(event) => {
              // Enter sends; Shift+Enter inserts a newline. Ignore Enter while an
              // IME composition is active (CJK etc.) so it does not send mid-word.
              // Also ignore it while streaming or while the effective model is
              // unavailable — mirrors the Send button's disabled condition (the
              // store's send() guards too, but the key handler must not even try).
              if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
                event.preventDefault();
                if (!c.streaming && c.modelAvailable && !voiceChatOn && c.activeChatCanWrite)
                  sendDraft();
              }
            }}
            disabled={c.streaming || !c.activeChatCanWrite}
          />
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
          <Tooltip
            title={!c.streaming && !c.modelAvailable ? t.chatModelUnavailable : ''}
            describeChild
          >
            <span>
              <Button
                type="submit"
                variant="contained"
                disabled={c.streaming || !c.modelAvailable || voiceChatOn || !c.activeChatCanWrite}
              >
                {t.send}
              </Button>
            </span>
          </Tooltip>
        </Box>
      )}
    </>
  );
}
