// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { RefObject, SubmitEvent } from 'react';
import { Box, Button, Tooltip, Typography } from '@mui/material';
import { TranscriptionComposer } from '../TranscriptionComposer';
import type { Translation } from '../shared/types';
import type { ChatStore } from './ChatStore';
import { ComposerAttachStrip } from './ComposerAttachStrip';
import { attachTooltipOf, promptTextsOf, threadKindFlags } from './chatDerivations';
import { GhostTextField } from './suggest/GhostTextField';
import type { useChatSuggestions } from './suggest/useChatSuggestions';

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
  const attachTooltip = attachTooltipOf(
    {
      attachMode: c.attachMode,
      isSpeechThread,
      modelImageCapable: c.modelImageCapable,
      modelVisionCapable: c.modelVisionCapable,
    },
    t,
  );
  const { promptLabel, promptHelperText } = promptTextsOf(
    { isImageThread, isSpeechThread, attachMode: c.attachMode },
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
          <ComposerAttachStrip t={t} c={c} attachTooltip={attachTooltip} />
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
