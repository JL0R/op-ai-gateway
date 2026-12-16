// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageCompareDialog } from './StorageCompareDialog';
import { messages } from '../i18n';
import { PortalApiError, type StorageCompare, type StoragePackage } from '../api';

const t = messages.de;
afterEach(cleanup);

const A = 'aa'.repeat(32);
const B = 'bb'.repeat(32);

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
    files: [],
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

const compare: StorageCompare = {
  common: [
    { sha256: A, size: 2048, paths: { p1: 'mmproj.gguf', p2: 'vision/mmproj.gguf' } },
    { sha256: B, size: 100, paths: { p1: 'tok.json', p2: 'tok.json' } },
  ],
};

const selected = [pkg({ id: 'p1', name: 'qwen' }), pkg({ id: 'p2', name: 'qwen-vl' })];

function shared(id: string, name: string, shas: string[], over: Partial<StoragePackage> = {}) {
  return pkg({
    id,
    name,
    shared: true,
    files: shas.map((s, i) => ({ rel_path: `f${i}`, size_bytes: 1, sha256: s })),
    ...over,
  });
}

function renderIt(
  over: Partial<Parameters<typeof StorageCompareDialog>[0]> = {},
  apiOver: Record<string, unknown> = {},
) {
  const api = {
    compareStoragePackages: vi.fn(async () => compare),
    extractToSharedPackage: vi.fn(async () => ({})),
    ...apiOver,
  };
  const onClose = vi.fn();
  const onDone = vi.fn();
  render(
    <StorageCompareDialog
      serverId="srv_1"
      packages={selected}
      candidates={[]}
      canExtract
      versions
      open
      onClose={onClose}
      onDone={onDone}
      t={t}
      api={api as never}
      {...over}
    />,
  );
  return { api, onClose, onDone };
}

