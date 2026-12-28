// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { afterEach, describe, expect, it, vi } from 'vitest';
import { createPortalApi, type WorkloadContainerRequest } from '../api';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const req: WorkloadContainerRequest = {
  slug: 'web',
  name: 'Web',
  server_id: 'srv-1',
  image: 'nginx@sha256:' + 'a'.repeat(64),
  port: 80,
  health_path: '/',
  args: [],
  env: { A: 'b' },
  memory_mb: 256,
  cpu_millis: null,
  mode: 'on_demand',
  idle_timeout_seconds: 600,
  startup_timeout_seconds: 120,
};

describe('workloadContainersApi', () => {
  it('lists and reads containers', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse([]));
    const api = createPortalApi(fetcher);
    await api.listWorkloadContainers();
    await api.getWorkloadContainer('c/1');
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/workload-containers');
    expect(fetcher.mock.calls[1][0]).toBe('/api/portal/workload-containers/c%2F1');
  });

  it('creates with POST and updates with PUT, sending the request body', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ id: 'c1' }));
    const api = createPortalApi(fetcher);
    await api.createWorkloadContainer(req);
    await api.updateWorkloadContainer('c1', req);
    const [url1, init1] = fetcher.mock.calls[0];
    expect(url1).toBe('/api/portal/workload-containers');
    expect(init1.method).toBe('POST');
    expect(JSON.parse(init1.body)).toEqual(req);
    const [url2, init2] = fetcher.mock.calls[1];
    expect(url2).toBe('/api/portal/workload-containers/c1');
    expect(init2.method).toBe('PUT');
    expect(JSON.parse(init2.body)).toEqual(req);
  });

  it('deletes with DELETE and accepts 204', async () => {
    const fetcher = vi.fn().mockResolvedValue(new Response(null, { status: 204 }));
    await createPortalApi(fetcher).deleteWorkloadContainer('c1');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/workload-containers/c1');
    expect(init.method).toBe('DELETE');
  });

  it('PUTs secrets as {set, clear}', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ id: 'c1' }));
    await createPortalApi(fetcher).setWorkloadContainerSecrets('c1', { K: 'v' }, ['OLD']);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/workload-containers/c1/secrets');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ set: { K: 'v' }, clear: ['OLD'] });
  });

  it('POSTs start, stop and reset', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ id: 'c1' }));
    const api = createPortalApi(fetcher);
    await api.startWorkloadContainer('c1');
    await api.stopWorkloadContainer('c1');
    await api.resetWorkloadContainer('c1');
    expect(fetcher.mock.calls.map((c) => [c[0], c[1].method])).toEqual([
      ['/api/portal/workload-containers/c1/start', 'POST'],
      ['/api/portal/workload-containers/c1/stop', 'POST'],
      ['/api/portal/workload-containers/c1/reset', 'POST'],
    ]);
  });

  it('PUTs the resource groups as {resource_group_ids}', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ id: 'c1' }));
    await createPortalApi(fetcher).setWorkloadContainerResourceGroups('c1', ['rg1', 'rg2']);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/workload-containers/c1/resource-groups');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ resource_group_ids: ['rg1', 'rg2'] });
  });

  it('GETs the energy with the days query', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ days: [] }));
    await createPortalApi(fetcher).workloadContainerEnergy('c1', 7);
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/workload-containers/c1/energy?days=7');
  });

  it('PUTs the router port and POSTs the token rotation', async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ id: 'srv/1' }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    const api = createPortalApi(fetcher);
    await api.setServerWorkloadRouterPort('srv/1', 0);
    await api.rotateServerWorkloadRouterToken('srv/1');
    const [url1, init1] = fetcher.mock.calls[0];
    expect(url1).toBe('/api/portal/servers/srv%2F1/workload-router');
    expect(init1.method).toBe('PUT');
    expect(JSON.parse(init1.body)).toEqual({ port: 0 });
    const [url2, init2] = fetcher.mock.calls[1];
    expect(url2).toBe('/api/portal/servers/srv%2F1/workload-router/rotate');
    expect(init2.method).toBe('POST');
  });

  it('setServerUserAgentsAllowed PUTs the opt-in to /user-agents', async () => {
    const fetcher = vi.fn().mockResolvedValueOnce(jsonResponse({ id: 'srv/1' }));
    await createPortalApi(fetcher).setServerUserAgentsAllowed('srv/1', true);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/servers/srv%2F1/user-agents');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ allowed: true });
  });
});

