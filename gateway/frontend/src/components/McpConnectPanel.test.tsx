// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { messages } from '../i18n';
import { McpConnectPanel } from './McpConnectPanel';

afterEach(cleanup);

const manifest = (gateway_url: string) => ({
  version: '',
  go_version: '',
  built_at: '',
  binaries: [],
  gateway_url,
});

describe.each(['de', 'en'] as const)('McpConnectPanel [%s]', (locale) => {
  const t = messages[locale];

  function setup(gatewayUrl: string | null) {
    const api = {
      connectBinaries: vi.fn(async () => {
        if (gatewayUrl === null) throw new Error('down');
        return manifest(gatewayUrl);
      }),
    };
    const servers = [
      { id: 'm1', slug: 'websearch', name: 'Web', kind: 'builtin_web_search', approval: 'auto' },
    ];
    render(<McpConnectPanel t={t} api={api} servers={servers} />);
    return api;
  }

  it('builds the snippets from the manifest gateway url', async () => {
    setup('https://gw.example');
    await waitFor(() =>
      expect(screen.getByTestId('mcp-connect-claude-cli')).toHaveTextContent(
        'claude mcp add --transport http op-gateway https://gw.example/mcp',
      ),
    );
    expect(screen.getByTestId('mcp-connect-codex')).toHaveTextContent('bearer_token_env_var');
    expect(screen.getByTestId('mcp-connect-vscode')).toHaveTextContent('${input:op-gateway-token}');
    expect(screen.getByTestId('mcp-connect-cursor')).toHaveTextContent('${env:OP_GATEWAY_TOKEN}');
  });

  it('falls back to the page origin without a gateway url', async () => {
    const api = setup('');
    await waitFor(() => expect(api.connectBinaries).toHaveBeenCalled());
    expect(screen.getByTestId('mcp-connect-claude-json')).toHaveTextContent(
      `"url":"${window.location.origin}/mcp"`,
    );
  });

  it('falls back to the page origin when the manifest fails', async () => {
    const api = setup(null);
    await waitFor(() => expect(api.connectBinaries).toHaveBeenCalled());
    expect(screen.getByTestId('mcp-connect-claude-cli')).toHaveTextContent(
      `${window.location.origin}/mcp`,
    );
  });

  it('switches every URL to one of the effective servers through the endpoint dropdown', async () => {
    setup('https://gw.example');
    fireEvent.mouseDown(await screen.findByLabelText(t.mcpConnectEndpointLabel));
    fireEvent.click(await screen.findByRole('option', { name: /Web \(websearch\)/ }));
    await waitFor(() =>
      expect(screen.getByTestId('mcp-connect-claude-cli')).toHaveTextContent(
        'op-gateway-websearch https://gw.example/mcp/websearch',
      ),
    );
    expect(screen.getByTestId('mcp-connect-codex')).toHaveTextContent(
      'url = "https://gw.example/mcp/websearch"',
    );
  });
});
