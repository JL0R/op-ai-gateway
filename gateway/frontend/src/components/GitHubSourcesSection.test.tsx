// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { GitHubSourcesSection } from './GitHubSourcesSection';
import { messages } from '../i18n';
import { PortalApiError, type GitHubSource, type StorageAgentStatus } from '../api';

const t = messages.de;
afterEach(cleanup);

const status = {
  effective: true,
  binaries_dir: true,
  versions: true,
  shared_packages: true,
  github: true,
} as StorageAgentStatus;

function source(over: Partial<GitHubSource> = {}): GitHubSource {
  return {
    id: 'gsr_1',
    repo: 'ggml-org/llama.cpp',
    mode: 'manual',
    check_interval_seconds: 21600,
    keep_versions: 3,
    tracked: [],
    state: '',
    error: '',
    available_tag: '',
    last_checked_at: null,
    created_at: '2026-12-01T10:00:00Z',
    ...over,
  };
}

function setup(over: Record<string, unknown> = {}) {
  const api = {
    listGitHubSources: vi.fn(async () => [source()]),
    createGitHubSource: vi.fn(async () =>
      source({ id: 'gsr_2', repo: 'leejet/stable-diffusion.cpp' }),
    ),
    deleteGitHubSource: vi.fn(async () => undefined),
    requestGitHubListing: vi.fn(async () => ({
      request_id: 'ghl_1',
      state: 'pending',
      repo: 'ggml-org/llama.cpp',
      error_code: '',
      rate_limit_reset: null,
      truncated: false,
      releases: [],
    })),
    getGitHubListing: vi.fn(),
    createGitHubImport: vi.fn(),
    ...over,
  };
  const onImported = vi.fn();
  const sleep = vi.fn(() => new Promise<void>(() => undefined));
  render(
    <GitHubSourcesSection
      t={t}
      api={api as never}
      serverId="srv_1"
      status={status}
      packages={[]}
      onImported={onImported}
      sleep={sleep}
    />,
  );
  return { api, onImported };
}

describe('GitHubSourcesSection', () => {
  it('lists the sources of the server', async () => {
    const { api } = setup();
    expect(await screen.findByText('ggml-org/llama.cpp')).toBeInTheDocument();
    expect(api.listGitHubSources).toHaveBeenCalledWith('srv_1');
    expect(screen.getByRole('heading', { name: t.githubSourcesTitle })).toBeInTheDocument();
  });

  it('says so when there is no source', async () => {
    setup({ listGitHubSources: vi.fn(async () => []) });
    expect(await screen.findByText(t.githubSourcesEmpty)).toBeInTheDocument();
  });

  it('adds a repository and reloads the list', async () => {
    const { api } = setup();
    await screen.findByText('ggml-org/llama.cpp');
    const add = screen.getByRole('button', { name: t.githubSourceAdd });
    expect(add).toBeDisabled();
    fireEvent.change(screen.getByLabelText(t.githubSourceRepo), {
      target: { value: ' leejet/stable-diffusion.cpp ' },
    });
    fireEvent.click(add);
    await waitFor(() =>
      expect(api.createGitHubSource).toHaveBeenCalledWith('srv_1', {
        repo: 'leejet/stable-diffusion.cpp',
      }),
    );
    await waitFor(() => expect(api.listGitHubSources).toHaveBeenCalledTimes(2));
    expect(screen.getByLabelText(t.githubSourceRepo)).toHaveValue('');
  });

  it('shows a refused add localized', async () => {
    setup({
      createGitHubSource: vi.fn(async () => {
        throw new PortalApiError(409, 'storage.github_source_exists', 'exists');
      }),
    });
    await screen.findByText('ggml-org/llama.cpp');
    fireEvent.change(screen.getByLabelText(t.githubSourceRepo), {
      target: { value: 'ggml-org/llama.cpp' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.githubSourceAdd }));
    expect(
      await screen.findByText(`storage.github_source_exists: ${t.errorStorageGitHubSourceExists}`),
    ).toBeInTheDocument();
  });

  it('removes a source only after the confirmation', async () => {
    const { api } = setup();
    const row = (await screen.findByText('ggml-org/llama.cpp')).closest('tr') as HTMLElement;
    fireEvent.click(within(row).getByRole('button', { name: t.githubSourceRemove }));
    expect(api.deleteGitHubSource).not.toHaveBeenCalled();
    const dialog = screen.getByRole('dialog');
    expect(
      within(dialog).getByText(t.githubSourceRemoveBody, { exact: false }),
    ).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole('button', { name: t.githubSourceRemove }));
    await waitFor(() => expect(api.deleteGitHubSource).toHaveBeenCalledWith('srv_1', 'gsr_1'));
    await waitFor(() => expect(api.listGitHubSources).toHaveBeenCalledTimes(2));
  });

  it('opens the download dialog for the source, which lists its releases', async () => {
    const { api } = setup();
    const row = (await screen.findByText('ggml-org/llama.cpp')).closest('tr') as HTMLElement;
    fireEvent.click(within(row).getByRole('button', { name: t.githubSourceDownload }));
    expect(await screen.findByText(t.githubImportTitle('ggml-org/llama.cpp'))).toBeInTheDocument();
    await waitFor(() =>
      expect(api.requestGitHubListing).toHaveBeenCalledWith('srv_1', {
        repo: 'ggml-org/llama.cpp',
      }),
    );
  });
});
