// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { McpServerRef } from '../../api';
import type { MessageKey, Translation } from './types';

// Display name of a server kind; an unknown kind shows as it came.
const kindKeys: Record<string, MessageKey> = {
  builtin_web_search: 'mcpKindWebSearch',
  builtin_images: 'mcpKindImages',
  builtin_files: 'mcpKindFiles',
  container: 'mcpKindContainer',
};

export function mcpKindLabel(t: Translation, kind: string): string {
  const key = kindKeys[kind];
  return key ? t[key] : kind;
}

// The outcome of a recorded call (mcpgw.Outcome*).
const outcomeKeys: Record<string, MessageKey> = {
  ok: 'mcpOutcomeOk',
  tool_error: 'mcpOutcomeToolError',
  refused: 'mcpOutcomeRefused',
  rate_limited: 'mcpOutcomeRateLimited',
  upstream_error: 'mcpOutcomeUpstreamError',
};

export function mcpOutcomeLabel(t: Translation, outcome: string): string {
  const key = outcomeKeys[outcome];
  return key ? t[key] : outcome;
}

// The error_code of a failed test (websearch.ErrorCode).
const testErrorKeys: Record<string, MessageKey> = {
  provider_unavailable: 'mcpTestErrorProviderUnavailable',
  provider_auth_failed: 'mcpTestErrorProviderAuthFailed',
  provider_rate_limited: 'mcpTestErrorProviderRateLimited',
  provider_blocked: 'mcpTestErrorProviderBlocked',
};

export function mcpTestErrorLabel(t: Translation, code: string | undefined): string {
  const key = code ? testErrorKeys[code] : undefined;
  return key ? t[key] : t.mcpTestErrorUnknown(code ?? '');
}

// "Name (slug)" of a server reference, the label of every picker.
export function mcpServerOptionLabel(server: Pick<McpServerRef, 'name' | 'slug'>): string {
  return server.name === server.slug ? server.name : `${server.name} (${server.slug})`;
}
