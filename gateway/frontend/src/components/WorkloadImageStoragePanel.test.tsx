// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { PortalServer, WorkloadImageImports } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  WorkloadImageStoragePanel,
  type WorkloadImageStorageApi,
} from './WorkloadImageStoragePanel';

afterEach(cleanup);

function server(id: string, name: string, marked = false): PortalServer {
  return { id, name, storage_workload_images: marked } as PortalServer;
}

describe.each(['de', 'en'] as const)('WorkloadImageStoragePanel [%s]', (locale) => {
  const t = messages[locale];

  function renderPanel(
    servers: PortalServer[],
    imports: WorkloadImageImports | null,
    canManage = true,
  ) {
    const api = {
      listStorageServers: vi.fn(async () => ({ data: servers })),
      getStorageCatalog: vi.fn(async () => ({ can_manage: canManage })),
      setStorageServerWorkloadImages: vi.fn(async () => undefined),
    } as unknown as WorkloadImageStorageApi;
    const onChanged = vi.fn();
    render(
      <ToastProvider>
        <WorkloadImageStoragePanel t={t} api={api} onChanged={onChanged} imports={imports} />
      </ToastProvider>,
    );
    return { api, onChanged };
  }

  const NONE: WorkloadImageImports = { auto_import: true, problem: 'image.no_storage_server' };

  it('toggles workload images on a storage server', async () => {
    const { api, onChanged } = renderPanel(
      [server('s1', 'Store One'), server('s2', 'Store Two')],
      NONE,
    );
    const box = await screen.findByRole('checkbox', {
      name: t.workloadImageStorageToggleLabel('Store One'),
    });
    expect(box).not.toBeChecked();
    fireEvent.click(box);
    await waitFor(() =>
      expect(api.setStorageServerWorkloadImages).toHaveBeenCalledWith('s1', true),
    );
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
  });

  it('disables the toggle for a caller who may only read the server', async () => {
    renderPanel([server('s1', 'Store One')], NONE, false);
    const box = await screen.findByRole('checkbox', {
      name: t.workloadImageStorageToggleLabel('Store One'),
    });
    expect(box).toBeDisabled();
  });

  it('marks the servers the import state names as default', async () => {
    renderPanel([server('s1', 'Store One'), server('s2', 'Store Two', true)], {
      auto_import: true,
      servers: [{ server_id: 's2', server_name: 'Store Two' }],
    });
    expect(await screen.findAllByText(t.workloadImageStorageDefault)).toHaveLength(1);
    expect(screen.queryByText(t.workloadImageStorageChoose)).not.toBeInTheDocument();
  });

  it('shows the choose-a-server notice with two servers', async () => {
    renderPanel([server('s1', 'Store One'), server('s2', 'Store Two')], NONE);
    expect(await screen.findByText(t.workloadImageStorageChoose)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageStorageDefault)).not.toBeInTheDocument();
  });

  it('follows the backend when the caller manages only one of two storage servers', async () => {
    // The list holds only the managed server; the backend counts both.
    renderPanel([server('s1', 'Store One')], NONE);
    expect(await screen.findByText(t.workloadImageStorageChoose)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageStorageDefault)).not.toBeInTheDocument();
  });

  it('shows neither default nor notice while the import state has no answer', async () => {
    renderPanel([server('s1', 'Store One')], { auto_import: true });
    await screen.findByText('Store One');
    expect(screen.queryByText(t.workloadImageStorageDefault)).not.toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageStorageChoose)).not.toBeInTheDocument();
  });
});
