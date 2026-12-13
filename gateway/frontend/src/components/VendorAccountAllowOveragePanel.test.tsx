// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountAllowOveragePanel } from './VendorAccountAllowOveragePanel';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import { PortalApiError } from '../api';
import type { VendorAccount, VendorAccountUsage } from '../api';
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

function makeUsage(overage: string): VendorAccountUsage {
  return {
    five_hour_pct: -1,
    five_hour_reset_at: null,
    weekly_pct: -1,
    weekly_reset_at: null,
    credit_balance: '',
    spend_unit: 'credits',
    spend_limit: '300',
    spend_used: '120',
    spend_remaining: '180',
    spend_used_pct: 40,
    spend_reset_at: '2027-01-01T00:00:00Z',
    credit_status: '',
    overage,
    overage_used: '0',
    updated_at: '2026-12-13T08:00:00Z',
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

    it('is disabled with the reason when GitHub does not permit overage', () => {
      renderPanel(makeAccount({ usage: makeUsage('not_permitted') }));

      expect(box()).toBeDisabled();
      expect(box()).not.toBeChecked();
      expect(screen.getByText(t.vendorAccountAllowOverageNotPermitted)).toBeInTheDocument();
    });

    it('still lets the owner turn a stored switch off when GitHub does not permit overage', async () => {
      const { api } = renderPanel(
        makeAccount({ allow_overage: true, usage: makeUsage('not_permitted') }),
      );
      expect(box()).toBeEnabled();
      expect(screen.getByText(t.vendorAccountAllowOverageNotPermitted)).toBeInTheDocument();

      fireEvent.click(box()!);

      await waitFor(() =>
        expect(api.setVendorAccountAllowOverage).toHaveBeenCalledWith('va_cp', false),
      );
    });

    it('stays enabled without the reason when overage is permitted or unknown', () => {
      for (const usage of [makeUsage('permitted'), makeUsage(''), undefined]) {
        renderPanel(makeAccount({ usage }));
        expect(box()).toBeEnabled();
        expect(screen.queryByText(t.vendorAccountAllowOverageNotPermitted)).toBeNull();
        cleanup();
      }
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
