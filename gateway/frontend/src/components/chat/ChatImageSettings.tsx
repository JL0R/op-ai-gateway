// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { SearchableSelect } from '../shared/SearchableSelect';
import type { Translation } from '../shared/types';
import {
  IMAGE_LOSSY_FORMATS,
  IMAGE_OUTPUT_FORMATS,
  IMAGE_SIZE_OPTIONS,
  optionsOr,
} from './ChatStore';
import { defaultHint } from './chatDerivations';
import { Box, Slider, TextField, Typography } from '@mui/material';
import type { ChatStore } from './ChatStore';
import { imageHintsOf } from './chatDerivations';
import { clampImageN, imageChoices, sizePresetFits } from './imageKnobs';

// Image-generation knobs. The gateway passes these through to
// sd-server, which honours size / n / output_format and (for a
// lossy format) output_compression; an untouched control sends
// nothing, leaving the upstream default.
export function ChatImageSettings({
  t,
  c,
}: Readonly<{
  t: Translation;
  c: ChatStore;
}>) {
  const imageOptions = c.modelImageOptions;
  const imageDefaults = imageOptions?.defaults;
  const defaultLabel = t.chatImageAdvancedDefault;
  const { imageCountCeiling, sizeDefaultHint } = imageHintsOf(imageOptions, t);
  return (
    <Box
      sx={{
        display: 'grid',
        gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))',
        gap: 2,
      }}
    >
      <SearchableSelect
        id="chat-image-size"
        label={t.chatImageSize}
        value={c.imageSettings.size}
        onChange={(value) => c.setImageSettings((s) => ({ ...s, size: value }))}
        disabled={c.streaming}
        helperText={sizeDefaultHint}
        options={imageChoices(
          IMAGE_SIZE_OPTIONS.filter((size) => sizePresetFits(size, imageOptions?.size_limits)),
          c.imageSettings.size,
          (size) => (size === '' ? t.chatImageSizeDefault : size),
        )}
      />
      <TextField
        id="chat-image-count"
        label={t.chatImageCount}
        type="number"
        value={String(c.imageSettings.n)}
        onChange={(event) =>
          c.setImageSettings((s) => ({
            ...s,
            n: clampImageN(Number(event.target.value), imageCountCeiling),
          }))
        }
        disabled={c.streaming}
        // A saved count above THIS model's ceiling is kept as typed but
        // flagged, since the run would otherwise ask for more than the
        // model offers.
        error={c.imageSettings.n > imageCountCeiling}
        helperText={`1–${imageCountCeiling}`}
      />
      <SearchableSelect
        id="chat-image-output-format"
        label={t.chatImageOutputFormat}
        value={c.imageSettings.output_format}
        onChange={(value) => c.setImageSettings((s) => ({ ...s, output_format: value }))}
        disabled={c.streaming}
        helperText={defaultHint(defaultLabel, imageDefaults?.output_format?.toUpperCase())}
        options={imageChoices(
          optionsOr(imageOptions?.output_formats, IMAGE_OUTPUT_FORMATS),
          c.imageSettings.output_format,
          (format) => (format === '' ? t.chatImageFormatDefault : format.toUpperCase()),
        )}
      />
      {IMAGE_LOSSY_FORMATS.includes(c.imageSettings.output_format) && (
        <Box>
          <Typography component="label" id="chat-image-compression-label">
            {t.chatImageCompression}: {c.imageSettings.output_compression}
          </Typography>
          <Slider
            aria-labelledby="chat-image-compression-label"
            min={0}
            max={100}
            step={1}
            value={c.imageSettings.output_compression}
            onChange={(_event, value) =>
              c.setImageSettings((s) => ({
                ...s,
                output_compression: value as number,
              }))
            }
            disabled={c.streaming}
          />
        </Box>
      )}
    </Box>
  );
}
