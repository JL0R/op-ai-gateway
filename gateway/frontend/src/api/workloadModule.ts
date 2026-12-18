// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

// The workload module probe (GET /api/portal/workload/enabled), readable by every
// gateway:use caller. enabled is the system switch workload_enabled.
export interface WorkloadModuleState {
  enabled: boolean;
}

export function workloadModuleApi(fetcher: Fetcher) {
  return {
    workloadModuleEnabled: () =>
      request<WorkloadModuleState>(fetcher, '/api/portal/workload/enabled'),
  };
}
