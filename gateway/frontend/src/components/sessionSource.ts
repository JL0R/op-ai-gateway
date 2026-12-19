// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { SESSION_SOURCE_MCP } from '../api';
import type { Translation } from './shared/types';

/** The label of a usage row's session source: the wire value, except for the one source with a name of its own. */
export function sessionSourceLabel(source: string | undefined, t: Translation): string {
  if (source === SESSION_SOURCE_MCP) return t.activitySourceMcp;
  return source || '?';
}
