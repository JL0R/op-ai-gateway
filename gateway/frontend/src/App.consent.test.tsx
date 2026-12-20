// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import { messages } from './i18n';
import { ThemeRoot } from './theme/ThemeRoot';

const user = {
  id: 'u1',
  email: 'e@x.io',
  display_name: 'E',
  role: 'user',
  preferred_language: 'de',
  totp_enabled: false,
  totp_mode: 'optional',
};

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

beforeEach(() => {
  const store = new Map<string, string>();
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, String(v)),
    removeItem: (k: string) => void store.delete(k),
    clear: () => store.clear(),
    key: () => null,
    length: 0,
  } satisfies Storage);
  vi.stubGlobal(
    'matchMedia',
    vi.fn().mockReturnValue({
      matches: false,
      media: '',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  );
  window.history.pushState({}, '', `${import.meta.env.BASE_URL}oauth/consent?request=req1`);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.history.pushState({}, '', '/');
});

describe('App on the OAuth consent path', () => {
  it('shows the login without a session and the consent page after signing in', async () => {
    let signedIn = false;
    const calls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        calls.push(`${init?.method ?? 'GET'} ${path}`);
        if (path === '/api/auth/session') {
          return json(signedIn ? { authenticated: true, user } : { authenticated: false });
        }
        if (path === '/api/auth/login') {
          signedIn = true;
          return json(user);
        }
        if (path === '/api/portal/oauth/requests/req1') {
          if (!signedIn)
            return json({ error: { code: 'auth.session_invalid', message: 'x' } }, 401);
          return json({
            request_id: 'req1',
            client_id: 'c1',
            client_name: 'Acme Client',
            redirect_host: 'client.example',
            resource: 'https://gw.example/mcp',
            parent_tokens: [{ id: 'tok1', name: 'Laptop', mcp_access: 'all' }],
            expires_at: '2026-12-19T12:00:00Z',
          });
        }
        if (path === '/api/portal/me') return signedIn ? json(user) : json({}, 401);
        return json({ data: [] });
      }),
    );
    render(
      <ThemeRoot>
        <App />
      </ThemeRoot>,
    );
    const email = await screen.findByLabelText(messages.de.emailLabel);
    expect(screen.queryByText(messages.de.oauthConsentTitle)).not.toBeInTheDocument();
    fireEvent.change(email, { target: { value: 'e@x.io' } });
    fireEvent.change(screen.getByLabelText(messages.de.passwordLabel), { target: { value: 'pw' } });
    fireEvent.click(screen.getByRole('button', { name: messages.de.loginButton }));
    expect(
      await screen.findByText(messages.de.oauthConsentIntro('Acme Client')),
    ).toBeInTheDocument();
    expect(window.location.pathname).toBe(`${import.meta.env.BASE_URL}oauth/consent`);
    // The consent request was fetched only after the session existed.
    await waitFor(() => expect(calls).toContain('GET /api/portal/oauth/requests/req1'));
    expect(calls.indexOf('POST /api/auth/login')).toBeLessThan(
      calls.indexOf('GET /api/portal/oauth/requests/req1'),
    );
  });
});
