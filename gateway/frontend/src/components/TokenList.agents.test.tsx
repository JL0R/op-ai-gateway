// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { PortalToken } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { TokenList } from './TokenList';

afterEach(cleanup);

function makeToken(over: Partial<PortalToken> = {}): PortalToken {
  return {
    id: 'tok1',
    name: 'My token',
    secret_prefix: 'op_abc',
    status: 'active',
    scopes: ['gateway:use'],
    expires_at: null,
    last_used_at: null,
    created_at: '2026-12-21T00:00:00Z',
    model_override: '',
    claude_code_usage_display: false,
    send_usage_limits: false,
    codex_model_switch_prompt: false,
    log_communication: false,
    secret: false,
    is_chat_session: false,
    deletable: true,
    ...over,
  };
}

describe.each(['de', 'en'] as const)('TokenList agent access [%s]', (locale) => {
  const t = messages[locale];

  function setup(token: PortalToken | null, agentsEnabled: boolean) {
    const api = {
      createToken: vi.fn(async (body: { name: string }) => ({
        token: makeToken({ name: body.name }),
        secret: 'op_secret',
      })),
      updateToken: vi.fn(async (_id: string, _body: object) => makeToken()),
      deleteToken: vi.fn(async () => ({ ok: true })),
      rotateToken: vi.fn(),
      myProjects: vi.fn(async () => []),
      serverModels: vi.fn(async () => []),
      updateChatSettings: vi.fn(),
      modelServers: vi.fn(async () => []),
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
      usableAgentTemplates: vi.fn(async () => [{ id: 'agt_a', slug: 'alpha', name: 'Alpha' }]),
      myVaultEntries: vi.fn(async () => []),
      tokenAgentSessions: vi.fn(async (_id: string) => []),
    };
    render(
      <ToastProvider>
        <TokenList
          t={t}
          api={api as never}
          tokens={token ? [token] : []}
          setTokens={vi.fn()}
          role="user"
          models={[]}
          agentsEnabled={agentsEnabled}
        />
      </ToastProvider>,
    );
    return api;
  }

  it('hides the field and sends nothing while the agents module is off', async () => {
    const api = setup(makeToken({ agent_access: 'selected', agent_template_ids: ['gone'] }), false);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(screen.queryByLabelText(t.tokenAgentAccessLabel)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    const body = api.updateToken.mock.calls[0][1];
    expect(body).not.toHaveProperty('agent_access');
    expect(body).not.toHaveProperty('agent_template_ids');
    expect(body).not.toHaveProperty('vault_entry_ids');
    expect(api.usableAgentTemplates).not.toHaveBeenCalled();
  });

  it('creates a token with a selected-template agent access', async () => {
    const api = setup(null, true);
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    fireEvent.mouseDown(screen.getByLabelText(t.tokenAgentAccessLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.tokenAgentAccessSelected }));
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.tokenAgentTemplatesLabel }));
    fireEvent.click(await screen.findByRole('option', { name: 'Alpha (alpha)' }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    await waitFor(() => expect(api.createToken).toHaveBeenCalledTimes(1));
    expect(api.createToken.mock.calls[0][0]).toMatchObject({
      agent_access: 'selected',
      agent_template_ids: ['agt_a'],
      vault_entry_ids: [],
    });
  });

  it('sends the stored selection back unchanged on a plain save', async () => {
    const api = setup(
      makeToken({
        agent_access: 'selected',
        agent_template_ids: ['agt_gone'],
        vault_entry_ids: ['vlt_gone'],
      }),
      true,
    );
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).toMatchObject({
      agent_access: 'selected',
      agent_template_ids: ['agt_gone'],
      vault_entry_ids: ['vlt_gone'],
    });
  });

  it('shows the sessions drill-down of the edited token on demand only', async () => {
    const api = setup(makeToken({ agent_access: 'all' }), true);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(api.tokenAgentSessions).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: t.tokenAgentSessionsShow }));
    expect(await screen.findByText(t.agentSessionsEmpty)).toBeInTheDocument();
    expect(api.tokenAgentSessions).toHaveBeenCalledWith('tok1');
    fireEvent.click(screen.getByRole('button', { name: t.tokenAgentSessionsHide }));
    expect(screen.queryByText(t.agentSessionsEmpty)).not.toBeInTheDocument();
  });

  it('has no sessions section while the agents module is off', () => {
    setup(makeToken(), false);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(
      screen.queryByRole('button', { name: t.tokenAgentSessionsShow }),
    ).not.toBeInTheDocument();
  });
});
