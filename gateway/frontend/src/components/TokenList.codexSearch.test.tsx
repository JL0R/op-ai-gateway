// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ModelOption, ModelServerRow, PortalToken } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { TokenList } from './TokenList';

afterEach(cleanup);

const model = (id: string, image: boolean): ModelOption => ({
  id,
  display_name: id,
  flavors: [],
  loading_on_count: 0,
  image,
});

const row = (mappingId: string, serverName: string, imageVerdict: string): ModelServerRow =>
  ({
    server_id: `srv-${mappingId}`,
    server_name: serverName,
    application_id: `app-${mappingId}`,
    mapping_id: mappingId,
    capabilities: [{ capability: 'image', verdict: imageVerdict, source: 'x', checked_at: '' }],
  }) as unknown as ModelServerRow;

function makeToken(over: Partial<PortalToken> = {}): PortalToken {
  return {
    id: 'tok1',
    name: 'My token',
    secret_prefix: 'op_abc',
    status: 'active',
    scopes: ['gateway:use'],
    expires_at: null,
    last_used_at: null,
    created_at: '2026-12-23T00:00:00Z',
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

describe.each(['de', 'en'] as const)('TokenList Codex search mode [%s]', (locale) => {
  const t = messages[locale];

  function setup(token: PortalToken | null) {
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
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
      modelServers: vi.fn(async (name: string) =>
        name === 'sd-turbo'
          ? [row('map1', 'GPU box', 'yes'), row('map2', 'CPU box', 'no')]
          : [row('map9', 'Chat box', 'yes')],
      ),
    };
    render(
      <ToastProvider>
        <TokenList
          t={t}
          api={api as never}
          tokens={token ? [token] : []}
          setTokens={vi.fn()}
          role="user"
          models={[model('sd-turbo', true), model('chat-model', false)]}
        />
      </ToastProvider>,
    );
    return api;
  }

  it('omits the key on create while the mode is automatic', async () => {
    const api = setup(null);
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    await screen.findByLabelText(t.tokenCodexSearchLabel);
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    await waitFor(() => expect(api.createToken).toHaveBeenCalledTimes(1));
    expect(api.createToken.mock.calls[0][0]).not.toHaveProperty('codex_search_mode');
  });

  it('sends the chosen mode on create', async () => {
    const api = setup(null);
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    fireEvent.mouseDown(await screen.findByLabelText(t.tokenCodexSearchLabel));
    expect(await screen.findByRole('option', { name: t.tokenCodexSearchAuto })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: t.tokenCodexSearchVendor })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: t.tokenCodexSearchOff })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: t.tokenCodexSearchGateway }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
    await waitFor(() => expect(api.createToken).toHaveBeenCalledTimes(1));
    expect(api.createToken.mock.calls[0][0]).toMatchObject({ codex_search_mode: 'gateway' });
  });

  it('sends the stored mode back unchanged on a plain save', async () => {
    const api = setup(makeToken({ codex_search_mode: 'vendor' }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    await screen.findByLabelText(t.tokenCodexSearchLabel);
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).toMatchObject({ codex_search_mode: 'vendor' });
  });

  it('sends off when Off is chosen on an update', async () => {
    const api = setup(makeToken({ codex_search_mode: 'auto' }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    fireEvent.mouseDown(await screen.findByLabelText(t.tokenCodexSearchLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.tokenCodexSearchOff }));
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateToken).toHaveBeenCalledTimes(1));
    expect(api.updateToken.mock.calls[0][1]).toMatchObject({ codex_search_mode: 'off' });
  });
});
