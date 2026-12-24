// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import { messages } from './i18n';
import { ThemeRoot } from './theme/ThemeRoot';

const user = {
  id: 'u1',
  email: 'e@x.io',
  display_name: 'E',
  role: 'user',
  preferred_language: 'en',
  totp_enabled: false,
  totp_mode: 'optional',
};
const project = {
  id: 'fp_1',
  name: 'Apollo',
  role: 'writer',
  members: [{ user_id: 'u1', name: 'E', role: 'writer', joined_at: '2026-12-24T10:00:00Z' }],
};
const TOKEN = 'ab'.repeat(32);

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
  // The connection banner and the chat store open event streams; none is needed here.
  vi.stubGlobal(
    'EventSource',
    class {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      addEventListener() {}
      close() {}
    },
  );
  vi.stubGlobal(
    'matchMedia',
    vi.fn().mockReturnValue({
      matches: false,
      media: '',
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  );
  window.history.pushState({}, '', `${import.meta.env.BASE_URL}file-project-invite?token=${TOKEN}`);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.history.pushState({}, '', '/');
});

describe('App on the file-project invite link', () => {
  it('accepts the token from the mailed link, opens the project and leaves the link', async () => {
    const accepts: unknown[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/auth/session') return json({ authenticated: true, user });
        if (path === '/api/portal/me') return json(user);
        if (path === '/api/portal/dashboard') {
          return json({
            metrics: { requests_24h: 0, tokens_24h: 0, healthy_hosts: '0/0', latency_p95_ms: 0 },
            routes: [],
          });
        }
        if (path === '/api/portal/files/enabled') return json({ files_enabled: true });
        if (path === '/api/portal/file-project-invites/accept') {
          accepts.push(JSON.parse(String(init?.body)));
          return json(project);
        }
        if (path === '/api/portal/file-projects') return json({ data: [project] });
        if (path === '/api/portal/file-projects/fp_1') return json(project);
        return json({ data: [] });
      }),
    );
    render(
      <ThemeRoot>
        <App />
      </ThemeRoot>,
    );
    expect(await screen.findByRole('heading', { name: 'Apollo' })).toBeInTheDocument();
    expect(accepts).toEqual([{ token: TOKEN }]);
    await waitFor(() => expect(window.location.pathname).toBe(import.meta.env.BASE_URL));
    expect(window.location.search).toBe('');
    expect(screen.getAllByText(messages.en.fileProjects).length).toBeGreaterThan(0);
  });
});
