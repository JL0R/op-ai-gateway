// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type OAuthConsentRequest } from '../api';
import { messages, type Locale } from '../i18n';
import { ThemeControlsContext, type ThemeControls } from '../theme/useThemeControls';
import { OAuthConsent } from './OAuthConsent';

afterEach(cleanup);

const themeControls = {
  brand: { mark: { type: 'text', text: 'OP' }, title: 'AI Gateway' },
  productName: 'OP',
} as unknown as ThemeControls;

const request = (over: Partial<OAuthConsentRequest> = {}): OAuthConsentRequest => ({
  request_id: 'req1',
  client_id: 'c1',
  client_name: 'Acme Client',
  redirect_host: 'client.example',
  resource: 'https://gw.example/mcp',
  parent_tokens: [
    { id: 'tok1', name: 'Laptop', mcp_access: 'all', covers_resource: true },
    { id: 'tok2', name: 'CI', mcp_access: 'all', project_name: 'Build', covers_resource: true },
  ],
  expires_at: '2026-12-19T12:00:00Z',
  ...over,
});

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(
    data: OAuthConsentRequest | Error,
    decide = vi.fn(async () => ({ redirect_url: 'https://client.example/cb?code=abc' })),
  ) {
    const api = {
      oauthConsentRequest: vi.fn(async () => {
        if (data instanceof Error) throw data;
        return data;
      }),
      decideOAuthConsent: decide,
    };
    const navigate = vi.fn();
    render(
      <ThemeControlsContext.Provider value={themeControls}>
        <OAuthConsent
          t={t}
          api={api}
          requestId="req1"
          locale={locale}
          onSelectLocale={vi.fn()}
          navigate={navigate}
        />
      </ThemeControlsContext.Provider>,
    );
    return { api, navigate };
  }

  describe(`OAuthConsent [${locale}]`, () => {
    it('shows the client, redirect host, resource and the token picker', async () => {
      setup(request());
      expect(await screen.findByText(t.oauthConsentIntro('Acme Client'))).toBeInTheDocument();
      expect(screen.getByText('client.example')).toBeInTheDocument();
      expect(screen.getByText('https://gw.example/mcp')).toBeInTheDocument();
      expect(screen.getByText(t.oauthConsentResourceAggregate)).toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.oauthConsentAllow })).toBeDisabled();
      fireEvent.mouseDown(screen.getByLabelText(t.oauthConsentParentLabel));
      const list = within(await screen.findByRole('listbox'));
      expect(list.getByRole('option', { name: 'Laptop' })).toBeInTheDocument();
      expect(list.getByRole('option', { name: 'CI (Build)' })).toBeInTheDocument();
    });

    it('names the server of a single-server resource', async () => {
      setup(request({ server_slug: 'web', server_name: 'Web Search' }));
      expect(await screen.findByText('Web Search')).toBeInTheDocument();
    });

    it('links to token creation when there is no candidate', async () => {
      setup(request({ parent_tokens: [] }));
      expect(await screen.findByText(t.oauthConsentNoToken, { exact: false })).toBeInTheDocument();
      expect(screen.getByRole('link', { name: t.oauthConsentCreateToken })).toHaveAttribute(
        'href',
        import.meta.env.BASE_URL,
      );
      expect(screen.getByRole('button', { name: t.oauthConsentAllow })).toBeDisabled();
    });

    it('allows with the chosen parent token and navigates to the redirect', async () => {
      const { api, navigate } = setup(request());
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.mouseDown(screen.getByLabelText(t.oauthConsentParentLabel));
      fireEvent.click(await screen.findByRole('option', { name: 'CI (Build)' }));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      await waitFor(() =>
        expect(navigate).toHaveBeenCalledWith('https://client.example/cb?code=abc'),
      );
      expect(api.decideOAuthConsent).toHaveBeenCalledWith('req1', {
        allow: true,
        parent_token_id: 'tok2',
      });
    });

    it('preselects a single candidate', async () => {
      const { api, navigate } = setup(
        request({
          parent_tokens: [{ id: 'only', name: 'Only', mcp_access: 'all', covers_resource: true }],
        }),
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      await waitFor(() => expect(navigate).toHaveBeenCalled());
      expect(api.decideOAuthConsent).toHaveBeenCalledWith('req1', {
        allow: true,
        parent_token_id: 'only',
      });
    });

    it('denies without a token and navigates to the redirect', async () => {
      const { api, navigate } = setup(request());
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentDeny }));
      await waitFor(() =>
        expect(navigate).toHaveBeenCalledWith('https://client.example/cb?code=abc'),
      );
      expect(api.decideOAuthConsent).toHaveBeenCalledWith('req1', {
        allow: false,
        parent_token_id: '',
      });
    });

    it('shows a decision error and stays on the page', async () => {
      const decide = vi.fn(async () => {
        throw new PortalApiError(400, 'oauth.parent_token_invalid', 'raw');
      });
      const { navigate } = setup(
        request({
          parent_tokens: [{ id: 'only', name: 'Only', mcp_access: 'all', covers_resource: true }],
        }),
        decide,
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      expect(await screen.findByRole('alert')).toHaveTextContent(t.errorOauthParentTokenInvalid);
      expect(navigate).not.toHaveBeenCalled();
    });

    it('says the tab can be closed while it hands over to the application', async () => {
      setup(
        request({
          parent_tokens: [{ id: 'only', name: 'Only', mcp_access: 'all', covers_resource: true }],
        }),
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      expect(await screen.findByText(t.oauthConsentRedirecting)).toBeInTheDocument();
      expect(screen.getByText(t.oauthConsentCloseTab)).toBeInTheDocument();
    });

    it('drops the decision buttons when the request is gone at decision time', async () => {
      const decide = vi.fn(async () => {
        throw new PortalApiError(404, 'oauth.request_not_found', 'gone');
      });
      const { navigate } = setup(
        request({
          parent_tokens: [{ id: 'only', name: 'Only', mcp_access: 'all', covers_resource: true }],
        }),
        decide,
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      expect(await screen.findByText(t.oauthConsentRequestGone)).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.oauthConsentAllow })).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.oauthConsentDeny })).not.toBeInTheDocument();
      expect(navigate).not.toHaveBeenCalled();
    });

    it('never keeps a chosen token the reloaded request no longer offers', async () => {
      const decide = vi.fn(async () => ({ redirect_url: 'https://client.example/cb?code=abc' }));
      const api = {
        oauthConsentRequest: vi.fn(async () => request()),
        decideOAuthConsent: decide,
      };
      const view = (a: typeof api) => (
        <ThemeControlsContext.Provider value={themeControls}>
          <OAuthConsent
            t={t}
            api={a}
            requestId="req1"
            locale={locale}
            onSelectLocale={vi.fn()}
            navigate={vi.fn()}
          />
        </ThemeControlsContext.Provider>
      );
      const { rerender } = render(view(api));
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.mouseDown(screen.getByLabelText(t.oauthConsentParentLabel));
      fireEvent.click(await screen.findByRole('option', { name: 'CI (Build)' }));
      // The request is fetched again and CI is no longer a candidate: the single one left is used.
      const api2 = {
        oauthConsentRequest: vi.fn(async () =>
          request({
            parent_tokens: [
              { id: 'tok1', name: 'Laptop', mcp_access: 'all', covers_resource: true },
            ],
          }),
        ),
        decideOAuthConsent: decide,
      };
      rerender(view(api2));
      await waitFor(() => expect(api2.oauthConsentRequest).toHaveBeenCalled());
      await waitFor(() =>
        expect(screen.getByRole('button', { name: t.oauthConsentAllow })).toBeEnabled(),
      );
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      await waitFor(() =>
        expect(decide).toHaveBeenLastCalledWith('req1', { allow: true, parent_token_id: 'tok1' }),
      );
    });

    it('lists the covering tokens first and warns about a token that cannot use the server', async () => {
      setup(
        request({
          server_slug: 'web',
          server_name: 'Web Search',
          parent_tokens: [
            { id: 'tok2', name: 'CI', mcp_access: 'selected', covers_resource: false },
            { id: 'tok1', name: 'Laptop', mcp_access: 'all', covers_resource: true },
          ],
        }),
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.mouseDown(screen.getByLabelText(t.oauthConsentParentLabel));
      const options = within(await screen.findByRole('listbox')).getAllByRole('option');
      expect(options.map((o) => o.textContent)).toEqual([
        '—',
        'Laptop',
        `CI · ${t.oauthConsentNotCoveringMark}`,
      ]);
      fireEvent.click(options[2]);
      expect(await screen.findByText(t.oauthConsentNotCovering('Web Search'))).toBeInTheDocument();
      // Still a valid choice: the token's selection can change later, and the parent is read live.
      expect(screen.getByRole('button', { name: t.oauthConsentAllow })).toBeEnabled();
    });

    it('warns when the token has no MCP server for the aggregate endpoint', async () => {
      setup(
        request({
          parent_tokens: [
            { id: 'tok1', name: 'Laptop', mcp_access: 'selected', covers_resource: false },
          ],
        }),
      );
      expect(await screen.findByText(t.oauthConsentNoServers)).toBeInTheDocument();
    });

    it('explains a switched-off MCP module in plain words', async () => {
      setup(new PortalApiError(409, 'mcp.module_disabled', 'off'));
      expect(await screen.findByText(t.oauthConsentModuleDisabled)).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.oauthConsentAllow })).not.toBeInTheDocument();
    });

    it('explains a module switched off between loading and deciding', async () => {
      const decide = vi.fn(async () => {
        throw new PortalApiError(409, 'mcp.module_disabled', 'off');
      });
      setup(
        request({
          parent_tokens: [{ id: 'only', name: 'Only', mcp_access: 'all', covers_resource: true }],
        }),
        decide,
      );
      await screen.findByText(t.oauthConsentIntro('Acme Client'));
      fireEvent.click(screen.getByRole('button', { name: t.oauthConsentAllow }));
      expect(await screen.findByRole('alert')).toHaveTextContent(t.oauthConsentModuleDisabled);
    });

    it('explains an expired or unknown request', async () => {
      setup(new PortalApiError(404, 'oauth.request_not_found', 'gone'));
      expect(await screen.findByText(t.oauthConsentRequestGone)).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.oauthConsentAllow })).not.toBeInTheDocument();
    });
  });
}