describe('setServerWorkloadIsolation', () => {
  it('PUTs the isolation policy to /workload-isolation', async () => {
    const fetcher = vi.fn().mockResolvedValueOnce(jsonResponse({ id: 'srv/1' }));
    await createPortalApi(fetcher).setServerWorkloadIsolation('srv/1', 'vm');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/servers/srv%2F1/workload-isolation');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ isolation: 'vm' });
  });
});

describe('subscribeWorkloadContainerLogs', () => {
  const sources: FakeSource[] = [];
  class FakeSource {
    listeners = new Map<string, (e: MessageEvent) => void>();
    closed = false;
    onopen: (() => void) | null = null;
    onerror: (() => void) | null = null;
    constructor(
      public url: string,
      public init?: EventSourceInit,
    ) {
      sources.push(this);
    }
    addEventListener(type: string, fn: (e: MessageEvent) => void) {
      this.listeners.set(type, fn);
    }
    close() {
      this.closed = true;
    }
  }

  afterEach(() => {
    sources.length = 0;
    vi.unstubAllGlobals();
  });

  it('opens the logs stream and routes status and log frames', () => {
    vi.stubGlobal('EventSource', FakeSource);
    const onBatch = vi.fn();
    const onState = vi.fn();
    const stop = createPortalApi(vi.fn()).subscribeWorkloadContainerLogs('c/1', onBatch, onState);
    const src = sources[0];
    expect(src.url).toBe('/api/portal/workload-containers/c%2F1/logs');
    src.listeners.get('status')?.({ data: '{"state":"streaming"}' } as MessageEvent);
    src.listeners.get('log')?.({
      data: '{"scrollback":true,"entries":[{"stream":"stdout","text":"hi"}]}',
    } as MessageEvent);
    src.listeners.get('log')?.({ data: 'not json' } as MessageEvent);
    expect(onState).toHaveBeenCalledWith('streaming');
    expect(onBatch).toHaveBeenCalledTimes(1);
    expect(onBatch).toHaveBeenCalledWith({
      scrollback: true,
      entries: [{ stream: 'stdout', text: 'hi' }],
    });
    stop();
    expect(src.closed).toBe(true);
  });

  it('reports the connection status through onStatus and passes event entries through', () => {
    vi.stubGlobal('EventSource', FakeSource);
    const onBatch = vi.fn();
    const onStatus = vi.fn();
    const stop = createPortalApi(vi.fn()).subscribeWorkloadContainerLogs(
      'c1',
      onBatch,
      vi.fn(),
      onStatus,
    );
    const src = sources[0];
    src.onopen?.();
    expect(onStatus).toHaveBeenLastCalledWith('open');
    src.listeners.get('log')?.({
      data: JSON.stringify({
        entries: [
          { at: '2026-12-18T10:00:00Z', stream: 'event', event: 'started' },
          { at: '2026-12-18T10:01:00Z', stream: 'event', event: 'exited', exit_code: 137 },
          { stream: 'event', event: 'dropped', dropped_bytes: 42 },
        ],
      }),
    } as MessageEvent);
    expect(onBatch).toHaveBeenCalledWith({
      entries: [
        { at: '2026-12-18T10:00:00Z', stream: 'event', event: 'started' },
        { at: '2026-12-18T10:01:00Z', stream: 'event', event: 'exited', exit_code: 137 },
        { stream: 'event', event: 'dropped', dropped_bytes: 42 },
      ],
    });
    src.onerror?.();
    expect(onStatus).toHaveBeenLastCalledWith('error');
    stop();
  });
});
