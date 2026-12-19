// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { McpServer, ResourceGroup } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { McpServerResourceGroupsSection } from './McpServerResourceGroupsSection';

afterEach(cleanup);

const group = (id: string, name: string): ResourceGroup => ({
  id,
  name,
  status: 'active',
  system_group: { id: 'sg', name: 'SG' },
  admin_groups: [],
  servers: [],
  container_ids: [],
  mcp_server_ids: [],
  vendor_accounts: [],
});

describe.each(['de', 'en'] as const)('McpServerResourceGroupsSection [%s]', (locale) => {
  const t = messages[locale];

  it('links a resource group and saves the full set', async () => {
    const server = { id: 'm1', resource_group_ids: ['g1'] } as McpServer;
    const api = {
      resourceGroups: vi.fn(async () => ({ data: [group('g1', 'Team A'), group('g2', 'Team B')] })),
      setMcpServerResourceGroups: vi.fn(async (_id: string, ids: string[]) => ({
        ...server,
        resource_group_ids: ids,
      })),
    };
    render(
      <ToastProvider>
        <McpServerResourceGroupsSection t={t} api={api} server={server} />
      </ToastProvider>,
    );
    expect(await screen.findByText('Team A')).toBeInTheDocument();
    fireEvent.mouseDown(
      await screen.findByRole('combobox', { name: t.mcpServerResourceGroupsLabel }),
    );
    fireEvent.click(await screen.findByRole('option', { name: 'Team B' }));
    fireEvent.click(screen.getByRole('button', { name: t.mcpServerResourceGroupsSave }));
    await waitFor(() =>
      expect(api.setMcpServerResourceGroups).toHaveBeenCalledWith('m1', ['g1', 'g2']),
    );
    expect(await screen.findByText(t.mcpServerResourceGroupsSaved)).toBeInTheDocument();
  });
});
