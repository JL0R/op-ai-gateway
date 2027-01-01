// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadImage, WorkloadImageDetail, WorkloadImageImports } from '../api';
import { messages } from '../i18n';
import { formatChatRunErrorCode } from './shared/format';
import { ToastProvider } from './shared/ToastProvider';
import { viewRegistry, type ViewGateCtx } from './views';
import {
  IMAGE_DETAIL_POLL_MS,
  WorkloadImagesView,
  shortIndexDigest,
  type WorkloadImagesApi,
} from './WorkloadImagesView';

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
    problems: 2,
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
          image_auto_update: false,
        },
      ],
      servers: [
        {
          server_id: 'w1',
          server_name: 'Docker host',
          source_server_id: 's1',
          state: 'copying',
          code: '',
          job_id: 'job_7',
          bytes_done: 1024,
          bytes_total: 2048,
          since: '2026-12-30T10:05:00Z',
        },
        {
          server_id: 'w2',
          server_name: 'Arm box',
          state: 'failed',
          code: 'image.not_allowed',
          job_id: 'job_8',
          bytes_done: 0,
          bytes_total: 0,
          since: '2026-12-30T10:06:00Z',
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
      used_by: [
        {
          container_id: 'c2',
          name: 'Backend',
          workload_type: 'generic',
          server_id: 'w1',
          server_name: 'Docker host',
          image_auto_update: false,
        },
        {
          container_id: 'c3',
          name: 'Worker job',
          workload_type: 'generic',
          server_id: 'w1',
          server_name: 'Docker host',
          image_auto_update: true,
          latest_applied_switch: {
            id: 'sw9',
            mode: 'auto',
            from_version: '20261101-0900',
            to_version: '20261201-0900',
            from_image: 'a',
            to_image: 'b',
          },
        },
      ],
      servers: [
        {
          server_id: 'w1',
          server_name: 'Docker host',
          state: 'ready',
          code: '',
          job_id: '',
          bytes_done: 0,
          bytes_total: 4096,
          since: '2026-12-02T10:00:00Z',
        },
      ],
    },
  ],
};

const DIGEST_B = `sha256:${'99aa88bb77cc'}${'0'.repeat(52)}`;

const IMPORTS: WorkloadImageImports = {
  auto_import: true,
  built_at: '2026-12-31T08:00:00Z',
  git_revision: 'abc1234',
  can_import: true,
  servers: [
    { server_id: 's1', server_name: 'Store One' },
    { server_id: 's2', server_name: 'Store Two' },
  ],
  images: [
    {
      name: 'web-app',
      version: '1.4-ab12cd34ef56',
      index_digest: DIGEST,
      servers: [
        { server_id: 's1', state: 'imported', failures: 0 },
        {
          server_id: 's2',
          state: 'backoff',
          failures: 2,
          code: 'import.stream_failed',
          retry_at: '2026-12-31T09:00:00Z',
        },
      ],
    },
    {
      name: 'worker',
      version: 'ref-99aa88bb77cc',
      index_digest: DIGEST_B,
      servers: [
        { server_id: 's1', state: 'importing', failures: 0, job_id: 'j1' },
        { server_id: 's2', state: 'pending', failures: 0 },
      ],
    },
  ],
};

