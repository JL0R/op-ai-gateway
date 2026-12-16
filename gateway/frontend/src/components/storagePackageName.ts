// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Derives a binary package's name, version and archive format from the archive
// file name the operator picked. The stem splits at the first "-" or "_" that
// is followed by a digit, or by "v"/"b" and a digit: llama-b6100-bin-ubuntu-x64.zip
// is llama / b6100-bin-ubuntu-x64. Null for anything that is not .zip/.tar.gz.
// parseArchiveName adds the llama.cpp variant and platform on top of it.

import type { StorageModelCategory } from '../api';
import type { MessageKey } from './shared/types';

export type ArchiveFormat = 'zip' | 'tar.gz';

const SPLIT = /[-_](?=[vb]?\d)/i;

export function packageNameFromArchive(
  fileName: string,
): { name: string; version: string; format: ArchiveFormat } | null {
  const lower = fileName.toLowerCase();
  let format: ArchiveFormat;
  let stem: string;
  if (lower.endsWith('.tar.gz')) {
    format = 'tar.gz';
    stem = fileName.slice(0, -'.tar.gz'.length);
  } else if (lower.endsWith('.zip')) {
    format = 'zip';
    stem = fileName.slice(0, -'.zip'.length);
  } else {
    return null;
  }
  const m = SPLIT.exec(stem);
  if (!m || m.index === 0) return { name: stem, version: '', format };
  return { name: stem.slice(0, m.index), version: stem.slice(m.index + 1), format };
}

// The platform of a GitHub asset: the os token and the arch token mapped to
// the descriptor vocabulary. Only the four known combinations resolve; any
// other (windows-arm64, darwin-x86_64 ...) stays '' for the operator to fill.
const OS_TOKEN: Record<string, string> = {
  win: 'windows',
  ubuntu: 'linux',
  linux: 'linux',
  macos: 'darwin',
};
// The platforms a binary can name (the descriptor vocabulary); '' is unknown.
export const STORAGE_PLATFORMS = [
  'linux-x86_64',
  'linux-aarch64',
  'darwin-arm64',
  'windows-x86_64',
] as const;
const KNOWN_PLATFORMS: ReadonlySet<string> = new Set(STORAGE_PLATFORMS);

function assetPlatform(os: string, arch: string): string {
  const goos = OS_TOKEN[os.toLowerCase()];
  const lower = arch.toLowerCase();
  let goarch = '';
  if (lower === 'x64') goarch = 'x86_64';
  else if (lower === 'arm64') goarch = goos === 'darwin' ? 'arm64' : 'aarch64';
  const platform = goos && goarch ? `${goos}-${goarch}` : '';
  return KNOWN_PLATFORMS.has(platform) ? platform : '';
}

// llama-<build>-bin-<os>-<variant...>-<arch>; the variant may be empty and may
// itself hold dashes (cuda-12.4).
const LLAMA_ASSET = /^llama-(b\d+)-bin-([A-Za-z]+)-(.+)$/;

// Derives name, version, variant and platform from an archive file name.
// A llama.cpp asset resolves all four; anything else gets the plain name and
// version split of packageNameFromArchive and an empty variant and platform.
export function parseArchiveName(file: string): {
  name: string;
  version: string;
  variant: string;
  platform: string;
} {
  const plain = packageNameFromArchive(file);
  const stem = file.replace(/\.(tar\.gz|zip)$/i, '');
  const m = LLAMA_ASSET.exec(stem);
  if (m) {
    const tokens = m[3].split('-');
    const arch = tokens.pop() ?? '';
    return {
      name: 'llama',
      version: m[1],
      variant: tokens.join('-'),
      platform: assetPlatform(m[2], arch),
    };
  }
  return { name: plain?.name ?? stem, version: plain?.version ?? '', variant: '', platform: '' };
}

// The safe-segment rule the gateway and the agent enforce for a package name,
// version and every rel_path segment: 1..128 of [A-Za-z0-9._-], no leading or
// trailing dot, and not a Windows reserved device name (CON, PRN, AUX, NUL,
// COM1-COM9, LPT1-LPT9, any case, with or without an extension). It mirrors
// routing.ValidStorageSegment, so the server only ever sees a name that passed.
const SAFE_SEGMENT = /^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$/;
const RESERVED_DEVICE = /^(?:CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$/i;
export function safeSegment(v: string): boolean {
  if (!SAFE_SEGMENT.test(v) || v.endsWith('.')) return false;
  return !RESERVED_DEVICE.test(v.split('.')[0]);
}

// The variant rule the gateway enforces (validateStorageVariant): none, or a
// safe segment other than the reserved _ (the agent's directory name for an
// unset variant).
export function variantOk(v: string): boolean {
  return v === '' || (v !== '_' && safeSegment(v));
}

// A package's label: the name, the version, and the variant and platform in
// parentheses, so the packages of one name (versions, variants, platforms)
// read apart wherever one is named alone.
export function storagePackageLabel(
  p: Readonly<{ name: string; version?: string; variant?: string; platform?: string }>,
): string {
  const version = p.version ? ` ${p.version}` : '';
  const qualifiers = [p.variant, p.platform].filter((x) => !!x);
  const extra = qualifiers.length > 0 ? ` (${qualifiers.join(', ')})` : '';
  return `${p.name}${version}${extra}`;
}

// The message key naming each model category.
export const STORAGE_CATEGORY_LABEL: Record<StorageModelCategory, MessageKey> = {
  chat: 'storageCategoryChat',
  embedding: 'storageCategoryEmbedding',
  reranker: 'storageCategoryReranker',
  image: 'storageCategoryImage',
  asr: 'storageCategoryAsr',
  tts: 'storageCategoryTts',
  other: 'storageCategoryOther',
};
