// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import {
  packageNameFromArchive,
  parseArchiveName,
  storagePackageLabel,
  variantOk,
} from './storagePackageName';

describe('packageNameFromArchive', () => {
  it('splits a llama.cpp release name', () => {
    expect(packageNameFromArchive('llama-b6100-bin-ubuntu-x64.zip')).toEqual({
      name: 'llama',
      version: 'b6100-bin-ubuntu-x64',
      format: 'zip',
    });
  });
  it('splits a tar.gz at the digit', () => {
    expect(packageNameFromArchive('sd-server-1.2.3.tar.gz')).toEqual({
      name: 'sd-server',
      version: '1.2.3',
      format: 'tar.gz',
    });
  });
  it('leaves the version empty without a split point', () => {
    expect(packageNameFromArchive('audio.cpp.zip')).toEqual({
      name: 'audio.cpp',
      version: '',
      format: 'zip',
    });
  });
  it('refuses other suffixes', () => {
    expect(packageNameFromArchive('x.tgz')).toBeNull();
  });
  it('reads an upper-case suffix', () => {
    expect(packageNameFromArchive('tool-v2.ZIP')?.format).toBe('zip');
  });
});

describe('parseArchiveName', () => {
  const cases: [string, string, string, string, string][] = [
    ['llama-b13335-bin-win-cuda-12.4-x64.zip', 'llama', 'b13335', 'cuda-12.4', 'windows-x86_64'],
    ['llama-b13335-bin-ubuntu-vulkan-x64.tar.gz', 'llama', 'b13335', 'vulkan', 'linux-x86_64'],
    ['llama-b13335-bin-macos-arm64.tar.gz', 'llama', 'b13335', '', 'darwin-arm64'],
    ['llama-b6100-bin-ubuntu-x64.zip', 'llama', 'b6100', '', 'linux-x86_64'],
    ['llama-b6100-bin-ubuntu-arm64.tar.gz', 'llama', 'b6100', '', 'linux-aarch64'],
    ['llama-b6100-bin-ubuntu-rocm-7.0-x64.tar.gz', 'llama', 'b6100', 'rocm-7.0', 'linux-x86_64'],
    ['llama-b6100-bin-win-cpu-arm64.zip', 'llama', 'b6100', 'cpu', ''],
    ['llama-b6100-bin-macos-x64.tar.gz', 'llama', 'b6100', '', ''],
    ['llama-b6100-bin-ubuntu-s390x.tar.gz', 'llama', 'b6100', '', ''],
    ['whisper-1.7.1.zip', 'whisper', '1.7.1', '', ''],
    ['sd-server-1.2.3.tar.gz', 'sd-server', '1.2.3', '', ''],
  ];
  it.each(cases)('%s', (file, name, version, variant, platform) => {
    expect(parseArchiveName(file)).toEqual({ name, version, variant, platform });
  });
});

describe('storagePackageLabel', () => {
  it('names the version, and the variant and platform in parentheses', () => {
    expect(storagePackageLabel({ name: 'qwen' })).toBe('qwen');
    expect(storagePackageLabel({ name: 'llama', version: 'b6000' })).toBe('llama b6000');
    expect(
      storagePackageLabel({
        name: 'llama',
        version: 'b6000',
        variant: 'cuda',
        platform: 'windows-x86_64',
      }),
    ).toBe('llama b6000 (cuda, windows-x86_64)');
    expect(
      storagePackageLabel({
        name: 'cudart',
        version: '12.4',
        variant: '',
        platform: 'linux-x86_64',
      }),
    ).toBe('cudart 12.4 (linux-x86_64)');
  });
});

describe('variantOk', () => {
  it('accepts no variant and a safe segment, refuses the reserved _', () => {
    expect(variantOk('')).toBe(true);
    expect(variantOk('cuda-12.4')).toBe(true);
    expect(variantOk('_')).toBe(false);
    expect(variantOk('cuda 12')).toBe(false);
  });
});
