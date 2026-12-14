// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

// The storage module probe (GET /api/portal/storage/enabled), readable by every
// gateway:use caller. storage_enabled is the system switch; mirror_enabled is the
// EFFECTIVE mirror state (storage AND the mirror sub-switch), so a caller never has
// to combine the two. A backend read error answers both false.
export interface StorageModuleState {
  storage_enabled: boolean;
  mirror_enabled: boolean;
}

export function storageModuleApi(fetcher: Fetcher) {
  return {
    storageModuleEnabled: () => request<StorageModuleState>(fetcher, '/api/portal/storage/enabled'),
  };
}
