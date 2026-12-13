// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Alert, AlertTitle } from '@mui/material';
import type { Translation } from './shared/types';

/**
 * The experimental / terms-of-service warning for GitHub Copilot accounts: shown in
 * the create form once Copilot is picked and on the account's detail view. The
 * gateway talks to GitHub's internal Copilot API the way VS Code does, which can
 * break or violate GitHub's terms; the seat is personal and never shared.
 */
export function VendorCopilotNotice({ t }: Readonly<{ t: Translation }>) {
  return (
    <Alert severity="warning" role="note" sx={{ mb: 2.25 }}>
      <AlertTitle>{t.vendorCopilotNoticeTitle}</AlertTitle>
      {t.vendorCopilotNoticeBody}
    </Alert>
  );
}
