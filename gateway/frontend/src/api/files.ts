// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The file-area routes: the files module probe, the caller's own areas and the
// admin list with quota editing. Mirrors the DTOs in portal (MyAreaDTO,
// AdminFileAreaDTO); open enums are typed as string on purpose.

import { type Fetcher, request, requestNoContent } from './transport';

// One of the caller's live file areas. quota_bytes 0 is unlimited.
export interface MyArea {
  id: string;
  root: string;
  scope: string;
  scope_ref: string;
  used_bytes: number;
  quota_bytes: number;
}

// One area as the admin list shows it: owners, servers and sizes only. It carries
// no group or chat title and no file name. quota_bytes 0 is unlimited.
export interface AdminFileArea {
  id: string;
  owner_kind: string;
  owner_id: string;
  owner_name: string;
  scope: string;
  storage_server_id: string;
  storage_server_name: string;
  used_bytes: number;
  quota_bytes: number;
  usage_at?: string;
  deleted_at?: string;
}

export function filesApi(fetcher: Fetcher) {
  return {
    // The EFFECTIVE files switch (the sub-switch AND storage); readable by every
    // gateway:use caller even while the module is off.
    getFilesEnabled: () =>
      request<{ files_enabled: boolean }>(fetcher, '/api/portal/files/enabled'),
    listMyAreas: () => request<{ data: MyArea[] }>(fetcher, '/api/portal/files/areas'),
    // Admin scope, not gated on the module: soft-deleted areas are included.
    listAdminAreas: () => request<{ data: AdminFileArea[] }>(fetcher, '/api/admin/files/areas'),
    // 0 is unlimited; a negative value is 400 files.quota_invalid.
    setAdminAreaQuota: (id: string, quotaBytes: number) =>
      requestNoContent(fetcher, `/api/admin/files/areas/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: { quota_bytes: quotaBytes },
      }),
  };
}
