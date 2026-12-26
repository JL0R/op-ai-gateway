// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AdminFileAreasTable, type AdminFileAreasApi } from './AdminFileAreasTable';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import { PortalApiError, type AdminAreaMark, type AdminFileArea } from '../api';
import { formatDate } from './shared/format';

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

const volume: AdminFileArea = {
  id: 'far_' + 'b'.repeat(32),
  owner_kind: 'workload',
  owner_id: 'ctr_1',
  owner_name: 'Postgres',
  scope: 'volume',
  scope_ref: 'data',
  storage_server_id: 'srv_a',
  storage_server_name: 'Beta',
  used_bytes: GIB,
  quota_bytes: 0,
};

const marks: AdminAreaMark[] = [
  { seq: 9, time: '2026-12-20T10:03:00Z', kind: 'auto', state: 'torn' },
  { seq: 5, time: '2026-12-20T10:01:00Z', kind: 'auto', state: 'paused' },
  { seq: 2, time: '2026-12-20T10:00:00Z', kind: 'named', state: 'clean' },
];

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(rows: AdminFileArea[] = [area, volume]) {
    const api: AdminFileAreasApi = {
      listAdminAreas: vi.fn(async () => ({ data: rows })),
      setAdminAreaQuota: vi.fn(async () => undefined),
      listAdminAreaSnapshots: vi.fn(async () => ({ data: marks })),
      restoreAdminArea: vi.fn(async () => ({ restored: true, files: 3, deleted: 0 })),
      breakAdminAreaLease: vi.fn(async () => ({ epoch: 4 })),
    };
    render(
      <ToastProvider>
        <AdminFileAreasTable t={t} api={api} />
      </ToastProvider>,
    );
    return api;
  }

  afterEach(cleanup);

  async function rowOf(owner: string) {
    return within((await screen.findByText(owner)).closest('tr') as HTMLElement);
  }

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
      fireEvent.click(
        (await rowOf('Ada Lovelace')).getByRole('button', { name: t.filesAreaEditQuota }),
      );
      const dialog = within(await screen.findByRole('dialog'));
      fireEvent.change(dialog.getByLabelText(t.filesQuotaLabel), { target: { value: '40' } });
      fireEvent.click(dialog.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.setAdminAreaQuota).toHaveBeenCalledWith(area.id, 40 * GIB));
    });

    it('offers snapshots and break-lease on workload areas only', async () => {
      setup();
      const user = await rowOf('Ada Lovelace');
      expect(user.getByRole('button', { name: t.filesAreaEditQuota })).toBeVisible();
      expect(user.queryByRole('button', { name: t.filesAreaSnapshots })).toBeNull();
      expect(user.queryByRole('button', { name: t.filesAreaBreakLease })).toBeNull();
      const vol = await rowOf('Postgres · data');
      expect(vol.getByRole('button', { name: t.filesAreaSnapshots })).toBeVisible();
      expect(vol.getByRole('button', { name: t.filesAreaBreakLease })).toBeVisible();
    });

    it('offers snapshots only on volume areas, not on other workload areas', async () => {
      setup([{ ...volume, scope: 'state', scope_ref: undefined, owner_name: 'Agent box' }]);
      const row = await rowOf('Agent box');
      expect(row.getByRole('button', { name: t.filesAreaEditQuota })).toBeVisible();
      expect(row.queryByRole('button', { name: t.filesAreaSnapshots })).toBeNull();
      expect(row.queryByRole('button', { name: t.filesAreaBreakLease })).toBeNull();
    });

    it('words the confirmation by mode and explains a taken volume name', async () => {
      const api = setup();
      (api.restoreAdminArea as ReturnType<typeof vi.fn>).mockRejectedValue(
        new PortalApiError(409, 'files.conflict', 'exists'),
      );
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      fireEvent.click(
        within(await screen.findByTestId('volume-mark-2')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      const dialog = within(await screen.findByRole('dialog', { name: t.filesAreaRestoreTitle }));
      // In place: the container must not run.
      expect(
        dialog.getByText(t.filesAreaRestoreInPlace(formatDate(marks[2].time, '2'))),
      ).toBeVisible();
      fireEvent.change(dialog.getByLabelText(t.filesAreaRestoreIntoLabel), {
        target: { value: 'data-copy' },
      });
      // Into a new volume: the source keeps running.
      expect(
        dialog.getByText(t.filesAreaRestoreIntoNew(formatDate(marks[2].time, '2'), 'data-copy')),
      ).toBeVisible();
      fireEvent.click(dialog.getByRole('button', { name: t.filesAreaRestoreConfirm }));
      expect(await screen.findByText(t.filesAreaRestoreNameTaken('data-copy'))).toBeVisible();
    });

    it('warns when the restore could not be marked', async () => {
      const api = setup();
      (api.restoreAdminArea as ReturnType<typeof vi.fn>).mockResolvedValue({
        restored: true,
        files: 3,
        deleted: 0,
        mark_failed: true,
      });
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      fireEvent.click(
        within(await screen.findByTestId('volume-mark-2')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      const dialog = within(await screen.findByRole('dialog', { name: t.filesAreaRestoreTitle }));
      fireEvent.click(dialog.getByRole('button', { name: t.filesAreaRestoreConfirm }));
      expect(await screen.findByText(t.filesAreaRestoreDone)).toBeVisible();
      expect(await screen.findByText(t.filesAreaRestoreMarkFailed)).toBeVisible();
    });

    it('labels a restored mark', async () => {
      const api = setup();
      (api.listAdminAreaSnapshots as ReturnType<typeof vi.fn>).mockResolvedValue({
        data: [{ seq: 12, time: '2026-12-21T09:00:00Z', kind: 'named', state: 'restored' }],
      });
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      expect(
        within(await screen.findByTestId('volume-mark-12')).getByText(t.filesAreaMarkStateRestored),
      ).toBeVisible();
    });

    it('restores a volume snapshot after confirmation', async () => {
      const api = setup();
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      await waitFor(() => expect(api.listAdminAreaSnapshots).toHaveBeenCalledWith(volume.id));
      // Newest first, no label anywhere.
      const rows = await screen.findAllByTestId(/volume-mark-/);
      expect(rows.map((r) => r.dataset.testid)).toEqual([
        'volume-mark-9',
        'volume-mark-5',
        'volume-mark-2',
      ]);
      fireEvent.click(
        within(screen.getByTestId('volume-mark-5')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      // Nothing is restored before the confirmation.
      expect(api.restoreAdminArea).not.toHaveBeenCalled();
      const dialog = within(await screen.findByRole('dialog', { name: t.filesAreaRestoreTitle }));
      fireEvent.click(dialog.getByRole('button', { name: t.filesAreaRestoreConfirm }));
      await waitFor(() =>
        expect(api.restoreAdminArea).toHaveBeenCalledWith(volume.id, {
          seq: 5,
          into: '',
          accept_torn: false,
        }),
      );
      await waitFor(() => expect(api.listAdminAreas).toHaveBeenCalledTimes(2));
    });

    it('restores into a new volume when a name is given', async () => {
      const api = setup();
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      fireEvent.click(
        within(await screen.findByTestId('volume-mark-2')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      const dialog = within(await screen.findByRole('dialog', { name: t.filesAreaRestoreTitle }));
      fireEvent.change(dialog.getByLabelText(t.filesAreaRestoreIntoLabel), {
        target: { value: 'data-copy' },
      });
      fireEvent.click(dialog.getByRole('button', { name: t.filesAreaRestoreConfirm }));
      await waitFor(() =>
        expect(api.restoreAdminArea).toHaveBeenCalledWith(volume.id, {
          seq: 2,
          into: 'data-copy',
          accept_torn: false,
        }),
      );
    });

    it('warns before restoring a torn state and offers the clean one', async () => {
      const api = setup();
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      fireEvent.click(
        within(await screen.findByTestId('volume-mark-9')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      const dialog = within(await screen.findByRole('dialog', { name: t.filesAreaRestoreTitle }));
      expect(dialog.getByText(new RegExp(t.filesAreaTornWarning.slice(0, 20)))).toBeInTheDocument();
      // The suggestion switches to the paused state at seq 5 and restores it clean.
      fireEvent.click(
        dialog.getByRole('button', {
          name: t.filesAreaTornUseSuggested(new Date(marks[1].time).toLocaleString()),
        }),
      );
      fireEvent.click(await screen.findByRole('button', { name: t.filesAreaRestoreConfirm }));
      await waitFor(() =>
        expect(api.restoreAdminArea).toHaveBeenCalledWith(volume.id, {
          seq: 5,
          into: '',
          accept_torn: false,
        }),
      );
    });

    it('restores a torn state only when it is accepted explicitly', async () => {
      const api = setup();
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaSnapshots }),
      );
      fireEvent.click(
        within(await screen.findByTestId('volume-mark-9')).getByRole('button', {
          name: t.filesAreaRestore,
        }),
      );
      fireEvent.click(await screen.findByRole('button', { name: t.filesAreaTornRestoreAnyway }));
      await waitFor(() =>
        expect(api.restoreAdminArea).toHaveBeenCalledWith(volume.id, {
          seq: 9,
          into: '',
          accept_torn: true,
        }),
      );
    });

    it('breaks a lease only after confirmation', async () => {
      const api = setup();
      fireEvent.click(
        (await rowOf('Postgres · data')).getByRole('button', { name: t.filesAreaBreakLease }),
      );
      const dialog = within(
        await screen.findByRole('dialog', { name: t.filesAreaBreakLeaseTitle }),
      );
      expect(api.breakAdminAreaLease).not.toHaveBeenCalled();
      fireEvent.click(dialog.getByRole('button', { name: t.filesAreaBreakLeaseConfirm }));
      await waitFor(() => expect(api.breakAdminAreaLease).toHaveBeenCalledWith(volume.id));
    });
  });
}
