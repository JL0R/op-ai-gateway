// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { McpServerRef, PortalToken } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { TokenList } from './TokenList';

afterEach(cleanup);

const ref = (id: string, slug: string, name: string, kind: string): McpServerRef => ({
  id,
  slug,
  name,
  kind,
  approval: 'auto',
});

function makeToken(over: Partial<PortalToken> = {}): PortalToken {
  return {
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
    ...over,
  };
}

describe.each(['de', 'en'] as const)('TokenList hosted web search [%s]', (locale) => {
  const t = messages[locale];

  function setup(token: PortalToken | null, mcpEnabled = true) {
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
      myMcpServers: vi.fn(async () => [
        ref('m1', 'web', 'Web', 'builtin_web_search'),
        ref('m2', 'img', 'Images', 'builtin_images'),
      ]),
      tokenMcpCalls: vi.fn(async () => []),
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
          mcpEnabled={mcpEnabled}
        />
      </ToastProvider>,
    );
    return api;
  }

  it('offers only granted web search servers and sends the pick on create', async () => {
    const api = setup(null);
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    fireEvent.mouseDown(await screen.findByLabelText(t.tokenHostedWebSearchLabel));
    expect(await screen.findByRole('option', { name: 'Web (web)' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'Images (img)' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: 'Web (web)' }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    await waitFor(() => expect(api.createToken).toHaveBeenCalledTimes(1));
    expect(api.createToken.mock.calls[0][0]).toMatchObject({ hosted_web_search_server_id: 'm1' });
  });

  it('marks a lapsed setting and sends it back unchanged on a plain save', async () => {
    const api = setup(
      makeToken({ hosted_web_search_server_id: 'gone', hosted_web_search_active: false }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(await screen.findByText(`gone · ${t.tokenHostedWebSearchLapsed}`)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).toMatchObject({ hosted_web_search_server_id: 'gone' });
  });

  it('fetches the granted servers once per dialog open for both MCP fields', async () => {
    const api = setup(makeToken({ mcp_access: 'selected', mcp_server_ids: ['m2'] }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    await screen.findByLabelText(t.tokenHostedWebSearchLabel);
    await waitFor(() => expect(api.myMcpServers).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(api.myMcpServers).toHaveBeenCalledTimes(1);
  });

  it('clears the setting with the Off option', async () => {
    const api = setup(
      makeToken({ hosted_web_search_server_id: 'm1', hosted_web_search_active: true }),
    );
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    fireEvent.mouseDown(await screen.findByLabelText(t.tokenHostedWebSearchLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.tokenHostedWebSearchOff }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).toMatchObject({ hosted_web_search_server_id: '' });
  });

  it('hides the field and sends nothing while the MCP module is off', async () => {
    const api = setup(makeToken({ hosted_web_search_server_id: 'm1' }), false);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    expect(screen.queryByLabelText(t.tokenHostedWebSearchLabel)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).not.toHaveProperty('hosted_web_search_server_id');
  });
});
