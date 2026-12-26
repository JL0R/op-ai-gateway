// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { Translation } from '../shared/types';
import { parseTranscriptionPassthrough, transcriptionPassthroughMessage } from './ChatStore';
import { Box, Button, Checkbox, FormControlLabel, TextField, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';

// Speech-to-text knobs (/v1/audio/transcriptions). The language is FREE TEXT
// (an ISO-639-1 code; blank = the model detects it), the prompt is free text, and
// a blank temperature leaves the model's own (a typed 0 is a value, not blank;
// not clamped, the model's own range applies). The reply is always text, so there
// is no format control, just the static hint. The "Diarized" toggle (#295) asks for
// a speaker-attributed transcript of a file or a recorded clip; it is off by
// default, and a live recording is never diarized (the hint says so). The
// "Advanced" section holds a JSON object of extra request fields, sent as form
// fields.
export function ChatTranscriptionSettings({
  t,
  c,
  advancedOpen,
  onToggleAdvanced,
  passthroughInvalid,
  passthroughParse,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  advancedOpen: boolean;
  onToggleAdvanced: () => void;
  passthroughInvalid: boolean;
  passthroughParse: ReturnType<typeof parseTranscriptionPassthrough>;
}>) {
  return (
    <>
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))',
          gap: 2,
        }}
      >
        <TextField
          id="chat-transcription-language"
          label={t.chatTranscriptionLanguage}
          value={c.transcriptionSettings.language}
          placeholder={t.chatTranscriptionDefault}
          helperText={t.chatTranscriptionLanguageHint}
          onChange={(event) =>
            c.setTranscriptionSettings((s) => ({
              ...s,
              language: event.target.value,
            }))
          }
          disabled={c.streaming}
          // Pinned shrunk with the notch open, like the speech fields, so the
          // placeholder (the model-default hint) is visible, not hidden behind the
          // resting label.
          slotProps={{ inputLabel: { shrink: true }, input: { notched: true } }}
        />
        <TextField
          id="chat-transcription-temperature"
          label={t.chatTranscriptionTemperature}
          type="number"
          value={c.transcriptionSettings.temperature}
          placeholder={t.chatTranscriptionDefault}
          onChange={(event) =>
            c.setTranscriptionSettings((s) => ({
              ...s,
              temperature: event.target.value,
            }))
          }
          disabled={c.streaming}
          slotProps={{
            inputLabel: { shrink: true },
            input: { notched: true },
            htmlInput: { min: 0, step: 0.1 },
          }}
        />
        <TextField
          id="chat-transcription-prompt"
          label={t.chatTranscriptionPrompt}
          multiline
          minRows={2}
          value={c.transcriptionSettings.prompt}
          placeholder={t.chatTranscriptionDefault}
          helperText={t.chatTranscriptionPromptHint}
          onChange={(event) =>
            c.setTranscriptionSettings((s) => ({
              ...s,
              prompt: event.target.value,
            }))
          }
          disabled={c.streaming}
          slotProps={{ inputLabel: { shrink: true }, input: { notched: true } }}
          sx={{ gridColumn: '1 / -1' }}
        />
      </Box>
      <FormControlLabel
        sx={{ justifySelf: 'start', mr: 0 }}
        control={
          <Checkbox
            size="small"
            checked={c.transcriptionSettings.diarize}
            onChange={(event) =>
              c.setTranscriptionSettings((s) => ({
                ...s,
                diarize: event.target.checked,
              }))
            }
            disabled={c.streaming}
            slotProps={{
              input: { 'aria-describedby': 'chat-transcription-diarize-hint' },
            }}
          />
        }
        label={t.chatTranscriptionDiarize}
      />
      <Typography id="chat-transcription-diarize-hint" variant="caption" color="text.secondary">
        {t.chatTranscriptionDiarizeHint}
      </Typography>
      <Typography variant="caption" color="text.secondary">
        {t.chatTranscriptionFormatHint}
      </Typography>
      <Button
        variant="text"
        size="small"
        aria-expanded={advancedOpen}
        onClick={() => onToggleAdvanced()}
        sx={{ justifySelf: 'start' }}
      >
        {t.chatTranscriptionAdvanced}
      </Button>
      {advancedOpen && (
        <TextField
          id="chat-transcription-passthrough"
          label={t.chatTranscriptionPassthrough}
          multiline
          minRows={4}
          fullWidth
          value={c.transcriptionSettings.passthrough}
          onChange={(event) =>
            c.setTranscriptionSettings((s) => ({
              ...s,
              passthrough: event.target.value,
            }))
          }
          disabled={c.streaming}
          error={passthroughInvalid}
          helperText={
            passthroughInvalid
              ? transcriptionPassthroughMessage(passthroughParse, t)
              : t.chatTranscriptionPassthroughHint
          }
          slotProps={{ htmlInput: { spellCheck: false } }}
          sx={{ '& textarea': { fontFamily: 'var(--font-mono, monospace)' } }}
        />
      )}
    </>
  );
}
