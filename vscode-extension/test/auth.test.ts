// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { mkdtemp, rm, writeFile, chmod, stat, symlink } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  HANDOFF_FILE,
  INSTALLED_SHA_KEY,
  normalizeUrl,
  SECRET_KEY,
  URL_KEY,
  consumeHandoff,
  signOut,
  type SecretStore,
  type StateStore,
} from '../src/auth';

const hooks = vi.hoisted(() => ({
  openError: undefined as NodeJS.ErrnoException | undefined,
  unlinkError: undefined as NodeJS.ErrnoException | undefined,
}));
vi.mock('node:fs/promises', async (orig) => {
  const real = await orig<typeof import('node:fs/promises')>();
  return {
    ...real,
    open: (...args: Parameters<typeof real.open>) => {
      if (hooks.openError) return Promise.reject(hooks.openError);
      return real.open(...args);
    },
    unlink: (...args: Parameters<typeof real.unlink>) => {
      if (hooks.unlinkError) return Promise.reject(hooks.unlinkError);
      return real.unlink(...args);
    },
  };
});

class MemSecrets implements SecretStore {
  data = new Map<string, string>();
  async get(k: string) {
    return this.data.get(k);
  }
  async store(k: string, v: string) {
    this.data.set(k, v);
  }
  async delete(k: string) {
    this.data.delete(k);
  }
}
class MemState implements StateStore {
  data = new Map<string, unknown>();
  get<T>(k: string) {
    return this.data.get(k) as T | undefined;
  }
  async update(k: string, v: unknown) {
    if (v === undefined) this.data.delete(k);
    else this.data.set(k, v);
  }
}

const posix = process.platform !== 'win32';
let dir: string;
let secrets: MemSecrets;
let state: MemState;
const file = () => join(dir, HANDOFF_FILE);
const write = async (body: unknown, mode = 0o600) => {
  await writeFile(file(), typeof body === 'string' ? body : JSON.stringify(body));
  await chmod(file(), mode);
};

beforeEach(async () => {
  dir = await mkdtemp(join(tmpdir(), 'opgw-'));
  secrets = new MemSecrets();
  state = new MemState();
});
afterEach(async () => {
  hooks.openError = undefined;
  hooks.unlinkError = undefined;
  vi.restoreAllMocks();
  await rm(dir, { recursive: true, force: true });
});

describe('consumeHandoff', () => {
  it('consumes the file once, stores token and url, and deletes it', async () => {
    await write({ gateway_url: 'https://gw.example.com/', token: 'tok-1' });
    const creds = await consumeHandoff(dir, secrets, state);
    expect(creds).toEqual({ url: 'https://gw.example.com', token: 'tok-1' });
    expect(secrets.data.get(SECRET_KEY)).toBe('tok-1');
    expect(state.data.get(URL_KEY)).toBe('https://gw.example.com');
    await expect(stat(file())).rejects.toThrow();
    expect(await consumeHandoff(dir, secrets, state)).toBeUndefined();
  });

  it('stores the installed build checksum the handoff names', async () => {
    const sha = 'AB'.repeat(32);
    await write({ gateway_url: 'https://gw.example.com', token: 'tok-1', vsix_sha256: sha });
    expect(await consumeHandoff(dir, secrets, state)).toEqual({
      url: 'https://gw.example.com',
      token: 'tok-1',
    });
    expect(state.data.get(INSTALLED_SHA_KEY)).toBe(sha.toLowerCase());
  });

  it('forgets an earlier build checksum when the handoff names none or an invalid one', async () => {
    for (const vsix_sha256 of [undefined, 'abc', 42, 'zz'.repeat(32)]) {
      await state.update(INSTALLED_SHA_KEY, 'cd'.repeat(32));
      await write({ gateway_url: 'https://gw.example.com', token: 'tok-1', vsix_sha256 });
      expect(await consumeHandoff(dir, secrets, state)).toEqual({
        url: 'https://gw.example.com',
        token: 'tok-1',
      });
      expect(state.data.has(INSTALLED_SHA_KEY)).toBe(false);
    }
  });

  it('returns undefined when there is no file', async () => {
    expect(await consumeHandoff(dir, secrets, state)).toBeUndefined();
    expect(secrets.data.size).toBe(0);
  });

  it.skipIf(!posix)('refuses a group/other-accessible file and leaves it', async () => {
    await write({ gateway_url: 'https://gw.example.com', token: 'tok-secret' }, 0o644);
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(secrets.data.size).toBe(0);
    await expect(stat(file())).resolves.toBeTruthy();
    expect(warnings).toHaveLength(1);
    expect(warnings.join()).not.toContain('tok-secret');
  });

  it('refuses malformed content without echoing it', async () => {
    await write('{"gateway_url":"ftp://x","token":"tok-secret"}');
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(secrets.data.size).toBe(0);
    expect(warnings.join()).not.toContain('tok-secret');
    await expect(stat(file())).resolves.toBeTruthy();
  });

  it.skipIf(!posix)('refuses a file owned by another user and leaves it', async () => {
    await write({ gateway_url: 'https://gw.example.com', token: 'tok-1' });
    vi.spyOn(process, 'getuid').mockReturnValue((process.getuid?.() ?? 0) + 1);
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(secrets.data.size).toBe(0);
    expect(warnings).toHaveLength(1);
    await expect(stat(file())).resolves.toBeTruthy();
  });

  it.skipIf(!posix)('refuses a symlink', async () => {
    const target = join(dir, 'real.json');
    await writeFile(target, JSON.stringify({ gateway_url: 'https://gw.example.com', token: 't' }));
    await chmod(target, 0o600);
    await symlink(target, file());
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(secrets.data.size).toBe(0);
    expect(warnings).toHaveLength(1);
  });

  it('treats a file lost to a concurrent consume as no file', async () => {
    hooks.openError = Object.assign(new Error('gone'), { code: 'ENOENT' });
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(warnings).toHaveLength(0);
  });

  it('still signs in when the file cannot be deleted, and says so', async () => {
    await write({ gateway_url: 'https://gw.example.com', token: 'tok-secret' });
    hooks.unlinkError = Object.assign(new Error('busy'), { code: 'EPERM' });
    const warnings: string[] = [];
    const creds = await consumeHandoff(dir, secrets, state, (m) => warnings.push(m));
    expect(creds).toEqual({ url: 'https://gw.example.com', token: 'tok-secret' });
    expect(secrets.data.get(SECRET_KEY)).toBe('tok-secret');
    expect(warnings).toEqual(['Handoff file could not be deleted.']);
  });

  it('refuses a plain-http gateway_url for a remote host', async () => {
    await write({ gateway_url: 'http://10.0.0.5', token: 'tok-secret' });
    const warnings: string[] = [];
    expect(await consumeHandoff(dir, secrets, state, (m) => warnings.push(m))).toBeUndefined();
    expect(secrets.data.size).toBe(0);
    expect(warnings).toHaveLength(1);
    expect(warnings.join()).not.toContain('tok-secret');
  });

  it('shares one consume between concurrent callers', async () => {
    await write({ gateway_url: 'https://gw.example.com', token: 'tok-1' });
    const [a, b] = await Promise.all([
      consumeHandoff(dir, secrets, state),
      consumeHandoff(dir, secrets, state),
    ]);
    expect(a).toEqual({ url: 'https://gw.example.com', token: 'tok-1' });
    expect(b).toEqual(a);
  });
});

