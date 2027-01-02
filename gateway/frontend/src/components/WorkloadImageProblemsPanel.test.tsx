// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadImageProblem } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  WorkloadImageProblemsPanel,
  type WorkloadImageProblemsApi,
} from './WorkloadImageProblemsPanel';

afterEach(cleanup);

const COPY_FAILED: WorkloadImageProblem = {
  key: 'copy_failed|w1|sha256:abc|image.copy_stalled|job_1',
  kind: 'copy_failed',
  severity: 'problem',
  code: 'image.copy_stalled',
  server_id: 'w1',
  server_name: 'Docker host',
  image: 'web-app',
  version: '20261230-1000',
  job_id: 'job_1',
  remedy: 'check the network path, then retry',
  since: '2026-12-30T10:00:00Z',
  actions: ['retry', 'dismiss'],
};
const WAITING: WorkloadImageProblem = {
  key: 'waiting_idle|w1||image.switch_waiting_idle|sw_1',
  kind: 'waiting_idle',
  severity: 'problem',
  code: 'image.switch_waiting_idle',
  server_id: 'w1',
  server_name: 'Docker host',
  image: 'web-app',
  switch_id: 'sw_1',
  remedy: 'switch now or wait',
  since: '2026-12-29T10:00:00Z',
  actions: ['switch_now', 'dismiss'],
};
const NOT_ALLOWED: WorkloadImageProblem = {
  key: 'predicted_refusal|w2|sha256:abc|image.not_allowed|',
  kind: 'predicted_refusal',
  severity: 'problem',
  code: 'image.not_allowed',
  server_id: 'w2',
  server_name: 'Arm box',
  image: 'worker',
  remedy: 'add the entry',
  since: '2026-12-30T10:00:00Z',
  actions: ['dismiss'],
};
const INFO: WorkloadImageProblem = {
  key: 'old_version|w1||image.newer_version_available|c1',
  kind: 'old_version',
  severity: 'info',
  code: 'image.newer_version_available',
  server_id: 'w1',
  server_name: 'Docker host',
  image: 'web-app',
  remedy: 'switch to the latest',
  since: '2026-12-30T10:00:00Z',
  actions: ['dismiss'],
};

