// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AdminFileAreasTable } from './AdminFileAreasTable';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import type { AdminFileArea } from '../api';
import type { PortalApi } from './shared/types';

const GIB = 2 ** 30;

const area: AdminFileArea = {
  id: 'far_' + 'a'.repeat(32),
  owner_kind: 'user',
  owner_id: 'usr_1',
  owner_name: 'Ada Lovelace',
  scope: 'group',
  storage_server_id: 'srv_a',
  storage_server_name: 'Alpha',
  used_bytes: 2 * GIB,
  quota_bytes: 10 * GIB,
};

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup() {
    const api: Pick<PortalApi, 'listAdminAreas' | 'setAdminAreaQuota'> = {
      listAdminAreas: vi.fn(async () => ({ data: [area] })),
      setAdminAreaQuota: vi.fn(async () => undefined),
    };
    render(
      <ToastProvider>
        <AdminFileAreasTable t={t} api={api} />
      </ToastProvider>,
    );
    return api;
  }

  afterEach(cleanup);

  describe(`AdminFileAreasTable [${locale}]`, () => {
    it('shows owner, scope, server, used and quota, and no title column', async () => {
      setup();
      expect(await screen.findByText('Ada Lovelace')).toBeInTheDocument();
      expect(screen.getByText('Alpha')).toBeInTheDocument();
      expect(screen.getByText(t.filesAreaScopeGroup)).toBeInTheDocument();
      expect(screen.getByText('2.00 GiB')).toBeInTheDocument();
      expect(screen.getByText('10.0 GiB')).toBeInTheDocument();
      const headers = screen.getAllByRole('columnheader').map((h) => h.textContent ?? '');
      expect(headers.some((h) => /titel|title|name der|chat/i.test(h))).toBe(false);
    });

    it('edits the quota in GiB and sends bytes', async () => {
      const api = setup();
      await screen.findByText('Ada Lovelace');
      fireEvent.click(screen.getByRole('button', { name: t.filesAreaEditQuota }));
      const dialog = within(await screen.findByRole('dialog'));
      fireEvent.change(dialog.getByLabelText(t.filesQuotaLabel), { target: { value: '40' } });
      fireEvent.click(dialog.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.setAdminAreaQuota).toHaveBeenCalledWith(area.id, 40 * GIB));
    });
  });
}