describe('StorageCompareDialog', () => {
  it('compares the packages and lists the common files', async () => {
    const { api } = renderIt();
    expect(await screen.findByText('mmproj.gguf')).toBeInTheDocument();
    expect(api.compareStoragePackages).toHaveBeenCalledWith('srv_1', ['p1', 'p2']);
    expect(screen.getByText('tok.json')).toBeInTheDocument();
    expect(screen.getByText('2.00 KiB')).toBeInTheDocument();
  });

  it('says so when nothing is common', async () => {
    renderIt({}, { compareStoragePackages: vi.fn(async () => ({ common: [] })) });
    expect(await screen.findByText(t.storageCompareNoCommon)).toBeInTheDocument();
  });

  it('shows a compare refusal', async () => {
    renderIt(
      {},
      {
        compareStoragePackages: vi.fn(async () => {
          throw new PortalApiError(400, 'storage.compare_invalid', 'x');
        }),
      },
    );
    expect(await screen.findByRole('alert')).toBeInTheDocument();
  });

  it('offers only the shared packages that hold every selected file', async () => {
    renderIt({
      candidates: [
        shared('s1', 'both', [A, B]),
        shared('s2', 'only-a', [A]),
        shared('s3', 'not-ready', [A, B], { state: 'ingesting' }),
        shared('s4', 'binary', [A, B], { kind: 'binary', category: '' }),
        shared('s5', 'picked', [A, B]),
      ],
      packages: [...selected, pkg({ id: 's5', name: 'x' })],
    });
    await screen.findByText('mmproj.gguf');
    expect(screen.getByRole('radio', { name: 'both' })).toBeInTheDocument();
    expect(screen.queryByRole('radio', { name: 'only-a' })).toBeNull();
    expect(screen.queryByRole('radio', { name: 'not-ready' })).toBeNull();
    expect(screen.queryByRole('radio', { name: 'binary' })).toBeNull();
    // Unticking a file widens the list again.
    fireEvent.click(screen.getByRole('checkbox', { name: 'tok.json' }));
    expect(screen.getByRole('radio', { name: 'only-a' })).toBeInTheDocument();
  });

  it('extracts into the chosen existing shared package', async () => {
    const { api, onDone, onClose } = renderIt({ candidates: [shared('s1', 'both', [A, B])] });
    await screen.findByText('mmproj.gguf');
    fireEvent.click(screen.getByRole('radio', { name: 'both' }));
    fireEvent.click(screen.getByRole('button', { name: t.storageExtractStart }));
    await waitFor(() =>
      expect(api.extractToSharedPackage).toHaveBeenCalledWith('srv_1', {
        package_ids: ['p1', 'p2'],
        files: [A, B],
        existing_shared_id: 's1',
      }),
    );
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(onClose).toHaveBeenCalled();
  });

  it('extracts into a new shared package with the typed coordinates', async () => {
    const { api } = renderIt();
    await screen.findByText('mmproj.gguf');
    const start = screen.getByRole('button', { name: t.storageExtractStart });
    expect(start).toBeDisabled();
    fireEvent.change(screen.getByLabelText(new RegExp(`^${t.storageUploadName}`)), {
      target: { value: 'mmproj' },
    });
    fireEvent.change(screen.getByLabelText(t.storageUploadVersion), { target: { value: 'v1' } });
    fireEvent.click(screen.getByRole('checkbox', { name: 'tok.json' }));
    fireEvent.click(start);
    await waitFor(() =>
      expect(api.extractToSharedPackage).toHaveBeenCalledWith('srv_1', {
        package_ids: ['p1', 'p2'],
        files: [A],
        new: { name: 'mmproj', version: 'v1', variant: '', platform: '', category: 'chat' },
      }),
    );
  });

  it('shows an extract refusal and stays open', async () => {
    const { onClose } = renderIt(
      { candidates: [shared('s1', 'both', [A, B])] },
      {
        extractToSharedPackage: vi.fn(async () => {
          throw new PortalApiError(409, 'storage.package_busy', 'x');
        }),
      },
    );
    await screen.findByText('mmproj.gguf');
    fireEvent.click(screen.getByRole('radio', { name: 'both' }));
    fireEvent.click(screen.getByRole('button', { name: t.storageExtractStart }));
    expect(
      await screen.findByText(`storage.package_busy: ${t.errorStoragePackageBusy}`),
    ).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('checks the coordinates of a new shared package like the server', async () => {
    renderIt();
    await screen.findByText('mmproj.gguf');
    const start = screen.getByRole('button', { name: t.storageExtractStart });
    const name = screen.getByLabelText(new RegExp(`^${t.storageUploadName}`));
    fireEvent.change(name, { target: { value: 'CUDA runtime' } });
    expect(start).toBeDisabled();
    expect(name).toHaveAttribute('aria-invalid', 'true');
    fireEvent.change(name, { target: { value: 'mmproj' } });
    expect(start).toBeEnabled();
    // A model variant needs a version, and _ is reserved.
    fireEvent.change(screen.getByLabelText(t.storageUploadVariant), { target: { value: 'q8' } });
    expect(start).toBeDisabled();
    fireEvent.change(screen.getByLabelText(t.storageUploadVersion), { target: { value: 'v1' } });
    expect(start).toBeEnabled();
    fireEvent.change(screen.getByLabelText(t.storageUploadVariant), { target: { value: '_' } });
    expect(start).toBeDisabled();
  });

  it("appends the server's field message to a refused extract", async () => {
    renderIt(
      {},
      {
        extractToSharedPackage: vi.fn(async () => {
          throw new PortalApiError(400, 'storage.extract_invalid', 'name must be a safe segment');
        }),
      },
    );
    await screen.findByText('mmproj.gguf');
    fireEvent.change(screen.getByLabelText(new RegExp(`^${t.storageUploadName}`)), {
      target: { value: 'mmproj' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.storageExtractStart }));
    expect(
      await screen.findByText(
        `storage.extract_invalid: ${t.errorStorageExtractInvalid} (name must be a safe segment)`,
      ),
    ).toBeInTheDocument();
  });

  it('is comparison only without the extract right', async () => {
    renderIt({ canExtract: false, candidates: [shared('s1', 'both', [A, B])] });
    await screen.findByText('mmproj.gguf');
    expect(screen.queryByRole('button', { name: t.storageExtractStart })).toBeNull();
    expect(screen.queryByRole('radio')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.storageCompareClose }),
    ).toBeEnabled();
  });

  it('leaves the platform to the packages for a new binary shared package', async () => {
    const bins = [
      pkg({ id: 'p1', kind: 'binary', category: '' }),
      pkg({ id: 'p2', kind: 'binary', category: '' }),
    ];
    const { api } = renderIt({ packages: bins });
    await screen.findByText('mmproj.gguf');
    fireEvent.change(screen.getByLabelText(new RegExp(`^${t.storageUploadName}`)), {
      target: { value: 'libs' },
    });
    fireEvent.change(screen.getByLabelText(new RegExp(`^${t.storageUploadVersion}`)), {
      target: { value: 'b1' },
    });
    expect(screen.getByText(t.storageExtractPlatformInherit)).toBeInTheDocument();
    expect(screen.queryByLabelText(t.storageUploadCategory)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.storageExtractStart }));
    await waitFor(() =>
      expect(api.extractToSharedPackage).toHaveBeenCalledWith('srv_1', {
        package_ids: ['p1', 'p2'],
        files: [A, B],
        new: { name: 'libs', version: 'b1', variant: '', platform: '', category: '' },
      }),
    );
  });

  it('asks for no version of a new binary shared package on an agent without versions', async () => {
    const bins = [
      pkg({ id: 'p1', kind: 'binary', category: '' }),
      pkg({ id: 'p2', kind: 'binary', category: '' }),
    ];
    const { api } = renderIt({ packages: bins, versions: false });
    await screen.findByText('mmproj.gguf');
    expect(screen.queryByLabelText(new RegExp(`^${t.storageUploadVersion}`))).toBeNull();
    expect(screen.queryByLabelText(t.storageUploadVariant)).toBeNull();
    fireEvent.change(screen.getByLabelText(new RegExp(`^${t.storageUploadName}`)), {
      target: { value: 'libs' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.storageExtractStart }));
    await waitFor(() =>
      expect(api.extractToSharedPackage).toHaveBeenCalledWith('srv_1', {
        package_ids: ['p1', 'p2'],
        files: [A, B],
        new: { name: 'libs', version: '', variant: '', platform: '', category: '' },
      }),
    );
  });
});
