// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { ModelOption } from '../api';

export type McpImageWarningCode =
  'mcp.image_model_unknown' | 'mcp.image_model_not_image' | 'mcp.default_model_no_edit';

export type McpImageWarning = { code: McpImageWarningCode; model: string };

// The portal twin of the backend's imageModelWarnings
// (internal/portal/service_mcp_image_warnings.go): the models in their stored
// order, then the default; each id is checked once. A missing or empty listing
// (also a failed read) yields no warnings.
export function mcpImageWarnings(
  models: string[],
  defaultModel: string,
  listing: ModelOption[] | null,
): McpImageWarning[] {
  if (!listing || listing.length === 0) return [];
  const byId = new Map<string, ModelOption>();
  for (const m of listing) byId.set(m.id, m);
  const out: McpImageWarning[] = [];
  const seen = new Set<string>();
  const check = (raw: string) => {
    const id = raw.trim();
    if (id === '' || seen.has(id)) return;
    seen.add(id);
    const m = byId.get(id);
    if (!m) out.push({ code: 'mcp.image_model_unknown', model: id });
    else if (!m.image) out.push({ code: 'mcp.image_model_not_image', model: id });
  };
  for (const id of models) check(id);
  check(defaultModel);
  const def = byId.get(defaultModel.trim());
  if (def?.image && !def.image_edit) {
    out.push({ code: 'mcp.default_model_no_edit', model: def.id });
  }
  return out;
}
