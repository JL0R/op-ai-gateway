// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { PortalApiError } from '../../api';
import { messages } from '../../i18n';
import { errorLabelByCode, formatPortalError } from './format';

// Every error code the agent template, vault and session routes can answer.
const codes = [
  'agents.not_found',
  'agents.own_not_allowed',
  'agents.personal_not_linkable',
  'agents.slug_invalid',
  'agents.slug_taken',
  'agents.repo_url_invalid',
  'agents.repo_hosts_invalid',
  'agents.max_sessions_invalid',
  'agents.timeout_invalid',
  'agents.approval_invalid',
  'agents.sync_invalid',
  'agents.field_invalid',
  'agents.template_not_usable',
  'agents.agent_unsupported',
  'agents.module_disabled',
  'agents.session_not_found',
  'agents.key_required',
  'agents.hub_unavailable',
  'agents.request_failed',
  'portal.agent_session_ended',
  'container.agent_not_linkable',
  'container.agent_mode_invalid',
  'vault.not_found',
  'vault.key_required',
  'vault.name_invalid',
  'vault.name_taken',
  'vault.name_ambiguous',
  'vault.kind_invalid',
  'vault.host_invalid',
  'vault.base_url_invalid',
  'vault.field_invalid',
  'vault.release_env_invalid',
  'vault.release_required',
  'vault.private_address_admin_only',
  'vault.value_too_large',
  'vault.value_required',
  'vault.entry_not_usable',
  'vault.request_failed',
];

describe.each(['de', 'en'] as const)('agent and vault error codes [%s]', (locale) => {
  const t = messages[locale];
  it('has a translated message for every code', () => {
    for (const code of codes) {
      const key = errorLabelByCode[code];
      expect(key, code).toBeDefined();
      const out = formatPortalError(new PortalApiError(400, code, 'raw english'), t);
      expect(out, code).toBe(`${code}: ${t[key!]}`);
      expect(out).not.toContain('raw english');
    }
  });
});