describe('normalizeUrl', () => {
  it('rejects userinfo and non-http schemes, trims slashes', () => {
    expect(normalizeUrl('https://user:pw@gw.example.com')).toBeUndefined();
    expect(normalizeUrl('https://user@gw.example.com')).toBeUndefined();
    expect(normalizeUrl('ftp://gw')).toBeUndefined();
    expect(normalizeUrl('https://gw.example.com//')).toBe('https://gw.example.com');
  });

  it('allows plain http only for a loopback host', () => {
    expect(normalizeUrl('http://10.0.0.5')).toBeUndefined();
    expect(normalizeUrl('http://gw.example.com')).toBeUndefined();
    expect(normalizeUrl('http://localhost.example.com')).toBeUndefined();
    expect(normalizeUrl('http://127.0.0.1:8080')).toBe('http://127.0.0.1:8080');
    expect(normalizeUrl('http://127.1.2.3')).toBe('http://127.1.2.3');
    expect(normalizeUrl('http://localhost')).toBe('http://localhost');
    expect(normalizeUrl('http://LOCALHOST:3000/')).toBe('http://localhost:3000');
    expect(normalizeUrl('http://x.localhost')).toBe('http://x.localhost');
    expect(normalizeUrl('http://[::1]:8080')).toBe('http://[::1]:8080');
    expect(normalizeUrl('https://10.0.0.5')).toBe('https://10.0.0.5');
  });

  it('rejects a query or fragment', () => {
    expect(normalizeUrl('https://gw/?x')).toBeUndefined();
    expect(normalizeUrl('https://gw/?')).toBeUndefined();
    expect(normalizeUrl('https://gw/#f')).toBeUndefined();
    expect(normalizeUrl('https://gw#')).toBeUndefined();
  });

  it('strips a pasted API suffix but keeps a path prefix', () => {
    expect(normalizeUrl('https://gw/v1')).toBe('https://gw');
    expect(normalizeUrl('https://gw/v1/')).toBe('https://gw');
    expect(normalizeUrl('https://gw/v1/models')).toBe('https://gw');
    expect(normalizeUrl('https://gw/anthropic/v1')).toBe('https://gw');
    expect(normalizeUrl('https://gw/anthropic/v1/models')).toBe('https://gw');
    expect(normalizeUrl('https://gw/prefix/v1')).toBe('https://gw/prefix');
    expect(normalizeUrl('https://gw/prefix')).toBe('https://gw/prefix');
    expect(normalizeUrl('https://v1')).toBe('https://v1');
  });
});

describe('signOut', () => {
  it('removes token and url', async () => {
    await secrets.store(SECRET_KEY, 't');
    await state.update(URL_KEY, 'https://x');
    await signOut(secrets, state);
    expect(secrets.data.size).toBe(0);
    expect(state.data.size).toBe(0);
  });
});
