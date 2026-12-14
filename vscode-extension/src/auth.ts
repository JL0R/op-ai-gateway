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
/**
 * Global-state key of the SHA-256 of the installed extension build (set by
 * the handoff and by the self-update); the self-update compares it with the
 * gateway's manifest.
 */
export const INSTALLED_SHA_KEY = 'opAiGateway.installedSha256';

const SHA256 = /^[0-9a-f]{64}$/;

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

// API suffixes a pasted URL may carry; the extension appends its own paths
// to the gateway root (gateway-connect's ClaudeRoot strips the same).
const API_SUFFIXES = ['/anthropic/v1/models', '/anthropic/v1', '/v1/models', '/v1'];

/**
 * Plain HTTP is allowed only for these hosts (as gateway-connect's
 * gwurl.IsLoopback): localhost, *.localhost, 127.0.0.0/8 and [::1]. `host`
 * is a WHATWG URL hostname, so it is lower-case and IPv4 is canonical.
 */
function isLoopback(host: string): boolean {
  return (
    host === 'localhost' ||
    host.endsWith('.localhost') ||
    /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host) ||
    host === '[::1]'
  );
}

/**
 * Returns the gateway root of an http(s) URL, undefined when it is not
 * acceptable: https, or http for a loopback host only; no credentials, query
 * or fragment. Trailing slashes and a pasted API suffix (/v1, /v1/models,
 * /anthropic/v1[/models]) are removed; another path prefix is kept.
 */
export function normalizeUrl(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined;
  const trimmed = raw.trim();
  if (trimmed.includes('?') || trimmed.includes('#')) return undefined;
  let u: URL;
  try {
    u = new URL(trimmed);
  } catch {
    return undefined;
  }
  if (u.protocol !== 'https:' && !(u.protocol === 'http:' && isLoopback(u.hostname))) {
    return undefined;
  }
  // Credentials never belong in the stored URL.
  if (u.username || u.password) return undefined;
  let path = u.pathname.replace(/\/+$/, '');
  const suffix = API_SUFFIXES.find((s) => path.endsWith(s));
  if (suffix) path = path.slice(0, -suffix.length).replace(/\/+$/, '');
  return `${u.protocol}//${u.host}${path}`;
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
 * Consumes <storageDir>/handoff.json ({gateway_url, token, vsix_sha256?}):
 * stores token and URL and deletes the file. vsix_sha256, the build
 * gateway-connect installed, is stored under INSTALLED_SHA_KEY; a handoff
 * without a valid one forgets an earlier value, which may name another build. A file the user does not own, a symlink, or one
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
    warn(
      'Handoff file ignored: it needs a token and an https gateway_url (http only for a loopback host) without credentials, query or fragment.',
    );
    return undefined;
  }
  const creds = { url, token };
  await storeCredentials(creds, secrets, state);
  const sha = typeof rec.vsix_sha256 === 'string' ? rec.vsix_sha256.toLowerCase() : '';
  await state.update(INSTALLED_SHA_KEY, SHA256.test(sha) ? sha : undefined);
  try {
    await unlink(path);
  } catch (e) {
    // The sign-in stands; a leftover file is consumed again next time.
    if (errCode(e) !== 'ENOENT') warn('Handoff file could not be deleted.');
  }
  return creds;
}
