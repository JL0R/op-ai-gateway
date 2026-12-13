// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, Checkbox, FormControlLabel, Typography } from '@mui/material';
import type { VendorAccount } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { useToast } from './shared/ToastProvider';

/**
 * The owner's allow-overage switch on a GitHub Copilot account: whether the gateway
 * keeps routing to the account after its included credits are used up, where GitHub
 * permits billed overage. Off by default. Offered only to the owner of a Copilot
 * account: the backend refuses every other vendor and caller.
 *
 * When the account's usage snapshot says GitHub does not permit overage, the switch
 * has no effect (the resolver ignores it) and is shown disabled with that reason; a
 * switch already on stays operable so the owner can still turn it off.
 */
export function VendorAccountAllowOveragePanel({
  t,
  api,
  account,
  disabled,
  onChanged,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'setVendorAccountAllowOverage'>;
  account: VendorAccount;
  disabled: boolean;
  onChanged: (updated: VendorAccount) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [busy, setBusy] = useState(false);

  if (!account.is_owner || account.vendor !== 'github_copilot') return null;

  const overageNotPermitted = account.usage?.overage === 'not_permitted';

  async function toggle(enabled: boolean) {
    setBusy(true);
    try {
      const updated = await api.setVendorAccountAllowOverage(account.id, enabled);
      showSuccess(t.vendorAccountAllowOverageSaved);
      onChanged(updated);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel titleId="vendor-account-allow-overage-heading" title={t.vendorAccountAllowOverageTitle}>
      <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 1 }}>
        <FormControlLabel
          control={
            <Checkbox
              checked={account.allow_overage}
              disabled={disabled || busy || (overageNotPermitted && !account.allow_overage)}
              onChange={(e) => void toggle(e.target.checked)}
            />
          }
          label={t.vendorAccountAllowOverageLabel}
        />
        <Typography variant="body2" color="text.secondary">
          {t.vendorAccountAllowOverageHelp}
        </Typography>
        {overageNotPermitted && (
          <Typography variant="body2" color="text.secondary">
            {t.vendorAccountAllowOverageNotPermitted}
          </Typography>
        )}
      </Box>
    </Panel>
  );
}
