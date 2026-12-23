// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { OAuthGrant, PortalToken } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { TokenList } from './TokenList';

afterEach(cleanup);

const token = {
  id: 'tok1',
  name: 'My token',
  secret_prefix: 'op_abc',
  status: 'active',
  scopes: ['gateway:use'],
  expires_at: null,
  last_used_at: null,
  created_at: '2026-12-19T00:00:00Z',
  model_override: '',
  claude_code_usage_display: false,
  send_usage_limits: false,
  codex_model_switch_prompt: false,
  log_communication: false,
  secret: false,
  is_chat_session: false,
  deletable: true,
} as PortalToken;

describe.each(['de', 'en'] as const)('TokenList OAuth connections [%s]', (locale) => {
  const t = messages[locale];

  function setup(grants: OAuthGrant[]) {
    const tokens = [token];
    const api = {
      createToken: vi.fn(),
      updateToken: vi.fn(),
      deleteToken: vi.fn(),
      rotateToken: vi.fn(),
      myProjects: vi.fn(async () => []),
      serverModels: vi.fn(async () => []),
      updateChatSettings: vi.fn(),
      modelServers: vi.fn(async () => []),
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
      myMcpServers: vi.fn(async () => []),
      tokenMcpCalls: vi.fn(async () => []),
      tokenOAuthGrants: vi.fn(async () => grants),
    };
    const ui = () => (
      <ToastProvider>
        <TokenList
          t={t}
          api={api as never}
          tokens={tokens}
          setTokens={vi.fn()}
          role="user"
          models={[]}
          mcpEnabled
        />
      </ToastProvider>
    );
    const view = render(ui());
    return { ...api, api, rerender: () => view.rerender(ui()) };
  }

  it('lists the connections inheriting from the token in its detail', async () => {
    const api = setup([
      {
        id: 'g1',
        client_id: 'c1',
        client_name: 'Acme Client',
        redirect_host: 'client.example',
        resource: 'https://gw.example/mcp',
        parent_token_id: 'tok1',
        parent_token_name: 'My token',
        created_at: '2026-12-18T10:00:00Z',
        last_used_at: '2026-12-19T10:00:00Z',
      },
    ]);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(await screen.findByText('Acme Client')).toBeInTheDocument();
    expect(api.tokenOAuthGrants).toHaveBeenCalledWith('tok1');
  });

  it('says so when no connection inherits from the token', async () => {
    setup([]);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(await screen.findByText(t.oauthTokenConnectionsEmpty)).toBeInTheDocument();
  });

  it('does not refetch the connections when the parent re-renders', async () => {
    const h = setup([]);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(await screen.findByText(t.oauthTokenConnectionsEmpty)).toBeInTheDocument();
    h.rerender();
    h.rerender();
    expect(h.tokenOAuthGrants).toHaveBeenCalledTimes(1);
  });
});
