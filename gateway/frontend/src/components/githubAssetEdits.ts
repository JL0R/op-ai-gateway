// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The operator's choices in the GitHub download dialog: per asset the package
// coordinates pre-filled from the gateway's guess and the suggested
// dependencies still ticked, and how they become the import request.

import type {
  GitHubAsset,
  GitHubAssetChoice,
  GitHubDependency,
  GitHubRelease,
  StorageAgentStatus,
} from '../api';
import { safeSegment } from './storagePackageName';

// One asset's coordinates as edited. deps holds the ticked suggestions as
// keys: a:<asset id> for an asset of the release, s:<package id> for an
// existing shared package.
export type AssetEdit = {
  name: string;
  version: string;
  variant: string;
  platform: string;
  shared: boolean;
  deps: string[];
};

export type AssetEdits = Record<number, AssetEdit>;

type Features = Pick<StorageAgentStatus, 'versions' | 'shared_packages'>;

export function depKey(d: GitHubDependency): string {
  return d.asset_id ? `a:${d.asset_id}` : `s:${d.shared_id ?? ''}`;
}

// The asset ids among dependency keys.
export function assetDepIds(keys: string[]): number[] {
  return keys.filter((k) => k.startsWith('a:')).map((k) => Number(k.slice(2)));
}

function sharedDepIds(keys: string[]): string[] {
  return keys.filter((k) => k.startsWith('s:')).map((k) => k.slice(2));
}

// The pre-filled edits of a release's importable assets: the guesses, every
// suggestion ticked. An agent without versions holds no variant or platform,
// one without shared packages no shared package or dependency.
export function initialEdits(rel: GitHubRelease, st: Features): AssetEdits {
  const out: AssetEdits = {};
  for (const a of rel.assets) {
    if (!a.importable) continue;
    const g = a.guess;
    out[a.id] = {
      name: g.name,
      version: g.version,
      variant: st.versions ? g.variant : '',
      platform: st.versions ? g.platform : '',
      shared: st.shared_packages && g.shared,
      deps: st.shared_packages ? a.suggested_dependencies.map(depKey) : [],
    };
  }
  return out;
}

// Whether an asset needs its variant typed: an incomplete guess on an agent
// that holds variants. A complete guess without a variant (ubuntu-x64) is a
// build without one.
export function variantRequired(a: GitHubAsset, versions: boolean): boolean {
  return versions && !a.guess.complete;
}

// Whether the edit can be submitted: a safe name and version, and a variant
// that is a safe segment other than _ (or empty where none is required).
export function editValid(a: GitHubAsset, e: AssetEdit, versions: boolean): boolean {
  if (!safeSegment(e.name) || !safeSegment(e.version)) return false;
  if (e.variant === '') return !variantRequired(a, versions);
  return e.variant !== '_' && safeSegment(e.variant);
}

// The chosen assets a package can depend on: those chosen as shared packages.
export function sharedChosen(chosen: number[], edits: AssetEdits, st: Features): number[] {
  return st.shared_packages ? chosen.filter((id) => edits[id]?.shared) : [];
}

// The choice an edit becomes. A shared package depends on nothing; a
// dependency on an asset counts only while that asset is chosen as a shared
// package too (depTargets, sharedChosen).
export function choiceOf(
  a: GitHubAsset,
  e: AssetEdit,
  depTargets: number[],
  st: Features,
): GitHubAssetChoice {
  const shared = st.shared_packages && e.shared;
  const deps = shared || !st.shared_packages ? [] : e.deps;
  return {
    asset_id: a.id,
    name: e.name,
    version: e.version,
    variant: st.versions ? e.variant : '',
    platform: st.versions ? e.platform : '',
    shared,
    depends_on_asset_ids: assetDepIds(deps).filter((id) => depTargets.includes(id)),
    depends_on_shared_ids: sharedDepIds(deps),
  };
}

// The chosen importable assets of the release in its order with their edits.
export function chosenAssets(
  rel: GitHubRelease,
  chosen: number[],
  edits: AssetEdits,
): { asset: GitHubAsset; edit: AssetEdit }[] {
  const out: { asset: GitHubAsset; edit: AssetEdit }[] = [];
  for (const a of rel.assets) {
    const edit = edits[a.id];
    if (a.importable && edit && chosen.includes(a.id)) out.push({ asset: a, edit });
  }
  return out;
}
