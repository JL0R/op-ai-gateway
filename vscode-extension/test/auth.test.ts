// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { mkdtemp, rm, writeFile, chmod, stat } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  HANDOFF_FILE,
  SECRET_KEY,
  URL_KEY,
  consumeHandoff,
  signOut,
  type SecretStore,
  type StateStore,
} from '../src/auth';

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
afterEach(() => rm(dir, { recursive: true, force: true }));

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
