// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { PortalServer } from '../api';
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

  function renderPanel(servers: PortalServer[]) {
    const api = {
      listStorageServers: vi.fn(async () => ({ data: servers })),
      setStorageServerWorkloadImages: vi.fn(async () => undefined),
    } as unknown as WorkloadImageStorageApi;
    const onChanged = vi.fn();
    render(
      <ToastProvider>
        <WorkloadImageStoragePanel t={t} api={api} onChanged={onChanged} />
      </ToastProvider>,
    );
    return { api, onChanged };
  }

  it('toggles workload images on a storage server', async () => {
    const { api, onChanged } = renderPanel([server('s1', 'Store One'), server('s2', 'Store Two')]);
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

  it('marks the only storage server as default', async () => {
    renderPanel([server('s1', 'Store One')]);
    expect(await screen.findByText(t.workloadImageStorageDefault)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageStorageChoose)).not.toBeInTheDocument();
  });

  it('marks the marked servers as default, not the unmarked one', async () => {
    renderPanel([server('s1', 'Store One'), server('s2', 'Store Two', true)]);
    expect(await screen.findAllByText(t.workloadImageStorageDefault)).toHaveLength(1);
    expect(screen.queryByText(t.workloadImageStorageChoose)).not.toBeInTheDocument();
  });

  it('shows the choose-a-server notice with two servers', async () => {
    renderPanel([server('s1', 'Store One'), server('s2', 'Store Two')]);
    expect(await screen.findByText(t.workloadImageStorageChoose)).toBeInTheDocument();
    expect(screen.queryByText(t.workloadImageStorageDefault)).not.toBeInTheDocument();
  });
});
