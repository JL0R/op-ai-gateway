// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  PortalApiError,
  type PortalServer,
  type StorageJob,
  type StorageUploadRequest,
} from '../api';
import { messages } from '../i18n';
import {
  WorkloadImageUploadDialog,
  defaultImageVersion,
  imageJobFailure,
  type WorkloadImageUploadApi,
} from './WorkloadImageUploadDialog';

afterEach(cleanup);

const t = messages.en;

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function server(id: string, name: string): PortalServer {
  return { id, name, roles: ['storage'] } as PortalServer;
}

function catalog(images: boolean, canManage = true) {
  return { packages: [], can_manage: canManage, status: { images } };
}

function job(over: Partial<StorageJob> = {}): StorageJob {
  return {
    id: 'j1',
    kind: 'upload',
    state: 'done',
    error_code: '',
    error_message: '',
    ...over,
  } as StorageJob;
}

type Bodies = { bytes: number[]; offsets: number[] };

function setup(opts: { jobs?: StorageJob[]; createError?: Error } = {}) {
  const sent: Bodies = { bytes: [], offsets: [] };
  const fetcher = vi.fn(async (url: unknown, init?: RequestInit) => {
    if (!init?.method) {
      return json({
        state: 'receiving',
        files: [{ rel_path: 'image.tar', received_bytes: 0, complete: false }],
      });
    }
    const body = init.body as Blob;
    sent.bytes.push(...new Uint8Array(await body.arrayBuffer()));
    sent.offsets.push(Number(new URL(String(url), 'http://x').searchParams.get('offset')));
    return json({ received_bytes: sent.bytes.length, complete: true });
  }) as unknown as typeof fetch;
  const createStorageUpload = vi.fn(async (_id: string, body: StorageUploadRequest) => {
    if (opts.createError) throw opts.createError;
    return { job_id: 'j1', package_id: 'p1', chunk_bytes: 1024, files: body.files };
  });
  const cancelStorageJob = vi.fn(async () => undefined);
  const catalogs: Record<string, ReturnType<typeof catalog>> = {
    a: catalog(true),
    b: catalog(false),
    c: catalog(true, false),
    d: catalog(true),
  };
  const api = {
    listStorageServers: vi.fn(async () => ({
      data: [server('a', 'Alpha'), server('b', 'Beta'), server('c', 'Gamma'), server('d', 'Delta')],
    })),
    getStorageCatalog: vi.fn(async (id: string) => catalogs[id]),
    createStorageUpload,
    cancelStorageJob,
    listStorageJobs: vi.fn(async () => opts.jobs ?? [job()]),
  } as unknown as WorkloadImageUploadApi;
  const onDone = vi.fn();
  render(
    <WorkloadImageUploadDialog
      open
      onClose={vi.fn()}
      onDone={onDone}
      t={t}
      api={api}
      fetcher={fetcher}
      sleep={async () => undefined}
      pollSleep={async () => undefined}
    />,
  );
  return { api, createStorageUpload, cancelStorageJob, onDone, sent };
}

const input = () => screen.getByTestId('workload-image-file-input') as HTMLInputElement;
const startBtn = () => screen.getByRole('button', { name: t.workloadImageUploadStart });

async function fill(file: File) {
  await waitFor(() => expect(screen.getByLabelText(t.workloadImageUploadServer)).toBeEnabled());
  fireEvent.change(screen.getByLabelText(t.workloadImageUploadName), {
    target: { value: 'web-app' },
  });
  fireEvent.change(input(), { target: { files: [file] } });
}

