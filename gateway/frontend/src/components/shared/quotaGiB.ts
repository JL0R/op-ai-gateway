// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// File-area quotas are shown and edited in whole GiB and sent as bytes. The
// maths stays on safe integers: a GiB count whose byte value would leave the safe
// range is refused rather than rounded.

const BYTES_PER_GIB = 2 ** 30;

// The byte value of a GiB input ("" and anything but digits is invalid, "0" is
// unlimited), or null when it is not a whole number or too large to represent.
export function gibToBytes(input: string): number | null {
  const text = input.trim();
  if (!/^\d+$/.test(text)) return null;
  const gib = Number(text);
  const bytes = gib * BYTES_PER_GIB;
  return Number.isSafeInteger(bytes) ? bytes : null;
}

// A stored quota as the GiB field shows it: the whole GiB count when it is one,
// otherwise a rounded decimal (kept only for display; an untouched field never
// sends it back).
export function bytesToGibInput(bytes: number): string {
  const gib = bytes / BYTES_PER_GIB;
  return Number.isInteger(gib) ? String(gib) : String(Math.round(gib * 1000) / 1000);
}
