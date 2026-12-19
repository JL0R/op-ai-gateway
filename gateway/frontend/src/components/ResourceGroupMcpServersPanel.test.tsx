// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type ResourceGroup } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { ResourceGroupMcpServersPanel } from './ResourceGroupMcpServersPanel';

afterEach(cleanup);

const group = (ids: string[]): ResourceGroup => ({
  id: 'g1',
  name: 'Team',
  status: 'active',
  system_group: { id: 'sg', name: 'SG' },
  admin_groups: [],
  servers: [],
  container_ids: [],
  mcp_server_ids: ids,
  vendor_accounts: [],
});

const ref = (id: string, slug: string, name: string) => ({
  id,
  slug,
  name,
  kind: 'builtin_web_search',
  approval: 'auto',
});

describe.each(['de', 'en'] as const)('ResourceGroupMcpServersPanel [%s]', (locale) => {
  const t = messages[locale];

  function setup(linked: string[], opts: { candidates?: boolean; fail?: boolean } = {}) {
    const api = {
      ...(opts.candidates === false
        ? {}
        : {
            resourceGroupMcpServerCandidates: vi.fn(async (_id: string) => [
              ref('m1', 'web', 'Web'),
              ref('m2', 'img', 'Images'),
            ]),
          }),
      setResourceGroupMcpServers: vi.fn(async (_id: string, ids: string[]) => {
        if (opts.fail) throw new PortalApiError(403, 'portal.principal_forbidden', 'no');
        return group(ids);
      }),
    };
    const onSaved = vi.fn();
    render(
      <ToastProvider>
        <ResourceGroupMcpServersPanel t={t} api={api} group={group(linked)} onSaved={onSaved} />
      </ToastProvider>,
    );
    return { api, onSaved };
  }

  it('links a server from the candidates and saves the full set', async () => {
    const { api, onSaved } = setup(['m1']);
    expect(await screen.findByText('Web (web)')).toBeInTheDocument();
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.resourceGroupMcpServersLabel }));
    fireEvent.click(await screen.findByRole('option', { name: 'Images (img)' }));
    fireEvent.click(screen.getByRole('button', { name: t.resourceGroupMcpServersSave }));
    await waitFor(() =>
      expect(api.setResourceGroupMcpServers).toHaveBeenCalledWith('g1', ['m1', 'm2']),
    );
    expect(await screen.findByText(t.resourceGroupMcpServersSaved)).toBeInTheDocument();
    expect(onSaved).toHaveBeenCalled();
  });

  it('keeps a link it cannot resolve in the selection by id', async () => {
    const { api } = setup(['m9'], { candidates: false });
    expect(await screen.findByText('m9')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.resourceGroupMcpServersSave }));
    await waitFor(() => expect(api.setResourceGroupMcpServers).toHaveBeenCalledWith('g1', ['m9']));
  });

  it('shows the empty note and a rejected save as a toast', async () => {
    const { api } = setup([], { fail: true });
    expect(screen.getByText(t.resourceGroupMcpServersEmpty)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.resourceGroupMcpServersSave }));
    await waitFor(() => expect(api.setResourceGroupMcpServers).toHaveBeenCalled());
    expect(await screen.findByText(/portal\.principal_forbidden/)).toBeInTheDocument();
  });
});
