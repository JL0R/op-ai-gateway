// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadImage, WorkloadImageDetail } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { viewRegistry, type ViewGateCtx } from './views';
import { WorkloadImagesView, shortIndexDigest, type WorkloadImagesApi } from './WorkloadImagesView';

afterEach(cleanup);

const DIGEST = `sha256:${'ab12cd34ef56'}${'0'.repeat(52)}`;

const LIST: WorkloadImage[] = [
  {
    name: 'web-app',
    latest_version: '20261230-1000',
    latest_index_digest: DIGEST,
    versions: 3,
    platforms: ['linux/amd64', 'linux/arm64'],
    in_use: 2,
  },
  {
    name: 'worker',
    latest_version: '',
    latest_index_digest: '',
    versions: 1,
    platforms: [],
    in_use: 0,
  },
];

const DETAIL: WorkloadImageDetail = {
  name: 'web-app',
  latest_version: '20261230-1000',
  versions: [
    {
      version: '20261230-1000',
      reference: `op-images.invalid/web-app@${DIGEST}`,
      index_digest: DIGEST,
      image: {
        index_digest: DIGEST,
        reference: `op-images.invalid/web-app@${DIGEST}`,
        platforms: [
          {
            platform: 'linux/amd64',
            manifest_digest: `sha256:${'1'.repeat(64)}`,
            config_digest: `sha256:${'2'.repeat(64)}`,
            bytes: 2048,
            layers: 4,
            created: '',
          },
        ],
        version_label: '1.4.2',
        origin: 'upload',
        built_at: null,
        git_revision: '',
      },
      created_at: '2026-12-30T10:00:00Z',
      storage: [{ server_id: 's1', server_name: 'Store One', package_id: 'p1', state: 'ready' }],
      used_by: [
        {
          container_id: 'c1',
          name: 'Frontend',
          workload_type: 'generic',
          server_id: 'w1',
          server_name: 'Docker host',
        },
      ],
    },
    {
      version: '20261201-0900',
      reference: '',
      index_digest: '',
      image: {
        index_digest: '',
        reference: '',
        platforms: [],
        version_label: '',
        origin: '',
        built_at: null,
        git_revision: '',
      },
      created_at: '2026-12-01T09:00:00Z',
      storage: [{ server_id: 's1', server_name: 'Store One', package_id: 'p0', state: 'failed' }],
      used_by: [],
    },
  ],
};

describe.each(['de', 'en'] as const)('WorkloadImagesView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(list: WorkloadImage[] = LIST) {
    const api = {
      listWorkloadImages: vi.fn(async () => list),
      getWorkloadImage: vi.fn(async () => DETAIL),
      listStorageServers: vi.fn(async () => ({ data: [] })),
      getStorageCatalog: vi.fn(),
      createStorageUpload: vi.fn(),
      cancelStorageJob: vi.fn(),
      listStorageJobs: vi.fn(async () => []),
    } as unknown as WorkloadImagesApi;
    render(
      <ToastProvider>
        <WorkloadImagesView t={t} api={api} />
      </ToastProvider>,
    );
    return api;
  }

  it('lists images with latest version and in-use count', async () => {
    renderView();
    const row = (await screen.findByRole('button', { name: 'web-app' })).closest('tr');
    expect(row).not.toBeNull();
    const cells = within(row as HTMLElement);
    expect(cells.getByText('20261230-1000')).toBeInTheDocument();
    expect(cells.getByText('ab12cd34ef56')).toBeInTheDocument();
    expect(cells.getByText('linux/amd64, linux/arm64')).toBeInTheDocument();
    expect(cells.getByText('2')).toBeInTheDocument();
    expect(cells.getByText('3')).toBeInTheDocument();
    const other = screen.getByRole('button', { name: 'worker' }).closest('tr') as HTMLElement;
    expect(within(other).getByText(t.workloadImagesNoLatest)).toBeInTheDocument();
  });

  it('opens detail with versions, reference copy and used-by', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const api = renderView();
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    expect(await screen.findByText(t.workloadImageDetailTitle('web-app'))).toBeInTheDocument();
    expect(api.getWorkloadImage).toHaveBeenCalledWith('web-app');
    const newest = await screen.findByRole('article', { name: '20261230-1000' });
    expect(within(newest).getByText(`op-images.invalid/web-app@${DIGEST}`)).toBeInTheDocument();
    expect(within(newest).getByText('Frontend (Docker host)')).toBeInTheDocument();
    expect(within(newest).getByText('Store One')).toBeInTheDocument();
    expect(within(newest).getByText(/linux\/amd64: .*4/)).toBeInTheDocument();
    fireEvent.click(within(newest).getByRole('button', { name: t.workloadImageCopyReference }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith(`op-images.invalid/web-app@${DIGEST}`),
    );
    // Newest first; a version without metadata has no reference to copy.
    const articles = screen.getAllByRole('article');
    expect(articles.map((a) => a.getAttribute('aria-label'))).toEqual([
      '20261230-1000',
      '20261201-0900',
    ]);
    expect(within(articles[1]).getByText(t.workloadImageVersionPending)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImagesBack }));
    expect(screen.queryByText(t.workloadImageDetailTitle('web-app'))).not.toBeInTheDocument();
  });

  it('shows an empty state when no image exists', async () => {
    renderView([]);
    expect(await screen.findByText(t.workloadImagesEmpty)).toBeInTheDocument();
  });

  it('opens the upload dialog from the page action', async () => {
    renderView();
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageUploadAction }));
    expect(
      await screen.findByRole('dialog', { name: t.workloadImageUploadTitle }),
    ).toBeInTheDocument();
  });
});

describe('shortIndexDigest', () => {
  it('keeps the first 12 hex digits of the sha256 digest', () => {
    expect(shortIndexDigest(DIGEST)).toBe('ab12cd34ef56');
    expect(shortIndexDigest('')).toBe('');
  });
});

describe('workloadImages nav entry', () => {
  const base: ViewGateCtx = {
    isAdmin: false,
    systemAdminMode: false,
    netbirdModuleEnabled: false,
    certificatesModuleEnabled: false,
    vendorAccountsEnabled: false,
    storageEnabled: true,
    mirrorEnabled: false,
    workloadEnabled: true,
    mcpEnabled: false,
    hasWorkloadRight: false,
    agentsEnabled: false,
    canCreateOwnAgents: false,
    canManageAgentTemplates: false,
    filesEnabled: false,
  };

  it('hides the nav entry when the storage module is off', () => {
    const entry = viewRegistry.workloadImages;
    expect(entry.href).toBe('/workload-images');
    expect(entry.gate(base)).toBe(true);
    expect(entry.gate({ ...base, storageEnabled: false })).toBe(false);
    expect(entry.gate({ ...base, workloadEnabled: false })).toBe(false);
  });
});
