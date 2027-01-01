// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  PortalApiError,
  type AgentTemplate,
  type AgentTemplateRequest,
  type WorkloadImageChoice,
} from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { AgentTemplateEditor, agentSlugValid, containerSpecChanged } from './AgentTemplateEditor';

afterEach(cleanup);

function makeTemplate(over: Partial<AgentTemplate> = {}): AgentTemplate {
  return {
    id: 'agt_1',
    slug: 'codex',
    name: 'Codex',
    description: '',
    container_id: 'ctr_1',
    owner_user_id: null,
    personal: false,
    repo_url: '',
    repo_ref: '',
    repo_user_editable: true,
    repo_hosts: [],
    max_sessions: 10,
    idle_timeout_seconds: 1800,
    max_session_seconds: 86400,
    approval: 'agent',
    bind_run_token_address: true,
    catalog_allow_http: false,
    approval_wait_seconds: 3300,
    task_permission_wait_seconds: 600,
    initial_mode: 'agent',
    default_model: '',
    sync_mode: 'auto',
    sync_interval_seconds: 30,
    workspace_uid: 1000,
    workspace_gid: 1000,
    state_dir: '',
    state: 'stopped',
    container: {
      server_id: 'srv_1',
      server_name: 'Docker host',
      image: 'ghcr.io/x/codex@sha256:abc',
      args: [],
      env: {},
      secret_names: [],
      registry_auth_set: false,
      memory_mb: 1024,
      cpu_millis: null,
      startup_timeout_seconds: 120,
      isolation: 'container',
      effective_isolation: 'container',
    },
    resource_group_ids: [],
    created_at: '2026-12-20T00:00:00Z',
    updated_at: '2026-12-20T00:00:00Z',
    ...over,
  };
}

const CODEX_NEW = `op-images.invalid/agent-codex@sha256:${'d'.repeat(64)}`;

const dockerServer = {
  id: 'srv_1',
  name: 'Docker host',
  workload: { kinds: [{ kind: 'docker', enabled: true }] },
};

