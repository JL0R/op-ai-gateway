// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ImageRolloutTarget, PortalServer } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  WorkloadImageRolloutDialog,
  type WorkloadImageRolloutApi,
} from './WorkloadImageRolloutDialog';

afterEach(cleanup);

const SERVERS = [
  { id: 'w1', name: 'Docker host' },
  { id: 'w2', name: 'Arm box' },
  { id: 'w3', name: 'Closed host' },
] as PortalServer[];

const PREVIEW: ImageRolloutTarget[] = [
  {
    server_id: 'w1',
    server_name: 'Docker host',
    platform: 'linux/amd64',
    bytes: 2048,
    eligible: true,
  },
  {
    server_id: 'w2',
    server_name: 'Arm box',
    platform: 'linux/arm64',
    bytes: 1024,
    eligible: false,
    reason: 'image.not_allowed',
    remedy: 'add op-images.invalid/web-app to workload_docker_allowed_images',
  },
  {
    server_id: 'w3',
    server_name: 'Closed host',
    platform: '',
    bytes: 0,
    eligible: false,
    reason: 'image.server_offline',
  },
];

describe.each(['de', 'en'] as const)('WorkloadImageRolloutDialog [%s]', (locale) => {
  const t = messages[locale];

  function renderDialog(rollout = vi.fn(async () => PREVIEW)) {
    const api = {
      listWorkloadServers: vi.fn(async () => ({ data: SERVERS })),
      rolloutWorkloadImage: rollout,
    } as unknown as WorkloadImageRolloutApi;
    const onDone = vi.fn();
    render(
      <ToastProvider>
        <WorkloadImageRolloutDialog
          open
          onClose={() => undefined}
          onDone={onDone}
          t={t}
          api={api}
          name="web-app"
          version="20261230-1000"
        />
      </ToastProvider>,
    );
    return { api, rollout, onDone };
  }

  async function preview() {
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageRolloutPreview }));
    return screen.findByRole('table');
  }

  it('previews targets with refusals and remedies', async () => {
    const { rollout } = renderDialog();
    expect(await screen.findByLabelText('Docker host')).toBeInTheDocument();
    const table = await preview();
    expect(rollout).toHaveBeenCalledWith('web-app', '20261230-1000', ['w1', 'w2', 'w3'], false);
    const ok = within(table).getByText('Docker host').closest('tr') as HTMLElement;
    expect(within(ok).getByText('linux/amd64')).toBeInTheDocument();
    expect(within(ok).getByText('2.00 KiB')).toBeInTheDocument();
    expect(within(ok).getByText(t.workloadImageRolloutEligible)).toBeInTheDocument();
    const refused = within(table).getByText('Arm box').closest('tr') as HTMLElement;
    expect(within(refused).getByText(t.errorImageNotAllowed)).toBeInTheDocument();
    expect(
      within(refused).getByText(t.workloadImageRolloutRemedyAllow('op-images.invalid/web-app')),
    ).toBeInTheDocument();
    const offline = within(table).getByText('Closed host').closest('tr') as HTMLElement;
    expect(within(offline).getByText(t.errorImageServerOffline)).toBeInTheDocument();
    expect(within(offline).getByText(t.workloadImageRolloutUnknownPlatform)).toBeInTheDocument();
  });

  it('copies the allowlist entry', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    renderDialog();
    const table = await preview();
    fireEvent.click(within(table).getByRole('button', { name: t.workloadImageRolloutCopyEntry }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith('op-images.invalid/web-app'));
  });

  it('says so when the clipboard refuses the copy', async () => {
    const writeText = vi.fn(async () => {
      throw new Error('denied');
    });
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    renderDialog();
    const table = await preview();
    fireEvent.click(within(table).getByRole('button', { name: t.workloadImageRolloutCopyEntry }));
    expect(await screen.findByText(t.copyFailed)).toBeInTheDocument();
  });

  it('confirms and lists the queued jobs', async () => {
    const queued: ImageRolloutTarget[] = [
      { ...PREVIEW[0], job_id: 'job_1' },
      PREVIEW[1],
      PREVIEW[2],
    ];
    const rollout = vi.fn(async (_n: string, _v: string, _ids: string[], confirm: boolean) =>
      confirm ? queued : PREVIEW,
    );
    const { onDone } = renderDialog(rollout as never);
    await preview();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageRolloutConfirm }));
    await waitFor(() =>
      expect(rollout).toHaveBeenLastCalledWith('web-app', '20261230-1000', ['w1'], true),
    );
    expect(await screen.findByText(t.workloadImageRolloutQueuedCount(1))).toBeInTheDocument();
    const row = screen.getByText('Docker host').closest('tr') as HTMLElement;
    expect(within(row).getByText(t.workloadImageRolloutQueued)).toBeInTheDocument();
    expect(onDone).toHaveBeenCalled();
  });
});