describe('WorkloadImageUploadDialog', () => {
  it('prefills the version as YYYYMMDD-HHMM of the local time', async () => {
    setup();
    await waitFor(() => expect(screen.getByLabelText(t.workloadImageUploadServer)).toBeEnabled());
    const field = screen.getByLabelText(t.workloadImageUploadVersion) as HTMLInputElement;
    expect(field.value).toMatch(/^\d{8}-\d{4}$/);
    expect(defaultImageVersion(new Date(2027, 0, 2, 3, 4))).toBe('20270102-0304');
  });

  it('offers only storage servers the caller manages that declare storage_images', async () => {
    setup();
    await waitFor(() => expect(screen.getByLabelText(t.workloadImageUploadServer)).toBeEnabled());
    fireEvent.mouseDown(screen.getByLabelText(t.workloadImageUploadServer));
    const options = screen.getAllByRole('option').map((o) => o.textContent);
    expect(options).toEqual(['Alpha', 'Delta']);
  });

  it('sends kind image with oci format and image.tar, and uploads the bytes', async () => {
    const { createStorageUpload, onDone, sent } = setup();
    await fill(new File([new Uint8Array([1, 2, 3, 4, 5])], 'export.tar'));
    fireEvent.change(screen.getByLabelText(t.workloadImageUploadVersion), {
      target: { value: '20270101-1200' },
    });
    fireEvent.click(startBtn());
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(createStorageUpload).toHaveBeenCalledWith('a', {
      kind: 'image',
      name: 'web-app',
      version: '20270101-1200',
      archive_format: 'oci',
      files: [{ rel_path: 'image.tar', size: 5 }],
    });
    expect(sent.bytes).toEqual([1, 2, 3, 4, 5]);
    expect(sent.offsets).toEqual([0]);
    expect(screen.getByText(t.workloadImageUploadDone)).toBeInTheDocument();
  });

  it('blocks an invalid name and an empty file', async () => {
    setup();
    await fill(new File([], 'empty.tar'));
    expect(startBtn()).toBeDisabled();
    expect(screen.getByText(t.workloadImageUploadErrFile)).toBeInTheDocument();
    fireEvent.change(input(), { target: { files: [new File(['x'], 'a.tar')] } });
    expect(startBtn()).toBeEnabled();
    fireEvent.change(screen.getByLabelText(t.workloadImageUploadName), {
      target: { value: 'Web App' },
    });
    expect(startBtn()).toBeDisabled();
    expect(screen.getByText(t.workloadImageUploadNameHelp)).toBeInTheDocument();
  });

  it('shows the duplicate error translated with the server message', async () => {
    const { onDone, cancelStorageJob } = setup({
      jobs: [
        job({
          state: 'failed',
          error_code: 'image.duplicate',
          error_message: 'identical to version 20261201-0900',
        }),
      ],
    });
    await fill(new File(['abc'], 'a.tar'));
    fireEvent.click(startBtn());
    const alert = await screen.findByText(/identical to version 20261201-0900/);
    expect(alert.textContent).toContain(t.errorImageDuplicate);
    expect(onDone).not.toHaveBeenCalled();
    expect(cancelStorageJob).not.toHaveBeenCalled();
  });

  it('shows a refused upload request translated', async () => {
    const err = new PortalApiError(409, 'storage.images_unsupported', 'x');
    const { cancelStorageJob } = setup({ createError: err });
    await fill(new File(['abc'], 'a.tar'));
    fireEvent.click(startBtn());
    expect(
      await screen.findByText(`storage.images_unsupported: ${t.errorStorageImagesUnsupported}`),
    ).toBeInTheDocument();
    expect(cancelStorageJob).not.toHaveBeenCalled();
  });
});

describe('imageJobFailure', () => {
  it('translates every image code of the storage agent', () => {
    for (const code of [
      'image.archive_corrupt',
      'image.blob_missing',
      'image.digest_mismatch',
      'image.foreign_layer',
      'image.manifest_invalid',
      'image.media_type',
      'image.no_platform',
      'image.platform_duplicate',
      'image.too_large',
      'image.too_many_blobs',
      'image.unexpected_entry',
    ]) {
      const msg = imageJobFailure(job({ state: 'failed', error_code: code }), t);
      expect(msg).toContain(`[${code}]`);
      expect(msg.startsWith(code)).toBe(false);
    }
  });
});
