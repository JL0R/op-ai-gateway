// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { McpServerRef, PortalService, ServiceTokenDTO } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { ServiceTokensSection } from './ServiceTokensSection';

afterEach(cleanup);

const ref = (id: string, slug: string, name: string): McpServerRef => ({
  id,
  slug,
  name,
  kind: 'builtin_web_search',
  approval: 'auto',
});

const stored = {
  id: 'tok1',
  service_id: 'svc1',
  name: 'Svc token',
  secret_prefix: 'svctok_a',
  status: 'active',
  scopes: ['llm:invoke'],
  expires_at: null,
  last_used_at: null,
  created_at: '2026-12-19T00:00:00Z',
  model_override: '',
  log_communication: false,
  secret: false,
  mcp_access: 'selected',
  mcp_server_ids: ['m1'],
  mcp_effective_servers: [ref('m1', 'web', 'Web')],
} as ServiceTokenDTO;

describe.each(['de', 'en'] as const)('ServiceTokensSection MCP access [%s]', (locale) => {
  const t = messages[locale];

  function setup(mcpEnabled: boolean) {
    const api = {
      serviceTokens: vi.fn(async () => ({ data: [stored] })),
      createServiceToken: vi.fn(),
      deleteServiceToken: vi.fn(),
      rotateServiceToken: vi.fn(),
      updateServiceToken: vi.fn(async (_s: string, _t: string, body: object) => ({
        ...stored,
        ...body,
      })),
      modelServers: vi.fn(async () => []),
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      serviceMcpServers: vi.fn(async (_id: string) => [
        ref('m1', 'web', 'Web'),
        ref('m2', 'img', 'Images'),
      ]),
      tokenMcpCalls: vi.fn(async () => []),
    };
    render(
      <ToastProvider>
        <ServiceTokensSection
          t={t}
          api={api as never}
          service={{ id: 'svc1' } as PortalService}
          models={[]}
          mcpEnabled={mcpEnabled}
        />
      </ToastProvider>,
    );
    return api;
  }

  it('edits the access against the service grant and sends it', async () => {
    const api = setup(true);
    await screen.findByText('Svc token');
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    const dialog = within(screen.getByRole('dialog'));
    await waitFor(() => expect(api.serviceMcpServers).toHaveBeenCalledWith('svc1'));
    fireEvent.mouseDown(await dialog.findByRole('combobox', { name: t.tokenMcpServersLabel }));
    fireEvent.click(await screen.findByRole('option', { name: 'Images (img)' }));
    fireEvent.click(dialog.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateServiceToken).toHaveBeenCalledTimes(1));
    expect(api.updateServiceToken.mock.calls[0][2]).toMatchObject({
      mcp_access: 'selected',
      mcp_server_ids: ['m1', 'm2'],
    });
  });

  it('sets the hosted web search server from the service grant and sends it', async () => {
    const api = setup(true);
    await screen.findByText('Svc token');
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    const dialog = within(screen.getByRole('dialog'));
    fireEvent.mouseDown(await dialog.findByLabelText(t.tokenHostedWebSearchLabel));
    fireEvent.click(await screen.findByRole('option', { name: 'Images (img)' }));
    fireEvent.click(dialog.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateServiceToken).toHaveBeenCalledTimes(1));
    expect(api.updateServiceToken.mock.calls[0][2]).toMatchObject({
      hosted_web_search_server_id: 'm2',
    });
  });

  it('shows no field and sends no MCP fields while the module is off', async () => {
    const api = setup(false);
    await screen.findByText('Svc token');
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    const dialog = within(screen.getByRole('dialog'));
    expect(dialog.queryByLabelText(t.tokenMcpAccessLabel)).not.toBeInTheDocument();
    fireEvent.click(dialog.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateServiceToken).toHaveBeenCalledTimes(1));
    expect(api.updateServiceToken.mock.calls[0][2]).not.toHaveProperty('mcp_access');
    expect(api.serviceMcpServers).not.toHaveBeenCalled();
  });
});
