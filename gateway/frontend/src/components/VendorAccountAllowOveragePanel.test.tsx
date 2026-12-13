// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountAllowOveragePanel } from './VendorAccountAllowOveragePanel';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import { PortalApiError } from '../api';
import type { VendorAccount } from '../api';
import type { PortalApi } from './shared/types';

afterEach(cleanup);

function makeAccount(overrides: Partial<VendorAccount> = {}): VendorAccount {
  return {
    id: 'va_cp',
    vendor: 'github_copilot',
    auth_type: 'subscription',
    name: 'My Copilot',
    status: 'active',
    model_prefix: '',
    base_url: '',
    api_key_set: false,
    subscription_connected: true,
    models: [],
    created_at: '2026-12-01T12:00:00Z',
    updated_at: '2026-12-01T12:00:00Z',
    share_level: 'none',
    admin_groups: [],
    system_group_id: '',
    system_group_name: '',
    is_owner: true,
    shared_by: '',
    share_usage_with_members: false,
    decision_emulation: false,
    allow_overage: false,
    ...overrides,
  };
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderPanel(
    account: VendorAccount,
    setVendorAccountAllowOverage: PortalApi['setVendorAccountAllowOverage'] = async (
      _id,
      enabled,
    ) => ({ ...account, allow_overage: enabled }),
    disabled = false,
  ) {
    const api = {
      setVendorAccountAllowOverage: vi.fn<PortalApi['setVendorAccountAllowOverage']>(
        setVendorAccountAllowOverage,
      ),
    };
    const onChanged = vi.fn();
    render(
      <ToastProvider>
        <VendorAccountAllowOveragePanel
          t={t}
          api={api}
          account={account}
          disabled={disabled}
          onChanged={onChanged}
        />
      </ToastProvider>,
    );
    return { api, onChanged };
  }

  const box = () => screen.queryByRole('checkbox', { name: t.vendorAccountAllowOverageLabel });

  describe(`VendorAccountAllowOveragePanel [${locale}]`, () => {
    it('shows the owner an unchecked box with its help text by default', () => {
      renderPanel(makeAccount());

      expect(box()).not.toBeChecked();
      expect(screen.getByText(t.vendorAccountAllowOverageTitle)).toBeInTheDocument();
      expect(screen.getByText(t.vendorAccountAllowOverageHelp)).toBeInTheDocument();
    });

    it('calls the API with the new value and hands the answered account on', async () => {
      const { api, onChanged } = renderPanel(makeAccount());

      fireEvent.click(box()!);

      await waitFor(() =>
        expect(api.setVendorAccountAllowOverage).toHaveBeenCalledWith('va_cp', true),
      );
      await waitFor(() =>
        expect(onChanged).toHaveBeenCalledWith(expect.objectContaining({ allow_overage: true })),
      );
      expect(await screen.findByText(t.vendorAccountAllowOverageSaved)).toBeInTheDocument();
    });

    it('turns a stored switch off again', async () => {
      const { api } = renderPanel(makeAccount({ allow_overage: true }));
      expect(box()).toBeChecked();

      fireEvent.click(box()!);

      await waitFor(() =>
        expect(api.setVendorAccountAllowOverage).toHaveBeenCalledWith('va_cp', false),
      );
    });

    it('renders nothing for a non-owner or a non-Copilot account', () => {
      renderPanel(makeAccount({ is_owner: false }));
      expect(box()).toBeNull();
      cleanup();
      renderPanel(makeAccount({ vendor: 'openai' }));
      expect(box()).toBeNull();
    });

    it('is disabled while the parent is busy', () => {
      renderPanel(makeAccount(), undefined, true);
      expect(box()).toBeDisabled();
    });

    it('shows a refusal as the localized toast and leaves the account unchanged', async () => {
      const { onChanged } = renderPanel(makeAccount(), async () => {
        throw new PortalApiError(
          409,
          'vendor_account.allow_overage_unsupported',
          'raw server text',
        );
      });

      fireEvent.click(box()!);

      expect(
        await screen.findByText(
          `vendor_account.allow_overage_unsupported: ${t.errorVendorAccountAllowOverageUnsupported}`,
        ),
      ).toBeInTheDocument();
      expect(onChanged).not.toHaveBeenCalled();
    });
  });
}
