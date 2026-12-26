// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Pure helpers of the image settings controls: what each knob's dropdown offers and how a typed
// count is kept honest.

import type { ImageModelOptions } from '../../api';
import type { SearchableOption } from '../shared/SearchableSelect';
import { isReported } from './chatDerivations';

// Clamp a typed image count to [1, max]; a non-number falls back to 1. The
// gateway passes n through and sd-server clamps too, but keeping the field
// honest avoids a request that silently generates a different count.
export function clampImageN(raw: number, max: number): number {
  if (!Number.isFinite(raw)) return 1;
  return Math.min(max, Math.max(1, Math.round(raw)));
}

// Whether `value` lies inside [min, max], where either bound may be unstated
// (undefined = unbounded on that side).
function withinBounds(value: number, min: number | undefined, max: number | undefined): boolean {
  return (!isReported(min) || value >= min) && (!isReported(max) || value <= max);
}

const SIZE_PRESET = /^(\d+)x(\d+)$/;

// Whether a "WxH" size preset fits the model's size envelope. An absent envelope
// or an unstated bound constrains nothing; "" (the model default) and anything
// that is not a WxH string always stay.
export function sizePresetFits(preset: string, limits: ImageModelOptions['size_limits']): boolean {
  const match = SIZE_PRESET.exec(preset);
  if (!limits || !match) return true;
  return (
    withinBounds(Number(match[1]), limits.min_width, limits.max_width) &&
    withinBounds(Number(match[2]), limits.min_height, limits.max_height)
  );
}

// The dropdown entries of one image knob: the given values with the "" default
// entry always first, and the thread's PERSISTED value appended as a trailing
// entry when the (narrowed) list omits it, so a saved pick the current model does
// not offer stays visible and selectable instead of rendering blank -- the same
// trick as the locked server-override option (see ChatServerOverrideSettings).
export function imageChoices(
  values: readonly string[],
  current: string,
  labelOf: (value: string) => string,
): SearchableOption[] {
  const entries = values.includes('') ? [...values] : ['', ...values];
  if (current !== '' && !entries.includes(current)) entries.push(current);
  return entries.map((value) => ({ value, label: labelOf(value) }));
}
