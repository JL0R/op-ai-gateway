// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { PortalApiError } from '../../api';

// Whether err is the 409 an agents route answers while the module is off.
export function isAgentsModuleDisabled(err: unknown): boolean {
  return err instanceof PortalApiError && err.code === 'agents.module_disabled';
}
