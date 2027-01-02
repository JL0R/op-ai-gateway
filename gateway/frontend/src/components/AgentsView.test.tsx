// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type AgentTemplate } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { AgentsView } from './AgentsView';
import { VaultView } from './VaultView';

afterEach(cleanup);

const CODEX_NEW = `op-images.invalid/agent-codex@sha256:${'d'.repeat(64)}`;

const tpl = (over: Partial<AgentTemplate>): AgentTemplate =>
  ({
    id: 'agt_1',
    slug: 'codex',
    name: 'Codex',
    personal: false,
    max_sessions: 10,
    state: 'stopped',
    resource_group_ids: [],
    container: { server_id: 's', server_name: 'Host A' },
    ...over,
  }) as AgentTemplate;

describe.each(['de', 'en'] as const)('AgentsView [%s]', (locale) => {
  const t = messages[locale];
  const base = {
    listWorkloadServers: vi.fn(async () => ({ data: [] })),
    myAgentServers: vi.fn(async () => []),
    createAgentTemplate: vi.fn(),
    updateAgentTemplate: vi.fn(),
    deleteAgentTemplate: vi.fn(async () => {}),
    managedAgentSessions: vi.fn(async () => []),
    stopAgentSession: vi.fn(),
    resourceGroups: vi.fn(async () => ({ data: [] })),
    setAgentTemplateResourceGroups: vi.fn(),
    listWorkloadImageChoices: vi.fn(async () => [
      {
        name: 'agent-codex',
        versions: [
          { version: '2.0', reference: CODEX_NEW, built_at: '2026-12-30T00:00:00Z', latest: true },
        ],
      },
    ]),
    previewWorkloadImageSwitch: vi.fn(async () => [
      {
        definition_id: 'ctr_1',
        definition_name: 'Codex',
        workload_type: 'agent',
        server_id: 's',
        server_name: 'Host A',
        from_image: 'old',
        from_version: '1.0',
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
  };

  it('shows the module-disabled hint on 409 agents.module_disabled', async () => {
    const api = {
      ...base,
      listAgentTemplates: vi.fn(async () => {
        throw new PortalApiError(409, 'agents.module_disabled', 'off');
      }),
    };
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    expect(await screen.findByTestId('agents-module-disabled')).toHaveTextContent(
      t.agentsModuleDisabledHint,
    );
  });

  it('shows ready and the instance count in the state cell, only when reported', async () => {
    const api = {
      ...base,
      listAgentTemplates: vi.fn(async () => [
        tpl({ id: 'agt_1', state: 'ready', instances_running: 2 }),
        tpl({ id: 'agt_2', slug: 'x', name: 'X', state: 'ready' }),
        tpl({ id: 'agt_4', slug: 'z', name: 'Z', state: 'stopped', instances_running: 0 }),
      ]),
    };
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    const cell = await screen.findByTestId('agent-state-agt_1');
    expect(cell).toHaveTextContent(t.workloadContainerStateReady);
    expect(cell).toHaveTextContent(t.workloadContainerInstancesRunning(2));
    expect(screen.getByTestId('agent-state-agt_2')).not.toHaveTextContent(/instanc|Instanz/i);
    expect(screen.getByTestId('agent-state-agt_4')).not.toHaveTextContent(/instanc|Instanz/i);
  });

  it('lists operator and personal templates on their own page, with the unsupported warning', async () => {
    const api = {
      ...base,
      listAgentTemplates: vi.fn(async () => [
        tpl({ id: 'agt_1', slug: 'codex', name: 'Codex' }),
        tpl({ id: 'agt_2', slug: 'mine', name: 'Mine', personal: true }),
        tpl({ id: 'agt_3', slug: 'old', name: 'Old', state: 'agent_unsupported' }),
      ]),
    };
    const { unmount } = render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    expect(await screen.findByText('Codex')).toBeInTheDocument();
    expect(screen.queryByText('Mine')).toBeNull();
    expect(screen.getByTestId('agent-state-agt_3')).toHaveTextContent(t.agentTemplateUnsupported);
    unmount();
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal />
      </ToastProvider>,
    );
    expect(await screen.findByText('Mine')).toBeInTheDocument();
    expect(screen.queryByText('Codex')).toBeNull();
  });

  it('new template defaults to the latest agent-codex with auto-update on', async () => {
    const api = { ...base, listAgentTemplates: vi.fn(async () => []) };
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    fireEvent.click(await screen.findByRole('button', { name: t.agentTemplateCreate }));
    await waitFor(() =>
      expect(
        (screen.getByLabelText(new RegExp(`^${t.workloadContainerImageLabel}`)) as HTMLInputElement)
          .value,
      ).toBe(CODEX_NEW),
    );
    expect(screen.getByRole('checkbox', { name: t.workloadImageAutoUpdateLabel })).toBeChecked();
  });

  it('shows the new version badge with a switch button only when auto-update is off', async () => {
    const hint = {
      name: 'agent-codex',
      current_version: '1.0',
      latest_version: '2.0',
      latest_reference: CODEX_NEW,
      ready_on_server: true,
    };
    const api = {
      ...base,
      listAgentTemplates: vi.fn(async () => [
        tpl({
          id: 'agt_1',
          name: 'Manual',
          container_id: 'ctr_1',
          container: {
            server_id: 's',
            server_name: 'Host A',
            image_auto_update: false,
            image_update: hint,
          } as never,
        }),
        tpl({
          id: 'agt_2',
          name: 'Auto',
          slug: 'auto',
          container_id: 'ctr_2',
          container: {
            server_id: 's',
            server_name: 'Host A',
            image_auto_update: true,
            image_update: hint,
          } as never,
        }),
      ]),
    };
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    await screen.findByText('Manual');
    expect(screen.getAllByText(t.workloadImageNewVersionBadge('2.0'))).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: `${t.workloadImageSwitchAction}: Manual` }));
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['ctr_1'],
        name: 'agent-codex',
        to_version: '2.0',
      }),
    );
  });

  it('deletes after confirmation', async () => {
    const api = { ...base, listAgentTemplates: vi.fn(async () => [tpl({})]) };
    render(
      <ToastProvider>
        <AgentsView t={t} api={api as never} personal={false} />
      </ToastProvider>,
    );
    fireEvent.click(await screen.findByRole('button', { name: t.agentTemplateDelete }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.click(
      Array.from(dialog.querySelectorAll('button')).find(
        (b) => b.textContent === t.agentTemplateDelete,
      )!,
    );
    await waitFor(() => expect(api.deleteAgentTemplate).toHaveBeenCalledWith('agt_1'));
  });

  it('shows the module-disabled hint on the vault page too', async () => {
    const api = {
      listVaultEntries: vi.fn(async () => {
        throw new PortalApiError(409, 'agents.module_disabled', 'off');
      }),
    };
    render(
      <ToastProvider>
        <VaultView t={t} api={api as never} shared={false} systemAdminMode={false} />
      </ToastProvider>,
    );
    expect(await screen.findByTestId('vault-module-disabled')).toBeInTheDocument();
  });
});
