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
  'updateSystemSettings' | 'listStorageServers' | 'listAdminAreas' | 'setAdminAreaQuota'
>;

const GIB = 2 ** 30;

function server(id: string, name: string, filesAllowed: boolean): PortalServer {
  return { id, name, files_allowed: filesAllowed } as unknown as PortalServer;
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(
    opts: {
      storageEnabled?: boolean;
      settings?: Partial<SystemSettings>;
      update?: Api['updateSystemSettings'];
    } = {},
  ) {
    const settings = {
      files_enabled: false,
      files_default_storage_server: '',
      files_user_area_quota_bytes: 10 * GIB,
      ...opts.settings,
    } as SystemSettings;
    const api: Api = {
      updateSystemSettings: opts.update ?? vi.fn(async () => settings),
      listStorageServers: vi.fn(async () => ({
        data: [server('srv_a', 'Alpha', true), server('srv_b', 'Beta', false)],
      })),
      listAdminAreas: vi.fn(async () => ({ data: [] })),
      setAdminAreaQuota: vi.fn(async () => undefined),
    };
    const onSaved = vi.fn();
    render(
      <ToastProvider>
        <FilesSettingsSection
          t={t}
          api={api}
          settings={settings}
          storageEnabled={opts.storageEnabled ?? true}
          onSaved={onSaved}
        />
      </ToastProvider>,
    );
    return { api, onSaved };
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

    it('saves the three settings with the quota converted from GiB to bytes', async () => {
      const { api, onSaved } = setup();
      fireEvent.click(await screen.findByLabelText(t.filesEnabledLabel));
      fireEvent.mouseDown(screen.getByLabelText(t.filesDefaultServerLabel));
      fireEvent.click(await screen.findByRole('option', { name: 'Alpha' }));
      fireEvent.change(screen.getByLabelText(t.filesQuotaLabel), { target: { value: '25' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith({
        files_enabled: true,
        files_default_storage_server: 'srv_a',
        files_user_area_quota_bytes: 25 * GIB,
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
      const field = await screen.findByLabelText(t.filesQuotaLabel);
      fireEvent.change(field, { target: { value: '-3' } });
      expect(screen.getByRole('button', { name: t.filesSaveLabel })).toBeDisabled();
      fireEvent.change(field, { target: { value: '0' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesSaveLabel }));
      await waitFor(() => expect(api.updateSystemSettings).toHaveBeenCalled());
      expect(api.updateSystemSettings).toHaveBeenCalledWith(
        expect.objectContaining({ files_user_area_quota_bytes: 0 }),
      );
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
