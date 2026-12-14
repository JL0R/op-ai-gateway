// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { createHash } from 'node:crypto';
import { mkdtemp, readdir, rm, stat, readFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { GatewayClient } from '../src/gatewayClient';
import { DOWNLOAD_PATH, MANIFEST_PATH, checkForUpdate, runSelfUpdate } from '../src/selfUpdate';

const TOKEN = 'tok-secret-456';
const VSIX = new TextEncoder().encode('PK fake vsix bytes');
const SHA = createHash('sha256').update(VSIX).digest('hex');

interface Call {
  url: string;
  init: RequestInit & { headers: Record<string, string> };
}

let dir: string;
beforeEach(async () => {
  dir = await mkdtemp(join(tmpdir(), 'selfupdate-test-'));
});
afterEach(async () => {
  await rm(dir, { recursive: true, force: true });
});

function gateway(
  opts: {
    manifest?: unknown;
    manifestStatus?: number;
    bytes?: Uint8Array;
    header?: string | null;
    downloadStatus?: number;
    /** Body and status text of a non-2xx answer. */
    errorBody?: string;
    statusText?: string;
  } = {},
) {
  const calls: Call[] = [];
  const f = (async (url: string, init: Call['init']) => {
    calls.push({ url, init });
    if (url.endsWith(MANIFEST_PATH)) {
      const status = opts.manifestStatus ?? 200;
      return new Response(
        status !== 200 && opts.errorBody !== undefined
          ? opts.errorBody
          : JSON.stringify(opts.manifest ?? { version: '0.3.0', sha256: SHA, size: VSIX.length }),
        { status, statusText: opts.statusText },
      );
    }
    if (url.endsWith(DOWNLOAD_PATH)) {
      const headers: Record<string, string> = {};
      const h = opts.header === undefined ? SHA : opts.header;
      if (h !== null) headers['X-Checksum-SHA256'] = h;
      const status = opts.downloadStatus ?? 200;
      const body =
        status !== 200 && opts.errorBody !== undefined ? opts.errorBody : (opts.bytes ?? VSIX);
      return new Response(body, { status, statusText: opts.statusText, headers });
    }
    return new Response('not found', { status: 404 });
  }) as unknown as typeof fetch;
  return { calls, client: new GatewayClient({ url: 'https://gw', token: TOKEN }, f) };
}

describe('checkForUpdate', () => {
  it('skips an equal version without downloading', async () => {
    const { calls, client } = gateway({ manifest: { version: '0.2.0', sha256: SHA } });
    const install = vi.fn();
    expect(await checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).toBeUndefined();
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe(`https://gw${MANIFEST_PATH}`);
    expect(install).not.toHaveBeenCalled();
  });

  it('installs a different version from a 0600 temp file and deletes it afterwards', async () => {
    const { calls, client } = gateway();
    let seen: { path: string; mode: number; bytes: Buffer } | undefined;
    const install = vi.fn(async (path: string) => {
      seen = { path, mode: (await stat(path)).mode & 0o777, bytes: await readFile(path) };
    });
    expect(await checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).toEqual({
      version: '0.3.0',
      sha256: SHA,
    });
    expect(calls.map((c) => c.url)).toEqual([
      `https://gw${MANIFEST_PATH}`,
      `https://gw${DOWNLOAD_PATH}`,
    ]);
    for (const c of calls) {
      expect(c.url).not.toContain(TOKEN);
      expect(c.init.headers.Authorization).toBe(`Bearer ${TOKEN}`);
    }
    expect(install).toHaveBeenCalledTimes(1);
    expect(seen?.path.startsWith(dir)).toBe(true);
    expect(seen?.path.endsWith('.vsix')).toBe(true);
    if (process.platform !== 'win32') expect(seen?.mode).toBe(0o600);
    expect(new Uint8Array(seen!.bytes)).toEqual(VSIX);
    expect(await readdir(dir)).toEqual([]);
  });

  it('skips the manifest version and checksum installed earlier this session', async () => {
    const { calls, client } = gateway();
    const install = vi.fn();
    expect(
      await checkForUpdate(client, '0.2.0', {
        install,
        tmpDir: dir,
        skip: { version: '0.3.0', sha256: SHA },
      }),
    ).toBeUndefined();
    expect(calls).toHaveLength(1);
    expect(install).not.toHaveBeenCalled();
  });

  it('installs a rebuilt VSIX of the same version (new checksum)', async () => {
    const { client } = gateway();
    const install = vi.fn();
    const old = createHash('sha256').update('old build').digest('hex');
    expect(
      await checkForUpdate(client, '0.2.0', {
        install,
        tmpDir: dir,
        skip: { version: '0.3.0', sha256: old },
      }),
    ).toEqual({ version: '0.3.0', sha256: SHA });
    expect(install).toHaveBeenCalledTimes(1);
  });

  it('installs a different build of the same version when the installed build is known', async () => {
    const { calls, client } = gateway({
      manifest: { version: '0.2.0', sha256: SHA, size: VSIX.length },
    });
    const install = vi.fn();
    const old = createHash('sha256').update('old build').digest('hex');
    expect(
      await checkForUpdate(client, '0.2.0', { install, tmpDir: dir, installedSha256: old }),
    ).toEqual({ version: '0.2.0', sha256: SHA });
    expect(calls).toHaveLength(2);
    expect(install).toHaveBeenCalledTimes(1);
  });

  it('skips the installed build even when the versions differ', async () => {
    const { calls, client } = gateway();
    const install = vi.fn();
    expect(
      await checkForUpdate(client, '0.2.0', {
        install,
        tmpDir: dir,
        installedSha256: SHA.toUpperCase(),
      }),
    ).toBeUndefined();
    expect(calls).toHaveLength(1);
    expect(install).not.toHaveBeenCalled();
  });

  it('compares versions when the installed build is unknown', async () => {
    for (const installedSha256 of [undefined, '', 'not-a-sha']) {
      const same = gateway({ manifest: { version: '0.2.0', sha256: SHA } });
      const install = vi.fn();
      expect(
        await checkForUpdate(same.client, '0.2.0', { install, tmpDir: dir, installedSha256 }),
      ).toBeUndefined();
      expect(install).not.toHaveBeenCalled();
      const newer = gateway();
      expect(
        await checkForUpdate(newer.client, '0.2.0', { install, tmpDir: dir, installedSha256 }),
      ).toEqual({ version: '0.3.0', sha256: SHA });
      expect(install).toHaveBeenCalledTimes(1);
    }
  });

  it('rejects a download whose checksum differs from the manifest', async () => {
    const other = createHash('sha256').update('other').digest('hex');
    const { client } = gateway({ manifest: { version: '0.3.0', sha256: other }, header: other });
    const install = vi.fn();
    await expect(checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).rejects.toThrow(
      /checksum/i,
    );
    expect(install).not.toHaveBeenCalled();
    expect(await readdir(dir)).toEqual([]);
  });

  it('rejects a download whose checksum header differs', async () => {
    const { client } = gateway({ header: '0'.repeat(64) });
    const install = vi.fn();
    await expect(checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).rejects.toThrow(
      /checksum/i,
    );
    expect(install).not.toHaveBeenCalled();
  });

  it('rejects a download without a checksum header', async () => {
    const { client } = gateway({ header: null });
    const install = vi.fn();
    await expect(checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).rejects.toThrow(
      /checksum/i,
    );
    expect(install).not.toHaveBeenCalled();
  });

  it('accepts an upper-case checksum', async () => {
    const { client } = gateway({
      manifest: { version: '0.3.0', sha256: SHA.toUpperCase() },
      header: SHA.toUpperCase(),
    });
    const install = vi.fn();
    expect(await checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).toEqual({
      version: '0.3.0',
      sha256: SHA,
    });
  });

  it('rejects an unreadable manifest', async () => {
    const { client } = gateway({ manifest: { sha256: SHA } });
    await expect(
      checkForUpdate(client, '0.2.0', { install: vi.fn(), tmpDir: dir }),
    ).rejects.toThrow();
  });

  it('deletes the temp file when the install fails', async () => {
    const { client } = gateway();
    const install = vi.fn(async () => {
      throw new Error('install failed');
    });
    await expect(checkForUpdate(client, '0.2.0', { install, tmpDir: dir })).rejects.toThrow(
      'install failed',
    );
    expect(await readdir(dir)).toEqual([]);
  });
});

describe('runSelfUpdate', () => {
  it('logs failures without the token', async () => {
    const log = vi.fn();
    for (const opts of [
      { manifestStatus: 500 },
      { header: '0'.repeat(64) },
      { downloadStatus: 403 },
    ]) {
      const { client } = gateway(opts);
      expect(await runSelfUpdate(client, '0.2.0', { install: vi.fn(), tmpDir: dir, log })).toBe(
        undefined,
      );
    }
    const failing = new GatewayClient({ url: 'https://gw', token: TOKEN }, (async () => {
      throw new Error(`connect failed with ${TOKEN}`);
    }) as unknown as typeof fetch);
    await runSelfUpdate(failing, '0.2.0', { install: vi.fn(), tmpDir: dir, log });
    expect(log).toHaveBeenCalledTimes(4);
    for (const [line] of log.mock.calls) {
      expect(line).not.toContain(TOKEN);
    }
  });

  it('redacts a token the gateway reflects in an error answer', async () => {
    const reflected = [
      { manifestStatus: 500, errorBody: JSON.stringify({ error: { message: `denied ${TOKEN}` } }) },
      { downloadStatus: 403, errorBody: JSON.stringify({ message: `denied ${TOKEN}` }) },
      { manifestStatus: 502, errorBody: '<html>', statusText: `denied ${TOKEN}` },
    ];
    for (const opts of reflected) {
      const log = vi.fn();
      const { client } = gateway(opts);
      await runSelfUpdate(client, '0.2.0', { install: vi.fn(), tmpDir: dir, log });
      expect(log).toHaveBeenCalledTimes(1);
      const [line] = log.mock.calls[0];
      expect(line).toContain('denied ***');
      expect(line).not.toContain(TOKEN);
    }
  });

  it('returns the installed version', async () => {
    const { client } = gateway();
    const log = vi.fn();
    expect(await runSelfUpdate(client, '0.2.0', { install: vi.fn(), tmpDir: dir, log })).toEqual({
      version: '0.3.0',
      sha256: SHA,
    });
  });
});
