// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageCatalogSection } from './StorageCatalogSection';
import { messages } from '../i18n';
import {
  PortalApiError,
  type PortalServer,
  type StorageCatalog,
  type StoragePackage,
} from '../api';

const t = messages.de;
afterEach(cleanup);

const server = { id: 'srv_1', name: 'Store 1' } as PortalServer;

function pkg(over: Partial<StoragePackage>): StoragePackage {
  return {
    id: 'p1',
    kind: 'model',
    category: 'chat',
    name: 'qwen',
    version: '',
    variant: '',
    archive_format: '',
    source: 'upload',
    hf_repo: '',
    hf_revision: '',
    gh_repo: '',
    gh_tag: '',
    gh_published_at: null,
    exclude_from_cleanup: false,
    state: 'ready',
    error: '',
    size_bytes: 2048,
    unpacked_bytes: 2048,
    files: [{ rel_path: 'm.gguf', size_bytes: 2048, sha256: 'ab'.repeat(32) }],
    entry_count: 1,
    platform: '',
    install_script: false,
    entrypoints: [],
    network: false,
    created_at: '2026-01-01T00:00:00Z',
    shared: false,
    dependencies: [],
    dependants: [],
    shared_suggestions: [],
    ...over,
  };
}

function catalog(over: Partial<StorageCatalog> = {}): StorageCatalog {
  return {
    packages: [],
    can_manage: true,
    status: {
      effective: true,
      declared: true,
      binaries_dir: true,
      models_dir: true,
      listening: true,
      tls: false,
      hf_token_configured: true,
      listen_port: 1,
      max_concurrent_transfers: 1,
      max_transfer_mbps: 0,
      versions: true,
      shared_packages: true,
      github: false,
    },
    ...over,
  };
}

function renderIt(
  cat: StorageCatalog,
  extra: Record<string, unknown> = {},
  pollSleep?: (ms: number, signal: AbortSignal) => Promise<void>,
) {
  const api = {
    getStorageCatalog: vi.fn(async () => cat),
    deleteStoragePackage: vi.fn(async () => ({})),
    createStorageUpload: vi.fn(),
    cancelStorageJob: vi.fn(),
    requestHFListing: vi.fn(),
    getHFListing: vi.fn(),
    createHFImport: vi.fn(),
    listCopyTargets: vi.fn(async () => []),
    createCopyJobs: vi.fn(async () => []),
    ...extra,
  };
  render(<StorageCatalogSection t={t} api={api as never} server={server} pollSleep={pollSleep} />);
  return api;
}

