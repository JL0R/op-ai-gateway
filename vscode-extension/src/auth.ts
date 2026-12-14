// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Sign-in state. Pure Node: no `vscode` import; the secret and state stores
// are passed in as small interfaces.
import { constants } from 'node:fs';
import { open, unlink } from 'node:fs/promises';
import { join } from 'node:path';

export const HANDOFF_FILE = 'handoff.json';
export const SECRET_KEY = 'opAiGateway.token';
export const URL_KEY = 'opAiGateway.url';

export interface Credentials {
  url: string;
  token: string;
}

export interface SecretStore {
  get(key: string): PromiseLike<string | undefined>;
  store(key: string, value: string): PromiseLike<void>;
  delete(key: string): PromiseLike<void>;
}

export interface StateStore {
  get<T>(key: string): T | undefined;
  update(key: string, value: unknown): PromiseLike<void>;
}

/** Trims whitespace and trailing slashes; undefined unless http(s). */
export function normalizeUrl(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined;
  const trimmed = raw.trim().replace(/\/+$/, '');
  try {
    const u = new URL(trimmed);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return undefined;
    // Credentials never belong in the stored URL.
    if (u.username || u.password) return undefined;
  } catch {
    return undefined;
  }
  return trimmed;
}

export async function storeCredentials(
  creds: Credentials,
  secrets: SecretStore,
  state: StateStore,
): Promise<void> {
  await secrets.store(SECRET_KEY, creds.token);
  await state.update(URL_KEY, creds.url);
}

export async function loadCredentials(
  secrets: SecretStore,
  state: StateStore,
): Promise<Credentials | undefined> {
  const token = await secrets.get(SECRET_KEY);
  const url = state.get<string>(URL_KEY);
  return token && url ? { url, token } : undefined;
}

export async function signOut(secrets: SecretStore, state: StateStore): Promise<void> {
  await secrets.delete(SECRET_KEY);
  await state.update(URL_KEY, undefined);
}

const inflight = new Map<string, Promise<Credentials | undefined>>();

/**
 * Consumes <storageDir>/handoff.json ({gateway_url, token}): stores token and
 * URL and deletes the file. A file the user does not own, a symlink, or one
 * readable by group/other (non-Windows) is refused and left in place.
 * Warnings never contain file content. Concurrent calls for the same
 * directory share one in-flight consume. The storage directory's own
 * permissions are owned by VS Code and out of scope here.
 */
export function consumeHandoff(
  storageDir: string,
  secrets: SecretStore,
  state: StateStore,
  warn: (message: string) => void = () => {},
): Promise<Credentials | undefined> {
  const path = join(storageDir, HANDOFF_FILE);
  const running = inflight.get(path);
  if (running) return running;
  const p = consume(path, secrets, state, warn).finally(() => inflight.delete(path));
  inflight.set(path, p);
  return p;
}

const errCode = (e: unknown) => (e as NodeJS.ErrnoException | undefined)?.code;

async function consume(
  path: string,
  secrets: SecretStore,
  state: StateStore,
  warn: (message: string) => void,
): Promise<Credentials | undefined> {
  let handle;
  try {
    // O_NOFOLLOW is undefined on Windows; there the open simply follows.
    handle = await open(path, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0));
  } catch (e) {
    if (errCode(e) === 'ENOENT') return undefined;
    warn(
      errCode(e) === 'ELOOP'
        ? 'Handoff file ignored: not a regular file.'
        : 'Handoff file ignored: it could not be opened.',
    );
    return undefined;
  }
  let raw: string;
  try {
    // Checks run on the opened handle, so the file cannot be swapped between
    // check and read.
    const info = await handle.stat();
    if (!info.isFile()) {
      warn('Handoff file ignored: not a regular file.');
      return undefined;
    }
    if (process.platform !== 'win32') {
      const uid = process.getuid?.();
      if ((uid !== undefined && info.uid !== uid) || (info.mode & 0o077) !== 0) {
        warn('Handoff file ignored: it must belong to you and not be accessible to others (0600).');
        return undefined;
      }
    }
    raw = await handle.readFile('utf8');
  } finally {
    await handle.close();
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    warn('Handoff file ignored: not valid JSON.');
    return undefined;
  }
  const rec = (parsed ?? {}) as Record<string, unknown>;
  const url = normalizeUrl(rec.gateway_url);
  const token = typeof rec.token === 'string' ? rec.token.trim() : '';
  if (!url || !token) {
    warn('Handoff file ignored: it needs an http(s) gateway_url without credentials, and a token.');
    return undefined;
  }
  const creds = { url, token };
  await storeCredentials(creds, secrets, state);
  try {
    await unlink(path);
  } catch (e) {
    if (errCode(e) !== 'ENOENT') throw e;
  }
  return creds;
}
