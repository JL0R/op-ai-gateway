// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The rules a GitHub source's settings follow, mirrored from the gateway
// (portal/service_storage_github.go normalizeGitHubSource and
// service_storage_github_schedule.go validateGitHubTrackGuesses) so the
// portal refuses what the server would refuse before sending it.

import type { GitHubAsset, GitHubTrack } from '../api';

// githubMinCheckInterval, githubMaxCheckInterval (seconds) and
// githubMinKeepVersions, githubMaxKeepVersions.
export const GITHUB_MIN_CHECK_INTERVAL_S = 900;
export const GITHUB_MAX_CHECK_INTERVAL_S = 604800;
export const GITHUB_MIN_KEEP_VERSIONS = 1;
export const GITHUB_MAX_KEEP_VERSIONS = 50;

// The interval bounds in hours, as the settings show them.
export const GITHUB_MIN_CHECK_INTERVAL_H = GITHUB_MIN_CHECK_INTERVAL_S / 3600;
export const GITHUB_MAX_CHECK_INTERVAL_H = GITHUB_MAX_CHECK_INTERVAL_S / 3600;

// githubBuildPlaceholder: the build part of a tracked asset's name.
export const GITHUB_BUILD_PLACEHOLDER = '{build}';

export const GITHUB_SOURCE_MODES = ['manual', 'notify', 'auto'] as const;

// A number typed with a decimal point or comma; NaN for anything else.
function parseDecimal(value: string): number {
  const v = value.trim().replace(',', '.');
  return v === '' ? Number.NaN : Number(v);
}

// The check interval in seconds of hours typed by the operator, or null when
// it is no number or outside the server's bounds.
export function checkIntervalSeconds(hours: string): number | null {
  const h = parseDecimal(hours);
  if (!Number.isFinite(h)) return null;
  const s = Math.round(h * 3600);
  return s >= GITHUB_MIN_CHECK_INTERVAL_S && s <= GITHUB_MAX_CHECK_INTERVAL_S ? s : null;
}

// Seconds as the hours the interval field shows (at most four decimals).
export function hoursOf(seconds: number): string {
  return String(Math.round((seconds / 3600) * 10000) / 10000);
}

// The versions kept of a typed value, or null unless a whole number within
// the server's bounds.
export function keepVersionsOf(value: string): number | null {
  const n = parseDecimal(value);
  if (!Number.isInteger(n)) return null;
  return n >= GITHUB_MIN_KEEP_VERSIONS && n <= GITHUB_MAX_KEEP_VERSIONS ? n : null;
}

// The tracked entry of a release asset, or null when it cannot be tracked.
// The gateway accepts an entry whose pattern holds {build} exactly once and
// which, with a build in its place, parses to a complete guess at that build
// with the entry's name, variant, platform and shared flag. So only a
// complete, non-shared guess whose version is the release tag, named in the
// asset exactly once, is tracked: its pattern is the name with that tag
// replaced by {build}, its coordinates the guess's own (a shared runtime
// such as cudart is attached as a dependency instead).
export function trackOf(asset: GitHubAsset, tag: string): GitHubTrack | null {
  const g = asset.guess;
  if (!g.complete || g.shared || tag === '' || g.version !== tag) return null;
  const name = asset.name;
  if (name.includes(GITHUB_BUILD_PLACEHOLDER)) return null;
  const at = name.indexOf(tag);
  if (at < 0 || name.includes(tag, at + tag.length)) return null;
  return {
    pattern: name.slice(0, at) + GITHUB_BUILD_PLACEHOLDER + name.slice(at + tag.length),
    name: g.name,
    variant: g.variant,
    platform: g.platform,
    shared: false,
  };
}
