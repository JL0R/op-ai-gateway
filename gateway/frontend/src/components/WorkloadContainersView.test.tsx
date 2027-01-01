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
  type WorkloadImageChoice,
} from '../api';
import { messages } from '../i18n';
import { formatPortalError } from './shared/format';
import { ToastProvider } from './shared/ToastProvider';
import { workloadContainerStateKeys } from './shared/workloadContainerLabels';
import { rowActionLabel } from './WorkloadContainerSecrets';
import {
  WorkloadContainersView,
  shortImageDigest,
  trimTrailingSlashes,
} from './WorkloadContainersView';

afterEach(cleanup);

const HEX = 'ab12cd34ef56' + '0'.repeat(52);
const IMAGE = `ghcr.io/acme/web@sha256:${HEX}`;
const NEW_REF = `op-images.invalid/web-app@sha256:${'c'.repeat(64)}`;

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
    isolation: 'container',
    effective_isolation: 'container',
    mode: 'on_demand',
    admin_state: '',
    workload_type: 'generic',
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

describe('trimTrailingSlashes', () => {
  it('drops every trailing slash and nothing else', () => {
    expect(trimTrailingSlashes('https://gw.example')).toBe('https://gw.example');
    expect(trimTrailingSlashes('https://gw.example/')).toBe('https://gw.example');
    expect(trimTrailingSlashes('https://gw.example///')).toBe('https://gw.example');
    expect(trimTrailingSlashes('https://gw.example/base/')).toBe('https://gw.example/base');
    expect(trimTrailingSlashes('https://gw.example/a//b')).toBe('https://gw.example/a//b');
    expect(trimTrailingSlashes('///')).toBe('');
    expect(trimTrailingSlashes('')).toBe('');
  });
});