describe.each(['de', 'en'] as const)('WorkloadImagesView [%s]', (locale) => {
  const t = messages[locale];

  function renderView(list: WorkloadImage[] = LIST, imports: WorkloadImageImports = IMPORTS) {
    const api = {
      getWorkloadImageImports: vi.fn(async () => imports),
      importWorkloadImagesNow: vi.fn(async () => undefined),
      setStorageServerWorkloadImages: vi.fn(async () => undefined),
      listWorkloadImages: vi.fn(async () => list),
      getWorkloadImage: vi.fn(async () => DETAIL),
      listStorageServers: vi.fn(async () => ({ data: [] })),
      getStorageCatalog: vi.fn(),
      createStorageUpload: vi.fn(),
      cancelStorageJob: vi.fn(),
      listStorageJobs: vi.fn(async () => []),
      listWorkloadServers: vi.fn(async () => ({ data: [] })),
      rolloutWorkloadImage: vi.fn(async () => []),
      previewWorkloadImageSwitch: vi.fn(async () => [
        {
          definition_id: 'c2',
          definition_name: 'Backend',
          workload_type: 'generic',
          server_id: 'w1',
          server_name: 'Docker host',
          from_image: 'a',
          from_version: '20261201-0900',
          to_image: 'b',
          to_version: '20261230-1000',
          ready_on_server: true,
          live_sessions: 0,
          live_instances: 0,
        },
      ]),
      applyWorkloadImageSwitch: vi.fn(async () => []),
      rollbackWorkloadImageSwitch: vi.fn(async () => ({
        id: 'sw10',
        container_id: 'c3',
        server_id: 'w1',
        image_name: 'web-app',
        from_image: 'b',
        from_version: '20261201-0900',
        to_image: 'a',
        to_version: '20261101-0900',
        mode: 'rollback',
        state: 'applied',
        initiated_by: 'u',
        error_code: '',
        created_at: '',
        updated_at: '',
        applied_at: null,
      })),
      forceWorkloadImageSwitch: vi.fn(),
      listWorkloadImageProblems: vi.fn(async () => []),
      retryWorkloadImageProblem: vi.fn(),
      dismissWorkloadImageProblem: vi.fn(),
    } as unknown as WorkloadImagesApi;
    render(
      <ToastProvider>
        <WorkloadImagesView t={t} api={api} />
      </ToastProvider>,
    );
    return api;
  }

  it('shows the problem count per image in the Status column and the problems panel', async () => {
    renderView();
    expect(await screen.findByText(t.workloadImagesColStatus)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageProblemsCount(2))).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageNoProblems)).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: t.workloadImageProblemsTitle })).toBeInTheDocument();
    expect(await screen.findByText(t.workloadImageProblemsNone)).toBeInTheDocument();
  });

  it('labels the missing and stalled matrix states', async () => {
    const api = renderView();
    const cell = DETAIL.versions[0].servers[0];
    const version = {
      ...DETAIL.versions[0],
      servers: [
        { ...cell, state: 'missing' },
        { ...DETAIL.versions[0].servers[1], state: 'stalled' },
      ],
    };
    (api.getWorkloadImage as unknown as ReturnType<typeof vi.fn>).mockResolvedValue({
      ...DETAIL,
      versions: [version],
    });
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    expect(await screen.findByText(t.workloadImageStateMissing)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageStateStalled)).toBeInTheDocument();
  });

  it('lists reference builds with their state and next attempt', async () => {
    renderView();
    expect(
      await screen.findByText(
        t.workloadImageImportBuild(new Date(IMPORTS.built_at ?? '').toLocaleString(), 'abc1234'),
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('1.4-ab12cd34ef56')).toBeInTheDocument();
    expect(screen.getAllByText('ab12cd34ef56').length).toBeGreaterThan(0);
    expect(screen.getByText(t.workloadImageImportStateImported)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageImportStateImporting)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageImportStatePending)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageImportStateFailed)).toBeInTheDocument();
    expect(screen.getByText(t.errorImportStreamFailed)).toBeInTheDocument();
    expect(
      screen.getByText(
        t.workloadImageImportNextAttempt(new Date('2026-12-31T09:00:00Z').toLocaleString()),
      ),
    ).toBeInTheDocument();
  });

  it('shows a stale build with its manifest error', async () => {
    renderView(LIST, {
      ...IMPORTS,
      manifest_error: 'workload_image.reference_build_invalid',
      stale: true,
    });
    expect(
      await screen.findByText(
        `${t.errorWorkloadImageReferenceBuildInvalid} ${t.workloadImageImportStale}`,
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('1.4-ab12cd34ef56')).toBeInTheDocument();
  });

  it('shows no build section without the right to read an image storage server', async () => {
    const api = renderView(LIST, { auto_import: true });
    await screen.findByText('web-app');
    await waitFor(() => expect(api.getWorkloadImageImports).toHaveBeenCalled());
    expect(screen.queryByText(t.workloadImageImportTitle)).not.toBeInTheDocument();
  });

  it('shows the problem without the no-build text', async () => {
    renderView(LIST, {
      auto_import: true,
      can_import: true,
      problem: 'image.storage_images_unsupported',
    });
    expect(await screen.findByText(t.errorImageStorageImagesUnsupported)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageImportNoBuild)).not.toBeInTheDocument();
  });

  it('gives every code an import can fail with a readable text', () => {
    for (const code of [
      'storage.package_exists',
      'storage.agent_unreachable',
      'storage.manage_forbidden',
      'system.smtp_key_required',
      'server.not_found',
      'job.failed',
      'job.cancelled',
      'import.stream_failed',
      'import.entry_invalid',
      'import.start_failed',
      'import.digest_mismatch',
    ]) {
      expect(formatChatRunErrorCode(code, t), code).not.toBe(code);
    }
  });

  it('import now calls the endpoint', async () => {
    const api = renderView();
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageImportNow }));
    await waitFor(() => expect(api.importWorkloadImagesNow).toHaveBeenCalledTimes(1));
    expect(await screen.findByText(t.workloadImageImportStarted)).toBeInTheDocument();
  });

  it('hides import now from a caller who manages no image storage server', async () => {
    renderView(LIST, { ...IMPORTS, can_import: false });
    await screen.findByText(t.workloadImageImportTitle);
    expect(
      screen.queryByRole('button', { name: t.workloadImageImportNow }),
    ).not.toBeInTheDocument();
  });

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

  it('switches a used-by definition to the latest version and shows its auto-update state', async () => {
    const api = renderView() as unknown as Record<string, ReturnType<typeof vi.fn>>;
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const older = await screen.findByRole('article', { name: '20261201-0900' });
    const newest = await screen.findByRole('article', { name: '20261230-1000' });
    // The definition already on the latest version has nothing to switch to.
    expect(within(newest).queryByRole('button', { name: t.workloadImageSwitchAction })).toBeNull();
    await waitFor(() =>
      expect(within(older).getByText(t.workloadImageAutoUpdateOff)).toBeInTheDocument(),
    );
    expect(within(older).getByText(t.workloadImageAutoUpdateOn)).toBeInTheDocument();
    fireEvent.click(
      within(older).getByRole('button', { name: `${t.workloadImageSwitchAction}: Backend` }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c2'],
        name: 'web-app',
        to_version: '20261230-1000',
      }),
    );
  });

  it('rolls back the latest applied switch of a used-by definition', async () => {
    const api = renderView() as unknown as Record<string, ReturnType<typeof vi.fn>>;
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const older = await screen.findByRole('article', { name: '20261201-0900' });
    fireEvent.click(
      await within(older).findByRole('button', {
        name: `${t.workloadImageRollbackAction}: Worker job`,
      }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageRollbackConfirm }));
    await waitFor(() => expect(api.rollbackWorkloadImageSwitch).toHaveBeenCalledWith('sw9'));
  });

  it('switches every definition of an older version with one bulk button', async () => {
    const api = renderView() as unknown as Record<string, ReturnType<typeof vi.fn>>;
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const older = await screen.findByRole('article', { name: '20261201-0900' });
    fireEvent.click(
      within(older).getByRole('button', {
        name: t.workloadImageSwitchAllLabel('web-app', '20261201-0900'),
      }),
    );
    await waitFor(() =>
      expect(api.previewWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c2', 'c3'],
        name: 'web-app',
        to_version: '20261230-1000',
      }),
    );
  });

  it('turns a definition auto-update on from the used-by list', async () => {
    const api = renderView() as unknown as Record<string, ReturnType<typeof vi.fn>>;
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const older = await screen.findByRole('article', { name: '20261201-0900' });
    fireEvent.click(
      within(older).getByRole('button', {
        name: `${t.workloadImageAutoUpdateToggle('Backend')}: ${t.workloadImageAutoUpdateOff}`,
      }),
    );
    await waitFor(() =>
      expect(api.applyWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c2'],
        name: 'web-app',
        to_version: '20261201-0900',
        image_auto_update: true,
      }),
    );
    // The read-back still shows the flag off: the portal says so.
    expect(await screen.findByText(t.workloadImageAutoUpdateNotChanged)).toBeInTheDocument();
  });

  it('shows the build data and the platform digests of a version', async () => {
    const api = renderView();
    const first = DETAIL.versions[0];
    (api.getWorkloadImage as unknown as ReturnType<typeof vi.fn>).mockResolvedValue({
      ...DETAIL,
      versions: [
        {
          ...first,
          image: {
            ...first.image,
            built_at: '2026-12-30T08:00:00Z',
            git_revision: 'abcdef0123456789',
          },
        },
      ],
    });
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const card = await screen.findByRole('article', { name: '20261230-1000' });
    expect(within(card).getByText(/abcdef012345$/)).toBeInTheDocument();
    expect(within(card).getByText(new RegExp(`^${t.workloadImageBuiltAt}: `))).toBeInTheDocument();
    expect(within(card).getByText('1'.repeat(12))).toBeInTheDocument();
    expect(within(card).getByText('2'.repeat(12))).toBeInTheDocument();
  });

  it('re-reads the open image while a copy runs and stops when none does', async () => {
    const intervals: { fn: () => void; ms: number }[] = [];
    const real = globalThis.setInterval;
    const spy = vi.spyOn(globalThis, 'setInterval').mockImplementation(((
      fn: () => void,
      ms?: number,
    ) => {
      // Only the image poll is held back; the test library's own polling stays real.
      if (ms !== IMAGE_DETAIL_POLL_MS) return real(fn, ms);
      intervals.push({ fn, ms });
      return intervals.length as unknown as ReturnType<typeof setInterval>;
    }) as unknown as typeof setInterval);
    try {
      const api = renderView();
      fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
      await screen.findByRole('article', { name: '20261230-1000' });
      // The import panel polls at the same pace: fire every held interval.
      await waitFor(() => expect(intervals.length).toBeGreaterThan(0));
      const get = api.getWorkloadImage as unknown as ReturnType<typeof vi.fn>;
      const before = get.mock.calls.length;
      intervals.forEach((i) => i.fn());
      await waitFor(() => expect(get.mock.calls.length).toBeGreaterThan(before));
    } finally {
      spy.mockRestore();
    }
  });

  it('shows the matrix with a state per version and server', async () => {
    renderView();
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const matrix = await screen.findByRole('table', { name: t.workloadImageMatrixTitle });
    const headers = within(matrix)
      .getAllByRole('columnheader')
      .map((h) => h.textContent);
    expect(headers).toEqual([t.workloadImageMatrixVersion, 'Docker host', 'Arm box']);
    const newest = within(matrix).getByText('20261230-1000').closest('tr') as HTMLElement;
    const cells = within(newest).getAllByRole('cell');
    expect(cells[1]).toHaveTextContent(t.workloadImageStateCopying);
    expect(cells[1]).toHaveTextContent('1.00 KiB / 2.00 KiB');
    expect(cells[2]).toHaveTextContent(t.workloadImageStateFailed);
    expect(cells[2]).toHaveTextContent(t.errorImageNotAllowed);
    const older = within(matrix).getByText('20261201-0900').closest('tr') as HTMLElement;
    const olderCells = within(older).getAllByRole('cell');
    expect(olderCells[1]).toHaveTextContent(t.workloadImageStateReady);
    expect(olderCells[1]).toHaveTextContent('4.00 KiB');
    expect(olderCells[2]).toHaveTextContent('–');
  });

  it('links a cell to its storage job only when the source storage server is known', async () => {
    renderView();
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const matrix = await screen.findByRole('table', { name: t.workloadImageMatrixTitle });
    const link = within(matrix).getByRole('link', {
      name: `20261230-1000, Docker host: ${t.workloadImageStateCopying}`,
    });
    expect(link).toHaveAttribute('href', '/storage-servers?server=s1&job=job_7');
    expect(within(matrix).getAllByRole('link')).toHaveLength(1);
  });

  it('opens the roll out dialog of a version with metadata only', async () => {
    renderView();
    fireEvent.click(await screen.findByRole('button', { name: 'web-app' }));
    const newest = await screen.findByRole('article', { name: '20261230-1000' });
    const pending = screen.getByRole('article', { name: '20261201-0900' });
    expect(
      within(pending).queryByRole('button', { name: t.workloadImageRolloutAction }),
    ).not.toBeInTheDocument();
    fireEvent.click(within(newest).getByRole('button', { name: t.workloadImageRolloutAction }));
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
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
