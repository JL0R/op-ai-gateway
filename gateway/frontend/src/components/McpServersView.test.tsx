// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  PortalApiError,
  type McpServer,
  type McpServerRequest,
  type McpSigningKey,
  type ModelOption,
  type WorkloadContainer,
} from '../api';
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
      containers?: Partial<WorkloadContainer>[];
      models?: () => Promise<{ data: Partial<ModelOption>[] }>;
      update?: (id: string, body: McpServerRequest) => Promise<McpServer>;
      keys?: McpSigningKey[];
      isAdmin?: boolean;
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
      updateMcpServer: vi.fn(
        opts.update ?? (async (id: string, _body: McpServerRequest) => makeServer({ id })),
      ),
      manageModels: vi.fn(opts.models ?? (async () => ({ data: [] }))),
      deleteMcpServer: vi.fn(async (_id: string) => {}),
      testMcpServer: vi.fn(opts.test ?? (async () => ({ ok: true }))),
      mcpServerCalls: vi.fn(async (_id: string) => []),
      resourceGroups: vi.fn(async () => ({ data: [] })),
      listWorkloadContainers: vi.fn(async () => (opts.containers ?? []) as WorkloadContainer[]),
      mcpSigningKeys: vi.fn(async () => opts.keys ?? []),
      rotateMcpSigningKey: vi.fn(async () => {}),
      setMcpServerResourceGroups: vi.fn(async (id: string, ids: string[]) =>
        makeServer({ id, resource_group_ids: ids }),
      ),
    };
    render(
      <ToastProvider>
        <McpServersView t={t} api={api as never} isAdmin={opts.isAdmin ?? true} />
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
        save_to: 'files_rules',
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
      save_to: 'files_rules',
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
    for (const id of ['sd-a', 'sd-b']) {
      fireEvent.change(field(t.mcpImagesModelsLabel), { target: { value: id } });
      fireEvent.keyDown(field(t.mcpImagesModelsLabel), { key: 'Enter' });
    }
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

  it('creates a files server with approval required and no kind settings', async () => {
    const api = renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    await choose(t.mcpServerKindLabel, t.mcpKindFiles);
    expect(screen.getByText(t.mcpFilesHelp)).toBeInTheDocument();
    expect(screen.queryByLabelText(t.mcpImagesModelsLabel)).not.toBeInTheDocument();
    expect(screen.getByLabelText(t.mcpApprovalLabel)).toHaveTextContent(t.mcpApprovalRequired);
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'files' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createMcpServer).toHaveBeenCalledTimes(1));
    const body = api.createMcpServer.mock.calls[0][0];
    expect(body).toMatchObject({ slug: 'files', kind: 'builtin_files' });
    expect(body.settings).toEqual({ calls_per_minute: 30, approval: 'required' });
  });

  it('edits the save_to policy of a web search server', async () => {
    const api = renderView([makeServer()]);
    await clickRowAction(t.mcpServerEdit);
    // Not stored yet: the files rules are the default.
    expect(screen.getByLabelText(t.mcpSaveToLabel)).toHaveTextContent(t.mcpSaveToFilesRules);
    expect(screen.queryByText(t.mcpSaveToAreaRightsHelp)).not.toBeInTheDocument();
    await choose(t.mcpSaveToLabel, t.mcpSaveToAreaRights);
    // The area rights say what they expose.
    expect(screen.getByText(t.mcpSaveToAreaRightsHelp)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    expect(api.updateMcpServer.mock.calls[0][1].settings).toMatchObject({
      provider: 'brave',
      approval: 'auto',
      save_to: 'area_rights',
    });
  });

  it('shows the stored save_to of an images server and none for a files server', async () => {
    renderView([
      makeServer({
        id: 'm2',
        slug: 'img',
        name: 'Pictures',
        kind: 'builtin_images',
        settings: { models: [], calls_per_minute: 30, approval: 'auto', save_to: 'area_rights' },
      }),
    ]);
    await clickRowAction(t.mcpServerEdit);
    expect(screen.getByLabelText(t.mcpSaveToLabel)).toHaveTextContent(t.mcpSaveToAreaRights);
    cleanup();
    renderView([]);
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    await choose(t.mcpServerKindLabel, t.mcpKindFiles);
    expect(screen.queryByLabelText(t.mcpSaveToLabel)).not.toBeInTheDocument();
  });

  it('edits a files server and keeps its stored approval', async () => {
    const files = makeServer({
      slug: 'files',
      name: 'Shared docs',
      kind: 'builtin_files',
      settings: { calls_per_minute: 30, approval: 'auto' },
    });
    const api = renderView([files]);
    expect(await screen.findByText(t.mcpKindFiles)).toBeInTheDocument();
    await clickRowAction(t.mcpServerEdit);
    expect(screen.getByLabelText(t.mcpApprovalLabel)).toHaveTextContent(t.mcpApprovalAuto);
    fireEvent.change(field(t.mcpCallsPerMinuteLabel), { target: { value: '12' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    expect(api.updateMcpServer.mock.calls[0][1].settings).toEqual({
      calls_per_minute: 12,
      approval: 'auto',
    });
  });

  describe('images server model notes', () => {
    const imagesServer = () =>
      makeServer({
        slug: 'img',
        name: 'Pictures',
        kind: 'builtin_images',
        settings: { models: ['typo'], default_model: '', calls_per_minute: 30, approval: 'auto' },
      });

    it('shows an info toast with the warnings the update returns', async () => {
      const api = renderView([imagesServer()], {
        models: async () => ({ data: [{ id: 'sd', image: true, image_edit: true }] }),
        update: async (id) => ({
          ...imagesServer(),
          id,
          warnings: [{ code: 'mcp.image_model_unknown', model: 'typo' }],
        }),
      });
      await clickRowAction(t.mcpServerEdit);
      await waitFor(() => expect(api.manageModels).toHaveBeenCalled());
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
      const toast = await screen.findByText(new RegExp(t.mcpImageWarningsSaved(1)));
      expect(toast).toHaveTextContent('typo');
      // The lines stay separate: newline in the text and pre-line rendering.
      expect(toast.textContent).toContain(`${t.mcpImageWarningsSaved(1)}\ntypo: `);
      const alert = toast.closest('[role="alert"]') as HTMLElement;
      expect(getComputedStyle(alert).whiteSpace).toBe('pre-line');
      expect(toast).toHaveTextContent(t.mcpImageWarningUnknown);
    });

    it('still saves when the model listing cannot be read, with no warning', async () => {
      const api = renderView([imagesServer()], {
        models: async () => {
          throw new Error('boom');
        },
      });
      await clickRowAction(t.mcpServerEdit);
      await waitFor(() => expect(api.manageModels).toHaveBeenCalled());
      expect(screen.queryByText(new RegExp(t.mcpImageWarningUnknown))).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
      expect(screen.queryByText(new RegExp(t.mcpImageWarningsSaved(1)))).not.toBeInTheDocument();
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

  const containers: Partial<WorkloadContainer>[] = [
    { id: 'c-mcp', slug: 'files', name: 'Files', workload_type: 'mcp' as const },
    { id: 'c-gen', slug: 'web', name: 'Web', workload_type: 'generic' as const },
  ];

  async function openContainerForm(opts: Parameters<typeof renderView>[1] = {}) {
    const api = renderView([], { containers, ...opts });
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    await choose(t.mcpServerKindLabel, t.mcpKindContainer);
    return api;
  }

  it('offers only MCP-type containers and sends container_id on create', async () => {
    const api = await openContainerForm();
    fireEvent.mouseDown(await screen.findByLabelText(new RegExp(t.mcpContainerLabel)));
    expect(await screen.findByRole('option', { name: 'Files (files)' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'Web (web)' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: 'Files (files)' }));
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'files' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createMcpServer).toHaveBeenCalledTimes(1));
    expect(api.createMcpServer.mock.calls[0][0]).toMatchObject({
      slug: 'files',
      kind: 'container',
      container_id: 'c-mcp',
      settings: {
        transport: 'http',
        mcp_path: '/mcp',
        identity: 'none',
        max_instances: 20,
        approval: 'required',
        user_credentials: [],
      },
    });
  });

  it('shows the container read-only after create and never resends container_id', async () => {
    const api = renderView(
      [
        makeServer({
          id: 'm9',
          slug: 'files',
          kind: 'container',
          container_id: 'c-mcp',
          settings: { transport: 'http', mcp_path: '/mcp', identity: 'none', approval: 'required' },
        }),
      ],
      { containers },
    );
    await clickRowAction(t.mcpServerEdit);
    await waitFor(() => expect(field(t.mcpContainerLabel).value).toBe('Files (files)'));
    expect(field(t.mcpContainerLabel)).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    expect(api.updateMcpServer.mock.calls[0][1]).not.toHaveProperty('container_id');
  });

  it('hides the jwt identity for the stdio transport', async () => {
    await openContainerForm();
    await choose(t.mcpIdentityLabel, t.mcpIdentityJwt);
    // Switching to stdio drops the jwt selection and removes the option.
    await choose(t.mcpTransportLabel, t.mcpTransportStdio);
    expect(screen.queryByLabelText(t.mcpPathLabel)).not.toBeInTheDocument();
    fireEvent.mouseDown(screen.getByLabelText(t.mcpIdentityLabel));
    expect(await screen.findByRole('option', { name: t.mcpIdentityNone })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: t.mcpIdentityJwt })).not.toBeInTheDocument();
  });

  it('shows the mapped error for per_user on a pinned container', async () => {
    await openContainerForm({
      create: async () => {
        throw new PortalApiError(400, 'mcp.per_user_not_pinnable', 'pinned');
      },
    });
    fireEvent.mouseDown(await screen.findByLabelText(new RegExp(t.mcpContainerLabel)));
    fireEvent.click(await screen.findByRole('option', { name: 'Files (files)' }));
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'files' } });
    await choose(t.mcpIdentityLabel, t.mcpIdentityPerUser);
    fireEvent.click(screen.getByRole('button', { name: t.mcpCredentialAdd }));
    fireEvent.change(field(t.mcpCredentialName), { target: { value: 'api_key' } });
    fireEvent.change(field(t.mcpCredentialEnv), { target: { value: 'API_KEY' } });
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(
      await screen.findByText((text) => text.includes(t.errorMcpPerUserNotPinnable)),
    ).toBeInTheDocument();
  });

  it('refuses an OP_ credential env and caps the credential fields at ten', async () => {
    await openContainerForm();
    fireEvent.mouseDown(await screen.findByLabelText(new RegExp(t.mcpContainerLabel)));
    fireEvent.click(await screen.findByRole('option', { name: 'Files (files)' }));
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'files' } });
    await choose(t.mcpIdentityLabel, t.mcpIdentityPerUser);
    const add = screen.getByRole('button', { name: t.mcpCredentialAdd });
    fireEvent.click(add);
    fireEvent.change(field(t.mcpCredentialName), { target: { value: 'k' } });
    fireEvent.change(field(t.mcpCredentialEnv), { target: { value: 'OP_KEY' } });
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    fireEvent.change(field(t.mcpCredentialEnv), { target: { value: 'KEY' } });
    expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
    for (let i = 0; i < 9; i++) fireEvent.click(add);
    expect(add).toBeDisabled();
    expect(screen.getAllByTestId(/^mcp-credential-\d+$/)).toHaveLength(10);
  });

  it('lists the signing keys and rotates only after confirmation', async () => {
    const api = renderView([], {
      keys: [
        {
          kid: 'kid-1',
          created_at: '2026-12-01T00:00:00Z',
          activate_at: '2026-12-01T00:00:00Z',
          active: true,
          published: true,
        },
        {
          kid: 'kid-2',
          created_at: '2026-12-18T00:00:00Z',
          activate_at: '2026-12-31T00:00:00Z',
          active: false,
          published: true,
        },
      ],
    });
    expect(await screen.findByText('kid-1')).toBeInTheDocument();
    expect(screen.getByText('kid-2')).toBeInTheDocument();
    expect(screen.getByText(t.mcpSigningKeyPending)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.mcpSigningKeyRotateNow }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.mcpSigningKeyRotateConfirmBody)).toBeInTheDocument();
    expect(api.rotateMcpSigningKey).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: t.mcpSigningKeyRotateNow }));
    await waitFor(() => expect(api.rotateMcpSigningKey).toHaveBeenCalledTimes(1));
  });

  it('shows no signing keys and no built-in kinds to a non-admin', async () => {
    const api = renderView([], { containers, isAdmin: false });
    fireEvent.click(await screen.findByRole('button', { name: t.mcpServerCreate }));
    expect(screen.queryByText(t.mcpSigningKeysTitle)).not.toBeInTheDocument();
    expect(api.mcpSigningKeys).not.toHaveBeenCalled();
    fireEvent.mouseDown(screen.getByLabelText(t.mcpServerKindLabel));
    expect(await screen.findByRole('option', { name: t.mcpKindContainer })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: t.mcpKindWebSearch })).not.toBeInTheDocument();
  });

  it('shows a non-admin the linked resource groups read-only, with no save', async () => {
    const api = renderView(
      [
        makeServer({
          id: 'm9',
          slug: 'files',
          kind: 'container',
          container_id: 'c-mcp',
          resource_group_ids: ['g1', 'g2'],
          settings: { transport: 'http', mcp_path: '/mcp', identity: 'none', approval: 'required' },
        }),
      ],
      { containers, isAdmin: false },
    );
    api.resourceGroups.mockResolvedValue({ data: [{ id: 'g1', name: 'Team A' }] } as never);
    await clickRowAction(t.mcpServerEdit);
    const panel = (
      await screen.findByRole('heading', { name: t.mcpServerResourceGroupsLabel })
    ).closest('section')!;
    expect(await within(panel).findByText('Team A')).toBeInTheDocument();
    // A group the viewer cannot list is shown by id.
    expect(within(panel).getByText('g2')).toBeInTheDocument();
    expect(within(panel).getByText(t.mcpServerResourceGroupsAdminOnly)).toBeInTheDocument();
    expect(
      within(panel).queryByRole('button', { name: t.mcpServerResourceGroupsSave }),
    ).not.toBeInTheDocument();
    expect(api.setMcpServerResourceGroups).not.toHaveBeenCalled();
  });

  it('keeps the stored instance limit when the identity is not per_user', async () => {
    const api = renderView(
      [
        makeServer({
          id: 'm9',
          slug: 'files',
          kind: 'container',
          container_id: 'c-mcp',
          settings: {
            transport: 'http',
            identity: 'none',
            max_instances: 50,
            approval: 'required',
          },
        }),
      ],
      { containers },
    );
    await clickRowAction(t.mcpServerEdit);
    fireEvent.click(await screen.findByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateMcpServer).toHaveBeenCalledTimes(1));
    expect(api.updateMcpServer.mock.calls[0][1].settings).toMatchObject({
      max_instances: 50,
      user_credentials: [],
    });
  });

  it('flags an invalid MCP path and an over-long credential label inline', async () => {
    await openContainerForm();
    fireEvent.mouseDown(await screen.findByLabelText(new RegExp(t.mcpContainerLabel)));
    fireEvent.click(await screen.findByRole('option', { name: 'Files (files)' }));
    fireEvent.change(field(t.mcpServerSlugLabel), { target: { value: 'files' } });
    for (const bad of ['/a/../b', '/a?x=1', '/a b', 'mcp', '/' + 'x'.repeat(256)]) {
      fireEvent.change(field(t.mcpPathLabel), { target: { value: bad } });
      expect(screen.getByText(t.mcpPathInvalid)).toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    }
    fireEvent.change(field(t.mcpPathLabel), { target: { value: '/rpc' } });
    expect(screen.queryByText(t.mcpPathInvalid)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeEnabled();

    await choose(t.mcpIdentityLabel, t.mcpIdentityPerUser);
    fireEvent.click(screen.getByRole('button', { name: t.mcpCredentialAdd }));
    fireEvent.change(field(t.mcpCredentialName), { target: { value: 'k' } });
    fireEvent.change(field(t.mcpCredentialEnv), { target: { value: 'KEY' } });
    fireEvent.change(field(t.mcpCredentialLabel), { target: { value: 'x'.repeat(121) } });
    expect(screen.getByText(t.mcpCredentialLabelTooLong)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
  });
});