describe.each(['de', 'en'] as const)('WorkloadImageProblemsPanel [%s]', (locale) => {
  const t = messages[locale];

  function setup(rows: WorkloadImageProblem[], onChanged?: () => void) {
    let current = rows;
    const api = {
      listWorkloadImageProblems: vi.fn(async () => current),
      retryWorkloadImageProblem: vi.fn(async () => undefined),
      dismissWorkloadImageProblem: vi.fn(async (key: string) => {
        current = current.filter((p) => p.key !== key);
      }),
      forceWorkloadImageSwitch: vi.fn(async () => ({})),
      previewWorkloadImageSwitch: vi.fn(async () => [
        {
          definition_id: 'c1',
          definition_name: 'Web',
          workload_type: 'generic',
          server_id: 'w1',
          server_name: 'Docker host',
          from_image: 'a',
          from_version: '1.0',
          to_image: 'b',
          to_version: '2.0',
          ready_on_server: true,
          live_sessions: 0,
          live_instances: 0,
        },
      ]),
      applyWorkloadImageSwitch: vi.fn(async () => []),
      rollbackWorkloadImageSwitch: vi.fn(async () => ({})),
    } as unknown as WorkloadImageProblemsApi;
    render(
      <ToastProvider>
        <WorkloadImageProblemsPanel t={t} api={api} onChanged={onChanged} />
      </ToastProvider>,
    );
    return api;
  }

  it('lists problems with remedy and actions', async () => {
    setup([COPY_FAILED, WAITING]);
    expect(await screen.findByText(t.errorImageCopyStalled)).toBeInTheDocument();
    expect(
      screen.getByText(`${t.workloadImageProblemRemedy}: ${t.workloadImageRemedyCopyStalled}`),
    ).toBeInTheDocument();
    expect(screen.getAllByText(/Docker host/).length).toBeGreaterThan(0);
    expect(screen.getByText(t.workloadImageProblemsCount(2))).toBeInTheDocument();
    expect(
      screen.getByRole('button', {
        name: `${t.workloadImageProblemRetry}: Docker host · web-app · 20261230-1000`,
      }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('button', {
        name: `${t.workloadImageProblemSwitchNow}: Docker host · web-app`,
      }),
    ).toBeInTheDocument();
  });

  it('retry calls the endpoint and refreshes', async () => {
    const onChanged = vi.fn();
    const api = setup([COPY_FAILED], onChanged);
    fireEvent.click(
      await screen.findByRole('button', { name: new RegExp(`^${t.workloadImageProblemRetry}`) }),
    );
    await waitFor(() =>
      expect(api.retryWorkloadImageProblem).toHaveBeenCalledWith(COPY_FAILED.key),
    );
    await waitFor(() => expect(api.listWorkloadImageProblems).toHaveBeenCalledTimes(2));
    expect(onChanged).toHaveBeenCalled();
  });

  it('switch now forces the switch', async () => {
    const api = setup([WAITING]);
    fireEvent.click(
      await screen.findByRole('button', {
        name: new RegExp(`^${t.workloadImageProblemSwitchNow}`),
      }),
    );
    // One click only asks; the second confirms (the switch ends live work).
    expect(api.forceWorkloadImageSwitch).not.toHaveBeenCalled();
    fireEvent.click(
      await screen.findByRole('button', {
        name: new RegExp(`^${t.workloadImageSwitchForceConfirm}`),
      }),
    );
    await waitFor(() => expect(api.forceWorkloadImageSwitch).toHaveBeenCalledWith('sw_1'));
    await waitFor(() => expect(api.listWorkloadImageProblems).toHaveBeenCalledTimes(2));
  });

  it('switch now can be cancelled at the confirmation', async () => {
    const api = setup([WAITING]);
    fireEvent.click(
      await screen.findByRole('button', {
        name: new RegExp(`^${t.workloadImageProblemSwitchNow}`),
      }),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.cancel }));
    expect(api.forceWorkloadImageSwitch).not.toHaveBeenCalled();
    expect(
      screen.getByRole('button', { name: new RegExp(`^${t.workloadImageProblemSwitchNow}`) }),
    ).toBeInTheDocument();
  });

  it('names the definition and offers a switch on an old-version row', async () => {
    const OLD: WorkloadImageProblem = {
      key: 'old_version|w1||image.newer_version_available|c1',
      kind: 'old_version',
      severity: 'problem',
      code: 'image.newer_version_available',
      server_id: 'w1',
      server_name: 'Docker host',
      image: 'web-app',
      version: '1.0',
      definition_id: 'c1',
      definition_name: 'Web',
      latest_version: '2.0',
      remedy: 'switch',
      since: '2026-12-29T10:00:00Z',
      actions: ['switch', 'dismiss'],
    };
    const api = setup([OLD]);
    const button = await screen.findByRole('button', {
      name: `${t.workloadImageSwitchAction}: Web · Docker host · web-app · 1.0`,
    });
    fireEvent.click(button);
    await waitFor(() =>
      expect(api.previewWorkloadImageSwitch).toHaveBeenCalledWith({
        definition_ids: ['c1'],
        name: 'web-app',
        to_version: '2.0',
      }),
    );
    const box = await screen.findByRole('checkbox', { name: t.workloadImageSwitchAutoUpdate });
    expect(box).not.toBeChecked();
  });

  it('translates the remedy of the no-image-storage and blocked-switch kinds', async () => {
    setup([
      {
        key: 'no_image_storage|||image.no_storage_server|',
        kind: 'no_image_storage',
        severity: 'problem',
        code: 'image.no_storage_server',
        remedy: 'mark one storage server as the image storage server',
        since: '0001-01-01T00:00:00Z',
        actions: [],
      },
      {
        key: 'switch_blocked|w1|x|image.no_source|sw_2',
        kind: 'switch_blocked',
        severity: 'problem',
        code: 'image.no_source',
        remedy: 'english text',
        since: '2026-12-29T10:00:00Z',
        actions: ['dismiss'],
      },
    ]);
    expect(
      await screen.findByText(
        `${t.workloadImageProblemRemedy}: ${t.workloadImageRemedyKindNoImageStorage}`,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(`${t.workloadImageProblemRemedy}: ${t.workloadImageRemedyNoSource}`),
    ).toBeInTheDocument();
  });

  it('dismiss removes the row', async () => {
    const api = setup([COPY_FAILED, WAITING]);
    fireEvent.click(
      (
        await screen.findAllByRole('button', {
          name: new RegExp(`^${t.workloadImageProblemDismiss}`),
        })
      )[0],
    );
    await waitFor(() =>
      expect(api.dismissWorkloadImageProblem).toHaveBeenCalledWith(COPY_FAILED.key),
    );
    await waitFor(() =>
      expect(screen.queryByText(t.errorImageCopyStalled)).not.toBeInTheDocument(),
    );
    expect(screen.getByText(t.errorImageSwitchWaitingIdle)).toBeInTheDocument();
  });

  it('info rows are folded and not counted', async () => {
    setup([COPY_FAILED, INFO]);
    expect(await screen.findByText(t.workloadImageProblemsCount(1))).toBeInTheDocument();
    expect(screen.queryByText(t.errorImageNewerVersionAvailable)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageProblemsInfoTitle(1) }));
    expect(screen.getByText(t.errorImageNewerVersionAvailable)).toBeInTheDocument();
    expect(screen.getByText(t.workloadImageProblemsCount(1))).toBeInTheDocument();
  });

  it('offers the allowlist entry for a refused image and copies it', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    setup([NOT_ALLOWED]);
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageRolloutCopyEntry }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith('op-images.invalid/worker'));
  });

  it('falls back to the server remedy for an unknown code and kind', async () => {
    setup([{ ...INFO, code: 'image.future_code', kind: 'future_kind', remedy: 'server text' }]);
    fireEvent.click(
      await screen.findByRole('button', { name: t.workloadImageProblemsInfoTitle(1) }),
    );
    expect(screen.getByText(`${t.workloadImageProblemRemedy}: server text`)).toBeInTheDocument();
  });

  it('interpolates the allowlist entry and the kind remedy, and shows the next attempt', async () => {
    setup([
      NOT_ALLOWED,
      {
        ...COPY_FAILED,
        key: 'k2',
        code: 'image.unknown',
        kind: 'import_failed',
        retry_at: '2026-12-31T09:00:00Z',
      },
    ]);
    expect(
      await screen.findByText(
        `${t.workloadImageProblemRemedy}: ${t.workloadImageRemedyNotAllowed('op-images.invalid/worker')}`,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(`${t.workloadImageProblemRemedy}: ${t.workloadImageRemedyKindImportFailed}`),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        t.workloadImageProblemNextAttempt(new Date('2026-12-31T09:00:00Z').toLocaleString()),
      ),
    ).toBeInTheDocument();
  });

  it('re-reads the list after a failed action so a stale row goes', async () => {
    const api = setup([COPY_FAILED]);
    (api.retryWorkloadImageProblem as unknown as ReturnType<typeof vi.fn>).mockRejectedValue(
      new Error('gone'),
    );
    fireEvent.click(
      await screen.findByRole('button', { name: new RegExp(`^${t.workloadImageProblemRetry}`) }),
    );
    await waitFor(() => expect(api.listWorkloadImageProblems).toHaveBeenCalledTimes(2));
  });

  it('says so when there are no problems', async () => {
    setup([]);
    expect(await screen.findByText(t.workloadImageProblemsNone)).toBeInTheDocument();
  });
});
