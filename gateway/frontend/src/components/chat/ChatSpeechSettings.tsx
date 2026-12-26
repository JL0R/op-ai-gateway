// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { AudioRetentionControl } from '../AudioRetentionControl';
import { SpeechVoiceField } from '../SpeechVoiceField';
import type { Translation } from '../shared/types';
import { audioPassthroughMessage, parseAudioPassthrough } from './ChatStore';
import { Box, Button, Checkbox, FormControlLabel, TextField, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';

// The speaking-rate hint of the speech settings: the neutral rate every OpenAI-style
// speech endpoint documents. A placeholder only -- a blank speed is never written, so
// the model keeps its own default (and its own range, which the portal does not clamp).
const SPEECH_SPEED_PLACEHOLDER = '1.0';
// The longest voice description (voice design) the speech composer takes, in characters: a
// plain sanity bound on free text, not a limit any other part of the system depends on.
const SPEECH_VOICE_DESCRIPTION_MAX_LENGTH = 500;

// Speech-synthesis knobs (/v1/audio/speech). The voice is a combobox over
// the voices the gateway has cached for the model (c.modelVoices) that
// stays FREE TEXT -- the cache is only what was seen, so any name may be
// typed -- and the model's own default is only a placeholder, never
// written. A blank speed leaves the model's rate (placeholder 1.0; not
// clamped, the model's own range applies). The output is always WAV, so
// there is no format control, just the static hint. The "Advanced"
// section holds a JSON object of extra request fields (OpenAI
// `instructions`, model-native knobs).
export function ChatSpeechSettings({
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
  passthroughParse: ReturnType<typeof parseAudioPassthrough>;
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
        <SpeechVoiceField
          id="chat-speech-voice"
          value={c.audioSettings.voice}
          voices={c.modelVoices}
          onChange={(voice) => c.setAudioSettings((s) => ({ ...s, voice }))}
          disabled={c.streaming}
          t={t}
        />
        {/* The language is free text (an ISO-639-1-ish code; the gateway does not say
    which codes a model accepts), offered only for a model the gateway says
    takes one (c.speechLanguage). The store pre-fills an empty thread with the
    portal's language unless the model detects it itself; blank = the model's
    own default and is never written. */}
        {c.speechLanguage && (
          <TextField
            id="chat-speech-language"
            label={t.chatSpeechLanguage}
            value={c.audioSettings.language}
            placeholder={t.chatSpeechLanguageDefault}
            helperText={t.chatSpeechLanguageHint}
            onChange={(event) =>
              c.setAudioSettings((s) => ({ ...s, language: event.target.value }))
            }
            disabled={c.streaming}
            // Pinned shrunk with the notch open, like the other speech fields, so the
            // placeholder (the model-default hint) is visible, not hidden behind the
            // resting label.
            slotProps={{ inputLabel: { shrink: true }, input: { notched: true } }}
          />
        )}
        <TextField
          id="chat-speech-speed"
          label={t.chatSpeechSpeed}
          type="number"
          value={c.audioSettings.speed}
          placeholder={SPEECH_SPEED_PLACEHOLDER}
          onChange={(event) => c.setAudioSettings((s) => ({ ...s, speed: event.target.value }))}
          disabled={c.streaming}
          slotProps={{
            inputLabel: { shrink: true },
            input: { notched: true },
            htmlInput: { min: 0, step: 0.1 },
          }}
        />
        {/* The voice description (voice design): free multi-line text the run sends
    as the OpenAI-style `instructions`, offered only for a model the operator
    marked speech_voice_design (c.speechVoiceDesign). Blank sends nothing; a
    description kept on the thread from an earlier model stays stored, and the
    backend forwards it upstream only to a voice-design model. Capped at
    SPEECH_VOICE_DESCRIPTION_MAX_LENGTH characters as a plain sanity bound. */}
        {c.speechVoiceDesign && (
          <TextField
            id="chat-speech-voice-description"
            label={t.chatSpeechVoiceDescription}
            multiline
            minRows={2}
            fullWidth
            value={c.audioSettings.instructions}
            placeholder={t.chatSpeechVoiceDescriptionPlaceholder}
            helperText={t.chatSpeechVoiceDescriptionHint}
            onChange={(event) =>
              c.setAudioSettings((s) => ({
                ...s,
                instructions: event.target.value,
              }))
            }
            disabled={c.streaming}
            sx={{ gridColumn: '1 / -1' }}
            slotProps={{
              inputLabel: { shrink: true },
              input: { notched: true },
              htmlInput: { maxLength: SPEECH_VOICE_DESCRIPTION_MAX_LENGTH },
            }}
          />
        )}
      </Box>
      {/* The streaming toggle exists only for a model the gateway says it can
  stream (c.speechStreaming: it streams and its output rate is known).
  On by default; only its opt-out is persisted. The run decides again
  server-side, so this is a choice, never an authority. */}
      {c.speechStreaming && (
        <FormControlLabel
          sx={{ justifySelf: 'start', mr: 0 }}
          control={
            <Checkbox
              size="small"
              checked={c.audioSettings.stream}
              onChange={(event) =>
                c.setAudioSettings((s) => ({ ...s, stream: event.target.checked }))
              }
              disabled={c.streaming}
              slotProps={{
                input: { 'aria-describedby': 'chat-speech-stream-hint' },
              }}
            />
          }
          label={t.chatSpeechStream}
        />
      )}
      {c.speechStreaming && (
        <Typography id="chat-speech-stream-hint" variant="caption" color="text.secondary">
          {t.chatSpeechStreamHint}
        </Typography>
      )}
      {/* The retention of the answers' audio (#281): keep all, keep the last N, or
  (streaming only) do not store. Keyed by the chat, since its keep-last-N
  choice is local to one thread's text. */}
      <AudioRetentionControl
        key={c.activeChatId ?? ''}
        keepAudio={c.audioSettings.keepAudio}
        keepLast={c.audioSettings.keepLast}
        speechStreaming={c.speechStreaming}
        disabled={c.streaming}
        onChange={(patch) => c.setAudioSettings((s) => ({ ...s, ...patch }))}
        pending={c.pendingAudioRetention}
        onApply={c.confirmAudioRetention}
        onDiscard={c.cancelAudioRetention}
        t={t}
      />
      <Typography variant="caption" color="text.secondary">
        {t.chatSpeechFormatHint}
      </Typography>
      <Button
        variant="text"
        size="small"
        aria-expanded={advancedOpen}
        onClick={() => onToggleAdvanced()}
        sx={{ justifySelf: 'start' }}
      >
        {t.chatSpeechAdvanced}
      </Button>
      {advancedOpen && (
        <TextField
          id="chat-speech-passthrough"
          label={t.chatSpeechPassthrough}
          multiline
          minRows={4}
          fullWidth
          value={c.audioSettings.passthrough}
          onChange={(event) =>
            c.setAudioSettings((s) => ({ ...s, passthrough: event.target.value }))
          }
          disabled={c.streaming}
          error={passthroughInvalid}
          helperText={
            passthroughInvalid
              ? audioPassthroughMessage(passthroughParse, t)
              : t.chatSpeechPassthroughHint
          }
          slotProps={{ htmlInput: { spellCheck: false } }}
          sx={{ '& textarea': { fontFamily: 'var(--font-mono, monospace)' } }}
        />
      )}
    </>
  );
}
