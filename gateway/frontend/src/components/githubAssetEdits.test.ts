// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { GitHubAsset, GitHubRelease } from '../api';
import {
  choiceOf,
  editValid,
  initialEdits,
  sharedChosen,
  type AssetEdit,
} from './githubAssetEdits';

function asset(id: number, complete: boolean, over: Partial<GitHubAsset> = {}): GitHubAsset {
  return {
    id,
    name: `a${id}.zip`,
    size: 1,
    sha256: 'a'.repeat(64),
    importable: true,
    guess: { name: 'llama', version: 'b1', variant: '', platform: '', shared: false, complete },
    suggested_dependencies: [],
    ...over,
  };
}

function edit(over: Partial<AssetEdit> = {}): AssetEdit {
  return {
    name: 'llama',
    version: 'b1',
    variant: '',
    platform: '',
    shared: false,
    deps: [],
    ...over,
  };
}

const both = { versions: true, shared_packages: true };

describe('editValid', () => {
  it('needs a variant for an incomplete guess only where the agent holds variants', () => {
    expect(editValid(asset(1, false), edit(), true)).toBe(false);
    expect(editValid(asset(1, false), edit({ variant: 'cpu' }), true)).toBe(true);
    expect(editValid(asset(1, false), edit(), false)).toBe(true);
  });

  it('takes a complete variant-less build without a variant', () => {
    expect(editValid(asset(1, true), edit(), true)).toBe(true);
  });

  it('refuses an unsafe name, a missing version and the variant _', () => {
    expect(editValid(asset(1, true), edit({ name: 'a/b' }), true)).toBe(false);
    expect(editValid(asset(1, true), edit({ version: '' }), true)).toBe(false);
    expect(editValid(asset(1, true), edit({ variant: '_' }), true)).toBe(false);
  });
});

describe('choiceOf', () => {
  const pkg = asset(1, true);
  const deps = ['a:2', 's:pkg_x'];

  it('keeps a dependency on an asset only while it is chosen as a shared package', () => {
    const edits = { 1: edit({ deps }), 2: edit({ shared: true }), 3: edit() };
    expect(choiceOf(pkg, edits[1], sharedChosen([1, 2], edits, both), both)).toMatchObject({
      depends_on_asset_ids: [2],
      depends_on_shared_ids: ['pkg_x'],
    });
    const notShared = { ...edits, 2: edit({ shared: false }) };
    expect(choiceOf(pkg, edits[1], sharedChosen([1, 2], notShared, both), both)).toMatchObject({
      depends_on_asset_ids: [],
      depends_on_shared_ids: ['pkg_x'],
    });
    // Not chosen at all: dropped as well.
    expect(
      choiceOf(pkg, edits[1], sharedChosen([1], edits, both), both).depends_on_asset_ids,
    ).toEqual([]);
  });

  it('sends no dependency for a shared package and none without shared package support', () => {
    expect(choiceOf(pkg, edit({ shared: true, deps }), [2], both)).toMatchObject({
      shared: true,
      depends_on_asset_ids: [],
      depends_on_shared_ids: [],
    });
    const plain = { versions: true, shared_packages: false };
    expect(choiceOf(pkg, edit({ shared: true, deps }), [2], plain)).toMatchObject({
      shared: false,
      depends_on_asset_ids: [],
      depends_on_shared_ids: [],
    });
  });

  it('sends no variant or platform to an agent without versions', () => {
    const plain = { versions: false, shared_packages: true };
    expect(
      choiceOf(pkg, edit({ variant: 'cuda-12.4', platform: 'linux-x86_64' }), [], plain),
    ).toMatchObject({ variant: '', platform: '' });
  });
});

describe('initialEdits', () => {
  it('pre-fills the guesses and ticks every suggestion of the importable assets', () => {
    const rel: GitHubRelease = {
      tag: 'b1',
      published_at: '2026-12-01T00:00:00Z',
      prerelease: false,
      assets_truncated: false,
      assets: [
        asset(1, true, { suggested_dependencies: [{ asset_id: 2 }, { shared_id: 'pkg_x' }] }),
        asset(2, true, { importable: false }),
      ],
    };
    const edits = initialEdits(rel, both);
    expect(edits[1].deps).toEqual(['a:2', 's:pkg_x']);
    expect(edits[2]).toBeUndefined();
    expect(initialEdits(rel, { versions: true, shared_packages: false })[1].deps).toEqual([]);
  });
});
