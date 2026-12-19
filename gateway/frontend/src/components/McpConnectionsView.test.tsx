// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { McpConnection } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { McpConnectionsView } from './McpConnectionsView';

afterEach(cleanup);

const connection: McpConnection = {
  server_id: 's1',
  slug: 'files',
  name: 'Files',
  fields: [
    { name: 'api_key', label: 'API key', required: true, set: false },
    { name: 'region', label: 'Region', required: false, set: true },
  ],
};

describe.each(['de', 'en'] as const)('McpConnectionsView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(list: McpConnection[]) {
    const api = {
      myMcpConnections: vi.fn(async () => list),
      setMyMcpCredentials: vi.fn(
        async (_id: string, _values: Record<string, string | null>) =>
          ({
            ...connection,
            fields: connection.fields.map((f) => ({ ...f, set: true })),
          }) as McpConnection,
      ),
    };
    render(
      <ToastProvider>
        <McpConnectionsView t={t} api={api as never} />
      </ToastProvider>,
    );
    return api;
  }

  const keyLabel = (set: boolean) =>
    `${t.mcpConnectionRequiredMark ? `API key (${t.mcpConnectionRequiredMark})` : 'API key'} (${set ? t.mcpSecretSet : t.mcpSecretNotSet})`;

  it('shows a loading line until the list has arrived', async () => {
    let release: (list: McpConnection[]) => void = () => {};
    const api = {
      myMcpConnections: vi.fn(() => new Promise<McpConnection[]>((resolve) => (release = resolve))),
      setMyMcpCredentials: vi.fn(),
    };
    render(
      <ToastProvider>
        <McpConnectionsView t={t} api={api as never} />
      </ToastProvider>,
    );
    expect(screen.getByRole('status')).toHaveTextContent(t.loading);
    release([]);
    expect(await screen.findByText(t.mcpConnectionsEmpty)).toBeInTheDocument();
    expect(screen.queryByText(t.loading)).not.toBeInTheDocument();
  });

  it('shows the required-missing state and never a stored value', async () => {
    renderView([connection]);
    expect(await screen.findByTestId('mcp-connection-state-s1')).toHaveTextContent(
      t.mcpConnectionMissing,
    );
    expect((screen.getByLabelText(keyLabel(false)) as HTMLInputElement).value).toBe('');
    const region = screen.getByLabelText(`Region (${t.mcpSecretSet})`) as HTMLInputElement;
    expect(region.value).toBe('');
    expect(region.type).toBe('password');
  });

  it('sends null for unchanged, "" for a clear and the value for a typed field', async () => {
    const api = renderView([connection]);
    fireEvent.change(await screen.findByLabelText(keyLabel(false)), {
      target: { value: 'secret-1' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.mcpSecretClear }));
    fireEvent.click(screen.getByRole('button', { name: t.mcpConnectionSave }));
    await waitFor(() => expect(api.setMyMcpCredentials).toHaveBeenCalledTimes(1));
    expect(api.setMyMcpCredentials).toHaveBeenCalledWith('s1', {
      api_key: 'secret-1',
      region: '',
    });
    // Everything is set afterwards.
    await waitFor(() =>
      expect(screen.getByTestId('mcp-connection-state-s1')).toHaveTextContent(
        t.mcpConnectionComplete,
      ),
    );
  });

  it('sends null for every untouched field', async () => {
    const api = renderView([connection]);
    fireEvent.click(await screen.findByRole('button', { name: t.mcpConnectionSave }));
    await waitFor(() => expect(api.setMyMcpCredentials).toHaveBeenCalledTimes(1));
    expect(api.setMyMcpCredentials).toHaveBeenCalledWith('s1', { api_key: null, region: null });
  });

  it('says so when no server is granted', async () => {
    renderView([]);
    expect(await screen.findByText(t.mcpConnectionsEmpty)).toBeInTheDocument();
  });
});
