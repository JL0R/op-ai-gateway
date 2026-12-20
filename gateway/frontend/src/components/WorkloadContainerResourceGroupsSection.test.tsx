// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ResourceGroup, WorkloadContainer } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { WorkloadContainerResourceGroupsSection } from './WorkloadContainerResourceGroupsSection';

afterEach(cleanup);

function group(id: string, name: string): ResourceGroup {
  return {
    id,
    name,
    status: 'active',
    system_group: { id: 'sg', name: 'SG' },
    admin_groups: [],
    servers: [],
    container_ids: [],
    mcp_server_ids: [],
    vendor_accounts: [],
  };
}

describe.each(['de', 'en'] as const)('WorkloadContainerResourceGroupsSection [%s]', (locale) => {
  const t = messages[locale];

  function setup(linked: string[], over: Partial<WorkloadContainer> = {}) {
    const container = { id: 'c1', resource_group_ids: linked, ...over } as WorkloadContainer;
    const api = {
      resourceGroups: vi.fn(async () => ({ data: [group('g1', 'Team A'), group('g2', 'Team B')] })),
      setWorkloadContainerResourceGroups: vi.fn(async (_id: string, ids: string[]) => ({
        ...container,
        resource_group_ids: ids,
      })),
    };
    render(
      <ToastProvider>
        <WorkloadContainerResourceGroupsSection t={t} api={api} container={container} />
      </ToastProvider>,
    );
    return api;
  }

  async function openList() {
    fireEvent.mouseDown(
      await screen.findByRole('combobox', { name: t.workloadContainerResourceGroupsLabel }),
    );
  }

  it('links and unlinks a resource group', async () => {
    const api = setup(['g1']);
    expect(await screen.findByText('Team A')).toBeInTheDocument();
    await openList();
    fireEvent.click(await screen.findByRole('option', { name: 'Team B' }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerResourceGroupsSave }));
    await waitFor(() =>
      expect(api.setWorkloadContainerResourceGroups).toHaveBeenLastCalledWith('c1', ['g1', 'g2']),
    );
    expect(await screen.findByText(t.workloadContainerResourceGroupsSaved)).toBeInTheDocument();

    // Unlink Team A through its chip.
    const chip = screen.getByText('Team A').closest('.MuiChip-root') as HTMLElement;
    fireEvent.click(chip.querySelector('.MuiChip-deleteIcon') as Element);
    fireEvent.click(screen.getByRole('button', { name: t.workloadContainerResourceGroupsSave }));
    await waitFor(() =>
      expect(api.setWorkloadContainerResourceGroups).toHaveBeenLastCalledWith('c1', ['g2']),
    );
  });

  it('shows an MCP container a note instead of the editor', async () => {
    const api = setup([], { workload_type: 'mcp' });
    expect(await screen.findByText(t.workloadContainerResourceGroupsMcpNote)).toBeInTheDocument();
    expect(
      screen.queryByRole('combobox', { name: t.workloadContainerResourceGroupsLabel }),
    ).not.toBeInTheDocument();
    expect(api.resourceGroups).not.toHaveBeenCalled();
  });
});
