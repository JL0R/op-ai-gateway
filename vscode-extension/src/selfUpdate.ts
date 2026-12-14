// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Self-update from the gateway's download endpoint. Pure Node: no `vscode`
// import; the installer is injected.
import { createHash, randomUUID } from 'node:crypto';
import { unlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { type GatewayClient, errorText } from './gatewayClient';
import { asObject, asString } from './wires/common';

export const MANIFEST_PATH = '/api/connect/v1/download/vscode-extension.json';
export const DOWNLOAD_PATH = '/api/connect/v1/download/vscode-extension';
export const CHECKSUM_HEADER = 'X-Checksum-SHA256';

type Client = Pick<GatewayClient, 'request'>;

export interface UpdateOptions {
  /** Installs the VSIX at the path (workbench.extensions.installExtension). */
  install(vsixPath: string): Promise<unknown>;
  /** Directory for the download; os.tmpdir() by default. */
  tmpDir?: string;
  /** A build installed earlier: skipped while the manifest still names it. */
  skip?: InstalledBuild;
  /**
   * SHA-256 of the installed build, when known (stored by the handoff or an
   * earlier self-update). It decides alone: the manifest's build is due
   * when its checksum differs, whatever the versions say.
   */
  installedSha256?: string;
}

export interface InstalledBuild {
  version: string;
  sha256: string;
}

const SHA256 = /^[0-9a-f]{64}$/;

async function get(client: Client, path: string, what: string): Promise<Response> {
  let res: Response;
  try {
    res = await client.request(path);
  } catch {
    throw new Error('Gateway unreachable');
  }
  if (!res.ok) throw new Error(`${what}: ${await errorText(res)}`);
  return res;
}

/**
 * Installs the gateway's extension build when it differs from the installed
 * one: by checksum when `opts.installedSha256` is known, else when its
 * version differs from `currentVersion`; never when it is `opts.skip`.
 * Returns the installed build,
 * undefined when there was nothing to do. Throws on any failure, a checksum
 * mismatch included; the downloaded file never outlives the call.
 */
export async function checkForUpdate(
  client: Client,
  currentVersion: string,
  opts: UpdateOptions,
): Promise<InstalledBuild | undefined> {
  const manifestRes = await get(client, MANIFEST_PATH, 'Update check failed');
  let manifest: Record<string, unknown>;
  try {
    manifest = asObject(await manifestRes.json());
  } catch {
    throw new Error('Update check failed: unreadable version information');
  }
  const version = asString(manifest.version).trim();
  const expected = asString(manifest.sha256).toLowerCase();
  if (!version || !SHA256.test(expected)) {
    throw new Error('Update check failed: incomplete version information');
  }
  const installed = (opts.installedSha256 ?? '').toLowerCase();
  if (SHA256.test(installed) ? installed === expected : version === currentVersion) {
    return undefined;
  }
  if (opts.skip && opts.skip.version === version && opts.skip.sha256.toLowerCase() === expected) {
    return undefined;
  }

  const download = await get(client, DOWNLOAD_PATH, 'Update download failed');
  const header = (download.headers.get(CHECKSUM_HEADER) ?? '').trim().toLowerCase();
  const bytes = new Uint8Array(await download.arrayBuffer());
  const actual = createHash('sha256').update(bytes).digest('hex');
  if (actual !== expected || actual !== header) {
    throw new Error(`Update ${version} rejected: checksum mismatch`);
  }
  if (typeof manifest.size === 'number' && manifest.size !== bytes.byteLength) {
    throw new Error(`Update ${version} rejected: size mismatch`);
  }

  const path = join(opts.tmpDir ?? tmpdir(), `op-ai-gateway-${randomUUID()}.vsix`);
  try {
    await writeFile(path, bytes, { mode: 0o600, flag: 'wx' });
    await opts.install(path);
  } finally {
    await unlink(path).catch(() => {});
  }
  return { version, sha256: expected };
}

/**
 * checkForUpdate for the periodic run: failures go to `log` (token redacted)
 * instead of throwing.
 */
export async function runSelfUpdate(
  client: Pick<GatewayClient, 'request' | 'redact'>,
  currentVersion: string,
  opts: UpdateOptions & { log(message: string): void },
): Promise<InstalledBuild | undefined> {
  try {
    return await checkForUpdate(client, currentVersion, opts);
  } catch (e) {
    const message = e instanceof Error ? e.message : 'unknown error';
    opts.log(`Self-update failed: ${client.redact(message)}`);
    return undefined;
  }
}
