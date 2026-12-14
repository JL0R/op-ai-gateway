// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { GatewayClient } from './gatewayClient';

/**
 * Returns a reporter that passes the client's warnings to `sink` only when
 * the set of fallback rows differs from the last report, so a periodic
 * refresh does not repeat the same warning.
 */
export function createWarningReporter(sink: (message: string) => void) {
  let last: string | undefined;
  return (client: Pick<GatewayClient, 'warnings' | 'fallbackIds'>): void => {
    const key = [...client.fallbackIds].sort().join('\n');
    if (key === last) return;
    last = key;
    for (const w of client.warnings) sink(w);
  };
}
