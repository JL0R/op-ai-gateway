// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { HFImportDialog, HF_POLL_MAX } from './HFImportDialog';
import { messages } from '../i18n';
import { PortalApiError } from '../api';
import type { HFListing, StorageAgentStatus } from '../api';

const t = messages.de;
afterEach(cleanup);

const status = { models_dir: true, binaries_dir: true, versions: true } as StorageAgentStatus;

function listing(over: Partial<HFListing>): HFListing {
  return {
    request_id: 'req1',
    state: 'ready',
    repo: 'org/My-Model',
    revision: 'main',
    commit: 'c'.repeat(40),
    error_code: '',
    files: [
      { path: 'a.gguf', size: 1024, lfs: true, importable: true },
      { path: 'b.gguf', size: 2048, lfs: true, importable: true },
      { path: '.gitattributes', size: 10, lfs: false, importable: false },
    ],
    truncated: false,
    ...over,
  };
}

function setup(over: Record<string, unknown> = {}, st: StorageAgentStatus = status) {
  const api = {
    requestHFListing: vi.fn(async () => listing({ state: 'pending', files: [] })),
    getHFListing: vi.fn(async () => listing({})),
    createHFImport: vi.fn(async () => ({})),
    ...over,
  };
  const sleep = vi.fn(async () => undefined);
  const onDone = vi.fn();
  const utils = render(
    <HFImportDialog
      serverId="srv_1"
      status={st}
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

function list() {
  fireEvent.change(screen.getByLabelText(t.hfRepo), { target: { value: 'org/My-Model' } });
  fireEvent.click(screen.getByRole('button', { name: t.hfListFiles }));
}

describe('HFImportDialog', () => {
  it('lists the files after a pending to ready poll and sends the chosen paths', async () => {
    const { api, onDone } = setup();
    list();
    expect(await screen.findByText('a.gguf (1.00 KiB)')).toBeInTheDocument();
    expect(api.requestHFListing).toHaveBeenCalledWith('srv_1', {
      repo: 'org/My-Model',
      revision: 'main',
    });
    expect(api.getHFListing).toHaveBeenCalledWith('srv_1', 'req1');
    // The name is prefilled from the repo's last segment.
    expect(screen.getByLabelText(t.hfName)).toHaveValue('My-Model');
    fireEvent.click(screen.getByRole('checkbox', { name: 'b.gguf (2.00 KiB)' }));
    fireEvent.click(screen.getByRole('button', { name: t.hfImportStart }));
    await waitFor(() =>
      expect(api.createHFImport).toHaveBeenCalledWith('srv_1', {
        request_id: 'req1',
        category: 'chat',
        name: 'My-Model',
        version: 'c'.repeat(12),
        variant: '',
        paths: ['b.gguf'],
      }),
    );
    expect(onDone).toHaveBeenCalled();
  });

  it('prefills the version with the 12-char commit and sends an edited version and variant', async () => {
    const { api } = setup();
    list();
    await screen.findByText('a.gguf (1.00 KiB)');
    expect(screen.getByLabelText(t.hfVersion)).toHaveValue('c'.repeat(12));
    fireEvent.change(screen.getByLabelText(t.hfVersion), { target: { value: 'r2' } });
    fireEvent.change(screen.getByLabelText(t.hfVariant), { target: { value: 'Q4_K_M' } });
    fireEvent.click(screen.getByRole('checkbox', { name: 'a.gguf (1.00 KiB)' }));
    fireEvent.click(screen.getByRole('button', { name: t.hfImportStart }));
    await waitFor(() =>
      expect(api.createHFImport).toHaveBeenCalledWith(
        'srv_1',
        expect.objectContaining({ version: 'r2', variant: 'Q4_K_M' }),
      ),
    );
  });

  it('keeps the variant disabled while the version is empty', async () => {
    setup();
    list();
    await screen.findByText('a.gguf (1.00 KiB)');
    fireEvent.change(screen.getByLabelText(t.hfVersion), { target: { value: '' } });
    expect(screen.getByLabelText(t.hfVariant)).toBeDisabled();
  });

  it('refuses the reserved variant _ like the server', async () => {
    setup();
    list();
    fireEvent.click(await screen.findByRole('checkbox', { name: 'a.gguf (1.00 KiB)' }));
    const start = screen.getByRole('button', { name: t.hfImportStart });
    expect(start).toBeEnabled();
    fireEvent.change(screen.getByLabelText(t.hfVariant), { target: { value: '_' } });
    expect(start).toBeDisabled();
    expect(screen.getByText(t.storageUploadErrVariant)).toBeInTheDocument();
  });

  it('hides version and variant and sends no commit for a server without version support', async () => {
    const { api } = setup({}, { ...status, versions: false });
    list();
    await screen.findByText('a.gguf (1.00 KiB)');
    expect(screen.queryByLabelText(t.hfVersion)).toBeNull();
    expect(screen.queryByLabelText(t.hfVariant)).toBeNull();
    fireEvent.click(screen.getByRole('checkbox', { name: 'a.gguf (1.00 KiB)' }));
    fireEvent.click(screen.getByRole('button', { name: t.hfImportStart }));
    await waitFor(() =>
      expect(api.createHFImport).toHaveBeenCalledWith(
        'srv_1',
        expect.objectContaining({ version: '', variant: '' }),
      ),
    );
  });

  it('disables an unimportable file, so its path is never sent', async () => {
    setup();
    list();
    const box = await screen.findByRole('checkbox', { name: '.gitattributes (10 B)' });
    expect(box).toBeDisabled();
  });

  it('shows a failed listing localized and retries with a new request', async () => {
    const failed = listing({ state: 'failed', error_code: 'hf.unauthorized', files: [] });
    const { api } = setup({ requestHFListing: vi.fn(async () => failed) });
    list();
    expect(await screen.findByText(t.errorHFUnauthorized)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.hfRetry }));
    await waitFor(() => expect(api.requestHFListing).toHaveBeenCalledTimes(2));
  });

  it('gives up after 60 polls', async () => {
    const pending = listing({ state: 'pending', files: [] });
    const { api, sleep } = setup({ getHFListing: vi.fn(async () => pending) });
    list();
    expect(await screen.findByText(t.hfListingTimeout)).toBeInTheDocument();
    expect(api.getHFListing).toHaveBeenCalledTimes(HF_POLL_MAX);
    expect(sleep).toHaveBeenCalledWith(1000, expect.anything());
  });

  it('stops polling when it unmounts', async () => {
    let release: () => void = () => undefined;
    const sleep = vi.fn(
      (_ms: number, signal: AbortSignal) =>
        new Promise<void>((resolve, reject) => {
          release = resolve;
          signal.addEventListener('abort', () => reject(new Error('aborted')));
        }),
    );
    const api = {
      requestHFListing: vi.fn(async () => listing({ state: 'pending', files: [] })),
      getHFListing: vi.fn(async () => listing({ state: 'pending', files: [] })),
      createHFImport: vi.fn(),
    };
    const { unmount } = render(
      <HFImportDialog
        serverId="s"
        status={status}
        open
        onClose={vi.fn()}
        onDone={vi.fn()}
        t={t}
        api={api as never}
        sleep={sleep}
      />,
    );
    list();
    await waitFor(() => expect(sleep).toHaveBeenCalledTimes(1));
    unmount();
    release();
    await Promise.resolve();
    expect(api.getHFListing).not.toHaveBeenCalled();
  });

  it('localizes a refused import', async () => {
    const { api } = setup({
      createHFImport: vi.fn(async () => {
        throw new PortalApiError(410, 'storage.hf_listing_expired', 'gone');
      }),
    });
    list();
    fireEvent.click(await screen.findByRole('checkbox', { name: 'a.gguf (1.00 KiB)' }));
    fireEvent.click(screen.getByRole('button', { name: t.hfImportStart }));
    expect(await screen.findByText(new RegExp(t.errorStorageHFListingExpired))).toBeInTheDocument();
    expect(api.createHFImport).toHaveBeenCalled();
  });

  it('sends shared: true when the shared box is ticked and hides it without support', async () => {
    const { api } = setup({}, { ...status, shared_packages: true });
    list();
    await screen.findByText('a.gguf (1.00 KiB)');
    fireEvent.click(screen.getByRole('checkbox', { name: t.storageUploadShared }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'a.gguf (1.00 KiB)' }));
    fireEvent.click(screen.getByRole('button', { name: t.hfImportStart }));
    await waitFor(() =>
      expect(api.createHFImport).toHaveBeenCalledWith(
        'srv_1',
        expect.objectContaining({ shared: true }),
      ),
    );
    cleanup();
    setup();
    list();
    await screen.findByText('a.gguf (1.00 KiB)');
    expect(screen.queryByRole('checkbox', { name: t.storageUploadShared })).toBeNull();
  });
});
