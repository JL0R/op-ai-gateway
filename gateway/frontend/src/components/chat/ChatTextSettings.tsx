// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type SearchableOption, SearchableSelect } from '../shared/SearchableSelect';
import type { Translation } from '../shared/types';
import { Box, Slider, TextField, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';

// Text-chat controls: a system prompt, sampling temperature and a
// token cap are all meaningless to the images, speech and transcription
// endpoints, so an image, speech or transcription thread hides them and
// shows its own knobs below instead.
export function ChatTextSettings({
  t,
  c,
  reasoningOptions,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  reasoningOptions: SearchableOption[] | null;
}>) {
  return (
    <>
      <TextField
        id="chat-system-prompt"
        label={t.chatSystemPrompt}
        multiline
        minRows={3}
        fullWidth
        value={c.systemPrompt}
        onChange={(event) => c.setSystemPrompt(event.target.value)}
        disabled={c.streaming}
      />
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))',
          gap: 2,
        }}
      >
        <Box>
          <Typography component="label" id="chat-temperature-label">
            {t.chatTemperature}: {c.temperature.toFixed(1)}
          </Typography>
          <Slider
            aria-labelledby="chat-temperature-label"
            min={0}
            max={2}
            step={0.1}
            value={c.temperature}
            onChange={(_event, value) => c.setTemperature(value as number)}
            disabled={c.streaming}
          />
        </Box>
        <TextField
          id="chat-max-tokens"
          label={t.chatMaxTokens}
          type="number"
          value={String(c.maxTokens)}
          onChange={(event) => c.setMaxTokens(Number(event.target.value))}
          disabled={c.streaming}
        />
        {reasoningOptions && (
          <SearchableSelect
            id="chat-reasoning"
            label={t.chatReasoningLevel}
            value={c.reasoningEffort}
            onChange={(value) => c.setReasoningEffort(value)}
            disabled={c.streaming}
            options={reasoningOptions}
          />
        )}
      </Box>
    </>
  );
}
