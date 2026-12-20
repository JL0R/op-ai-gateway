// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { McpServerRef } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  TokenMcpAccessField,
  mcpAccessDraftFromToken,
  mcpAccessRequest,
  type McpAccessDraft,
} from './TokenMcpAccessField';

afterEach(cleanup);

const ref = (id: string, slug: string, name = slug): McpServerRef => ({
  id,
  slug,
  name,
  kind: 'builtin_web_search',
  approval: 'auto',
});

describe('mcpAccessRequest / mcpAccessDraftFromToken', () => {
  it('sends the list only in the selected mode', () => {
    expect(mcpAccessRequest({ access: 'none', serverIds: ['a'] })).toEqual({ mcp_access: 'none' });
    expect(mcpAccessRequest({ access: 'all', serverIds: ['a'] })).toEqual({ mcp_access: 'all' });
    expect(mcpAccessRequest({ access: 'selected', serverIds: ['a'] })).toEqual({
      mcp_access: 'selected',
      mcp_server_ids: ['a'],
    });
  });

  it('reads a token without the fields as none', () => {
    expect(mcpAccessDraftFromToken({})).toEqual({ access: 'none', serverIds: [] });
  });
});

describe.each(['de', 'en'] as const)('TokenMcpAccessField [%s]', (locale) => {
  const t = messages[locale];

  function Harness({
    initial,
    token,
    loadGranted,
    onDraft,
    loadCalls,
  }: Readonly<{
    initial: McpAccessDraft;
    token?: Parameters<typeof TokenMcpAccessField>[0]['token'];
    loadGranted: () => Promise<McpServerRef[]>;
    onDraft: (d: McpAccessDraft) => void;
    loadCalls?: () => Promise<never[]>;
  }>) {
    const [draft, setDraft] = useState(initial);
    return (
      <ToastProvider>
        <TokenMcpAccessField
          t={t}
          idPrefix="tok"
          value={draft}
          onChange={(d) => {
            setDraft(d);
            onDraft(d);
          }}
          loadGranted={loadGranted}
          grantedKey="me"
          token={token}
          loadCalls={loadCalls}
        />
      </ToastProvider>
    );
  }

  it('offers none, all and selected with a picker of the granted servers', async () => {
    const loadGranted = vi.fn(async () => [ref('m1', 'web', 'Web'), ref('m2', 'img', 'Images')]);
    const onDraft = vi.fn();
    render(
      <Harness
        initial={{ access: 'none', serverIds: [] }}
        loadGranted={loadGranted}
        onDraft={onDraft}
      />,
    );
    // No picker while the access is none.
    expect(
      screen.queryByRole('combobox', { name: t.tokenMcpServersLabel }),
    ).not.toBeInTheDocument();

    fireEvent.mouseDown(screen.getByLabelText(t.tokenMcpAccessLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.tokenMcpAccessSelected }));
    expect(onDraft).toHaveBeenLastCalledWith({ access: 'selected', serverIds: [] });

    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.tokenMcpServersLabel }));
    expect(await screen.findByRole('option', { name: 'Images (img)' })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: 'Web (web)' }));
    expect(onDraft).toHaveBeenLastCalledWith({ access: 'selected', serverIds: ['m1'] });
  });

  it('marks a selected server that is no longer in the effective set', async () => {
    const onDraft = vi.fn();
    render(
      <Harness
        initial={{ access: 'selected', serverIds: ['m1', 'gone'] }}
        token={{
          id: 't1',
          mcp_access: 'selected',
          mcp_server_ids: ['m1', 'gone'],
          mcp_effective_servers: [ref('m1', 'web', 'Web')],
        }}
        loadGranted={async () => [ref('m1', 'web', 'Web')]}
        onDraft={onDraft}
      />,
    );
    expect(await screen.findByText(`gone · ${t.tokenMcpNoLongerGranted}`)).toBeInTheDocument();
    // The served one is not marked and shows by name.
    expect(screen.getAllByText('Web (web)').length).toBeGreaterThan(0);
    expect(screen.queryByText(`m1 · ${t.tokenMcpNoLongerGranted}`)).not.toBeInTheDocument();
    // A plain save would send the lapsed id back unchanged.
    expect(mcpAccessRequest({ access: 'selected', serverIds: ['m1', 'gone'] })).toEqual({
      mcp_access: 'selected',
      mcp_server_ids: ['m1', 'gone'],
    });
  });

  it('does not judge a stored list behind none or all', async () => {
    render(
      <Harness
        initial={{ access: 'selected', serverIds: ['old'] }}
        token={{ id: 't1', mcp_access: 'none', mcp_server_ids: ['old'], mcp_effective_servers: [] }}
        loadGranted={async () => []}
        onDraft={vi.fn()}
      />,
    );
    expect(await screen.findByText('old')).toBeInTheDocument();
    expect(screen.queryByText(`old · ${t.tokenMcpNoLongerGranted}`)).not.toBeInTheDocument();
    expect(screen.getByText(t.tokenMcpNoneGranted)).toBeInTheDocument();
  });

  it('lists the effective servers and loads the calls on demand', async () => {
    const loadCalls = vi.fn(async () => []);
    render(
      <Harness
        initial={{ access: 'all', serverIds: [] }}
        token={{
          id: 't1',
          mcp_access: 'all',
          mcp_server_ids: [],
          mcp_effective_servers: [ref('m1', 'web', 'Web')],
        }}
        loadGranted={async () => []}
        onDraft={vi.fn()}
        loadCalls={loadCalls}
      />,
    );
    expect(screen.getByText(t.tokenMcpEffectiveTitle)).toBeInTheDocument();
    expect(screen.getByText('Web (web)')).toBeInTheDocument();
    expect(loadCalls).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: t.tokenMcpCallsShow }));
    await waitFor(() => expect(loadCalls).toHaveBeenCalledTimes(1));
    expect(await screen.findByText(t.mcpCallsEmpty)).toBeInTheDocument();
  });

  it('loads the granted list only once the selected mode is chosen', async () => {
    const loadGranted = vi.fn(async () => [ref('m1', 'web', 'Web')]);
    render(
      <Harness
        initial={{ access: 'all', serverIds: [] }}
        loadGranted={loadGranted}
        onDraft={vi.fn()}
      />,
    );
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
    expect(loadGranted).not.toHaveBeenCalled();
    fireEvent.mouseDown(screen.getByLabelText(t.tokenMcpAccessLabel));
    fireEvent.click(await screen.findByRole('option', { name: t.tokenMcpAccessSelected }));
    await waitFor(() => expect(loadGranted).toHaveBeenCalledTimes(1));
  });

  it('offers the client snippets built from the token effective servers', async () => {
    const connectApi = {
      connectBinaries: vi.fn(async () => ({
        version: '',
        go_version: '',
        built_at: '',
        binaries: [],
        gateway_url: 'https://gw.example',
      })),
    };
    render(
      <ToastProvider>
        <TokenMcpAccessField
          t={t}
          idPrefix="tok"
          value={{ access: 'all', serverIds: [] }}
          onChange={vi.fn()}
          loadGranted={async () => []}
          grantedKey="me"
          token={{
            id: 't1',
            mcp_access: 'all',
            mcp_effective_servers: [ref('m1', 'web', 'Web')],
          }}
          connectApi={connectApi}
        />
      </ToastProvider>,
    );
    expect(screen.queryByTestId('mcp-connect-claude-cli')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.mcpConnectShow }));
    await waitFor(() =>
      expect(screen.getByTestId('mcp-connect-claude-cli')).toHaveTextContent(
        'https://gw.example/mcp',
      ),
    );
    fireEvent.mouseDown(screen.getByLabelText(t.mcpConnectEndpointLabel));
    fireEvent.click(await screen.findByRole('option', { name: /Web \(web\)/ }));
    await waitFor(() =>
      expect(screen.getByTestId('mcp-connect-claude-cli')).toHaveTextContent('/mcp/web'),
    );
  });
});