describe.each(['de', 'en'] as const)('AgentTemplateEditor [%s]', (locale) => {
  const t = messages[locale];

  function renderEditor(
    template: AgentTemplate | null,
    opts: {
      personal?: boolean;
      create?: (b: AgentTemplateRequest) => Promise<AgentTemplate>;
      update?: (id: string, b: Partial<AgentTemplateRequest>) => Promise<AgentTemplate>;
      agentServers?: { id: string; name: string; isolation_policy?: string }[];
      workloadServers?: unknown[];
      choices?: WorkloadImageChoice[];
    } = {},
  ) {
    const api = {
      listWorkloadServers: vi.fn(async () => ({ data: opts.workloadServers ?? [dockerServer] })),
      myAgentServers: vi.fn(
        async () => opts.agentServers ?? [{ id: 'srv_own', name: 'Own server' }],
      ),
      listWorkloadImageChoices: vi.fn(async () => opts.choices ?? []),
      previewWorkloadImageSwitch: vi.fn(async () => [
        {
          definition_id: 'ctr_1',
          definition_name: 'Codex',
          workload_type: 'agent',
          server_id: 'srv_1',
          server_name: 'Docker host',
          from_image: 'ghcr.io/x/codex@sha256:abc',
          from_version: '',
          to_image: CODEX_NEW,
          to_version: '2.0',
          ready_on_server: true,
          live_sessions: 0,
          live_instances: 0,
        },
      ]),
      applyWorkloadImageSwitch: vi.fn(async () => []),
      rollbackWorkloadImageSwitch: vi.fn(),
      forceWorkloadImageSwitch: vi.fn(),
      createAgentTemplate: vi.fn(opts.create ?? (async () => makeTemplate())),
      updateAgentTemplate: vi.fn(opts.update ?? (async () => makeTemplate())),
    };
    const cbs = { onCreated: vi.fn(), onDone: vi.fn(), onCancel: vi.fn() };
    render(
      <ToastProvider>
        <AgentTemplateEditor
          t={t}
          api={api as never}
          template={template}
          personal={opts.personal ?? false}
          {...cbs}
        />
      </ToastProvider>,
    );
    return { api, ...cbs };
  }

  async function choose(label: string, option: string) {
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(`^${label}`)));
    fireEvent.click(await screen.findByRole('option', { name: option }));
  }
  const type = (label: string, value: string) =>
    fireEvent.change(screen.getByLabelText(new RegExp(`^${label}`)), { target: { value } });

  it('posts exactly the expected payload', async () => {
    const { api, onCreated } = renderEditor(null);
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    type(t.agentTemplateSlugLabel, 'codex');
    type(t.agentTemplateNameLabel, 'Codex');
    await choose(t.workloadContainerServerLabel, 'Docker host');
    type(t.workloadContainerImageLabel, 'ghcr.io/x/codex@sha256:abc');
    type(t.agentTemplateRepoUrlLabel, 'https://github.com/acme/app');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.createAgentTemplate.mock.calls[0][0]).toEqual({
      slug: 'codex',
      personal: false,
      name: 'Codex',
      description: '',
      repo_url: 'https://github.com/acme/app',
      repo_ref: '',
      repo_user_editable: true,
      repo_hosts: [],
      max_sessions: 10,
      idle_timeout_seconds: 1800,
      max_session_seconds: 86400,
      approval: 'agent',
      bind_run_token_address: true,
      catalog_allow_http: false,
      approval_wait_seconds: 3300,
      task_permission_wait_seconds: 600,
      initial_mode: 'agent',
      default_model: '',
      sync_mode: 'auto',
      sync_interval_seconds: 30,
      workspace_uid: 1000,
      workspace_gid: 1000,
      state_dir: '',
      server_id: 'srv_1',
      image: 'ghcr.io/x/codex@sha256:abc',
      args: [],
      env: {},
      memory_mb: 1024,
      cpu_millis: null,
      startup_timeout_seconds: 120,
      isolation: 'container',
      image_auto_update: false,
    });
    await waitFor(() => expect(onCreated).toHaveBeenCalled());
  });

  it('offers the catalog HTTP switch, off by default, and sends it when ticked', async () => {
    const { api } = renderEditor(null);
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    const box = screen.getByLabelText(t.agentTemplateCatalogAllowHttpLabel) as HTMLInputElement;
    expect(box.checked).toBe(false);
    type(t.agentTemplateSlugLabel, 'codex');
    type(t.agentTemplateNameLabel, 'Codex');
    await choose(t.workloadContainerServerLabel, 'Docker host');
    type(t.workloadContainerImageLabel, 'ghcr.io/x/codex@sha256:abc');
    fireEvent.click(box);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.createAgentTemplate.mock.calls[0][0]).toMatchObject({ catalog_allow_http: true });
  });

  it('sends isolation with the agent template', async () => {
    const { api } = renderEditor(null);
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    type(t.agentTemplateSlugLabel, 'codex');
    type(t.agentTemplateNameLabel, 'Codex');
    await choose(t.workloadContainerServerLabel, 'Docker host');
    type(t.workloadContainerImageLabel, 'ghcr.io/x/codex@sha256:abc');
    type(t.agentTemplateRepoUrlLabel, 'https://github.com/acme/app');
    fireEvent.change(screen.getByLabelText(t.workloadContainerCpuLabel), {
      target: { value: '1500' },
    });
    await choose(t.workloadContainerIsolationLabel, t.workloadContainerIsolationVm);
    expect(screen.getByTestId('agent-vcpus')).toHaveTextContent(t.workloadContainerVcpus(2));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.createAgentTemplate.mock.calls[0][0].isolation).toBe('vm');
  });

  it('sends the area sync settings of the template', async () => {
    const { api } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`));
    await choose(t.agentTemplateSyncModeLabel, t.agentTemplateSyncModeStartEnd);
    type(t.agentTemplateSyncIntervalLabel, '60');
    type(t.agentTemplateWorkspaceUidLabel, '0');
    type(t.agentTemplateWorkspaceGidLabel, '1002');
    type(t.agentTemplateStateDirLabel, 'home/node');
    expect(screen.getByText(t.agentTemplateStateDirInvalid)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    for (const reserved of ['/workspace', '/workspace/state', '/proc/x', '/dev']) {
      type(t.agentTemplateStateDirLabel, reserved);
      expect(screen.getByText(t.agentTemplateStateDirInvalid)).toBeInTheDocument();
    }
    type(t.agentTemplateStateDirLabel, '/workspaces/state');
    expect(screen.queryByText(t.agentTemplateStateDirInvalid)).toBeNull();
    type(t.agentTemplateStateDirLabel, '/home/node/.codex');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.updateAgentTemplate.mock.calls[0][1]).toMatchObject({
      sync_mode: 'start_end',
      sync_interval_seconds: 60,
      workspace_uid: 0,
      workspace_gid: 1002,
      state_dir: '/home/node/.codex',
    });
  });

  it('refuses an interval out of range on the client', async () => {
    renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`));
    type(t.agentTemplateSyncIntervalLabel, '4');
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });

  it('shows the translated message of the server error code', async () => {
    renderEditor(null, {
      create: async () => {
        throw new PortalApiError(400, 'agents.slug_invalid', 'raw english');
      },
    });
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    type(t.agentTemplateSlugLabel, 'ok-slug');
    await choose(t.workloadContainerServerLabel, 'Docker host');
    type(t.workloadContainerImageLabel, 'img@sha256:1');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText(new RegExp(t.errorAgentsSlugInvalid.slice(0, 20))),
    ).toBeInTheDocument();
    expect(screen.queryByText(/raw english/)).toBeNull();
  });

  it('refuses the reserved slug on the client', async () => {
    renderEditor(null);
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    type(t.agentTemplateSlugLabel, 'sessions');
    expect(screen.getByText(t.agentTemplateSlugInvalid)).toBeInTheDocument();
    expect(agentSlugValid('sessions')).toBe(false);
    expect(agentSlugValid('codex-2')).toBe(true);
  });

  it('lists the opt-in servers of a personal template', async () => {
    const { api } = renderEditor(null, { personal: true });
    await waitFor(() => expect(api.myAgentServers).toHaveBeenCalled());
    expect(api.listWorkloadServers).not.toHaveBeenCalled();
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`)));
    expect(await screen.findByRole('option', { name: 'Own server' })).toBeInTheDocument();
  });

  it('offers a workload server with only the VM kind enabled', async () => {
    const { api } = renderEditor(null, {
      workloadServers: [
        dockerServer,
        { id: 'srv_v', name: 'VM host', workload: { kinds: [{ kind: 'vm', enabled: true }] } },
        {
          id: 'srv_n',
          name: 'Native host',
          workload: { kinds: [{ kind: 'native', enabled: true }] },
        },
      ],
    });
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`)));
    expect(await screen.findByRole('option', { name: 'VM host' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'Native host' })).not.toBeInTheDocument();
  });

  it('fixes the isolation to VM on a vm-only server', async () => {
    const { api } = renderEditor(null, {
      personal: true,
      agentServers: [{ id: 'srv_vm', name: 'VM server', isolation_policy: 'vm' }],
    });
    await waitFor(() => expect(api.myAgentServers).toHaveBeenCalled());
    await choose(t.workloadContainerServerLabel, 'VM server');
    const select = screen.getByLabelText(new RegExp(`^${t.workloadContainerIsolationLabel}`));
    expect(select).toHaveAttribute('aria-disabled', 'true');
    expect(select).toHaveTextContent(t.workloadContainerIsolationVm);
    expect(screen.getByText(t.workloadContainerIsolationVmOnlyHint)).toBeInTheDocument();
    expect(screen.getByTestId('agent-vcpus')).toBeInTheDocument();
  });

  it('fixes the isolation to VM on a vm-only workload server of an operator template', async () => {
    const { api } = renderEditor(null, {
      workloadServers: [
        {
          id: 'srv_vm',
          name: 'VM host',
          workload: { kinds: [{ kind: 'docker', enabled: true }], isolation_policy: 'vm' },
        },
      ],
    });
    await waitFor(() => expect(api.listWorkloadServers).toHaveBeenCalled());
    await choose(t.workloadContainerServerLabel, 'VM host');
    const select = screen.getByLabelText(new RegExp(`^${t.workloadContainerIsolationLabel}`));
    expect(select).toHaveAttribute('aria-disabled', 'true');
    expect(select).toHaveTextContent(t.workloadContainerIsolationVm);
  });

  it('warns that live sessions end before saving a container change', async () => {
    const { api, onDone } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`));
    type(t.workloadContainerImageLabel, 'ghcr.io/x/codex@sha256:new');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(t.agentTemplateSpecChangeBody)).toBeInTheDocument();
    expect(api.updateAgentTemplate).not.toHaveBeenCalled();
    const dialog = screen.getByRole('dialog');
    fireEvent.click(
      Array.from(dialog.querySelectorAll('button')).find((b) => b.textContent === t.save)!,
    );
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.updateAgentTemplate.mock.calls[0][1].image).toBe('ghcr.io/x/codex@sha256:new');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
  });

  it('saves a template-only change without the warning', async () => {
    const { api } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`));
    type(t.agentTemplateNameLabel, 'Renamed');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(screen.queryByText(t.agentTemplateSpecChangeBody)).toBeNull();
  });

  it('saves a timeout or registry change without the instance_lost warning', async () => {
    const { api } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.workloadContainerServerLabel}`));
    const set = (id: string, value: string) =>
      fireEvent.change(document.getElementById(id)!, { target: { value } });
    set('agent-idle', '900');
    set('agent-startup', '60');
    set('agent-registry-user', 'bot');
    set('agent-registry-token', 'tok');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(screen.queryByText(t.agentTemplateSpecChangeBody)).toBeNull();
  });

  it('warns when the server agent lacks workload_agent', async () => {
    renderEditor(makeTemplate({ state: 'agent_unsupported', reason: 'agents.agent_unsupported' }));
    expect(await screen.findByTestId('agent-unsupported')).toHaveTextContent(
      t.agentTemplateUnsupported,
    );
  });

  it('leaves image_auto_update out of an update while the toggle is untouched', async () => {
    const { api } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateNameLabel}`));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.updateAgentTemplate.mock.calls[0][1]).not.toHaveProperty('image_auto_update');
  });

  it('saves image_auto_update', async () => {
    const { api } = renderEditor(makeTemplate());
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateNameLabel}`));
    fireEvent.click(screen.getByRole('checkbox', { name: t.workloadImageAutoUpdateLabel }));
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.updateAgentTemplate.mock.calls[0][1]).toMatchObject({ image_auto_update: true });
  });

  it('offers move to the catalog image for a matching registry image', async () => {
    const template = makeTemplate();
    template.container = {
      ...template.container!,
      image_move: { name: 'agent-codex', latest_version: '2.0', latest_reference: CODEX_NEW },
    };
    const { api } = renderEditor(template);
    fireEvent.click(
      await screen.findByRole('button', {
        name: `${t.workloadImageMoveAction('agent-codex')}: Codex`,
      }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['ctr_1'],
        name: 'agent-codex',
        to_version: '2.0',
        image_auto_update: true,
      }),
    );
  });

  it('disables the image actions while the form has unsaved changes', async () => {
    const template = makeTemplate();
    template.container = {
      ...template.container!,
      image_move: { name: 'agent-codex', latest_version: '2.0', latest_reference: CODEX_NEW },
    };
    renderEditor(template);
    const move = await screen.findByRole('button', {
      name: `${t.workloadImageMoveAction('agent-codex')}: Codex`,
    });
    expect(move).toBeEnabled();
    type(t.agentTemplateNameLabel, 'Codex 2');
    expect(move).toBeDisabled();
    expect(screen.getByText(t.workloadImageSaveFirst)).toBeInTheDocument();
  });

  it('shows the new-version hint with a switch button when auto-update is off', async () => {
    const template = makeTemplate();
    template.container = {
      ...template.container!,
      image_auto_update: false,
      image_update: {
        name: 'agent-codex',
        current_version: '1.0',
        latest_version: '2.0',
        latest_reference: CODEX_NEW,
        ready_on_server: true,
      },
    };
    const { api } = renderEditor(template);
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.workloadImageSwitchAction}: Codex` }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['ctr_1'],
        name: 'agent-codex',
        to_version: '2.0',
      }),
    );
  });

  it('prefills the latest agent-codex with auto-update on for a new template', async () => {
    const { api } = renderEditor(null, {
      choices: [
        {
          name: 'agent-codex',
          versions: [
            {
              version: '2.0',
              reference: CODEX_NEW,
              built_at: '2026-12-30T00:00:00Z',
              latest: true,
            },
          ],
        },
      ],
    });
    await waitFor(() =>
      expect(
        (screen.getByLabelText(new RegExp(`^${t.workloadContainerImageLabel}`)) as HTMLInputElement)
          .value,
      ).toBe(CODEX_NEW),
    );
    expect(screen.getByRole('checkbox', { name: t.workloadImageAutoUpdateLabel })).toBeChecked();
    await screen.findByLabelText(new RegExp(`^${t.agentTemplateSlugLabel}`));
    type(t.agentTemplateSlugLabel, 'codex');
    await choose(t.workloadContainerServerLabel, 'Docker host');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createAgentTemplate).toHaveBeenCalledTimes(1));
    expect(api.createAgentTemplate.mock.calls[0][0]).toMatchObject({
      image: CODEX_NEW,
      image_auto_update: true,
    });
  });
});

describe('containerSpecChanged', () => {
  const t0 = makeTemplate();
  const same = {
    serverId: 'srv_1',
    image: t0.container!.image,
    args: [],
    env: {},
    memoryMb: 1024,
    cpuMillis: null,
  };
  it('is true for a field of the spec hash', () => {
    expect(containerSpecChanged(t0, same)).toBe(false);
    expect(containerSpecChanged(t0, { ...same, env: { A: '1' } })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, args: ['x'] })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, memoryMb: 2048 })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, cpuMillis: 500 })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, serverId: 'srv_2' })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, isolation: 'vm' })).toBe(true);
    expect(containerSpecChanged(t0, { ...same, isolation: 'container' })).toBe(false);
  });
});
