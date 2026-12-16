// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { GitHubImportDialog, GITHUB_POLL_MAX } from './GitHubImportDialog';
import { messages } from '../i18n';
import { PortalApiError } from '../api';
import type {
  GitHubAsset,
  GitHubListing,
  GitHubRelease,
  StorageAgentStatus,
  StoragePackage,
} from '../api';

const t = messages.de;
afterEach(cleanup);

const status = {
  binaries_dir: true,
  models_dir: true,
  effective: true,
  versions: true,
  shared_packages: true,
  github: true,
} as StorageAgentStatus;

const CUDA = 'llama-b4500-bin-win-cuda-12.4-x64.zip';
const CUDART = 'cudart-llama-bin-win-cuda-12.4-x64.zip';
const UBUNTU = 'llama-b4500-bin-ubuntu-x64.zip';
const ODD = 'odd-build.tar.gz';
const SUMS = 'checksums.txt';

function asset(over: Partial<GitHubAsset> & Pick<GitHubAsset, 'id' | 'name'>): GitHubAsset {
  return {
    size: 1024,
    sha256: 'a'.repeat(64),
    importable: true,
    guess: { name: '', version: '', variant: '', platform: '', shared: false, complete: false },
    suggested_dependencies: [],
    ...over,
  };
}

const b4500: GitHubRelease = {
  tag: 'b4500',
  published_at: '2026-12-01T10:00:00Z',
  prerelease: false,
  assets_truncated: false,
  assets: [
    asset({
      id: 1,
      name: CUDA,
      size: 2048,
      guess: {
        name: 'llama',
        version: 'b4500',
        variant: 'cuda-12.4',
        platform: 'windows-x86_64',
        shared: false,
        complete: true,
      },
      suggested_dependencies: [{ asset_id: 2 }],
    }),
    asset({
      id: 2,
      name: CUDART,
      guess: {
        name: 'cudart-llama',
        version: '12.4',
        variant: 'cuda-12.4',
        platform: 'windows-x86_64',
        shared: true,
        complete: true,
      },
    }),
    asset({
      id: 3,
      name: UBUNTU,
      guess: {
        name: 'llama',
        version: 'b4500',
        variant: '',
        platform: 'linux-x86_64',
        shared: false,
        complete: true,
      },
    }),
    asset({
      id: 4,
      name: ODD,
      guess: {
        name: '',
        version: 'b4500',
        variant: '',
        platform: '',
        shared: false,
        complete: false,
      },
    }),
    asset({ id: 5, name: SUMS, sha256: '', importable: false }),
  ],
};

const b4499: GitHubRelease = {
  tag: 'b4499',
  published_at: '2026-11-30T10:00:00Z',
  prerelease: true,
  assets_truncated: false,
  assets: [
    asset({
      id: 11,
      name: 'llama-b4499-bin-macos-arm64.zip',
      guess: {
        name: 'llama',
        version: 'b4499',
        variant: '',
        platform: 'darwin-arm64',
        shared: false,
        complete: true,
      },
    }),
  ],
};

function listing(over: Partial<GitHubListing> = {}): GitHubListing {
  return {
    request_id: 'ghl_1',
    state: 'ready',
    repo: 'ggml-org/llama.cpp',
    error_code: '',
    rate_limit_reset: null,
    truncated: false,
    releases: [b4500, b4499],
    ...over,
  };
}

function setup(
  over: Record<string, unknown> = {},
  st: StorageAgentStatus = status,
  packages: StoragePackage[] = [],
) {
  const api = {
    requestGitHubListing: vi.fn(async () => listing({ state: 'pending', releases: [] })),
    getGitHubListing: vi.fn(async () => listing()),
    createGitHubImport: vi.fn(async () => []),
    ...over,
  };
  const sleep = vi.fn(async () => undefined);
  const onDone = vi.fn();
  const utils = render(
    <GitHubImportDialog
      serverId="srv_1"
      repo="ggml-org/llama.cpp"
      status={st}
      packages={packages}
      open
      onClose={vi.fn()}
      onDone={onDone}
      t={t}
      api={api as never}
      sleep={sleep}
    />,
  );
  return { api, sleep, onDone, ...utils };
}

