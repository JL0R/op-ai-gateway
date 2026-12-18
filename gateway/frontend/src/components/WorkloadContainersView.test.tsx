// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { ReactNode } from 'react';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  PortalApiError,
  WORKLOAD_CONTAINER_STATES,
  type PortalServer,
  type WorkloadContainer,
  type WorkloadContainerRequest,
} from '../api';
import { messages } from '../i18n';
import { formatPortalError } from './shared/format';
import { ToastProvider } from './shared/ToastProvider';
import { workloadContainerStateKeys } from './shared/workloadContainerLabels';
import { WorkloadContainersView, shortImageDigest } from './WorkloadContainersView';

afterEach(cleanup);

const HEX = 'ab12cd34ef56' + '0'.repeat(52);
const IMAGE = `ghcr.io/acme/web@sha256:${HEX}`;

function makeContainer(over: Partial<WorkloadContainer> = {}): WorkloadContainer {
  return {
    id: 'c1',
    slug: 'web',
    name: 'Web',
    server_id: 'srv-d',
    server_name: 'Docker host',
    image: IMAGE,
    port: 8080,
    health_path: '/healthz',
    args: [],
    env: {},
    secret_names: [],
    registry_auth_set: false,
    memory_mb: 256,
    cpu_millis: null,
    mode: 'on_demand',
    admin_state: '',
    idle_timeout_seconds: 600,
    startup_timeout_seconds: 120,
    url_path: '/containers/web/',
    state: 'stopped',
    restarts: 0,
    memory_bytes: 0,
    resource_group_ids: [],
    created_at: '2026-12-18T00:00:00Z',
    updated_at: '2026-12-18T00:00:00Z',
    ...over,
  };
}

function makeServer(id: string, name: string, docker: boolean): PortalServer {
  return {
    id,
    name,
    roles: ['workload'],
    workload: {
      kinds: [{ kind: 'docker', enabled: docker, state: docker ? 'usable' : 'not_enabled' }],
    },
  } as PortalServer;
}

