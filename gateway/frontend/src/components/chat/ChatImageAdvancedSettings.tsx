// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { SearchableSelect } from '../shared/SearchableSelect';
import type { Translation } from '../shared/types';
import { IMAGE_SAMPLERS, IMAGE_SCHEDULERS, optionsOr } from './ChatStore';
import { defaultHint } from './chatDerivations';
import { Box, Button, TextField, Tooltip } from '@mui/material';
import type { ChatStore } from './ChatStore';
import { imageHintsOf } from './chatDerivations';
import { imageChoices } from './imageKnobs';

// Advanced (sd-server) knobs: the native sampler/steps/cfg/etc.,
// collapsed by default. The gateway folds the SET ones into the
// prompt's <sd_cpp_extra_args> block; a blank numeric field leaves
// sd-server's own per-model default. Sampler/scheduler (and the size,
// format and count above) narrow to the picked model's reported
// options, else the static sd-cpp enum superset (a build that lacks
// one ignores it); the model's reported defaults show as hints.
export function ChatImageAdvancedSettings({
  t,
  c,
  advancedOpen,
  onToggleAdvanced,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  advancedOpen: boolean;
  onToggleAdvanced: () => void;
}>) {
  const imageOptions = c.modelImageOptions;
  const imageDefaults = imageOptions?.defaults;
  const defaultLabel = t.chatImageAdvancedDefault;
  const { hintOr } = imageHintsOf(imageOptions, t);
  return (
    <>
      <Button
        variant="text"
        size="small"
        onClick={() => onToggleAdvanced()}
        sx={{ justifySelf: 'start' }}
      >
        {t.chatImageAdvanced}
      </Button>
      {advancedOpen && (
        <Box
          sx={{
            display: 'grid',
            gridTemplateColumns: 'repeat(auto-fit, minmax(200px, 1fr))',
            gap: 2,
          }}
        >
          <TextField
            id="chat-image-negative-prompt"
            label={t.chatImageNegativePrompt}
            multiline
            minRows={2}
            fullWidth
            value={c.imageSettings.negative_prompt}
            onChange={(event) =>
              c.setImageSettings((s) => ({
                ...s,
                negative_prompt: event.target.value,
              }))
            }
            disabled={c.streaming}
            placeholder={defaultHint(defaultLabel, imageDefaults?.negative_prompt)}
            sx={{ gridColumn: '1 / -1' }}
          />
          <SearchableSelect
            id="chat-image-sampler"
            label={t.chatImageSampler}
            value={c.imageSettings.sampler}
            onChange={(value) => c.setImageSettings((s) => ({ ...s, sampler: value }))}
            disabled={c.streaming}
            helperText={defaultHint(defaultLabel, imageDefaults?.sampler)}
            options={imageChoices(
              optionsOr(imageOptions?.samplers, IMAGE_SAMPLERS),
              c.imageSettings.sampler,
              (sampler) => (sampler === '' ? defaultLabel : sampler),
            )}
          />
          <SearchableSelect
            id="chat-image-scheduler"
            label={t.chatImageScheduler}
            value={c.imageSettings.scheduler}
            onChange={(value) => c.setImageSettings((s) => ({ ...s, scheduler: value }))}
            disabled={c.streaming}
            helperText={defaultHint(defaultLabel, imageDefaults?.scheduler)}
            options={imageChoices(
              optionsOr(imageOptions?.schedulers, IMAGE_SCHEDULERS),
              c.imageSettings.scheduler,
              (scheduler) => (scheduler === '' ? defaultLabel : scheduler),
            )}
          />
          <TextField
            id="chat-image-steps"
            label={t.chatImageSteps}
            type="number"
            value={c.imageSettings.steps}
            placeholder={hintOr(imageDefaults?.steps)}
            onChange={(event) => c.setImageSettings((s) => ({ ...s, steps: event.target.value }))}
            disabled={c.streaming}
          />
          <TextField
            id="chat-image-cfg"
            label={t.chatImageCFG}
            type="number"
            value={c.imageSettings.cfg}
            placeholder={hintOr(imageDefaults?.cfg)}
            onChange={(event) => c.setImageSettings((s) => ({ ...s, cfg: event.target.value }))}
            disabled={c.streaming}
          />
          <TextField
            id="chat-image-seed"
            label={t.chatImageSeed}
            type="number"
            value={c.imageSettings.seed}
            placeholder={hintOr(imageDefaults?.seed)}
            onChange={(event) => c.setImageSettings((s) => ({ ...s, seed: event.target.value }))}
            disabled={c.streaming}
          />
          <TextField
            id="chat-image-clip-skip"
            label={t.chatImageClipSkip}
            type="number"
            value={c.imageSettings.clip_skip}
            placeholder={hintOr(imageDefaults?.clip_skip)}
            onChange={(event) =>
              c.setImageSettings((s) => ({ ...s, clip_skip: event.target.value }))
            }
            disabled={c.streaming}
          />
          {/* The edit knob: how far an image edit departs from its
      source. Blank = sd-server's own default (0.75, stated in
      the tooltip, which also notes that reference-edit models
      often want more); sd-server ignores it for a generation. */}
          <Tooltip title={t.chatImageStrengthHint} describeChild>
            <TextField
              id="chat-image-strength"
              label={t.chatImageStrength}
              type="number"
              value={c.imageSettings.strength}
              placeholder={defaultLabel}
              onChange={(event) =>
                c.setImageSettings((s) => ({ ...s, strength: event.target.value }))
              }
              disabled={c.streaming}
              slotProps={{ htmlInput: { min: 0, max: 1, step: 0.05 } }}
            />
          </Tooltip>
        </Box>
      )}
    </>
  );
}
