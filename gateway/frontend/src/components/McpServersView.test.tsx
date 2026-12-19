// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type McpServer, type McpServerRequest } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { McpServersView } from './McpServersView';

afterEach(cleanup);

function makeServer(over: Partial<McpServer> = {}): McpServer {
  return {
    id: 'm1',
    slug: 'web',
    name: 'Search A',
    description: '',
    kind: 'builtin_web_search',
    enabled: true,
    settings: {
      provider: 'brave',
      searxng_url: '',
      filter_mode: 'blocklist',
      domains: ['bad.example'],
      max_results: 8,
      fetch_max_bytes: 5242880,
      calls_per_minute: 30,
      approval: 'auto',
      brave_api_key_set: true,
      searxng_auth_header_set: false,
    },
    resource_group_ids: ['g1'],
    created_at: '2026-12-19T00:00:00Z',
    updated_at: '2026-12-19T00:00:00Z',
    ...over,
  };
}

describe.each(['de', 'en'] as const)('McpServersView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(
    servers: McpServer[],
    opts: {
      test?: () => Promise<{ ok: boolean; error_code?: string }>;
      create?: (body: McpServerRequest) => Promise<McpServer>;
    } = {},
  ) {
    let current = servers;
    const api = {
      listMcpServers: vi.fn(async () => current),
      createMcpServer: vi.fn(
        opts.create ??
          (async (body: McpServerRequest) => {
            const created = makeServer({
              id: 'new-id',
              slug: body.slug ?? '',
              kind: body.kind ?? 'builtin_web_search',
              resource_group_ids: [],
            });
            current = [...current, created];
            return created;
          }),
      ),
      updateMcpServer: vi.fn(async (id: string, _body: McpServerRequest) => makeServer({ id })),
      deleteMcpServer: vi.fn(async (_id: string) => {}),
      testMcpServer: vi.fn(opts.test ?? (async () => ({ ok: true }))),
      mcpServerCalls: vi.fn(async (_id: string) => []),
      resourceGroups: vi.fn(async () => ({ data: [] })),
      setMcpServerResourceGroups: vi.fn(async (id: string, ids: string[]) =>
        makeServer({ id, resource_group_ids: ids }),
      ),
    };
    render(
      <ToastProvider>
        <McpServersView t={t} api={api as never} />
      </ToastProvider>,
    );
    return api;
  }

  async function clickRowAction(name: string) {
    // Three actions or fewer show as inline icon buttons.
    fireEvent.click(await screen.findByRole('button', { name }));
  }

  const field = (label: string) => screen.getByLabelText(label) as HTMLInputElement;

  async function choose(label: string, option: string) {
    fireEvent.mouseDown(screen.getByLabelText(label));
    fireEvent.click(await screen.findByRole('option', { name: option }));
  }

  it('lists the servers with kind and status', async () => {
    renderView([
      makeServer(),
      makeServer({
        id: 'm2',
        slug: 'img',
        name: 'Pictures',
        kind: 'builtin_images',
        enabled: false,
      }),
    ]);
    expect(await screen.findByText('Search A')).toBeInTheDocument();
    expect(screen.getByText(t.mcpKindWebSearch)).toBeInTheDocument();
    expect(screen.getByText(t.mcpKindImages)).toBeInTheDocument();
    expect(screen.getByText(t.statusDisabled)).toBeInTheDocument();
  });

  it('warns about DuckDuckGo and an empty allowlist, then creates the server', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));

    // The allowlist default is empty: nothing is reachable, said before saving.
    expect(screen.getByTestId('mcp-allowlist-warning')).toHaveTextContent(
      t.mcpAllowlistEmptyWarning,
    );
    expect(screen.queryByTestId('mcp-duckduckgo-warning')).not.toBeInTheDocument();
    await choose(t.mcpProviderLabel, t.mcpProviderDuckDuckGo);
    expect(screen.getByTestId('mcp-duckduckgo-warning')).toHaveTextContent(t.mcpDuckDuckGoWarning);

    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'web' } });
    fireEvent.change(field(t.mcpDomainsLabel), {
      target: { value: 'example.com\n\n docs.dev/x \n' },
    });
    expect(screen.queryByTestId('mcp-allowlist-warning')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));

    await waitFor(() => expect(api.createMcpServer).toHaveBeenCalledTimes(1));
    expect(api.createMcpServer.mock.calls[0][0]).toStrictEqual({
      slug: 'web',
      kind: 'builtin_web_search',
      name: '',
      description: '',
      enabled: true,
      settings: {
        calls_per_minute: 30,
        approval: 'auto',
        provider: 'duckduckgo',
        searxng_url: '',
        filter_mode: 'allowlist',
        domains: ['example.com', 'docs.dev/x'],
        max_results: 8,
        fetch_max_bytes: 5 * 1024 * 1024,
      },
    });
    // The created server opens in its edit form, which carries the group links.
    expect(await screen.findByText(t.mcpServerEditTitle)).toBeInTheDocument();
    expect(
      screen.getByText(t.mcpServerResourceGroupsLabel, { selector: 'h2' }),
    ).toBeInTheDocument();
  });

  it('shows the secret state and sends "" only for a clear', async () => {
    const api = renderView([makeServer()]);
    await clickRowAction(t.mcpServerEdit);
    // The stored key is "set" and never shown.
    const key = field(`${t.mcpBraveApiKeyLabel} (${t.mcpSecretSet})`);
    expect(key.value).toBe('');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    const untouched = api.updateMcpServer.mock.calls[0][1];
    expect(untouched.settings).toStrictEqual({
      provider: 'brave',
      searxng_url: '',
      filter_mode: 'blocklist',
      domains: ['bad.example'],
      max_results: 8,
      fetch_max_bytes: 5242880,
      calls_per_minute: 30,
      approval: 'auto',
    });
    expect(untouched.settings).not.toHaveProperty('brave_api_key');
    expect(untouched.settings).not.toHaveProperty('brave_api_key_set');

    await clickRowAction(t.mcpServerEdit);
    fireEvent.click(screen.getByRole('button', { name: t.mcpSecretClear }));
    expect(screen.getByText(t.mcpSecretWillClear)).toBeInTheDocument();
    expect(field(`${t.mcpBraveApiKeyLabel} (${t.mcpSecretNotSet})`)).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(2));
    expect(api.updateMcpServer.mock.calls[1][1].settings).toMatchObject({ brave_api_key: '' });
  });

  it('sends a typed secret as the new value', async () => {
    const api = renderView([
      makeServer({ settings: { ...makeServer().settings, brave_api_key_set: false } }),
    ]);
    await clickRowAction(t.mcpServerEdit);
    expect(screen.queryByRole('button', { name: t.mcpSecretClear })).not.toBeInTheDocument();
    fireEvent.change(field(`${t.mcpBraveApiKeyLabel} (${t.mcpSecretNotSet})`), {
      target: { value: 'k-123' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    expect(api.updateMcpServer.mock.calls[0][1].settings).toMatchObject({ brave_api_key: 'k-123' });
  });

  it('runs the test with the form values and reports a failure without blocking save', async () => {
    const api = renderView([makeServer()], {
      test: async () => ({ ok: false, error_code: 'provider_blocked' }),
    });
    await clickRowAction(t.mcpServerEdit);
    fireEvent.change(field(t.mcpMaxResultsLabel), { target: { value: '5' } });
    fireEvent.click(screen.getByRole('button', { name: t.mcpTestButton }));
    const result = await screen.findByTestId('mcp-test-result');
    expect(result).toHaveTextContent(t.mcpTestFailed(t.mcpTestErrorProviderBlocked));
    expect(api.testMcpServer).toHaveBeenCalledWith(
      'm1',
      expect.objectContaining({ max_results: 5, provider: 'brave' }),
    );
    expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
  });

  it('reports a successful row test as a toast', async () => {
    const api = renderView([makeServer()]);
    await clickRowAction(t.mcpTestButton);
    await waitFor(() => expect(api.testMcpServer).toHaveBeenCalledWith('m1'));
    expect(await screen.findByText(t.mcpTestOk)).toBeInTheDocument();
  });

  it('deletes only after confirmation', async () => {
    const api = renderView([makeServer()]);
    await clickRowAction(t.mcpServerDelete);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.mcpServerDeleteConfirm)).toBeInTheDocument();
    expect(api.deleteMcpServer).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: t.mcpServerDelete }));
    await waitFor(() => expect(api.deleteMcpServer).toHaveBeenCalledWith('m1'));
  });

  it('shows a translated error for a taken slug and stays on the form', async () => {
    renderView([], {
      create: async () => {
        throw new PortalApiError(409, 'mcp.slug_taken', 'taken');
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'web' } });
    fireEvent.change(field(t.mcpSearxngUrlLabel), { target: { value: 'https://s.example' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(new RegExp(t.errorMcpSlugTaken))).toBeInTheDocument();
    // Still on the form.
    expect(field(t.mcpServerSlugLabel).value).toBe('web');
  });

  it('creates an images server with its model list', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    await choose(t.mcpServerKindLabel, t.mcpKindImages);
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'img' } });
    fireEvent.change(field(t.mcpImagesModelsLabel), { target: { value: 'sd-a\nsd-b' } });
    fireEvent.change(field(t.mcpImagesDefaultModelLabel), { target: { value: 'sd-a' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createMcpServer).toHaveBeenCalledTimes(1));
    expect(api.createMcpServer.mock.calls[0][0]).toMatchObject({
      slug: 'img',
      kind: 'builtin_images',
      settings: {
        models: ['sd-a', 'sd-b'],
        default_model: 'sd-a',
        calls_per_minute: 30,
        approval: 'auto',
      },
    });
  });

  it('sends only the selected provider settings', async () => {
    const api = renderView([
      makeServer({
        settings: {
          ...makeServer().settings,
          provider: 'searxng',
          searxng_url: 'https://s.example',
        },
      }),
    ]);
    await clickRowAction(t.mcpServerEdit);
    fireEvent.change(field(`${t.mcpSearxngAuthHeaderLabel} (${t.mcpSecretNotSet})`), {
      target: { value: 'Bearer x' },
    });
    await choose(t.mcpProviderLabel, t.mcpProviderBrave);
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    const settings = api.updateMcpServer.mock.calls[0][1].settings as Record<string, unknown>;
    expect(settings.provider).toBe('brave');
    expect(settings.searxng_url).toBe('');
    expect(settings).not.toHaveProperty('searxng_auth_header');
  });

  it('labels the clear button Undo while cleared', async () => {
    renderView([makeServer()]);
    await clickRowAction(t.mcpServerEdit);
    fireEvent.click(screen.getByRole('button', { name: t.mcpSecretClear }));
    expect(screen.getByRole('button', { name: t.mcpSecretUndoClear })).toBeInTheDocument();
  });

  it('flags a DuckDuckGo instance and its block time in the list row', async () => {
    renderView([
      makeServer({
        settings: { provider: 'duckduckgo', calls_per_minute: 30 },
        provider_blocked_at: '2026-12-19T10:00:00Z',
      }),
      makeServer({ id: 'm2', slug: 'other', name: 'Other' }),
    ]);
    const note = await screen.findByTestId('mcp-ddg-note-m1');
    expect(note).toHaveTextContent(t.mcpDuckDuckGoListNote);
    expect(note.textContent).toContain(t.mcpProviderBlockedAt('').slice(0, 8));
    expect(screen.queryByTestId('mcp-ddg-note-m2')).not.toBeInTheDocument();
  });
});
