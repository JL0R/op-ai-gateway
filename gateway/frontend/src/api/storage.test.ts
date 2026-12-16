// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi, PortalApiError } from '../api';

function json(body: unknown, status = 200, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

describe('storage routes', () => {
  it('uses the documented paths and methods', async () => {
    const fetcher = vi.fn().mockImplementation(async () => json({ data: [] }));
    const api = createPortalApi(fetcher);
    await api.getStorageCatalog('s/1');
    await api.deleteStoragePackage('s1', 'p 1');
    await api.createStorageUpload('s1', {
      kind: 'model',
      category: 'chat',
      name: 'm',
      version: '',
      variant: '',
      platform: '',
      archive_format: '',
      files: [],
    });
    await api.getStorageUploadStatus('s1', 'j1');
    await api.requestHFListing('s1', { repo: 'a/b', revision: 'main' });
    await api.getHFListing('s1', 'r1');
    await api.createHFImport('s1', {
      request_id: 'r1',
      category: 'chat',
      name: 'm',
      version: '',
      variant: '',
      paths: ['a'],
    });
    expect(await api.listStorageJobs('s1', { active: true, limit: 5 })).toEqual([]);
    await api.listStorageJobs('s1');
    const calls = fetcher.mock.calls.map((c) => [c[1].method ?? 'GET', c[0]]);
    expect(calls).toEqual([
      ['GET', '/api/portal/storage-servers/s%2F1/packages'],
      ['DELETE', '/api/portal/storage-servers/s1/packages/p%201'],
      ['POST', '/api/portal/storage-servers/s1/uploads'],
      ['GET', '/api/portal/storage-servers/s1/uploads/j1'],
      ['POST', '/api/portal/storage-servers/s1/hf/listings'],
      ['GET', '/api/portal/storage-servers/s1/hf/listings/r1'],
      ['POST', '/api/portal/storage-servers/s1/hf/imports'],
      ['GET', '/api/portal/storage-servers/s1/jobs?active=1&limit=5'],
      ['GET', '/api/portal/storage-servers/s1/jobs'],
    ]);
  });

  it('posts the compare and extract requests with the documented bodies', async () => {
    const fetcher = vi
      .fn()
      .mockImplementation(async (url: string) =>
        json(url.endsWith('/compare') ? { common: [] } : { id: 'j1' }),
      );
    const api = createPortalApi(fetcher);
    expect(await api.compareStoragePackages('s/1', ['a', 'b'])).toEqual({ common: [] });
    await api.extractToSharedPackage('s1', {
      package_ids: ['a', 'b'],
      files: ['f'],
      existing_shared_id: 'sh',
    });
    expect(fetcher.mock.calls.map((c) => [c[1].method, c[0], c[1].body])).toEqual([
      [
        'POST',
        '/api/portal/storage-servers/s%2F1/compare',
        JSON.stringify({ package_ids: ['a', 'b'] }),
      ],
      [
        'POST',
        '/api/portal/storage-servers/s1/extract',
        JSON.stringify({ package_ids: ['a', 'b'], files: ['f'], existing_shared_id: 'sh' }),
      ],
    ]);
  });

  it('puts the clean-up exclusion of a package with the documented body', async () => {
    const fetcher = vi.fn().mockResolvedValue(json({ id: 'p 1', exclude_from_cleanup: true }));
    const res = await createPortalApi(fetcher).setStoragePackageExcluded('s/1', 'p 1', true);
    expect(res.exclude_from_cleanup).toBe(true);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-servers/s%2F1/packages/p%201/exclude-from-cleanup');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ excluded: true });
  });

  it('posts the copy targets, never the legacy target_server_ids', async () => {
    const fetcher = vi.fn().mockResolvedValue(json({ data: [] }));
    await createPortalApi(fetcher).createCopyJobs('s1', 'p1', [
      { server_id: 'a', target: 'native' },
      { server_id: 'a', target: 'wsl:Ubuntu-24.04' },
    ]);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-servers/s1/packages/p1/copies');
    expect(init.method).toBe('POST');
    expect(JSON.parse(init.body)).toEqual({
      targets: [
        { server_id: 'a', target: 'native' },
        { server_id: 'a', target: 'wsl:Ubuntu-24.04' },
      ],
    });
  });

  it('uses the documented GitHub paths and unwraps the lists', async () => {
    const fetcher = vi
      .fn()
      .mockImplementation(async (_url: string, init: { method?: string }) =>
        init.method === 'DELETE'
          ? new Response(null, { status: 204 })
          : json({ data: [{ id: 'x' }] }),
      );
    const api = createPortalApi(fetcher);
    expect(await api.listGitHubSources('s/1')).toEqual([{ id: 'x' }]);
    await api.createGitHubSource('s1', { repo: 'ggml-org/llama.cpp' });
    await api.deleteGitHubSource('s1', 'gsr 1');
    await api.updateGitHubSource('s1', 'gsr 1', {
      mode: 'auto',
      check_interval_seconds: 900,
      keep_versions: 2,
      tracked: [],
    });
    await api.requestGitHubListing('s1', { repo: 'ggml-org/llama.cpp' });
    await api.getGitHubListing('s1', 'ghl_1');
    const body = {
      request_id: 'ghl_1',
      tag: 'b4500',
      assets: [
        {
          asset_id: 1,
          name: 'llama',
          version: 'b4500',
          variant: '',
          platform: 'linux-x86_64',
          shared: false,
          depends_on_asset_ids: [],
          depends_on_shared_ids: [],
        },
      ],
    };
    expect(await api.createGitHubImport('s1', body)).toEqual([{ id: 'x' }]);
    const calls = fetcher.mock.calls.map((c) => [c[1].method ?? 'GET', c[0]]);
    expect(calls).toEqual([
      ['GET', '/api/portal/storage-servers/s%2F1/github/sources'],
      ['POST', '/api/portal/storage-servers/s1/github/sources'],
      ['DELETE', '/api/portal/storage-servers/s1/github/sources/gsr%201'],
      ['PUT', '/api/portal/storage-servers/s1/github/sources/gsr%201'],
      ['POST', '/api/portal/storage-servers/s1/github/listings'],
      ['GET', '/api/portal/storage-servers/s1/github/listings/ghl_1'],
      ['POST', '/api/portal/storage-servers/s1/github/imports'],
    ]);
    expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ repo: 'ggml-org/llama.cpp' });
    expect(JSON.parse(fetcher.mock.calls[3][1].body)).toEqual({
      mode: 'auto',
      check_interval_seconds: 900,
      keep_versions: 2,
      tracked: [],
    });
    expect(JSON.parse(fetcher.mock.calls[6][1].body)).toEqual(body);
  });

  it('cancels a job with POST and reads the 204', async () => {
    const fetcher = vi.fn().mockResolvedValue(new Response(null, { status: 204 }));
    await createPortalApi(fetcher).cancelStorageJob('j/1');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-jobs/j%2F1/cancel');
    expect(init.method).toBe('POST');
    expect(init.headers['X-OP-CSRF']).toBe('1');
  });

  it('PUTs a chunk as a raw body with the CSRF header', async () => {
    const fetcher = vi.fn().mockResolvedValue(json({ received_bytes: 3, complete: false }));
    const chunk = new Blob([new Uint8Array([1, 2, 3])]);
    const res = await createPortalApi(fetcher).putStorageUploadChunk('s1', 'j1', 2, 10, chunk);
    expect(res).toEqual({ received_bytes: 3, complete: false });
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/storage-servers/s1/uploads/j1/files/2?offset=10');
    expect(init.method).toBe('PUT');
    expect(init.headers['X-OP-CSRF']).toBe('1');
    expect(init.body.size).toBe(3);
    expect(init.credentials).toBe('include');
  });

  it('keeps the relayed fields and Retry-After on a chunk error', async () => {
    const fetcher = vi.fn().mockResolvedValue(
      json(
        {
          error: { code: 'upload.offset_mismatch', message: 'x' },
          received_bytes: 4096,
          error_code: 'e1',
        },
        409,
        { 'Retry-After': '2' },
      ),
    );
    const err = await createPortalApi(fetcher)
      .putStorageUploadChunk('s1', 'j1', 0, 0, new Blob(['a']))
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(PortalApiError);
    const e = err as PortalApiError;
    expect([e.status, e.code, e.receivedBytes, e.errorCode, e.retryAfterSeconds]).toEqual([
      409,
      'upload.offset_mismatch',
      4096,
      'e1',
      2,
    ]);
  });
});
