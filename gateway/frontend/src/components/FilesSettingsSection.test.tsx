// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FilesSettingsSection } from './FilesSettingsSection';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import { PortalApiError, type PortalServer, type SystemSettings } from '../api';
import type { PortalApi } from './shared/types';

type Api = Pick<
  PortalApi,
  | 'updateSystemSettings'
  | 'listStorageServers'
  | 'listAdminAreas'
  | 'setAdminAreaQuota'
  | 'listAdminAreaSnapshots'
  | 'restoreAdminArea'
  | 'breakAdminAreaLease'
>;

const GIB = 2 ** 30;

function server(id: string, name: string, filesAllowed: boolean, areaStore = true): PortalServer {
  return {
    id,
    name,
    files_allowed: filesAllowed,
    files_area_store: areaStore,
  } as unknown as PortalServer;
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(
    opts: {
      storageEnabled?: boolean;
      settings?: Partial<SystemSettings>;
      update?: Api['updateSystemSettings'];
      listStorageServers?: Api['listStorageServers'];
    } = {},
  ) {
    const settings = {
      storage_enabled: opts.storageEnabled ?? true,
      files_enabled: false,
      files_default_storage_server: '',
      files_user_area_quota_bytes: 10 * GIB,
      files_project_area_quota_bytes: 10 * GIB,
      ...opts.settings,
    } as SystemSettings;
    const api: Api = {
      updateSystemSettings: opts.update ?? vi.fn(async () => settings),
      listStorageServers:
        opts.listStorageServers ??
        vi.fn(async () => ({
          data: [server('srv_a', 'Alpha', true), server('srv_b', 'Beta', false)],
        })),
      listAdminAreas: vi.fn(async () => ({ data: [] })),
      setAdminAreaQuota: vi.fn(async () => undefined),
      listAdminAreaSnapshots: vi.fn(async () => ({ data: [] })),
      restoreAdminArea: vi.fn(async () => ({ restored: true, files: 0, deleted: 0 })),
      breakAdminAreaLease: vi.fn(async () => ({ epoch: 1 })),
    };
    const onSaved = vi.fn();
    const view = (current: SystemSettings) => (
      <ToastProvider>
        <FilesSettingsSection
          t={t}
          api={api}
          settings={current}
          storageEnabled={current.storage_enabled}
          onSaved={onSaved}
        />
      </ToastProvider>
    );
    const { rerender } = render(view(settings));
    return { api, onSaved, settings, rerender: (s: SystemSettings) => rerender(view(s)) };
  }

  afterEach(cleanup);

  describe(`FilesSettingsSection [${locale}]`, () => {
    it('disables the switch while storage is off', async () => {
      setup({ storageEnabled: false });
      expect(await screen.findByLabelText(t.filesEnabledLabel)).toBeDisabled();
    });

    it('enables the switch while storage is on', async () => {
      setup({ storageEnabled: true });
      expect(await screen.findByLabelText(t.filesEnabledLabel)).toBeEnabled();
    });

    it('lists only files_allowed servers in the default server select', async () => {
      setup();
      const select = await screen.findByLabelText(t.filesDefaultServerLabel);
      await waitFor(() => expect(screen.queryByText(t.loading)).not.toBeInTheDocument());
      fireEvent.mouseDown(select);
      const list = within(await screen.findByRole('listbox'));
      expect(list.getByRole('option', { name: 'Alpha' })).toBeInTheDocument();
      expect(list.queryByRole('option', { name: 'Beta' })).not.toBeInTheDocument();
    });

    it('lists only servers whose agent declares area_store', async () => {
      setup({
        listStorageServers: vi.fn(async () => ({
          data: [server('srv_a', 'Alpha', true), server('srv_c', 'Gamma', true, false)],
        })),
      });
      const select = await screen.findByLabelText(t.filesDefaultServerLabel);
      await waitFor(() => expect(screen.queryByText(t.loading)).not.toBeInTheDocument());
      fireEvent.mouseDown(select);
      const list = within(await screen.findByRole('listbox'));
      expect(list.getByRole('option', { name: 'Alpha' })).toBeInTheDocument();
      expect(list.queryByRole('option', { name: 'Gamma' })).not.toBeInTheDocument();
    });

    // The stored default stops being eligible in three ways: its agent lacks
    // area_store, it is opted out of files, or the id names no storage server.
    for (const [why, id] of [
      ['its agent lacks area_store', 'srv_c'],
      ['it is opted out of files', 'srv_b'],
      ['the id is unknown', 'srv_gone'],
    ] as const) {
      it(`warns when the stored default is not eligible because ${why}`, async () => {
        const list = vi.fn(async () => ({
          data: [
            server('srv_a', 'Alpha', true),
            server('srv_b', 'Beta', false),
            server('srv_c', 'Gamma', true, false),
          ],
        }));
        setup({ settings: { files_default_storage_server: id }, listStorageServers: list });
        expect(await screen.findByText(t.filesDefaultServerIneligible)).toBeInTheDocument();
      });
    }

    it('links the ineligible-default warning to the select only while it is shown', async () => {
      const list = vi.fn(async () => ({
        data: [server('srv_a', 'Alpha', true), server('srv_c', 'Gamma', true, false)],
      }));
      setup({ settings: { files_default_storage_server: 'srv_c' }, listStorageServers: list });
      await screen.findByText(t.filesDefaultServerIneligible);
      const select = screen.getByLabelText(t.filesDefaultServerLabel);
      expect(select).toHaveAccessibleDescription(
        `${t.filesDefaultServerNote} ${t.filesDefaultServerIneligible}`,
      );
      cleanup();
      setup({ settings: { files_default_storage_server: 'srv_a' } });
      const eligible = await screen.findByLabelText(t.filesDefaultServerLabel);
      await waitFor(() => expect(screen.queryByText(t.loading)).not.toBeInTheDocument());
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(eligible).toHaveAccessibleDescription(t.filesDefaultServerNote);
    });

    it('does not warn when the stored default is eligible or none', async () => {
      setup({ settings: { files_default_storage_server: 'srv_a' } });
      await screen.findByLabelText(t.filesDefaultServerLabel);
      await waitFor(() => expect(screen.queryByText(t.loading)).not.toBeInTheDocument());
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.queryByText(t.filesDefaultServerIneligible)).not.toBeInTheDocument();
      cleanup();
      setup();
      await screen.findByLabelText(t.filesDefaultServerLabel);
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.queryByText(t.filesDefaultServerIneligible)).not.toBeInTheDocument();
    });

    it('saves the three settings with the quota converted from GiB to bytes', async () => {
      const { api, onSaved } = setup();
      fireEvent.click(await screen.findByLabelText(t.filesEnabledLabel));
      fireEvent.mouseDown(screen.getByLabelText(t.filesDefaultServerLabel));
      fireEvent.click(await screen.findByRole('option', { name: 'Alpha' }));
      fireEvent.change(screen.getByLabelText(t.filesUserQuotaLabel), { target: { value: '25' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith({
        files_enabled: true,
        files_default_storage_server: 'srv_a',
        files_user_area_quota_bytes: 25 * GIB,
        files_project_area_quota_bytes: 10 * GIB,
      });
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
    });

    it('sends the stored quota unchanged when the field is untouched', async () => {
      const { api } = setup({ settings: { files_user_area_quota_bytes: 1.5 * GIB } });
      fireEvent.click(await screen.findByLabelText(t.filesEnabledLabel));
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith(
        expect.objectContaining({ files_user_area_quota_bytes: 1.5 * GIB }),
      );
    });

    it('treats 0 as unlimited and refuses an invalid quota', async () => {
      const { api } = setup();
      const field = await screen.findByLabelText(t.filesUserQuotaLabel);
      fireEvent.change(field, { target: { value: '-3' } });
      expect(screen.getByRole('button', { name: t.filesSaveLabel })).toBeDisabled();
      fireEvent.change(field, { target: { value: '0' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith(
        expect.objectContaining({ files_user_area_quota_bytes: 0 }),
      );
    });

    it('saves the project quota separately, 0 as unlimited, and refuses an invalid one', async () => {
      const { api } = setup({ settings: { files_project_area_quota_bytes: 2 * GIB } });
      const field = await screen.findByLabelText(t.filesProjectQuotaLabel);
      expect(field).toHaveValue('2');
      fireEvent.change(field, { target: { value: 'x' } });
      expect(screen.getByRole('button', { name: t.filesSaveLabel })).toBeDisabled();
      fireEvent.change(field, { target: { value: '0' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith(
        expect.objectContaining({
          files_user_area_quota_bytes: 10 * GIB,
          files_project_area_quota_bytes: 0,
        }),
      );
    });

    it('does not read the server list while storage is off, and shows no error', async () => {
      // The route answers 409 storage.module_disabled while storage is off.
      const list = vi.fn(async () => {
        throw new PortalApiError(409, 'storage.module_disabled', 'raw');
      });
      setup({ storageEnabled: false, listStorageServers: list });
      expect(await screen.findByLabelText(t.filesEnabledLabel)).toBeDisabled();
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(list).not.toHaveBeenCalled();
      expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('loads the server list once storage is switched on', async () => {
      const { api, settings, rerender } = setup({ storageEnabled: false });
      await screen.findByLabelText(t.filesEnabledLabel);
      expect(api.listStorageServers).not.toHaveBeenCalled();
      rerender({ ...settings, storage_enabled: true });
      await waitFor(() => expect(api.listStorageServers).toHaveBeenCalledTimes(1));
      fireEvent.mouseDown(screen.getByLabelText(t.filesDefaultServerLabel));
      expect(
        within(await screen.findByRole('listbox')).getByRole('option', { name: 'Alpha' }),
      ).toBeInTheDocument();
    });

    it('does not send an untouched default server, so a stale one cannot block saving', async () => {
      const { api } = setup({
        settings: { files_enabled: true, files_default_storage_server: 'srv_gone' },
      });
      fireEvent.click(await screen.findByLabelText(t.filesEnabledLabel));
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith({
        files_enabled: false,
        files_user_area_quota_bytes: 10 * GIB,
        files_project_area_quota_bytes: 10 * GIB,
      });
    });

    it('shows a localized message for files.default_server_not_allowed', async () => {
      setup({
        update: vi.fn(async () => {
          throw new PortalApiError(400, 'files.default_server_not_allowed', 'raw');
        }),
      });
      fireEvent.click(await screen.findByLabelText(t.filesEnabledLabel));
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      expect(
        await screen.findByText(new RegExp(t.errorFilesDefaultServerNotAllowed)),
      ).toBeInTheDocument();
    });
  });
}
