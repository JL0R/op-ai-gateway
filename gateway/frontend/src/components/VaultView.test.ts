// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { VaultEntry } from '../api';
import { vaultReleaseValue, vaultTarget } from './VaultView';

function entry(over: Partial<VaultEntry>): VaultEntry {
  return {
    id: 'vlt_1',
    name: 'gh',
    kind: 'git',
    owner_user_id: 'u1',
    shared: false,
    value_set: true,
    version: 1,
    host: 'github.com',
    path_prefix: '',
    username: 'x-access-token',
    allow_push: false,
    base_url: 'https://api.example.com',
    header_name: '',
    header_prefix: '',
    allow_private_address: false,
    release_allowed: false,
    release_env: '',
    agent_template_ids: [],
    resource_group_ids: [],
    created_at: '2026-12-20T00:00:00Z',
    updated_at: '2026-12-20T00:00:00Z',
    ...over,
  };
}

describe('vault list columns', () => {
  it('targets the host of a git entry, the base URL of an http entry, nothing for a secret', () => {
    expect(vaultTarget(entry({ kind: 'git' }))).toBe('github.com');
    expect(vaultTarget(entry({ kind: 'http' }))).toBe('https://api.example.com');
    expect(vaultTarget(entry({ kind: 'secret' }))).toBe('');
  });

  it('values the release column off, on, or by its env name', () => {
    expect(vaultReleaseValue(entry({ release_allowed: false, release_env: 'GH_TOKEN' }))).toBe(
      'off',
    );
    expect(vaultReleaseValue(entry({ release_allowed: true, release_env: '' }))).toBe('on');
    expect(vaultReleaseValue(entry({ release_allowed: true, release_env: 'GH_TOKEN' }))).toBe(
      'GH_TOKEN',
    );
  });
});
