// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { GitHubSourcesSection } from './GitHubSourcesSection';
import { messages } from '../i18n';
import {
  PortalApiError,
  type GitHubAsset,
  type GitHubListing,
  type GitHubRelease,
  type GitHubSource,
  type StorageAgentStatus,
} from '../api';
import { formatDate } from './shared/format';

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

const CUDA = 'llama-b13340-bin-win-cuda-12.4-x64.zip';
const CUDART = 'cudart-llama-bin-win-cuda-12.4-x64.zip';
const ODD = 'odd-build.tar.gz';
const CUDA_TRACK = {
  pattern: 'llama-{build}-bin-win-cuda-12.4-x64.zip',
  name: 'llama',
  variant: 'cuda-12.4',
  platform: 'windows-x86_64',
  shared: false,
};

function asset(id: number, name: string, guess: Partial<GitHubAsset['guess']>): GitHubAsset {
  return {
    id,
    name,
    size: 1024,
    sha256: 'a'.repeat(64),
    importable: true,
    guess: {
      name: '',
      version: '',
      variant: '',
      platform: '',
      shared: false,
      complete: false,
      ...guess,
    },
    suggested_dependencies: [],
  };
}

function release(tag: string): GitHubRelease {
  return {
    tag,
    published_at: '2026-12-01T10:00:00Z',
    prerelease: false,
    assets_truncated: false,
    assets: [
      asset(1, CUDA.replace('b13340', tag), {
        name: 'llama',
        version: tag,
        variant: 'cuda-12.4',
        platform: 'windows-x86_64',
        complete: true,
      }),
      asset(2, CUDART, {
        name: 'cudart-llama',
        version: '12.4',
        variant: 'cuda-12.4',
        platform: 'windows-x86_64',
        shared: true,
        complete: true,
      }),
      asset(3, ODD, { version: tag }),
    ],
  };
}

function listing(): GitHubListing {
  return {
    request_id: 'ghl_1',
    state: 'ready',
    repo: 'ggml-org/llama.cpp',
    error_code: '',
    rate_limit_reset: null,
    truncated: false,
    releases: [release('b13341'), release('b13340')],
  };
}

const rowOf = async (repo: string) => (await screen.findByText(repo)).closest('tr') as HTMLElement;