const pick = (name: string) => fireEvent.click(screen.getByRole('checkbox', { name }));
const field = (col: string, name: string) => screen.getByLabelText(`${col}: ${name}`);
const submit = () => screen.getByRole('button', { name: t.githubImportStart });

describe('GitHubImportDialog', () => {
  it('lists the releases and the assets of the newest with their guesses', async () => {
    const { api } = setup();
    expect(await screen.findByText(CUDA)).toBeInTheDocument();
    expect(api.requestGitHubListing).toHaveBeenCalledWith('srv_1', { repo: 'ggml-org/llama.cpp' });
    expect(api.getGitHubListing).toHaveBeenCalledWith('srv_1', 'ghl_1');
    // Both releases are offered; the newest is shown.
    const release = screen.getByLabelText(t.githubRelease);
    expect(release).toHaveValue('b4500');
    expect(within(release).getAllByRole('option')).toHaveLength(2);
    // The guesses are shown before an asset is chosen.
    const row = screen.getByTestId('github-asset-1');
    expect(within(row).getByText('llama')).toBeInTheDocument();
    expect(within(row).getByText('cuda-12.4')).toBeInTheDocument();
    expect(within(row).getByText('windows-x86_64')).toBeInTheDocument();
    // An asset without a digest cannot be chosen.
    expect(screen.getByRole('checkbox', { name: SUMS })).toBeDisabled();
    // Another release shows its own assets.
    fireEvent.change(release, { target: { value: 'b4499' } });
    expect(await screen.findByText('llama-b4499-bin-macos-arm64.zip')).toBeInTheDocument();
    expect(screen.queryByText(CUDA)).toBeNull();
  });

  it('pre-ticks the cudart suggestion and posts the expected request', async () => {
    const { api, onDone } = setup();
    await screen.findByText(CUDA);
    pick(CUDA);
    // The chosen asset's guesses are editable inputs now.
    expect(field(t.githubColName, CUDA)).toHaveValue('llama');
    expect(field(t.githubColVersion, CUDA)).toHaveValue('b4500');
    expect(field(t.githubColVariant, CUDA)).toHaveValue('cuda-12.4');
    expect(field(t.githubColPlatform, CUDA)).toHaveValue('windows-x86_64');
    // The suggested cudart is ticked as a dependency and chosen with it.
    const deps = screen.getByRole('group', { name: `${t.githubDependencies}: ${CUDA}` });
    expect(within(deps).getByRole('checkbox', { name: CUDART })).toBeChecked();
    const cudartRow = screen.getByTestId('github-asset-2');
    expect(within(cudartRow).getByRole('checkbox', { name: CUDART })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: `${t.githubColShared}: ${CUDART}` })).toBeChecked();
    fireEvent.click(submit());
    await waitFor(() =>
      expect(api.createGitHubImport).toHaveBeenCalledWith('srv_1', {
        request_id: 'ghl_1',
        tag: 'b4500',
        assets: [
          {
            asset_id: 1,
            name: 'llama',
            version: 'b4500',
            variant: 'cuda-12.4',
            platform: 'windows-x86_64',
            shared: false,
            depends_on_asset_ids: [2],
            depends_on_shared_ids: [],
          },
          {
            asset_id: 2,
            name: 'cudart-llama',
            version: '12.4',
            variant: 'cuda-12.4',
            platform: 'windows-x86_64',
            shared: true,
            depends_on_asset_ids: [],
            depends_on_shared_ids: [],
          },
        ],
      }),
    );
    expect(onDone).toHaveBeenCalled();
    expect(await screen.findByText(t.githubImportDone)).toBeInTheDocument();
  });

  it('drops an unticked suggestion from the request', async () => {
    const { api } = setup();
    await screen.findByText(CUDA);
    pick(CUDA);
    const deps = screen.getByRole('group', { name: `${t.githubDependencies}: ${CUDA}` });
    fireEvent.click(within(deps).getByRole('checkbox', { name: CUDART }));
    // The cudart asset stays chosen on its own.
    fireEvent.click(submit());
    await waitFor(() => expect(api.createGitHubImport).toHaveBeenCalled());
    const body = (api.createGitHubImport.mock.calls[0] as unknown[])[1] as {
      assets: { depends_on_asset_ids: number[] }[];
    };
    expect(body.assets[0].depends_on_asset_ids).toEqual([]);
  });

  it('drops the dependency on an asset that is no longer chosen as a shared package', async () => {
    const { api } = setup();
    await screen.findByText(CUDA);
    pick(CUDA);
    const cudartShared = screen.getByRole('checkbox', { name: `${t.githubColShared}: ${CUDART}` });
    fireEvent.click(cudartShared);
    const deps = screen.getByRole('group', { name: `${t.githubDependencies}: ${CUDA}` });
    // The dependency cannot be ticked while its target is not shared, and says why.
    const dep = within(deps).getByRole('checkbox', { name: CUDART });
    expect(dep).not.toBeChecked();
    expect(dep).toBeDisabled();
    expect(within(deps).getByText(t.githubDependencyNotShared)).toBeInTheDocument();
    // Marking the target shared again restores the ticked dependency.
    fireEvent.click(cudartShared);
    expect(within(deps).getByRole('checkbox', { name: CUDART })).toBeChecked();
    expect(within(deps).getByRole('checkbox', { name: CUDART })).toBeEnabled();
    expect(within(deps).queryByText(t.githubDependencyNotShared)).toBeNull();
    fireEvent.click(cudartShared);
    fireEvent.click(submit());
    await waitFor(() => expect(api.createGitHubImport).toHaveBeenCalled());
    const body = (api.createGitHubImport.mock.calls[0] as unknown[])[1] as {
      assets: { asset_id: number; shared: boolean; depends_on_asset_ids: number[] }[];
    };
    expect(body.assets.map((a) => [a.asset_id, a.shared, a.depends_on_asset_ids])).toEqual([
      [1, false, []],
      [2, false, []],
    ]);
  });

  it('pre-ticks a suggested existing shared package', async () => {
    const cudart = {
      id: 'pkg_cudart',
      name: 'cudart-llama',
      version: '12.4',
      variant: 'cuda-12.4',
      shared: true,
    } as StoragePackage;
    const rel: GitHubRelease = {
      ...b4500,
      assets: [{ ...b4500.assets[0], suggested_dependencies: [{ shared_id: 'pkg_cudart' }] }],
    };
    const { api } = setup(
      { getGitHubListing: vi.fn(async () => listing({ releases: [rel] })) },
      status,
      [cudart],
    );
    await screen.findByText(CUDA);
    pick(CUDA);
    const deps = screen.getByRole('group', { name: `${t.githubDependencies}: ${CUDA}` });
    expect(
      within(deps).getByRole('checkbox', { name: 'cudart-llama 12.4 (cuda-12.4)' }),
    ).toBeChecked();
    fireEvent.click(submit());
    await waitFor(() =>
      expect(api.createGitHubImport).toHaveBeenCalledWith(
        'srv_1',
        expect.objectContaining({
          assets: [
            expect.objectContaining({
              asset_id: 1,
              depends_on_asset_ids: [],
              depends_on_shared_ids: ['pkg_cudart'],
            }),
          ],
        }),
      ),
    );
  });

  it('keeps an incomplete asset from being submitted until name and variant are typed', async () => {
    const { api } = setup();
    await screen.findByText(ODD);
    pick(ODD);
    expect(submit()).toBeDisabled();
    expect(screen.getByText(t.githubFixFields)).toBeInTheDocument();
    fireEvent.change(field(t.githubColName, ODD), { target: { value: 'odd' } });
    expect(submit()).toBeDisabled();
    expect(screen.getByText(t.githubFixFields)).toBeInTheDocument();
    fireEvent.change(field(t.githubColVariant, ODD), { target: { value: 'cpu' } });
    expect(submit()).toBeEnabled();
    expect(screen.queryByText(t.githubFixFields)).toBeNull();
    // A missing version is named by the same hint.
    fireEvent.change(field(t.githubColVersion, ODD), { target: { value: '' } });
    expect(submit()).toBeDisabled();
    expect(screen.getByText(t.githubFixFields)).toBeInTheDocument();
    fireEvent.change(field(t.githubColVersion, ODD), { target: { value: 'b4500' } });
    fireEvent.change(field(t.githubColPlatform, ODD), { target: { value: 'linux-x86_64' } });
    fireEvent.click(submit());
    await waitFor(() =>
      expect(api.createGitHubImport).toHaveBeenCalledWith('srv_1', {
        request_id: 'ghl_1',
        tag: 'b4500',
        assets: [
          {
            asset_id: 4,
            name: 'odd',
            version: 'b4500',
            variant: 'cpu',
            platform: 'linux-x86_64',
            shared: false,
            depends_on_asset_ids: [],
            depends_on_shared_ids: [],
          },
        ],
      }),
    );
  });

  it('asks for no variant on an agent without versions, and none for a complete guess', async () => {
    setup({}, { ...status, versions: false });
    await screen.findByText(ODD);
    pick(CUDA);
    expect(screen.queryByText(t.githubFixFields)).toBeNull();
    pick(ODD);
    // Only the empty name is missing: there is no variant to enter.
    expect(screen.getByText(t.githubFixFields)).toBeInTheDocument();
    fireEvent.change(field(t.githubColName, ODD), { target: { value: 'odd' } });
    expect(screen.queryByText(t.githubFixFields)).toBeNull();
    expect(submit()).toBeEnabled();
  });

  it('submits a complete variant-less build without a variant', async () => {
    const { api } = setup();
    await screen.findByText(UBUNTU);
    pick(UBUNTU);
    expect(field(t.githubColVariant, UBUNTU)).toHaveValue('');
    expect(submit()).toBeEnabled();
    fireEvent.click(submit());
    await waitFor(() =>
      expect(api.createGitHubImport).toHaveBeenCalledWith(
        'srv_1',
        expect.objectContaining({
          assets: [expect.objectContaining({ asset_id: 3, variant: '', platform: 'linux-x86_64' })],
        }),
      ),
    );
  });

  it('refuses an unsafe name and needs a chosen asset', async () => {
    setup();
    await screen.findByText(UBUNTU);
    expect(submit()).toBeDisabled();
    pick(UBUNTU);
    fireEvent.change(field(t.githubColName, UBUNTU), { target: { value: 'a/b' } });
    expect(submit()).toBeDisabled();
  });

  it('hides variant, platform, shared and dependencies on an agent without versions and shared packages', async () => {
    const { api } = setup({}, { ...status, versions: false, shared_packages: false });
    await screen.findByText(CUDA);
    pick(CUDA);
    expect(screen.queryByLabelText(`${t.githubColVariant}: ${CUDA}`)).toBeNull();
    expect(screen.queryByLabelText(`${t.githubColPlatform}: ${CUDA}`)).toBeNull();
    expect(screen.queryByRole('group', { name: `${t.githubDependencies}: ${CUDA}` })).toBeNull();
    fireEvent.click(submit());
    await waitFor(() =>
      expect(api.createGitHubImport).toHaveBeenCalledWith('srv_1', {
        request_id: 'ghl_1',
        tag: 'b4500',
        assets: [
          {
            asset_id: 1,
            name: 'llama',
            version: 'b4500',
            variant: '',
            platform: '',
            shared: false,
            depends_on_asset_ids: [],
            depends_on_shared_ids: [],
          },
        ],
      }),
    );
  });

  it('shows a rate-limited listing with the reset time and retries with a new request', async () => {
    const reset = '2026-12-16T12:30:00Z';
    const { api } = setup({
      getGitHubListing: vi.fn(async () =>
        listing({
          state: 'failed',
          error_code: 'github.rate_limited',
          rate_limit_reset: reset,
          releases: [],
        }),
      ),
    });
    expect(await screen.findByText(t.errorGitHubRateLimited)).toBeInTheDocument();
    expect(
      screen.getByText(t.githubRateLimitResetAt(new Date(reset).toLocaleString())),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.hfRetry }));
    await waitFor(() => expect(api.requestGitHubListing).toHaveBeenCalledTimes(2));
  });

  it('says so when the repository has no releases', async () => {
    setup({ getGitHubListing: vi.fn(async () => listing({ releases: [] })) });
    expect(await screen.findByText(t.githubNoReleases)).toBeInTheDocument();
    expect(screen.queryByLabelText(t.githubRelease)).toBeNull();
  });

  it(`gives up after ${GITHUB_POLL_MAX} polls`, async () => {
    const pending = listing({ state: 'pending', releases: [] });
    const { api } = setup({ getGitHubListing: vi.fn(async () => pending) });
    expect(await screen.findByText(t.githubListingTimeout)).toBeInTheDocument();
    expect(api.getGitHubListing).toHaveBeenCalledTimes(GITHUB_POLL_MAX);
  });

  it('localizes a refused import and names the field', async () => {
    const err = new PortalApiError(
      400,
      'storage.github_import_invalid',
      'version must be a safe segment',
    );
    const { onDone } = setup({ createGitHubImport: vi.fn(async () => Promise.reject(err)) });
    await screen.findByText(UBUNTU);
    pick(UBUNTU);
    fireEvent.click(submit());
    expect(
      await screen.findByText(
        `storage.github_import_invalid: ${t.errorStorageGitHubImportInvalid} (version must be a safe segment)`,
      ),
    ).toBeInTheDocument();
    expect(onDone).not.toHaveBeenCalled();
  });

  it.each([
    ['storage.invalid_dependency', 'the shared package is for another platform'],
    ['storage.invalid_platform', 'the platform must be one of linux-x86_64'],
  ])('appends the message of a %s refusal', async (code, message) => {
    const err = new PortalApiError(400, code, message);
    setup({ createGitHubImport: vi.fn(async () => Promise.reject(err)) });
    await screen.findByText(UBUNTU);
    pick(UBUNTU);
    fireEvent.click(submit());
    expect(
      await screen.findByText(new RegExp(`^${code}: .+ \\(${message}\\)$`)),
    ).toBeInTheDocument();
  });

  it('opens at the given release when it is listed', async () => {
    render(
      <GitHubImportDialog
        serverId="srv_1"
        repo="ggml-org/llama.cpp"
        status={status}
        packages={[]}
        open
        initialTag="b4499"
        onClose={vi.fn()}
        onDone={vi.fn()}
        t={t}
        api={
          {
            requestGitHubListing: vi.fn(async () => listing()),
            getGitHubListing: vi.fn(),
            createGitHubImport: vi.fn(),
          } as never
        }
        sleep={vi.fn(async () => undefined)}
      />,
    );
    expect(await screen.findByText('llama-b4499-bin-macos-arm64.zip')).toBeInTheDocument();
    expect(screen.getByLabelText(t.githubRelease)).toHaveValue('b4499');
  });

  it('in track mode shows a tracked asset ticked and disabled and hands over only new ones', async () => {
    const onTrack = vi.fn();
    const onClose = vi.fn();
    render(
      <GitHubImportDialog
        serverId="srv_1"
        repo="ggml-org/llama.cpp"
        status={status}
        packages={[]}
        open
        mode="track"
        trackedPatterns={['llama-{build}-bin-ubuntu-x64.zip']}
        onTrack={onTrack}
        onClose={onClose}
        onDone={vi.fn()}
        t={t}
        api={
          {
            requestGitHubListing: vi.fn(async () => listing()),
            getGitHubListing: vi.fn(),
            createGitHubImport: vi.fn(),
          } as never
        }
        sleep={vi.fn(async () => undefined)}
      />,
    );
    const tracked = await screen.findByRole('checkbox', { name: UBUNTU });
    expect(tracked).toBeChecked();
    expect(tracked).toBeDisabled();
    expect(screen.getByRole('checkbox', { name: SUMS })).toBeDisabled();
    fireEvent.click(screen.getByRole('checkbox', { name: CUDA }));
    fireEvent.click(screen.getByRole('button', { name: t.githubTrackStart }));
    expect(onTrack).toHaveBeenCalledWith([
      {
        pattern: 'llama-{build}-bin-win-cuda-12.4-x64.zip',
        name: 'llama',
        variant: 'cuda-12.4',
        platform: 'windows-x86_64',
        shared: false,
      },
    ]);
    expect(onClose).toHaveBeenCalled();
  });
});
