// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, expect, it } from 'vitest';
import type { GitHubAsset, GitHubAssetGuess, GitHubTrack } from '../api';
import {
  GITHUB_MAX_CHECK_INTERVAL_S,
  GITHUB_MIN_CHECK_INTERVAL_S,
  checkIntervalSeconds,
  hoursOf,
  keepVersionsOf,
  trackOf,
} from './githubSourceRules';

function asset(name: string, guess: Partial<GitHubAssetGuess>): GitHubAsset {
  return {
    id: 1,
    name,
    size: 1,
    sha256: 'a'.repeat(64),
    importable: true,
    guess: {
      name: 'llama',
      version: 'b13335',
      variant: '',
      platform: '',
      shared: false,
      complete: true,
      ...guess,
    },
    suggested_dependencies: [],
  };
}

// The table the gateway's TestGitHubTrackCasesMatchTheGateway checks against
// ParseReleaseAsset and validateGitHubTrackGuesses: the guess the gateway
// sends for each asset and the entry the portal must derive (or null).
type TrackCase = {
  repo: string;
  tag: string;
  asset: string;
  guess: GitHubAssetGuess;
  track: GitHubTrack | null;
};
const casesPath = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  '../../../backend/internal/portal/testdata/github_track_cases.json',
);
const trackCases = (JSON.parse(fs.readFileSync(casesPath, 'utf8')) as { cases: TrackCase[] }).cases;

describe('trackOf against the gateway table', () => {
  it('reads the shared table', () => {
    expect(trackCases.length).toBeGreaterThan(0);
  });

  it.each(trackCases.map((c) => [`${c.asset}@${c.tag}`, c] as const))(
    'derives the entry the gateway accepts for %s, or none',
    (_name, c) => {
      expect(trackOf(asset(c.asset, c.guess), c.tag)).toEqual(c.track);
    },
  );
});

describe('trackOf', () => {
  it('replaces the release tag in the asset name with {build}, keeping the guess', () => {
    const a = asset('llama-b13335-bin-win-cuda-12.4-x64.zip', {
      variant: 'cuda-12.4',
      platform: 'windows-x86_64',
    });
    expect(trackOf(a, 'b13335')).toEqual({
      pattern: 'llama-{build}-bin-win-cuda-12.4-x64.zip',
      name: 'llama',
      variant: 'cuda-12.4',
      platform: 'windows-x86_64',
      shared: false,
    });
  });

  it('refuses a shared runtime, an incomplete guess and a version that is not the tag', () => {
    const cudart = asset('cudart-llama-bin-win-cuda-12.4-x64.zip', {
      name: 'cudart-llama',
      version: '12.4',
      shared: true,
    });
    expect(trackOf(cudart, 'b13335')).toBeNull();
    expect(
      trackOf(asset('llama-b13335-bin-win-arm64.zip', { complete: false }), 'b13335'),
    ).toBeNull();
    expect(trackOf(asset('llama-b1-bin-ubuntu-x64.zip', { version: 'b1' }), 'b13335')).toBeNull();
  });

  it('refuses a name without the tag, with it twice, or holding the placeholder', () => {
    expect(trackOf(asset('llama-bin-ubuntu-x64.zip', {}), 'b13335')).toBeNull();
    expect(trackOf(asset('llama-b13335-bin-b13335-x64.zip', {}), 'b13335')).toBeNull();
    expect(trackOf(asset('llama-b13335-bin-{build}-x64.zip', {}), 'b13335')).toBeNull();
    expect(trackOf(asset('llama-b13335-bin-ubuntu-x64.zip', {}), '')).toBeNull();
  });
});

describe('check interval and versions kept', () => {
  it('converts hours to seconds within the server bounds, a comma accepted', () => {
    expect(checkIntervalSeconds('0,25')).toBe(GITHUB_MIN_CHECK_INTERVAL_S);
    expect(checkIntervalSeconds('168')).toBe(GITHUB_MAX_CHECK_INTERVAL_S);
    expect(checkIntervalSeconds(' 6 ')).toBe(21600);
    expect(checkIntervalSeconds('0.2')).toBeNull();
    expect(checkIntervalSeconds('168.1')).toBeNull();
    expect(checkIntervalSeconds('')).toBeNull();
    expect(checkIntervalSeconds('abc')).toBeNull();
  });

  it('shows seconds as hours', () => {
    expect(hoursOf(21600)).toBe('6');
    expect(hoursOf(900)).toBe('0.25');
  });

  it('accepts 1 to 50 whole versions', () => {
    expect(keepVersionsOf('1')).toBe(1);
    expect(keepVersionsOf('50')).toBe(50);
    expect(keepVersionsOf('0')).toBeNull();
    expect(keepVersionsOf('51')).toBeNull();
    expect(keepVersionsOf('2.5')).toBeNull();
    expect(keepVersionsOf('')).toBeNull();
  });
});
