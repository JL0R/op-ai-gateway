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