describe.each(['de', 'en'] as const)('WorkloadContainersView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(
    containers: WorkloadContainer[],
    opts: {
      servers?: PortalServer[];
      create?: (body: WorkloadContainerRequest) => Promise<WorkloadContainer>;
      renderLogs?: (c: WorkloadContainer, onClose: () => void) => ReactNode;
    } = {},
  ) {
    let current = containers;
    const api = {
      listWorkloadContainers: vi.fn(async () => current),
      listWorkloadServers: vi.fn(async () => ({
        data: opts.servers ?? [
          makeServer('srv-d', 'Docker host', true),
          makeServer('srv-n', 'Native host', false),
        ],
      })),
      createWorkloadContainer: vi.fn(
        opts.create ??
          (async (body: WorkloadContainerRequest) => {
            const created = makeContainer({ ...body, id: 'new-id', slug: body.slug ?? '' });
            current = [...current, created];
            return created;
          }),
      ),
      updateWorkloadContainer: vi.fn(async (id: string, body: WorkloadContainerRequest) => {
        const prev = current.find((c) => c.id === id) ?? makeContainer();
        return { ...prev, ...body } as WorkloadContainer;
      }),
      deleteWorkloadContainer: vi.fn(async (_id: string) => {}),
      setWorkloadContainerSecrets: vi.fn(
        async (id: string, _set: Record<string, string>, _clear: string[]) =>
          current.find((c) => c.id === id) ?? makeContainer({ id }),
      ),
      startWorkloadContainer: vi.fn(async (id: string) => makeContainer({ id })),
      stopWorkloadContainer: vi.fn(async (id: string) => makeContainer({ id })),
      resetWorkloadContainer: vi.fn(async (id: string) => makeContainer({ id })),
    };
    render(
      <ToastProvider>
        <WorkloadContainersView t={t} api={api} pollIntervalMs={0} renderLogs={opts.renderLogs} />
      </ToastProvider>,
    );
    return api;
  }

  async function clickRowAction(name: string) {
    fireEvent.click(await screen.findByRole('button', { name: t.listRowMenu }));
    fireEvent.click(await screen.findByRole('menuitem', { name }));
  }

  function field(label: string): HTMLInputElement {
    return screen.getByLabelText(label) as HTMLInputElement;
  }

  async function chooseServer(name: string) {
    fireEvent.mouseDown(screen.getByLabelText(t.workloadContainerServerLabel));
    fireEvent.click(await screen.findByRole('option', { name }));
  }

  it('creates a container with the exact payload', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());

    // Only the managed servers with Docker enabled are offered.
    fireEvent.mouseDown(screen.getByLabelText(t.workloadContainerServerLabel));
    expect(await screen.findByRole('option', { name: 'Docker host' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'Native host' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: 'Docker host' }));

    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'web' } });
    fireEvent.change(field(t.workloadContainerNameLabel), { target: { value: 'Web' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });
    fireEvent.change(field(t.workloadContainerPortLabel), { target: { value: '8080' } });
    fireEvent.change(field(t.workloadContainerHealthPathLabel), {
      target: { value: '/healthz' },
    });
    fireEvent.change(field(t.workloadContainerArgsLabel), {
      target: { value: '--listen\n0.0.0.0:8080\n' },
    });
    fireEvent.change(field(t.workloadContainerMemoryLabel), { target: { value: '256' } });
    fireEvent.change(field(t.workloadContainerCpuLabel), { target: { value: '500' } });

    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerEnvAdd }));
    const env = screen.getByTestId('workload-env-0');
    fireEvent.change(within(env).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'LOG_LEVEL' },
    });
    fireEvent.change(within(env).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'debug' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    const secret = screen.getByTestId('workload-secret-new-0');
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'API_TOKEN' },
    });
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 's3cret' },
    });

    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(api.createWorkloadContainer).toHaveBeenCalledTimes(1));
    const body = api.createWorkloadContainer.mock.calls[0][0];
    expect(body).toStrictEqual({
      slug: 'web',
      name: 'Web',
      server_id: 'srv-d',
      image: IMAGE,
      port: 8080,
      health_path: '/healthz',
      args: ['--listen', '0.0.0.0:8080'],
      env: { LOG_LEVEL: 'debug' },
      memory_mb: 256,
      cpu_millis: 500,
      mode: 'on_demand',
      idle_timeout_seconds: 600,
      startup_timeout_seconds: 120,
    });
    expect('registry_auth' in body).toBe(false);
    await waitFor(() =>
      expect(api.setWorkloadContainerSecrets).toHaveBeenCalledWith(
        'new-id',
        { API_TOKEN: 's3cret' },
        [],
      ),
    );
    // Back on the list, refreshed.
    expect(await screen.findByText('web')).toBeInTheDocument();
  });

  it('rejects a tag-only image with the translated error', async () => {
    const err = new PortalApiError(400, 'container.image_digest_required', 'digest required');
    const api = renderView([], {
      create: async () => {
        throw err;
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'web' } });
    fireEvent.change(field(t.workloadContainerImageLabel), {
      target: { value: 'nginx:latest' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent(formatPortalError(err, t));
    expect(alert).toHaveTextContent(t.errorContainerImageDigestRequired);
    expect(api.setWorkloadContainerSecrets).not.toHaveBeenCalled();
    // Still on the form.
    expect(field(t.workloadContainerImageLabel).value).toBe('nginx:latest');
  });

  it('secret rows never render stored values and send clear/replace correctly', async () => {
    const api = renderView([
      makeContainer({ secret_names: ['API_KEY', 'DB_PASSWORD'], registry_auth_set: true }),
    ]);
    await clickRowAction(t.workloadContainerEdit);
    for (const name of ['API_KEY', 'DB_PASSWORD']) {
      const row = screen.getByTestId(`workload-secret-${name}`);
      expect(
        (within(row).getByLabelText(t.workloadContainerEnvValueLabel) as HTMLInputElement).value,
      ).toBe('');
    }
    // The stored registry credential is never shown either.
    expect(field(t.workloadContainerRegistryUserLabel).value).toBe('');
    expect(field(t.workloadContainerRegistryTokenLabel).value).toBe('');

    fireEvent.change(
      within(screen.getByTestId('workload-secret-API_KEY')).getByLabelText(
        t.workloadContainerEnvValueLabel,
      ),
      { target: { value: 'rotated' } },
    );
    fireEvent.click(
      within(screen.getByTestId('workload-secret-DB_PASSWORD')).getByRole('button', {
        name: t.workloadContainerSecretClear,
      }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    const [id, body] = api.updateWorkloadContainer.mock.calls[0];
    expect(id).toBe('c1');
    expect('slug' in body).toBe(false);
    expect('registry_auth' in body).toBe(false);
    await waitFor(() =>
      expect(api.setWorkloadContainerSecrets).toHaveBeenCalledWith('c1', { API_KEY: 'rotated' }, [
        'DB_PASSWORD',
      ]),
    );
  });

  it('sends registry credentials as one JSON string and clears them', async () => {
    const api = renderView([makeContainer({ registry_auth_set: true })]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.change(field(t.workloadContainerRegistryUserLabel), { target: { value: 'bot' } });
    fireEvent.change(field(t.workloadContainerRegistryTokenLabel), { target: { value: 'pat' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    expect(api.updateWorkloadContainer.mock.calls[0][1].registry_auth).toBe(
      JSON.stringify({ username: 'bot', password: 'pat' }),
    );
    // No secret changes: no secrets call.
    expect(api.setWorkloadContainerSecrets).not.toHaveBeenCalled();

    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerRegistryAuthClear }));
    expect(screen.getByText(t.workloadContainerRegistryAuthCleared)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(2));
    expect(api.updateWorkloadContainer.mock.calls[1][1].registry_auth).toBe('');
  });

  it('shows the URL only for containers with a port', async () => {
    renderView([
      makeContainer(),
      makeContainer({ id: 'c2', slug: 'batch', name: 'Batch', port: null, url_path: '' }),
    ]);
    const url = `${window.location.origin}/containers/web/`;
    expect(await screen.findByText(url)).toBeInTheDocument();
    expect(screen.queryByText(/\/containers\/batch\//)).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: t.workloadContainerCopyUrl })).toHaveLength(1);
  });

  it('shows the short image digest', async () => {
    renderView([makeContainer()]);
    expect(await screen.findByText('ab12cd34ef56')).toBeInTheDocument();
    expect(shortImageDigest('nginx:latest')).toBe('nginx:latest');
  });

  it('start/stop/reset call the API and refresh', async () => {
    const api = renderView([makeContainer()]);
    await screen.findByText('web');
    expect(api.listWorkloadContainers).toHaveBeenCalledTimes(1);

    await clickRowAction(t.workloadContainerStart);
    await waitFor(() => expect(api.startWorkloadContainer).toHaveBeenCalledWith('c1'));
    await waitFor(() => expect(api.listWorkloadContainers).toHaveBeenCalledTimes(2));

    await clickRowAction(t.workloadContainerStop);
    await waitFor(() => expect(api.stopWorkloadContainer).toHaveBeenCalledWith('c1'));
    await waitFor(() => expect(api.listWorkloadContainers).toHaveBeenCalledTimes(3));

    await clickRowAction(t.workloadContainerReset);
    await waitFor(() => expect(api.resetWorkloadContainer).toHaveBeenCalledWith('c1'));
    await waitFor(() => expect(api.listWorkloadContainers).toHaveBeenCalledTimes(4));
  });

  it('deletes a container only after confirmation', async () => {
    const api = renderView([makeContainer()]);
    await clickRowAction(t.workloadContainerDelete);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadContainerDeleteConfirm)).toBeInTheDocument();
    expect(api.deleteWorkloadContainer).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: t.workloadContainerDelete }));
    await waitFor(() => expect(api.deleteWorkloadContainer).toHaveBeenCalledWith('c1'));
  });

  it('opens the logs slot for a container', async () => {
    const renderLogs = vi.fn((c: WorkloadContainer) => <div>logs of {c.slug}</div>);
    renderView([makeContainer()], { renderLogs });
    await clickRowAction(t.workloadContainerLogs);
    expect(await screen.findByText('logs of web')).toBeInTheDocument();
  });

  it('state badge shows the explanation for each state', async () => {
    for (const state of WORKLOAD_CONTAINER_STATES) {
      renderView([makeContainer({ state })]);
      const keys = workloadContainerStateKeys[state];
      expect(await screen.findByText(t[keys.label])).toBeInTheDocument();
      expect(screen.getByLabelText(t[keys.hint])).toBeInTheDocument();
      cleanup();
    }
  });

  it('disables the server choice when no managed server has Docker enabled', async () => {
    renderView([], { servers: [makeServer('srv-n', 'Native host', false)] });
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    expect(await screen.findByText(t.workloadContainerNoDockerServers)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });
});
