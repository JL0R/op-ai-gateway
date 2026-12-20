// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import type { McpCall } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { McpCallsTable } from './McpCallsTable';

afterEach(cleanup);

const call = (over: Partial<McpCall>): McpCall => ({
  id: 'c1',
  at: '2026-12-19T10:00:00Z',
  server_id: 'm1',
  server_slug: 'websearch',
  tool: 'web_search',
  user_id: 'u1',
  service_id: '',
  token_id: 't1',
  project_id: '',
  endpoint: 'aggregate',
  duration_ms: 123,
  outcome: 'ok',
  error_code: '',
  client_name: 'claude-code',
  client_version: '2.0',
  oauth_client_id: '',
  ...over,
});

describe.each(['de', 'en'] as const)('McpCallsTable [%s]', (locale) => {
  const t = messages[locale];
  const wrap = (load: () => Promise<McpCall[]>) =>
    render(
      <ToastProvider>
        <McpCallsTable t={t} load={load} storageKey="op.test" />
      </ToastProvider>,
    );

  it('shows the calls with a translated outcome', async () => {
    const rows = [
      call({}),
      call({ id: 'c2', outcome: 'rate_limited', error_code: 'rate_limited', tool: 'web_fetch' }),
    ];
    wrap(async () => rows);
    expect(await screen.findByText('web_fetch')).toBeInTheDocument();
    expect(screen.getByText(t.mcpOutcomeOk)).toBeInTheDocument();
    expect(screen.getByText(t.mcpOutcomeRateLimited)).toBeInTheDocument();
    expect(screen.getAllByText('claude-code 2.0')).toHaveLength(2);
  });

  it('shows the empty state', async () => {
    wrap(async () => []);
    expect(await screen.findByText(t.mcpCallsEmpty)).toBeInTheDocument();
  });
});