// Opens the settings of the source in repo's row and answers the dialog.
async function openSettings(repo = 'ggml-org/llama.cpp') {
  fireEvent.click(
    within(await rowOf(repo)).getByRole('button', { name: `${t.githubSourceSettings} ${repo}` }),
  );
  return screen.findByRole('dialog', { name: t.githubSourceSettingsTitle(repo) });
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
    getGitHubListing: vi.fn(async () => listing()),
    createGitHubImport: vi.fn(),
    updateGitHubSource: vi.fn(
      async (_srv: string, id: string, body: Partial<GitHubSource>): Promise<GitHubSource> =>
        source({ id, ...body }),
    ),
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
    fireEvent.click(
      within(row).getByRole('button', { name: `${t.githubSourceRemove} ggml-org/llama.cpp` }),
    );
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
    fireEvent.click(
      within(row).getByRole('button', { name: `${t.githubSourceDownload} ggml-org/llama.cpp` }),
    );
    expect(await screen.findByText(t.githubImportTitle('ggml-org/llama.cpp'))).toBeInTheDocument();
    await waitFor(() =>
      expect(api.requestGitHubListing).toHaveBeenCalledWith('srv_1', {
        repo: 'ggml-org/llama.cpp',
      }),
    );
  });

  it('reloads the sources once a download was queued', async () => {
    const newest = CUDA.replace('b13340', 'b13341');
    const { api, onImported } = setup({
      requestGitHubListing: vi.fn(async () => listing()),
      createGitHubImport: vi.fn(async () => []),
    });
    fireEvent.click(
      within(await rowOf('ggml-org/llama.cpp')).getByRole('button', {
        name: `${t.githubSourceDownload} ggml-org/llama.cpp`,
      }),
    );
    fireEvent.click(await screen.findByRole('checkbox', { name: newest }));
    fireEvent.click(screen.getByRole('button', { name: t.githubImportStart }));
    await waitFor(() => expect(onImported).toHaveBeenCalled());
    await waitFor(() => expect(api.listGitHubSources).toHaveBeenCalledTimes(2));
  });

  it('reloads the sources when the refresh key changes', async () => {
    const listGitHubSources = vi.fn(async () => [source()]);
    const props = {
      t,
      api: { listGitHubSources } as never,
      serverId: 'srv_1',
      status,
      packages: [],
      onImported: vi.fn(),
    };
    const { rerender } = render(<GitHubSourcesSection {...props} refreshKey={0} />);
    await screen.findByText('ggml-org/llama.cpp');
    expect(listGitHubSources).toHaveBeenCalledTimes(1);
    rerender(<GitHubSourcesSection {...props} refreshKey={1} />);
    await waitFor(() => expect(listGitHubSources).toHaveBeenCalledTimes(2));
  });

  it('saves a changed mode and shows the source the server answers', async () => {
    const { api } = setup();
    const dialog = await openSettings();
    fireEvent.change(within(dialog).getByLabelText(t.githubSourceMode), {
      target: { value: 'notify' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.githubSourceSave }));
    await waitFor(() =>
      expect(api.updateGitHubSource).toHaveBeenCalledWith('srv_1', 'gsr_1', {
        mode: 'notify',
        check_interval_seconds: 21600,
        keep_versions: 3,
        tracked: [],
      }),
    );
    const row = await rowOf('ggml-org/llama.cpp');
    await waitFor(() => expect(within(row).getByText(t.githubModeNotify)).toBeInTheDocument());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('rejects an interval below 0.25 h client-side with the server bounds', async () => {
    const { api } = setup();
    const dialog = await openSettings();
    const hours = within(dialog).getByLabelText(t.githubCheckIntervalHours);
    expect(hours).toHaveValue('6');
    fireEvent.change(hours, { target: { value: '0.2' } });
    expect(within(dialog).getByText(t.githubCheckIntervalRange(0.25, 168))).toBeInTheDocument();
    const save = within(dialog).getByRole('button', { name: t.githubSourceSave });
    expect(save).toBeDisabled();
    fireEvent.click(save);
    expect(api.updateGitHubSource).not.toHaveBeenCalled();
    fireEvent.change(hours, { target: { value: '0,25' } });
    fireEvent.click(save);
    await waitFor(() =>
      expect(api.updateGitHubSource).toHaveBeenCalledWith(
        'srv_1',
        'gsr_1',
        expect.objectContaining({ check_interval_seconds: 900 }),
      ),
    );
  });

  it("shows the server's message when it refuses the settings", async () => {
    setup({
      updateGitHubSource: vi.fn(async () => {
        throw new PortalApiError(
          400,
          'storage.github_source_invalid',
          'check_interval_seconds must be 900 to 604800',
        );
      }),
    });
    const dialog = await openSettings();
    fireEvent.click(within(dialog).getByRole('button', { name: t.githubSourceSave }));
    expect(
      await within(dialog).findByText(
        `storage.github_source_invalid: ${t.errorStorageGitHubSourceInvalid} (check_interval_seconds must be 900 to 604800)`,
      ),
    ).toBeInTheDocument();
  });

  it('shows and saves the versions kept only for mode auto', async () => {
    const { api } = setup();
    const dialog = await openSettings();
    expect(within(dialog).queryByLabelText(t.githubKeepVersions)).toBeNull();
    fireEvent.change(within(dialog).getByLabelText(t.githubSourceMode), {
      target: { value: 'auto' },
    });
    const keep = within(dialog).getByLabelText(t.githubKeepVersions);
    expect(keep).toHaveValue('3');
    const save = within(dialog).getByRole('button', { name: t.githubSourceSave });
    fireEvent.change(keep, { target: { value: '51' } });
    expect(within(dialog).getByText(t.githubKeepVersionsRange(1, 50))).toBeInTheDocument();
    expect(save).toBeDisabled();
    fireEvent.change(keep, { target: { value: '5' } });
    fireEvent.click(save);
    await waitFor(() =>
      expect(api.updateGitHubSource).toHaveBeenCalledWith('srv_1', 'gsr_1', {
        mode: 'auto',
        check_interval_seconds: 21600,
        keep_versions: 5,
        tracked: [],
      }),
    );
  });

  it('tracks the complete builds picked in the track mode of the download dialog', async () => {
    const { api } = setup({
      listGitHubSources: vi.fn(async () => [source({ mode: 'auto' })]),
      requestGitHubListing: vi.fn(async () => listing()),
    });
    const settings = await openSettings();
    expect(within(settings).getByText(t.githubSourceNoTracked)).toBeInTheDocument();
    fireEvent.click(within(settings).getByRole('button', { name: t.githubTrackedChoose }));
    const picker = await screen.findByRole('dialog', {
      name: t.githubTrackTitle('ggml-org/llama.cpp'),
    });
    await within(picker).findByText(CUDA.replace('b13340', 'b13341'));
    // A shared runtime and an incomplete guess cannot be tracked.
    expect(within(picker).getByRole('checkbox', { name: CUDART })).toBeDisabled();
    expect(within(picker).getByRole('checkbox', { name: ODD })).toBeDisabled();
    expect(within(picker).getByText(CUDA_TRACK.pattern)).toBeInTheDocument();
    const track = within(picker).getByRole('button', { name: t.githubTrackStart });
    expect(track).toBeDisabled();
    fireEvent.click(
      within(picker).getByRole('checkbox', { name: CUDA.replace('b13340', 'b13341') }),
    );
    fireEvent.click(track);
    await waitFor(() =>
      expect(
        screen.queryByRole('dialog', { name: t.githubTrackTitle('ggml-org/llama.cpp') }),
      ).toBeNull(),
    );
    expect(within(settings).getByText(CUDA_TRACK.pattern)).toBeInTheDocument();
    expect(within(settings).queryByText(t.githubSourceNoTracked)).toBeNull();
    fireEvent.click(within(settings).getByRole('button', { name: t.githubSourceSave }));
    await waitFor(() =>
      expect(api.updateGitHubSource).toHaveBeenCalledWith('srv_1', 'gsr_1', {
        mode: 'auto',
        check_interval_seconds: 21600,
        keep_versions: 3,
        tracked: [CUDA_TRACK],
      }),
    );
  });

  it('stops tracking an asset', async () => {
    const { api } = setup({
      listGitHubSources: vi.fn(async () => [source({ mode: 'auto', tracked: [CUDA_TRACK] })]),
    });
    const settings = await openSettings();
    fireEvent.click(
      within(settings).getByRole('button', {
        name: `${t.githubTrackedRemove}: ${CUDA_TRACK.pattern}`,
      }),
    );
    expect(within(settings).queryByText(CUDA_TRACK.pattern)).toBeNull();
    fireEvent.click(within(settings).getByRole('button', { name: t.githubSourceSave }));
    await waitFor(() =>
      expect(api.updateGitHubSource).toHaveBeenCalledWith(
        'srv_1',
        'gsr_1',
        expect.objectContaining({ tracked: [] }),
      ),
    );
  });

  it('shows the notice of a notify source and opens the download dialog at its release', async () => {
    const { api } = setup({
      listGitHubSources: vi.fn(async () => [
        source({ mode: 'notify', available_tag: 'b13340', tracked: [CUDA_TRACK] }),
      ]),
      requestGitHubListing: vi.fn(async () => listing()),
    });
    const row = await rowOf('ggml-org/llama.cpp');
    expect(within(row).getByText(t.githubSourceAvailable('b13340'))).toBeInTheDocument();
    fireEvent.click(within(row).getByRole('button', { name: `${t.githubSourceDownload} b13340` }));
    expect(await screen.findByText(t.githubImportTitle('ggml-org/llama.cpp'))).toBeInTheDocument();
    await waitFor(() => expect(api.requestGitHubListing).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByLabelText(t.githubRelease)).toHaveValue('b13340'));
    expect(screen.getByText(CUDA)).toBeInTheDocument();
  });

  it('shows no notice outside mode notify', async () => {
    setup({
      listGitHubSources: vi.fn(async () => [
        source({ mode: 'auto', available_tag: 'b13340', tracked: [CUDA_TRACK] }),
      ]),
    });
    await rowOf('ggml-org/llama.cpp');
    expect(screen.queryByText(t.githubSourceAvailable('b13340'))).toBeNull();
  });

  it('shows the state of each source', async () => {
    const checked = '2026-12-10T08:00:00Z';
    setup({
      listGitHubSources: vi.fn(async () => [
        source({
          id: 'a',
          repo: 'o/rate',
          mode: 'notify',
          state: 'rate_limited',
          error: 'github.rate_limited',
          tracked: [CUDA_TRACK],
        }),
        source({
          id: 'b',
          repo: 'o/err',
          mode: 'auto',
          state: 'error',
          error: 'storage.package_exists',
          tracked: [CUDA_TRACK],
        }),
        source({
          id: 'c',
          repo: 'o/blocked',
          mode: 'auto',
          state: 'retention_blocked',
          error: 'storage.retention_blocked',
          tracked: [CUDA_TRACK],
        }),
        source({
          id: 'd',
          repo: 'o/ok',
          mode: 'notify',
          last_checked_at: checked,
          tracked: [CUDA_TRACK],
        }),
        source({ id: 'e', repo: 'o/new', mode: 'auto', tracked: [CUDA_TRACK] }),
        source({ id: 'f', repo: 'o/manual' }),
      ]),
    });
    expect(
      within(await rowOf('o/rate')).getByText(t.githubSourceStateRateLimited),
    ).toBeInTheDocument();
    expect(within(await rowOf('o/err')).getByText(t.errorStoragePackageExists)).toBeInTheDocument();
    expect(
      within(await rowOf('o/blocked')).getByText(t.githubSourceStateRetentionBlocked),
    ).toBeInTheDocument();
    const ok = await rowOf('o/ok');
    expect(within(ok).getByText(t.githubSourceStateOk)).toBeInTheDocument();
    expect(
      within(ok).getByText(t.githubSourceLastChecked(formatDate(checked, ''))),
    ).toBeInTheDocument();
    expect(within(await rowOf('o/new')).getByText(t.githubSourceNotChecked)).toBeInTheDocument();
    const manual = await rowOf('o/manual');
    expect(within(manual).getByText(t.githubSourceStateManual)).toBeInTheDocument();
    expect(within(manual).getByText(t.githubModeManual)).toBeInTheDocument();
  });

  it('keeps the title of the settings while they close', async () => {
    setup();
    const dialog = await openSettings();
    fireEvent.click(within(dialog).getByRole('button', { name: t.storageDeleteCancel }));
    // The dialog fades out still naming the repository.
    expect(screen.getByText(t.githubSourceSettingsTitle('ggml-org/llama.cpp'))).toBeInTheDocument();
    expect(screen.queryByText(t.githubSourceSettingsTitle('').trim())).toBeNull();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('starts the settings afresh after a cancelled edit', async () => {
    setup();
    let dialog = await openSettings();
    fireEvent.change(within(dialog).getByLabelText(t.githubCheckIntervalHours), {
      target: { value: '12' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.storageDeleteCancel }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    dialog = await openSettings();
    expect(within(dialog).getByLabelText(t.githubCheckIntervalHours)).toHaveValue('6');
  });

  it("shows the server's message with any refusal that carries one", async () => {
    setup({
      updateGitHubSource: vi.fn(async () => {
        throw new PortalApiError(404, 'storage.github_source_not_found', 'source gsr_1 is gone');
      }),
    });
    const dialog = await openSettings();
    fireEvent.click(within(dialog).getByRole('button', { name: t.githubSourceSave }));
    expect(
      await within(dialog).findByText(
        `storage.github_source_not_found: ${t.errorStorageGitHubSourceNotFound} (source gsr_1 is gone)`,
      ),
    ).toBeInTheDocument();
  });
});