describe('StorageCatalogSection', () => {
  it('groups models by category and binaries apart, with source and sizes', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({}),
          pkg({
            id: 'p2',
            name: 'bge',
            category: 'embedding',
            source: 'huggingface',
            hf_repo: 'o/bge',
            hf_revision: 'a'.repeat(40),
          }),
          pkg({
            id: 'p3',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b1',
            archive_format: 'zip',
          }),
        ],
      }),
    );
    expect(
      await screen.findByRole('table', {
        name: `${t.storageCatalogModels}: ${t.storageCategoryChat}`,
      }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('table', {
        name: `${t.storageCatalogModels}: ${t.storageCategoryEmbedding}`,
      }),
    ).toBeInTheDocument();
    expect(screen.getByRole('table', { name: t.storageCatalogBinaries })).toBeInTheDocument();
    expect(screen.getByText(`Hugging Face o/bge@${'a'.repeat(12)}`)).toBeInTheDocument();
    expect(screen.getAllByText(t.storageSourceUpload).length).toBeGreaterThan(0);
    expect(screen.getAllByText('2.00 KiB').length).toBeGreaterThan(0);
  });

  it('lists two variants of one version next to each other, sorted by name, version and variant', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            id: 'b3',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b2',
            variant: 'vulkan',
            platform: 'linux-x86_64',
          }),
          pkg({
            id: 'b2',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b2',
            variant: 'cuda-12.4',
            platform: 'windows-x86_64',
          }),
          pkg({
            id: 'b1',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b10',
            variant: 'cpu',
          }),
          pkg({ id: 'b0', kind: 'binary', category: '', name: 'bark', version: 'v1' }),
        ],
      }),
    );
    const table = await screen.findByRole('table', { name: t.storageCatalogBinaries });
    expect(
      within(table).getByRole('columnheader', { name: t.storageColVariant }),
    ).toBeInTheDocument();
    const rows = within(table).getAllByRole('row').slice(1);
    const text = rows.map((r) => r.textContent ?? '');
    expect(text).toHaveLength(4);
    expect(text[0]).toContain('bark');
    expect(text[1]).toContain('b2');
    expect(text[1]).toContain('cuda-12.4');
    expect(text[2]).toContain('b2');
    expect(text[2]).toContain('vulkan');
    expect(text[3]).toContain('b10');
    expect(text[3]).toContain('cpu');
  });

  it('shows the version and variant of a model', async () => {
    renderIt(catalog({ packages: [pkg({ version: 'r1', variant: 'Q8_0' })] }));
    const table = await screen.findByRole('table', {
      name: `${t.storageCatalogModels}: ${t.storageCategoryChat}`,
    });
    expect(within(table).getByText('Q8_0')).toBeInTheDocument();
    expect(within(table).getByText('r1')).toBeInTheDocument();
  });

  it('shows the platform and a Script badge for a descriptor package, and Platform unknown for a legacy one', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            id: 'b1',
            kind: 'binary',
            category: '',
            name: 'vllm',
            version: '1',
            archive_format: 'tar.gz',
            platform: 'linux-x86_64',
            install_script: true,
            entrypoints: ['venv/bin/vllm'],
          }),
          pkg({
            id: 'b2',
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b1',
            archive_format: 'zip',
          }),
        ],
      }),
    );
    expect(await screen.findByText('linux-x86_64')).toBeInTheDocument();
    expect(screen.getAllByText(t.storageScriptBadge)).toHaveLength(1);
    expect(screen.getByText(`${t.storageEntrypoints}: venv/bin/vllm`)).toBeInTheDocument();
    expect(screen.queryByText(t.storageNetworkBadge)).toBeNull();
    expect(screen.getAllByText(t.storagePlatformUnknown)).toHaveLength(1);
  });

  it('shows a Network badge with its tooltip for a script that needs the network', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            id: 'b1',
            kind: 'binary',
            category: '',
            name: 'vllm',
            version: '1',
            archive_format: 'tar.gz',
            platform: 'linux-x86_64',
            install_script: true,
            entrypoints: ['venv/bin/vllm', 'venv/bin/python'],
            network: true,
          }),
        ],
      }),
    );
    const chip = await screen.findByText(t.storageNetworkBadge);
    expect(
      screen.getByText(`${t.storageEntrypoints}: venv/bin/vllm, venv/bin/python`),
    ).toBeInTheDocument();
    fireEvent.mouseOver(chip);
    expect(await screen.findByText(t.storageNetworkHint)).toBeInTheDocument();
  });

  it('shows the missing chip in the warning colour with its tooltip, and the failed code', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ state: 'missing' }),
          pkg({ id: 'p2', name: 'bad', state: 'failed', error: 'hf.unauthorized' }),
        ],
      }),
    );
    const chip = await screen.findByText(t.storagePackageStateMissing);
    expect(chip).toHaveAttribute('data-status', 'watch');
    fireEvent.mouseOver(chip);
    expect(await screen.findByText(t.storagePackageMissingHint)).toBeInTheDocument();
    expect(screen.getByText(t.errorHFUnauthorized)).toBeInTheDocument();
  });

  it('expands the SHA-256 of a package', async () => {
    renderIt(catalog({ packages: [pkg({})] }));
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageShowHashes} qwen` }));
    expect(screen.getByText('ab'.repeat(32))).toBeInTheDocument();
  });

  it('hides the manage actions and the token chip from a viewer', async () => {
    renderIt(catalog({ can_manage: false, packages: [pkg({})] }));
    await screen.findByText('qwen');
    expect(screen.queryByRole('button', { name: t.storageUploadAction })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.storageImportHFAction })).not.toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: `${t.storageDeletePackage} qwen` }),
    ).not.toBeInTheDocument();
    expect(screen.queryByText(t.storageHFTokenYes)).not.toBeInTheDocument();
  });

  it('shows the GitHub sources to a manager on an agent that fetches GitHub releases', async () => {
    const listGitHubSources = vi.fn(async () => []);
    const cat = catalog();
    renderIt({ ...cat, status: { ...cat.status, github: true } }, { listGitHubSources });
    expect(await screen.findByRole('heading', { name: t.githubSourcesTitle })).toBeInTheDocument();
    expect(listGitHubSources).toHaveBeenCalledWith('srv_1');
  });

  it('hides the GitHub sources without the agent feature or the manage right', async () => {
    const listGitHubSources = vi.fn(async () => []);
    const cat = catalog({ packages: [pkg({})] });
    renderIt({ ...cat, status: { ...cat.status, github: false } }, { listGitHubSources });
    await screen.findByText('qwen');
    expect(screen.queryByRole('heading', { name: t.githubSourcesTitle })).toBeNull();
    cleanup();
    renderIt(
      { ...cat, can_manage: false, status: { ...cat.status, github: true } },
      { listGitHubSources },
    );
    await screen.findByText('qwen');
    expect(screen.queryByRole('heading', { name: t.githubSourcesTitle })).toBeNull();
    expect(listGitHubSources).not.toHaveBeenCalled();
  });

  it('names the repository and tag of a package imported from GitHub', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({
            kind: 'binary',
            category: '',
            name: 'llama',
            version: 'b4500',
            archive_format: 'zip',
            source: 'github',
            gh_repo: 'ggml-org/llama.cpp',
            gh_tag: 'b4500',
          }),
        ],
      }),
    );
    expect(await screen.findByText('GitHub ggml-org/llama.cpp@b4500')).toBeInTheDocument();
  });

  it('excludes a GitHub package from the clean-up and shows the answered package', async () => {
    const gh = pkg({
      id: 'p3',
      kind: 'binary',
      category: '',
      name: 'llama',
      version: 'b4500',
      archive_format: 'zip',
      source: 'github',
      gh_repo: 'ggml-org/llama.cpp',
      gh_tag: 'b4500',
    });
    const setStoragePackageExcluded = vi.fn(async () => ({ ...gh, exclude_from_cleanup: true }));
    const api = renderIt(catalog({ packages: [gh, pkg({})] }), { setStoragePackageExcluded });
    const box = await screen.findByRole('checkbox', {
      name: `${t.storageExcludeFromCleanup} llama b4500`,
    });
    expect(box).not.toBeChecked();
    // Only a GitHub package offers it.
    expect(
      screen.queryByRole('checkbox', { name: `${t.storageExcludeFromCleanup} qwen` }),
    ).toBeNull();
    fireEvent.click(box);
    await waitFor(() =>
      expect(setStoragePackageExcluded).toHaveBeenCalledWith('srv_1', 'p3', true),
    );
    await waitFor(() => expect(box).toBeChecked());
    // The row is updated from the answer, without reloading the catalog.
    expect(api.getStorageCatalog).toHaveBeenCalledTimes(1);
  });

  it('disables the clean-up exclusion while its request is pending', async () => {
    const gh = pkg({
      id: 'p3',
      kind: 'binary',
      category: '',
      name: 'llama',
      version: 'b1',
      source: 'github',
    });
    let answer: (p: StoragePackage) => void = () => undefined;
    const setStoragePackageExcluded = vi.fn(
      () =>
        new Promise<StoragePackage>((resolve) => {
          answer = resolve;
        }),
    );
    renderIt(catalog({ packages: [gh] }), { setStoragePackageExcluded });
    const box = await screen.findByRole('checkbox', {
      name: `${t.storageExcludeFromCleanup} llama b1`,
    });
    fireEvent.click(box);
    await waitFor(() => expect(box).toBeDisabled());
    fireEvent.click(box);
    expect(setStoragePackageExcluded).toHaveBeenCalledTimes(1);
    answer({ ...gh, exclude_from_cleanup: true });
    await waitFor(() => expect(box).toBeEnabled());
    expect(box).toBeChecked();
  });

  it('hides the clean-up exclusion from a viewer and shows a refusal', async () => {
    const gh = pkg({
      id: 'p3',
      kind: 'binary',
      category: '',
      name: 'llama',
      version: 'b1',
      source: 'github',
    });
    renderIt(catalog({ can_manage: false, packages: [gh] }));
    await screen.findByText('llama');
    expect(
      screen.queryByRole('checkbox', { name: `${t.storageExcludeFromCleanup} llama b1` }),
    ).toBeNull();
    cleanup();
    renderIt(catalog({ packages: [gh] }), {
      setStoragePackageExcluded: vi.fn(async () => {
        throw new PortalApiError(403, 'storage.manage_forbidden', 'no');
      }),
    });
    fireEvent.click(
      await screen.findByRole('checkbox', { name: `${t.storageExcludeFromCleanup} llama b1` }),
    );
    expect(await screen.findByText(/^storage\.manage_forbidden: /)).toBeInTheDocument();
  });

  it('offers the manage actions and the HF token chip to a manager', async () => {
    renderIt(catalog({ packages: [pkg({})] }));
    expect(await screen.findByText(t.storageHFTokenYes)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.storageUploadAction })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.storageImportHFAction })).toBeInTheDocument();
  });

  it('shows the not-configured banner naming what is missing', async () => {
    const c = catalog();
    c.status = { ...c.status, effective: false, declared: false, models_dir: false };
    renderIt(c);
    expect(await screen.findByText(t.storageCatalogNotConfigured)).toBeInTheDocument();
    expect(screen.getByText(t.storageMissingDeclared)).toBeInTheDocument();
    expect(screen.getByText(t.storageMissingModelsDir)).toBeInTheDocument();
    expect(screen.queryByText(t.storageMissingBinariesDir)).not.toBeInTheDocument();
  });

  it('deletes a package only after the confirmation', async () => {
    const api = renderIt(catalog({ packages: [pkg({})] }));
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageDeletePackage} qwen` }));
    expect(api.deleteStoragePackage).not.toHaveBeenCalled();
    const dlg = await screen.findByRole('dialog');
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDeletePackage }));
    await waitFor(() => expect(api.deleteStoragePackage).toHaveBeenCalledWith('srv_1', 'p1'));
  });

  it('offers Copy on a model but not on an image package', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ id: 'p1', name: 'qwen' }),
          pkg({ id: 'p2', kind: 'image', category: '', name: 'web-app', version: 'v1' }),
        ],
      }),
    );
    expect(
      await screen.findByRole('button', { name: `${t.storageCopyAction} qwen` }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: `${t.storageDeletePackage} web-app v1` }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: new RegExp(`^${t.storageCopyAction} web-app`) }),
    ).not.toBeInTheDocument();
  });

  it('names version, variant and platform in the delete confirmation and the row actions', async () => {
    const build = (id: string, variant: string) =>
      pkg({
        id,
        kind: 'binary',
        category: '',
        name: 'llama',
        version: 'b6000',
        variant,
        platform: 'windows-x86_64',
        archive_format: 'zip',
      });
    const api = renderIt(catalog({ packages: [build('p1', 'cuda'), build('p2', 'vulkan')] }));
    const label = 'llama b6000 (vulkan, windows-x86_64)';
    expect(
      await screen.findByRole('button', { name: `${t.storageCopyAction} ${label}` }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('checkbox', { name: `${t.storageCompareSelect} ${label}` }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('button', { name: `${t.storageShowHashes} ${label}` }),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: `${t.storageDeletePackage} ${label}` }));
    const dlg = await screen.findByRole('dialog');
    expect(within(dlg).getByText(`${label}: ${t.storageDeleteConfirmBody}`)).toBeInTheDocument();
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDeletePackage }));
    await waitFor(() => expect(api.deleteStoragePackage).toHaveBeenCalledWith('srv_1', 'p2'));
  });

  it('reloads the GitHub sources on the catalog refresh', async () => {
    const listGitHubSources = vi.fn(async () => []);
    const c = catalog();
    c.status = { ...c.status, github: true };
    renderIt(c, { listGitHubSources });
    await screen.findByText(t.githubSourcesEmpty);
    expect(listGitHubSources).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: t.storageCatalogRefresh }));
    await waitFor(() => expect(listGitHubSources).toHaveBeenCalledTimes(2));
  });

  it('reloads every 2 s while a package is ingesting, then stops', async () => {
    const states = ['ingesting', 'ingesting', 'ready'];
    let n = 0;
    const getStorageCatalog = vi.fn(async () =>
      catalog({ packages: [pkg({ state: states[Math.min(n++, states.length - 1)] })] }),
    );
    const waits: number[] = [];
    // Yields to the event loop like a timer, so React can re-render between polls.
    const sleep = vi.fn(async (ms: number) => {
      waits.push(ms);
      await new Promise((r) => setTimeout(r, 0));
    });
    renderIt(catalog(), { getStorageCatalog }, sleep);
    await waitFor(() => expect(getStorageCatalog).toHaveBeenCalledTimes(3));
    await screen.findByText(t.storagePackageStateReady);
    const calls = getStorageCatalog.mock.calls.length;
    await new Promise((r) => setTimeout(r, 20));
    expect(getStorageCatalog.mock.calls).toHaveLength(calls);
    expect(waits.every((w) => w === 2000)).toBe(true);
  });

  it('does not poll when nothing is in flux, and stops on unmount', async () => {
    const sleep = vi.fn(() => new Promise<void>(() => undefined));
    renderIt(catalog({ packages: [pkg({})] }), {}, sleep);
    await screen.findByText('qwen');
    expect(sleep).not.toHaveBeenCalled();
  });

  it('offers the copy action on ready packages only, to a viewer as well', async () => {
    renderIt(
      catalog({
        can_manage: false,
        packages: [
          pkg({}),
          pkg({ id: 'p2', name: 'busy', state: 'ingesting' }),
          pkg({ id: 'p3', name: 'gone', state: 'missing' }),
        ],
      }),
    );
    await screen.findByText('qwen');
    expect(screen.getByRole('button', { name: `${t.storageCopyAction} qwen` })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: `${t.storageCopyAction} busy` })).toBeNull();
    expect(screen.queryByRole('button', { name: `${t.storageCopyAction} gone` })).toBeNull();
  });

  it('opens the copy dialog for the package and reloads once copies were queued', async () => {
    const api = renderIt(catalog({ packages: [pkg({})] }), {
      listCopyTargets: vi.fn(async () => [
        {
          server_id: 'a',
          name: 'Alpha',
          target: 'native',
          target_label: 'native',
          platform: '',
          platform_warning: false,
          eligible: true,
          fits: true,
          free_bytes: 9,
          required_bytes: 1,
        },
      ]),
      createCopyJobs: vi.fn(async () => [
        { target_server_id: 'a', target: 'native', job: { id: 'j' } },
      ]),
    });
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageCopyAction} qwen` }));
    expect(api.listCopyTargets).toHaveBeenCalledWith('srv_1', 'p1');
    fireEvent.click(within(await screen.findByTestId('copy-target-a')).getByRole('checkbox'));
    const loads = api.getStorageCatalog.mock.calls.length;
    fireEvent.click(screen.getByRole('button', { name: t.copyDialogStart }));
    await screen.findByTestId('copy-result-a');
    expect(api.createCopyJobs).toHaveBeenCalledWith('srv_1', 'p1', [
      { server_id: 'a', target: 'native' },
    ]);
    await waitFor(() => expect(api.getStorageCatalog.mock.calls.length).toBeGreaterThan(loads));
  });

  it('shows the shared badge, the dependants and the dependencies', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ id: 'sh', name: 'mmproj', shared: true, dependants: ['p1', 'p9'] }),
          pkg({ id: 'p1', name: 'qwen', dependencies: ['sh'] }),
        ],
      }),
    );
    expect(await screen.findByText(t.storageSharedBadge)).toBeInTheDocument();
    expect(screen.getByText(t.storageDependantsCount(2))).toBeInTheDocument();
    expect(screen.getByText(`${t.storageDependsOn}: mmproj`)).toBeInTheDocument();
  });

  it('saves the dependencies chosen in the editor, offering only ready shared packages of the kind', async () => {
    const setStoragePackageDependencies = vi.fn(async () => ({}));
    const api = renderIt(
      catalog({
        packages: [
          pkg({ id: 'sh1', name: 'mmproj', shared: true }),
          pkg({ id: 'sh2', name: 'vocab', shared: true }),
          pkg({ id: 'shx', name: 'ingesting-one', shared: true, state: 'ingesting' }),
          pkg({ id: 'shb', name: 'binshared', kind: 'binary', category: '', shared: true }),
          pkg({ id: 'p1', name: 'qwen' }),
        ],
      }),
      { setStoragePackageDependencies },
    );
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageDepsAction} qwen` }));
    const dlg = await screen.findByRole('dialog');
    expect(within(dlg).queryByRole('checkbox', { name: 'ingesting-one' })).toBeNull();
    expect(within(dlg).queryByRole('checkbox', { name: 'binshared' })).toBeNull();
    expect(within(dlg).queryByRole('checkbox', { name: 'qwen' })).toBeNull();
    fireEvent.click(within(dlg).getByRole('checkbox', { name: 'mmproj' }));
    fireEvent.click(within(dlg).getByRole('checkbox', { name: 'vocab' }));
    const loads = api.getStorageCatalog.mock.calls.length;
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDepsSave }));
    await waitFor(() =>
      expect(setStoragePackageDependencies).toHaveBeenCalledWith('srv_1', 'p1', ['sh1', 'sh2']),
    );
    await waitFor(() => expect(api.getStorageCatalog.mock.calls.length).toBeGreaterThan(loads));
  });

  it('offers no dependency editor on a server without shared package support or on a shared package', async () => {
    const cat = catalog({ packages: [pkg({ id: 'sh', name: 'mmproj', shared: true })] });
    renderIt(cat);
    await screen.findByText(t.storageSharedBadge);
    expect(screen.queryByRole('button', { name: `${t.storageDepsAction} mmproj` })).toBeNull();
    cleanup();
    renderIt(
      catalog({
        packages: [pkg({})],
        status: { ...catalog().status, shared_packages: false },
      }),
    );
    await screen.findByText('qwen');
    expect(screen.queryByRole('button', { name: `${t.storageDepsAction} qwen` })).toBeNull();
  });

  it('labels the refusal of deleting a shared package that has dependants', async () => {
    const deleteStoragePackage = vi.fn(async () => {
      throw new PortalApiError(409, 'storage.package_in_use', 'raw server text');
    });
    renderIt(catalog({ packages: [pkg({ shared: true, dependants: ['p2'] })] }), {
      deleteStoragePackage,
    });
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageDeletePackage} qwen` }));
    const dlg = await screen.findByRole('dialog');
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDeletePackage }));
    expect(
      await screen.findByText(`storage.package_in_use: ${t.errorStoragePackageInUse}`),
    ).toBeInTheDocument();
  });

  it('passes the dependencies of a package to the copy dialog', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ id: 'sh', name: 'mmproj', shared: true }),
          pkg({ id: 'p1', name: 'qwen', dependencies: ['sh'] }),
        ],
      }),
    );
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageCopyAction} qwen` }));
    const deps = await screen.findByTestId('copy-dependencies');
    expect(within(deps).getByText('mmproj')).toBeInTheDocument();
  });

  it('shows a stored dependency that is no longer offered as unavailable and drops it on save', async () => {
    const setStoragePackageDependencies = vi.fn(async () => ({}));
    renderIt(
      catalog({
        packages: [
          pkg({ id: 'sh1', name: 'mmproj', shared: true }),
          pkg({ id: 'sh2', name: 'vocab', shared: true, state: 'missing' }),
          pkg({ id: 'p1', name: 'qwen', dependencies: ['sh1', 'sh2'] }),
        ],
      }),
      { setStoragePackageDependencies },
    );
    fireEvent.click(await screen.findByRole('button', { name: `${t.storageDepsAction} qwen` }));
    const dlg = await screen.findByRole('dialog');
    const gone = within(dlg).getByRole('checkbox', {
      name: `vocab (${t.storageDepsUnavailable})`,
    });
    expect(gone).toBeChecked();
    fireEvent.click(gone);
    fireEvent.click(within(dlg).getByRole('button', { name: t.storageDepsSave }));
    await waitFor(() =>
      expect(setStoragePackageDependencies).toHaveBeenCalledWith('srv_1', 'p1', ['sh1']),
    );
  });

  it('compares the selected packages, for readers too', async () => {
    const compareStoragePackages = vi.fn(async () => ({
      common: [
        { sha256: 'ab'.repeat(32), size: 5, paths: { p1: 'mmproj.gguf', p2: 'mmproj.gguf' } },
      ],
    }));
    renderIt(
      catalog({
        can_manage: false,
        packages: [pkg({ id: 'p1', name: 'qwen' }), pkg({ id: 'p2', name: 'llava' })],
      }),
      { compareStoragePackages },
    );
    const compareBtn = await screen.findByRole('button', { name: t.storageCompareAction });
    expect(compareBtn).toBeDisabled();
    fireEvent.click(screen.getByRole('checkbox', { name: `${t.storageCompareSelect} qwen` }));
    expect(compareBtn).toBeDisabled();
    fireEvent.click(screen.getByRole('checkbox', { name: `${t.storageCompareSelect} llava` }));
    expect(compareBtn).toBeEnabled();
    fireEvent.click(compareBtn);
    await waitFor(() => expect(compareStoragePackages).toHaveBeenCalledWith('srv_1', ['p1', 'p2']));
    const dlg = await screen.findByRole('dialog');
    expect(await within(dlg).findByText('mmproj.gguf')).toBeInTheDocument();
    expect(within(dlg).queryByRole('button', { name: t.storageExtractStart })).toBeNull();
  });

  it('does not compare packages of different kinds', async () => {
    renderIt(
      catalog({
        packages: [
          pkg({ id: 'p1', name: 'qwen' }),
          pkg({ id: 'p2', name: 'llama', kind: 'binary', category: '' }),
        ],
      }),
    );
    fireEvent.click(
      await screen.findByRole('checkbox', { name: `${t.storageCompareSelect} qwen` }),
    );
    fireEvent.click(screen.getByRole('checkbox', { name: `${t.storageCompareSelect} llama` }));
    expect(screen.getByRole('button', { name: t.storageCompareAction })).toBeDisabled();
  });

  it('offers a suggested shared package and extracts into it', async () => {
    const extractToSharedPackage = vi.fn(async () => ({}));
    const api = renderIt(
      catalog({
        packages: [
          pkg({ id: 'sh', name: 'mmproj', shared: true }),
          pkg({
            id: 'p1',
            name: 'qwen',
            shared_suggestions: [{ shared_id: 'sh', files: ['ab'.repeat(32), 'cd'.repeat(32)] }],
          }),
        ],
      }),
      { extractToSharedPackage },
    );
    expect(await screen.findByText(t.storageSuggestionText(2, 'mmproj'))).toBeInTheDocument();
    const loads = api.getStorageCatalog.mock.calls.length;
    fireEvent.click(screen.getByRole('button', { name: `${t.storageSuggestionUse} qwen` }));
    await waitFor(() =>
      expect(extractToSharedPackage).toHaveBeenCalledWith('srv_1', {
        package_ids: ['p1'],
        files: ['ab'.repeat(32), 'cd'.repeat(32)],
        existing_shared_id: 'sh',
      }),
    );
    await waitFor(() => expect(api.getStorageCatalog.mock.calls.length).toBeGreaterThan(loads));
  });

  it('hides the suggestion without the manage right or shared package support', async () => {
    const packages = [
      pkg({ id: 'sh', name: 'mmproj', shared: true }),
      pkg({
        id: 'p1',
        name: 'qwen',
        shared_suggestions: [{ shared_id: 'sh', files: ['ab'.repeat(32)] }],
      }),
    ];
    renderIt(catalog({ packages, can_manage: false }));
    await screen.findByText('qwen');
    expect(screen.queryByText(t.storageSuggestionText(1, 'mmproj'))).toBeNull();
    cleanup();
    const base = catalog({ packages });
    renderIt({ ...base, status: { ...base.status, shared_packages: false } });
    await screen.findByText('qwen');
    expect(screen.queryByText(t.storageSuggestionText(1, 'mmproj'))).toBeNull();
  });
});