describe.each(['de', 'en'] as const)('WorkloadContainersView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(
    containers: WorkloadContainer[],
    opts: {
      servers?: PortalServer[];
      create?: (body: WorkloadContainerRequest) => Promise<WorkloadContainer>;
      gatewayUrl?: string;
      choices?: WorkloadImageChoice[];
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
      resourceGroups: vi.fn(async () => ({ data: [] })),
      setWorkloadContainerResourceGroups: vi.fn(async (id: string, ids: string[]) =>
        makeContainer({ id, resource_group_ids: ids }),
      ),
      workloadContainerEnergy: vi.fn(async (_id: string, _days: number) => ({
        days: [],
        last_24h_wh: 0,
        last_30d_wh: 0,
        last_24h_cost_eur: 0,
        last_30d_cost_eur: 0,
      })),
      listWorkloadImageChoices: vi.fn(async () => opts.choices ?? []),
      previewWorkloadImageSwitch: vi.fn(async () => [
        {
          definition_id: 'c1',
          definition_name: 'Web',
          workload_type: 'generic',
          server_id: 'srv-d',
          server_name: 'Docker host',
          from_image: IMAGE,
          from_version: '1.0',
          to_image: NEW_REF,
          to_version: '2.0',
          ready_on_server: true,
          live_sessions: 0,
          live_instances: 0,
        },
      ]),
      applyWorkloadImageSwitch: vi.fn(async () => []),
      rollbackWorkloadImageSwitch: vi.fn(),
      forceWorkloadImageSwitch: vi.fn(),
      connectBinaries: vi.fn(async () => {
        if (opts.gatewayUrl === undefined) throw new Error('unavailable');
        return {
          version: '',
          go_version: '',
          built_at: '',
          binaries: [],
          gateway_url: opts.gatewayUrl,
        };
      }),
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
      workload_type: 'generic',
      isolation: 'container',
      idle_timeout_seconds: 600,
      startup_timeout_seconds: 120,
      image_auto_update: false,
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

  it('adds a volume to a container', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'db' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });

    fireEvent.click(screen.getByRole('button', { name: t.workloadVolumeAdd }));
    const volume = within(screen.getByTestId('workload-volume-0'));
    // The defaults of a new volume: pause on, a 60 s interval.
    expect(volume.getByLabelText(t.workloadVolumePauseLabel)).toBeChecked();
    expect(volume.getByLabelText(t.workloadVolumeIntervalLabel)).toHaveValue(60);
    fireEvent.change(volume.getByLabelText(t.workloadVolumeNameLabel), {
      target: { value: 'data' },
    });
    fireEvent.change(volume.getByLabelText(t.workloadVolumeMountPathLabel), {
      target: { value: '/var/lib/postgresql/data' },
    });
    fireEvent.change(volume.getByLabelText(t.workloadVolumeIntervalLabel), {
      target: { value: '120' },
    });
    fireEvent.click(volume.getByLabelText(t.workloadVolumePauseLabel));
    // pre_snapshot is a list of arguments, one field each.
    for (const [i, arg] of ['pg_dump', '-f', '/tmp/dump.sql'].entries()) {
      fireEvent.click(volume.getByRole('button', { name: t.workloadVolumeArgAdd }));
      fireEvent.change(screen.getByTestId(`workload-volume-0-arg-${i}`).querySelector('input')!, {
        target: { value: arg },
      });
    }
    // An argument can be dropped again.
    fireEvent.click(
      within(screen.getByTestId('workload-volume-0-arg-1')).getByRole('button', {
        name: t.workloadVolumeArgRemove,
      }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(api.createWorkloadContainer).toHaveBeenCalledTimes(1));
    expect(api.createWorkloadContainer.mock.calls[0][0].volumes).toStrictEqual([
      {
        name: 'data',
        mount_path: '/var/lib/postgresql/data',
        pause: false,
        pre_snapshot: ['pg_dump', '/tmp/dump.sql'],
        sync_interval_seconds: 120,
      },
    ]);
  });

  it('refuses a volume the backend would refuse, with the reason on its field', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'db' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });
    const save = screen.getByRole('button', { name: t.save });
    expect(save).toBeEnabled();

    fireEvent.click(screen.getByRole('button', { name: t.workloadVolumeAdd }));
    const volume = within(screen.getByTestId('workload-volume-0'));
    const set = (label: string, value: string) =>
      fireEvent.change(volume.getByLabelText(label), { target: { value } });
    // An empty new volume has no name and no path yet.
    expect(save).toBeDisabled();
    set(t.workloadVolumeNameLabel, 'data');
    set(t.workloadVolumeMountPathLabel, '/data');
    expect(save).toBeEnabled();

    for (const bad of ['Data', '-data', 'a b', 'x'.repeat(64)]) {
      set(t.workloadVolumeNameLabel, bad);
      expect(save).toBeDisabled();
      expect(volume.getByText(t.workloadVolumeNameInvalid)).toBeVisible();
    }
    set(t.workloadVolumeNameLabel, 'data');
    for (const bad of ['data', '/', '/proc', '/sys/x', '/dev', '/a/../b', '/a/', '//a', '/a/./b']) {
      set(t.workloadVolumeMountPathLabel, bad);
      expect(save).toBeDisabled();
      expect(volume.getByText(t.workloadVolumePathInvalid)).toBeVisible();
    }
    set(t.workloadVolumeMountPathLabel, '/data');
    for (const bad of ['9', '86401', '1.5', '']) {
      set(t.workloadVolumeIntervalLabel, bad);
      expect(save).toBeDisabled();
    }
    set(t.workloadVolumeIntervalLabel, '10');
    expect(save).toBeEnabled();
    // The first pre_snapshot argument is the program: not empty.
    fireEvent.click(volume.getByRole('button', { name: t.workloadVolumeArgAdd }));
    expect(save).toBeDisabled();
    expect(volume.getByText(t.workloadVolumePreSnapshotInvalid)).toBeVisible();
    fireEvent.change(screen.getByTestId('workload-volume-0-arg-0').querySelector('input')!, {
      target: { value: 'dump' },
    });
    expect(save).toBeEnabled();

    // A second volume: the same name, and a nested path, are refused.
    fireEvent.click(screen.getByRole('button', { name: t.workloadVolumeAdd }));
    const second = within(screen.getByTestId('workload-volume-1'));
    fireEvent.change(second.getByLabelText(t.workloadVolumeNameLabel), {
      target: { value: 'data' },
    });
    fireEvent.change(second.getByLabelText(t.workloadVolumeMountPathLabel), {
      target: { value: '/other' },
    });
    expect(save).toBeDisabled();
    fireEvent.change(second.getByLabelText(t.workloadVolumeNameLabel), {
      target: { value: 'two' },
    });
    expect(save).toBeEnabled();
    fireEvent.change(second.getByLabelText(t.workloadVolumeMountPathLabel), {
      target: { value: '/data/sub' },
    });
    expect(save).toBeDisabled();
    expect(second.getByText(t.workloadVolumePathNested)).toBeVisible();
  });

  it('shows no volumes for an agent definition and sends none', async () => {
    const api = renderView([makeContainer({ workload_type: 'agent' })]);
    await clickRowAction(t.workloadContainerEdit);
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    expect(screen.queryByText(t.workloadVolumesLabel)).toBeNull();
    expect(screen.queryByRole('button', { name: t.workloadVolumeAdd })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    expect('volumes' in api.updateWorkloadContainer.mock.calls[0][1]).toBe(false);
  });

  it('keeps the volumes of a saved container and removes them with an empty list', async () => {
    const volume = {
      name: 'data',
      mount_path: '/data',
      pause: true,
      pre_snapshot: [],
      sync_interval_seconds: 60,
    };
    const api = renderView([makeContainer({ volumes: [volume] })]);
    await clickRowAction(t.workloadContainerEdit);
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    expect(
      within(screen.getByTestId('workload-volume-0')).getByLabelText(t.workloadVolumeNameLabel),
    ).toHaveValue('data');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    expect(api.updateWorkloadContainer.mock.calls[0][1].volumes).toStrictEqual([volume]);
    await screen.findByRole('button', { name: t.workloadContainerCreate });
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(
      await screen.findByRole('button', { name: rowActionLabel(t.workloadVolumeRemove, 'data') }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(2));
    expect(api.updateWorkloadContainer.mock.calls[1][1].volumes).toStrictEqual([]);
  });

  it('sends the mcp workload type and keeps the port optional', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'files' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });
    fireEvent.mouseDown(screen.getByLabelText(t.workloadContainerTypeLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.workloadContainerTypeMcp }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createWorkloadContainer).toHaveBeenCalledTimes(1));
    const body = api.createWorkloadContainer.mock.calls[0][0];
    expect(body).toMatchObject({ workload_type: 'mcp', port: null });
  });

  it('explains that an MCP container cannot go back to generic', async () => {
    renderView([makeContainer({ workload_type: 'mcp' })]);
    await clickRowAction(t.workloadContainerEdit);
    expect(
      await screen.findByText((text) => text.includes(t.workloadContainerTypeLockedHelp)),
    ).toBeInTheDocument();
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
        name: rowActionLabel(t.workloadContainerSecretClear, 'DB_PASSWORD'),
      }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    const [id, body] = api.updateWorkloadContainer.mock.calls[0];
    expect(id).toBe('c1');
    expect('slug' in body).toBe(false);
    expect('registry_auth' in body).toBe(false);
    // Clears before the definition, sets after it.
    await waitFor(() => expect(api.setWorkloadContainerSecrets).toHaveBeenCalledTimes(2));
    expect(api.setWorkloadContainerSecrets.mock.calls).toEqual([
      ['c1', {}, ['DB_PASSWORD']],
      ['c1', { API_KEY: 'rotated' }, []],
    ]);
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
    renderView(
      [
        makeContainer(),
        makeContainer({ id: 'c2', slug: 'batch', name: 'Batch', port: null, url_path: '' }),
      ],
      { gatewayUrl: 'https://gw.example.test/' },
    );
    // The configured public gateway URL wins over the page origin.
    const url = 'https://gw.example.test/containers/web/';
    expect(await screen.findByText(url)).toBeInTheDocument();
    expect(screen.queryByText(/\/containers\/batch\//)).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: t.workloadContainerCopyUrl })).toHaveLength(1);
  });

  it('shows a VM badge for an effectively VM-isolated container', async () => {
    renderView([
      makeContainer({ isolation: 'container', effective_isolation: 'vm', vcpus: 1 }),
      makeContainer({ id: 'c2', slug: 'plain', name: 'Plain' }),
    ]);
    await screen.findByText('web');
    // Only the container running in a VM carries the badge (a vm-only server
    // makes a container definition effective vm).
    expect(screen.getAllByTestId('workload-container-vm-badge')).toHaveLength(1);
    expect(screen.getByTestId('workload-container-vm-badge')).toHaveTextContent(
      t.workloadContainerVmBadge,
    );
  });

  it('labels the vm_required state and the VM reasons', async () => {
    renderView([
      makeContainer({ state: 'vm_required', reason: 'vm_required' }),
      makeContainer({
        id: 'c2',
        slug: 'b',
        name: 'B',
        state: 'start_failed',
        reason: 'rootfs_prepare_failed',
      }),
    ]);
    expect(await screen.findByText(t.workloadContainerStateVmRequired)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerReasonVmRequired)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerReasonRootfsPrepareFailed)).toBeInTheDocument();
  });

  it('shows ready and the instance count of an instanced definition', async () => {
    renderView([
      makeContainer({ state: 'ready', instances_running: 3 }),
      makeContainer({ id: 'c2', slug: 'b', name: 'B', state: 'ready', instances_running: 0 }),
      makeContainer({ id: 'c3', slug: 'c', name: 'C', state: 'stopped' }),
      makeContainer({
        id: 'c4',
        slug: 'd',
        name: 'D',
        state: 'stopped',
        reason: 'force_stopped',
        instances_running: 0,
      }),
    ]);
    expect(await screen.findAllByText(t.workloadContainerStateReady)).toHaveLength(2);
    expect(screen.getByText(t.workloadContainerInstancesRunning(3))).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerInstancesRunning(0))).toBeInTheDocument();
    expect(screen.getAllByText(/instanc|Instanz/i)).toHaveLength(2);
  });

  it('labels the start_failed reason of a VM operation', async () => {
    renderView([makeContainer({ state: 'backoff', reason: 'start_failed' })]);
    expect(await screen.findByText(t.workloadContainerReasonStartFailed)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadReasonUnknown('start_failed'))).not.toBeInTheDocument();
  });

  it('shows the vCPU count for a VM definition with cpu_millis 1500 as 2', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    // Container isolation shows no vCPU line.
    expect(screen.queryByTestId('workload-container-vcpus')).not.toBeInTheDocument();
    fireEvent.mouseDown(screen.getByLabelText(t.workloadContainerIsolationLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.workloadContainerIsolationVm }));
    expect(screen.getByTestId('workload-container-vcpus')).toHaveTextContent(
      t.workloadContainerVcpus(1),
    );
    fireEvent.change(field(t.workloadContainerCpuLabel), { target: { value: '1500' } });
    expect(screen.getByTestId('workload-container-vcpus')).toHaveTextContent(
      t.workloadContainerVcpus(2),
    );
    fireEvent.change(field(t.workloadContainerCpuLabel), { target: { value: '500' } });
    expect(screen.getByTestId('workload-container-vcpus')).toHaveTextContent(
      t.workloadContainerVcpus(1),
    );
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'vmc' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createWorkloadContainer).toHaveBeenCalledTimes(1));
    expect(api.createWorkloadContainer.mock.calls[0][0].isolation).toBe('vm');
  });

  it('disables the isolation select on a vm-only server', async () => {
    const vmOnly = {
      ...makeServer('srv-d', 'Docker host', true),
      workload: {
        kinds: [{ kind: 'docker', enabled: true, state: 'usable' }],
        isolation_policy: 'vm',
      },
    } as PortalServer;
    const api = renderView([], { servers: [vmOnly] });
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    const select = screen.getByLabelText(t.workloadContainerIsolationLabel);
    expect(select).toHaveAttribute('aria-disabled', 'true');
    expect(select).toHaveTextContent(t.workloadContainerIsolationVm);
    expect(screen.getByText(t.workloadContainerIsolationVmOnlyHint)).toBeInTheDocument();
    expect(screen.getByTestId('workload-container-vcpus')).toBeInTheDocument();
  });

  it('falls back to the page origin without a public gateway URL', async () => {
    renderView([makeContainer()]);
    expect(
      await screen.findByText(`${window.location.origin}/containers/web/`),
    ).toBeInTheDocument();
  });

  it('blocks a partial registry credential', async () => {
    renderView([makeContainer()]);
    await clickRowAction(t.workloadContainerEdit);
    const save = screen.getByRole('button', { name: t.save });
    fireEvent.change(field(t.workloadContainerRegistryTokenLabel), { target: { value: 'pat' } });
    expect(screen.getByText(t.workloadContainerRegistryAuthPartial)).toBeInTheDocument();
    expect(save).toBeDisabled();
    fireEvent.change(field(t.workloadContainerRegistryTokenLabel), { target: { value: '' } });
    fireEvent.change(field(t.workloadContainerRegistryUserLabel), { target: { value: 'bot' } });
    expect(save).toBeDisabled();
    fireEvent.change(field(t.workloadContainerRegistryTokenLabel), { target: { value: 'pat' } });
    expect(screen.queryByText(t.workloadContainerRegistryAuthPartial)).not.toBeInTheDocument();
    expect(save).not.toBeDisabled();
  });

  it('blocks duplicate env names', async () => {
    renderView([makeContainer({ env: { A: '1' } })]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerEnvAdd }));
    fireEvent.change(
      within(screen.getByTestId('workload-env-1')).getByLabelText(t.workloadContainerEnvNameLabel),
      { target: { value: 'A' } },
    );
    expect(screen.getByText(t.workloadContainerDuplicateNames('A'))).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });

  it('moves a secret to the env in one save: clear, then definition', async () => {
    const api = renderView([makeContainer({ secret_names: ['MOVED'] })]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(
      screen.getByRole('button', {
        name: rowActionLabel(t.workloadContainerSecretClear, 'MOVED'),
      }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerEnvAdd }));
    const env = screen.getByTestId('workload-env-0');
    fireEvent.change(within(env).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'MOVED' },
    });
    fireEvent.change(within(env).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'plain' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalledTimes(1));
    expect(api.setWorkloadContainerSecrets).toHaveBeenCalledTimes(1);
    expect(api.setWorkloadContainerSecrets).toHaveBeenCalledWith('c1', {}, ['MOVED']);
    expect(api.setWorkloadContainerSecrets.mock.invocationCallOrder[0]).toBeLessThan(
      api.updateWorkloadContainer.mock.invocationCallOrder[0],
    );
    expect(api.updateWorkloadContainer.mock.calls[0][1].env).toEqual({ MOVED: 'plain' });
  });

  it('moves an env variable to the secrets in one save: definition, then set', async () => {
    const api = renderView([makeContainer({ env: { MOVED: 'plain' } })]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(
      screen.getByRole('button', { name: rowActionLabel(t.workloadContainerEnvRemove, 'MOVED') }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    const secret = screen.getByTestId('workload-secret-new-0');
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'MOVED' },
    });
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'hidden' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() =>
      expect(api.setWorkloadContainerSecrets).toHaveBeenCalledWith('c1', { MOVED: 'hidden' }, []),
    );
    expect(api.updateWorkloadContainer.mock.calls[0][1].env).toEqual({});
    expect(api.updateWorkloadContainer.mock.invocationCallOrder[0]).toBeLessThan(
      api.setWorkloadContainerSecrets.mock.invocationCallOrder[0],
    );
  });

  it('reports a saved container whose secrets failed and retries as an update', async () => {
    const api = renderView([]);
    const err = new PortalApiError(400, 'container.env_invalid', 'bad');
    api.setWorkloadContainerSecrets.mockRejectedValueOnce(err);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await chooseServer('Docker host');
    fireEvent.change(field(t.workloadContainerSlugLabel), { target: { value: 'web' } });
    fireEvent.change(field(t.workloadContainerImageLabel), { target: { value: IMAGE } });
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerSecretAdd }));
    const secret = screen.getByTestId('workload-secret-new-0');
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvNameLabel), {
      target: { value: 'TOKEN' },
    });
    fireEvent.change(within(secret).getByLabelText(t.workloadContainerEnvValueLabel), {
      target: { value: 'v' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    expect(await screen.findByRole('alert')).toHaveTextContent(
      t.workloadContainerSecretsNotSaved(formatPortalError(err, t)),
    );
    // The panel is now the created container's edit form; the typed secret stays.
    expect(screen.getByRole('heading', { name: t.workloadContainerEditTitle })).toBeInTheDocument();
    expect(screen.queryByLabelText(t.workloadContainerSlugLabel)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() =>
      expect(api.updateWorkloadContainer).toHaveBeenCalledWith('new-id', expect.any(Object)),
    );
    expect(api.createWorkloadContainer).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(api.setWorkloadContainerSecrets).toHaveBeenCalledTimes(2));
    expect(api.setWorkloadContainerSecrets).toHaveBeenLastCalledWith('new-id', { TOKEN: 'v' }, []);
  });

  it('reloads the list when the form is cancelled', async () => {
    const api = renderView([makeContainer()]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(screen.getByRole('button', { name: t.cancel }));
    await waitFor(() => expect(api.listWorkloadContainers).toHaveBeenCalledTimes(2));
  });

  it('shows resource groups and energy in the edit view of a saved container only', async () => {
    const api = renderView([makeContainer()]);
    await clickRowAction(t.workloadContainerEdit);
    expect(await screen.findByText(t.workloadContainerEnergyTitle)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerResourceGroupsHelp)).toBeInTheDocument();
    await waitFor(() => expect(api.workloadContainerEnergy).toHaveBeenCalledWith('c1', 30));
    cleanup();
    renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await screen.findByLabelText(t.workloadContainerSlugLabel);
    expect(screen.queryByText(t.workloadContainerEnergyTitle)).not.toBeInTheDocument();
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

  it('shows a failing final push and the server holding a volume lease', async () => {
    renderView([
      makeContainer({
        id: 'c1',
        name: 'Pushing',
        state: 'stopping',
        reason: 'image_not_allowed',
        sync: 'sync.final_push_failed',
      }),
      makeContainer({
        id: 'c2',
        slug: 'moved',
        name: 'Moved',
        state: 'backoff',
        reason: 'volume_leased',
        lease_holder_kind: 'server',
        lease_holder_server_name: 'Old host',
      }),
    ]);
    expect(await screen.findByText(t.workloadContainerSyncFinalPushFailed)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerReasonImageNotAllowed)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerVolumeLeasedBy('Old host'))).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerReasonVolumeLeased)).toBeInTheDocument();
    if (locale === 'en') {
      expect(screen.getByText('final push of a volume is failing')).toBeInTheDocument();
      expect(screen.getByText('volume held by Old host, final push pending')).toBeInTheDocument();
    }
  });

  it('shows an admin restore, a hidden and an unknown lease holder without a pending push', async () => {
    renderView([
      makeContainer({
        id: 'c1',
        slug: 'restoring',
        name: 'Restoring',
        state: 'backoff',
        reason: 'volume_leased',
        lease_holder_kind: 'restore',
      }),
      makeContainer({
        id: 'c2',
        slug: 'hidden',
        name: 'Hidden',
        state: 'backoff',
        reason: 'volume_leased',
        lease_holder_kind: 'other',
      }),
      makeContainer({
        id: 'c3',
        slug: 'unknown',
        name: 'Unknown',
        state: 'backoff',
        reason: 'volume_leased',
        lease_holder_kind: 'other',
        lease_holder_server_name: 'srv_gone',
      }),
    ]);
    expect(await screen.findByText(t.workloadContainerVolumeLeasedByRestore)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerVolumeLeasedByOther)).toBeInTheDocument();
    expect(
      screen.getByText(t.workloadContainerVolumeLeasedByUnknown('srv_gone')),
    ).toBeInTheDocument();
    expect(screen.queryByText(t.workloadContainerVolumeLeasedBy('srv_gone'))).toBeNull();
    if (locale === 'en') {
      expect(screen.getByText('volume held by an admin restore')).toBeInTheDocument();
      expect(screen.getByText('volume held by another server')).toBeInTheDocument();
      expect(screen.getByText('volume held by srv_gone')).toBeInTheDocument();
      expect(screen.queryByText(/final push pending/)).toBeNull();
    }
  });

  it('names a failed unpause and falls back to the area label for an unknown sync code', async () => {
    renderView([
      makeContainer({
        id: 'c1',
        name: 'Frozen',
        state: 'backoff',
        reason: 'volume_unpause_failed',
        sync: 'sync.stale',
      }),
      makeContainer({
        id: 'c2',
        slug: 'odd',
        name: 'Odd',
        state: 'running',
        sync: 'sync.made_up',
      }),
    ]);
    expect(
      await screen.findByText(t.workloadContainerReasonVolumeUnpauseFailed),
    ).toBeInTheDocument();
    expect(screen.queryByText(t.workloadReasonUnknown('volume_unpause_failed'))).toBeNull();
    expect(screen.getByText(t.agentSyncErrorLabel('sync.stale'))).toBeInTheDocument();
    expect(screen.getByText(t.agentSyncErrorLabel('sync.made_up'))).toBeInTheDocument();
    if (locale === 'en') {
      expect(screen.getByText('stale')).toBeInTheDocument();
      expect(screen.getByText('Error: sync.made_up')).toBeInTheDocument();
    }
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

  it('names the workload_vm version for an agent_unsupported vm definition', async () => {
    renderView([makeContainer({ state: 'agent_unsupported', effective_isolation: 'vm' })]);
    expect(
      await screen.findByLabelText(t.workloadContainerStateHintAgentUnsupportedVm),
    ).toBeInTheDocument();
  });

  it('offers a server with only the VM kind enabled', async () => {
    const vmHost = {
      id: 'srv-v',
      name: 'VM host',
      roles: ['workload'],
      workload: {
        kinds: [
          { kind: 'docker', enabled: false, state: 'not_enabled' },
          { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'usable' },
        ],
      },
    } as PortalServer;
    const api = renderView([], { servers: [vmHost, makeServer('srv-n', 'Native host', false)] });
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    fireEvent.mouseDown(screen.getByLabelText(t.workloadContainerServerLabel));
    expect(await screen.findByRole('option', { name: 'VM host' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'Native host' })).not.toBeInTheDocument();
  });

  it('disables the server choice when no managed server has Docker enabled', async () => {
    renderView([], { servers: [makeServer('srv-n', 'Native host', false)] });
    fireEvent.click(await screen.findByRole('button', { name: t.workloadContainerCreate }));
    expect(await screen.findByText(t.workloadContainerNoDockerServers)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });

  it('shows the new version badge only when auto-update is off', async () => {
    const hint = {
      name: 'web-app',
      current_version: '1.0',
      latest_version: '2.0',
      latest_reference: NEW_REF,
      ready_on_server: true,
    };
    renderView([
      makeContainer({
        id: 'c1',
        name: 'Manual',
        slug: 'manual',
        image_auto_update: false,
        image_update: hint,
      }),
      makeContainer({
        id: 'c2',
        name: 'Auto',
        slug: 'auto',
        image_auto_update: true,
        image_update: hint,
      }),
    ]);
    await screen.findByText('Manual');
    expect(screen.getAllByText(t.workloadImageNewVersionBadge('2.0'))).toHaveLength(1);
  });

  it('switches from the badge through the preview dialog', async () => {
    const api = renderView([
      makeContainer({
        id: 'c1',
        image_auto_update: false,
        image_update: {
          name: 'web-app',
          current_version: '1.0',
          latest_version: '2.0',
          latest_reference: NEW_REF,
          ready_on_server: true,
        },
      }),
    ]);
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.workloadImageSwitchAction}: Web` }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c1'],
        name: 'web-app',
        to_version: '2.0',
      }),
    );
  });

  it('saves image_auto_update from the editor', async () => {
    const api = renderView([makeContainer({ image_auto_update: false })]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(await screen.findByRole('checkbox', { name: t.workloadImageAutoUpdateLabel }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateWorkloadContainer).toHaveBeenCalled());
    expect(api.updateWorkloadContainer.mock.calls[0][1]).toMatchObject({ image_auto_update: true });
  });

  it('offers move to the catalog image for a matching registry image', async () => {
    const api = renderView([
      makeContainer({
        image_move: { name: 'web-app', latest_version: '2.0', latest_reference: NEW_REF },
      }),
    ]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.workloadImageMoveAction('web-app')}: Web` }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c1'],
        name: 'web-app',
        to_version: '2.0',
        image_auto_update: true,
      }),
    );
  });

  it('offers the move as a badge in the list and switches from there', async () => {
    const api = renderView([
      makeContainer({
        image_move: { name: 'web-app', latest_version: '2.0', latest_reference: NEW_REF },
      }),
    ]);
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.workloadImageMoveButton}: Web` }),
    );
    const box = await screen.findByRole('checkbox', { name: t.workloadImageSwitchAutoUpdate });
    expect(box).toBeChecked();
    fireEvent.click(box);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c1'],
        name: 'web-app',
        to_version: '2.0',
      }),
    );
  });

  it('offers rollback of the latest applied switch in the editor', async () => {
    renderView([
      makeContainer({
        latest_applied_switch: {
          id: 'sw1',
          mode: 'manual',
          from_version: '1.0',
          to_version: '2.0',
          from_image: IMAGE,
          to_image: NEW_REF,
        },
      }),
    ]);
    await clickRowAction(t.workloadContainerEdit);
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.workloadImageRollbackAction}: Web` }),
    );
    expect(await screen.findByText(t.workloadImageRollbackIntro('1.0', '2.0'))).toBeInTheDocument();
  });
});
