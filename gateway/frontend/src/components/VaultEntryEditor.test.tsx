// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type VaultEntry, type VaultEntryRequest } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { VaultEntryEditor, vaultKindHelp, vaultReleaseConsistent } from './VaultEntryEditor';

afterEach(cleanup);

function makeEntry(over: Partial<VaultEntry> = {}): VaultEntry {
  return {
    id: 'vlt_1',
    name: 'gh',
    kind: 'git',
    owner_user_id: 'u1',
    shared: false,
    value_set: true,
    version: 3,
    host: 'github.com',
    path_prefix: '',
    username: 'x-access-token',
    allow_push: false,
    base_url: '',
    header_name: '',
    header_prefix: '',
    allow_private_address: false,
    release_allowed: false,
    release_env: '',
    agent_template_ids: ['agt_1'],
    resource_group_ids: [],
    created_at: '2026-12-20T00:00:00Z',
    updated_at: '2026-12-20T00:00:00Z',
    ...over,
  };
}

describe.each(['de', 'en'] as const)('VaultEntryEditor [%s]', (locale) => {
  const t = messages[locale];

  it('explains each kind in the kind field', () => {
    expect(vaultKindHelp(t, 'git')).toBe(t.vaultKindGitHelp);
    expect(vaultKindHelp(t, 'http')).toBe(t.vaultKindHttpHelp);
    expect(vaultKindHelp(t, 'secret')).toBe(t.vaultKindSecretHelp);
  });

  function renderEditor(
    entry: VaultEntry | null,
    opts: {
      shared?: boolean;
      systemAdminMode?: boolean;
      create?: (shared: boolean, b: VaultEntryRequest) => Promise<VaultEntry>;
    } = {},
  ) {
    const api = {
      createVaultEntry: vi.fn(opts.create ?? (async () => makeEntry())),
      updateVaultEntry: vi.fn(async (_s: boolean, _id: string, _b: Partial<VaultEntryRequest>) =>
        makeEntry(),
      ),
      setVaultEntryAgents: vi.fn(async (_s: boolean, _id: string, ids: string[]) =>
        makeEntry({ agent_template_ids: ids }),
      ),
      listAgentTemplates: vi.fn(async () => [{ id: 'agt_1', slug: 'codex', name: 'Codex' }]),
      usableAgentTemplates: vi.fn(async () => [{ id: 'agt_1', slug: 'codex', name: 'Codex' }]),
    };
    const cbs = { onCreated: vi.fn(), onDone: vi.fn(), onCancel: vi.fn() };
    const view = render(
      <ToastProvider>
        <VaultEntryEditor
          t={t}
          api={api as never}
          entry={entry}
          shared={opts.shared ?? false}
          systemAdminMode={opts.systemAdminMode ?? false}
          {...cbs}
        />
      </ToastProvider>,
    );
    return { api, view, ...cbs };
  }
  const type = (label: string, value: string) =>
    fireEvent.change(screen.getByLabelText(new RegExp(`^${label}`)), { target: { value } });
  async function chooseKind(option: string) {
    fireEvent.mouseDown(screen.getByLabelText(t.vaultKindLabel));
    fireEvent.click(await screen.findByRole('option', { name: option }));
  }

  it('never renders a stored value, only that one is set, and replaces it on demand', async () => {
    const { api, view } = renderEditor(makeEntry());
    expect(screen.getByTestId('vault-value')).toHaveTextContent(t.vaultValueSet);
    expect(view.container.querySelectorAll('input[type="password"]')).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: t.vaultValueReplace }));
    type(t.vaultValueNewLabel, 'new-secret');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateVaultEntry).toHaveBeenCalledTimes(1));
    expect(api.updateVaultEntry.mock.calls[0][2]).toMatchObject({ value: 'new-secret' });
  });

  it('keeps the stored value when it is not replaced', async () => {
    const { api } = renderEditor(makeEntry());
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.updateVaultEntry).toHaveBeenCalledTimes(1));
    expect('value' in (api.updateVaultEntry.mock.calls[0][2] as object)).toBe(false);
  });

  it('shows the release warning and release_env only while release is on', async () => {
    renderEditor(makeEntry());
    expect(screen.queryByTestId('vault-release-warning')).toBeNull();
    expect(screen.queryByLabelText(t.vaultReleaseEnvLabel)).toBeNull();
    fireEvent.click(screen.getByLabelText(t.vaultReleaseLabel));
    expect(screen.getByTestId('vault-release-warning')).toHaveTextContent(t.vaultReleaseWarning);
    expect(screen.getByLabelText(t.vaultReleaseEnvLabel)).toBeInTheDocument();
  });

  it('cannot save a secret without release, with a client message', async () => {
    const { api } = renderEditor(null);
    await chooseKind(t.vaultKindSecret);
    type(t.vaultNameLabel, 'api_key');
    type(t.vaultValueLabel, 'abc');
    expect(screen.getByTestId('vault-release-required')).toHaveTextContent(
      t.vaultSecretNeedsRelease,
    );
    expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    fireEvent.click(screen.getByLabelText(t.vaultReleaseLabel));
    expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
    expect(api.createVaultEntry).not.toHaveBeenCalled();
  });

  it('shows the translated vault.release_required of the server', async () => {
    renderEditor(null, {
      create: async () => {
        throw new PortalApiError(400, 'vault.release_required', 'raw english');
      },
    });
    type(t.vaultNameLabel, 'gh');
    type(t.vaultHostLabel, 'github.com');
    type(t.vaultValueLabel, 'tok');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    expect(await screen.findByText(/vault\.release_required/)).toHaveTextContent(
      t.errorVaultReleaseRequired,
    );
  });

  it('keeps the typed value after a failed save and clears it after success', async () => {
    let fail = true;
    const { api } = renderEditor(null, {
      create: async () => {
        if (fail) throw new PortalApiError(400, 'vault.host_invalid', 'raw');
        return makeEntry();
      },
    });
    type(t.vaultNameLabel, 'gh');
    type(t.vaultHostLabel, 'github.com');
    type(t.vaultValueLabel, 'tok-123');
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await screen.findByText(/vault\.host_invalid/);
    expect(
      (screen.getByLabelText(new RegExp(`^${t.vaultValueLabel}`)) as HTMLInputElement).value,
    ).toBe('tok-123');
    fail = false;
    fireEvent.click(screen.getByRole('button', { name: t.save }));
    await waitFor(() => expect(api.createVaultEntry).toHaveBeenCalledTimes(2));
    expect(api.createVaultEntry.mock.calls[1][1]).toMatchObject({ value: 'tok-123' });
    await waitFor(() =>
      expect(
        (screen.getByLabelText(new RegExp(`^${t.vaultValueLabel}`)) as HTMLInputElement).value,
      ).toBe(''),
    );
  });

  it('hides the private-address field from non-admins', async () => {
    const first = renderEditor(makeEntry());
    expect(screen.queryByLabelText(t.vaultAllowPrivateLabel)).toBeNull();
    first.view.unmount();
    renderEditor(makeEntry(), { systemAdminMode: true });
    expect(screen.getByLabelText(t.vaultAllowPrivateLabel)).toBeInTheDocument();
  });

  it('saves the agent grants of a stored entry', async () => {
    const { api } = renderEditor(makeEntry({ agent_template_ids: [] }));
    await waitFor(() => expect(api.usableAgentTemplates).toHaveBeenCalled());
    fireEvent.mouseDown(await screen.findByLabelText(t.vaultGrantsLabel));
    fireEvent.click(await screen.findByRole('option', { name: /Codex/ }));
    fireEvent.click(screen.getByRole('button', { name: t.vaultGrantsSave }));
    await waitFor(() =>
      expect(api.setVaultEntryAgents).toHaveBeenCalledWith(false, 'vlt_1', ['agt_1']),
    );
  });
});

describe('vaultReleaseConsistent', () => {
  it('requires release for a secret and for an env name', () => {
    expect(vaultReleaseConsistent('secret', false, '')).toBe(false);
    expect(vaultReleaseConsistent('git', false, 'X')).toBe(false);
    expect(vaultReleaseConsistent('git', false, '')).toBe(true);
    expect(vaultReleaseConsistent('secret', true, 'X')).toBe(true);
  });
});
