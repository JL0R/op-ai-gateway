// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { OAuthGrant } from '../api';
import { messages, type Locale } from '../i18n';
import { ConnectedAppsSection } from './ConnectedAppsSection';
import { ToastProvider } from './shared/ToastProvider';

afterEach(cleanup);

const grant = (over: Partial<OAuthGrant> = {}): OAuthGrant => ({
  id: 'g1',
  client_id: 'c1',
  client_name: 'Acme Client',
  redirect_host: 'client.example',
  resource: 'https://gw.example/mcp',
  parent_token_id: 'tok1',
  parent_token_name: 'Laptop',
  created_at: '2026-12-18T10:00:00Z',
  last_used_at: '2026-12-19T10:00:00Z',
  ...over,
});

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(grants: OAuthGrant[]) {
    const api = {
      myOAuthGrants: vi.fn(async () => grants),
      deleteMyOAuthGrant: vi.fn(async () => undefined),
    };
    render(
      <ToastProvider>
        <ConnectedAppsSection t={t} api={api} />
      </ToastProvider>,
    );
    return api;
  }

  describe(`ConnectedAppsSection [${locale}]`, () => {
    it('lists the connected applications with their token', async () => {
      setup([grant()]);
      expect(await screen.findByText('Acme Client')).toBeInTheDocument();
      expect(screen.getByText('Laptop')).toBeInTheDocument();
      expect(screen.getByText('https://gw.example/mcp')).toBeInTheDocument();
    });

    it('says so when nothing is connected', async () => {
      setup([]);
      expect(await screen.findByText(t.oauthAppsEmpty)).toBeInTheDocument();
    });

    it('disconnects only after the confirmation and reloads', async () => {
      const api = setup([grant()]);
      await screen.findByText('Acme Client');
      fireEvent.click(screen.getByRole('button', { name: t.oauthAppsDisconnect }));
      expect(api.deleteMyOAuthGrant).not.toHaveBeenCalled();
      const dialog = await screen.findByRole('dialog');
      expect(
        within(dialog).getByText(t.oauthAppsDisconnectTitle('Acme Client')),
      ).toBeInTheDocument();
      fireEvent.click(within(dialog).getByRole('button', { name: t.oauthAppsDisconnect }));
      await waitFor(() => expect(api.deleteMyOAuthGrant).toHaveBeenCalledWith('g1'));
      await waitFor(() => expect(api.myOAuthGrants).toHaveBeenCalledTimes(2));
    });

    it('does not delete when the confirmation is cancelled', async () => {
      const api = setup([grant()]);
      await screen.findByText('Acme Client');
      fireEvent.click(screen.getByRole('button', { name: t.oauthAppsDisconnect }));
      const dialog = await screen.findByRole('dialog');
      fireEvent.click(within(dialog).getByRole('button', { name: t.cancel }));
      expect(api.deleteMyOAuthGrant).not.toHaveBeenCalled();
    });
  });
}
