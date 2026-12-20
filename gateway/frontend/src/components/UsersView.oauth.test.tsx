// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AdminUser } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { UsersView } from './UsersView';

afterEach(() => {
  cleanup();
  localStorage.clear();
});

describe.each(['de', 'en'] as const)('UsersView OAuth grant count [%s]', (locale) => {
  const t = messages[locale];
  function renderUsers() {
    const users: AdminUser[] = [
      {
        id: 'u1',
        email: 'a@x.io',
        display_name: 'Ann',
        role: 'user',
        status: 'active',
        preferred_language: 'de',
        created_at: '2026-12-01T00:00:00Z',
        totp_enabled: false,
        oauth_grant_count: 3,
      },
    ];
    const api = {
      adminUsers: vi.fn(async () => ({ data: users })),
      createUser: vi.fn(),
      groups: vi.fn(async () => ({ system: [], admin: [], user: [] })),
      updateUser: vi.fn(),
      reinviteUser: vi.fn(),
      adminResetTotp: vi.fn(),
      userLimits: vi.fn(),
      setUserLimits: vi.fn(),
    };
    render(
      <ToastProvider>
        <UsersView t={t} api={api as never} canAssignSystemAdmin={false} />
      </ToastProvider>,
    );
  }

  it('hides the MCP connections column by default (it reads 0 on a gateway without MCP)', async () => {
    renderUsers();
    await screen.findByText('a@x.io');
    expect(
      screen.queryByRole('columnheader', { name: new RegExp(t.tableOAuthGrants) }),
    ).not.toBeInTheDocument();
  });

  it('shows the count of MCP connections per user once the column is shown', async () => {
    localStorage.setItem('op.pref.table.op.users.hidden', JSON.stringify([]));
    renderUsers();
    const row = (await screen.findByText('a@x.io')).closest('tr') as HTMLElement;
    expect(
      screen.getByRole('columnheader', { name: new RegExp(t.tableOAuthGrants) }),
    ).toBeInTheDocument();
    expect(within(row).getByText('3')).toBeInTheDocument();
  });
});
