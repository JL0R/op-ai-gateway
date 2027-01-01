// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type ImageSwitchPreview, type WorkloadImageSwitch } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import {
  WorkloadImageSwitchDialog,
  type WorkloadImageSwitchApi,
  type WorkloadImageSwitchDialogProps,
} from './WorkloadImageSwitchDialog';

afterEach(cleanup);

const OLD = `op-images.invalid/web-app@sha256:${'a'.repeat(64)}`;
const NEW = `op-images.invalid/web-app@sha256:${'b'.repeat(64)}`;

function row(over: Partial<ImageSwitchPreview>): ImageSwitchPreview {
  return {
    definition_id: 'c1',
    definition_name: 'Web',
    workload_type: 'generic',
    server_id: 's1',
    server_name: 'Docker host',
    from_image: OLD,
    from_version: '1.0',
    to_image: NEW,
    to_version: '2.0',
    ready_on_server: true,
    live_sessions: 0,
    live_instances: 0,
    ...over,
  };
}

function recorded(over: Partial<WorkloadImageSwitch>): WorkloadImageSwitch {
  return {
    id: 'sw1',
    container_id: 'c1',
    server_id: 's1',
    image_name: 'web-app',
    from_image: OLD,
    from_version: '1.0',
    to_image: NEW,
    to_version: '2.0',
    mode: 'manual',
    state: 'applied',
    initiated_by: 'u1',
    error_code: '',
    created_at: '2026-12-31T10:00:00Z',
    updated_at: '2026-12-31T10:00:00Z',
    applied_at: '2026-12-31T10:00:00Z',
    ...over,
  };
}

describe.each(['de', 'en'] as const)('WorkloadImageSwitchDialog [%s]', (locale) => {
  const t = messages[locale];

  function renderDialog(
    api: Partial<WorkloadImageSwitchApi>,
    props: Partial<WorkloadImageSwitchDialogProps> = {},
  ) {
    const onDone = vi.fn();
    render(
      <ToastProvider>
        <WorkloadImageSwitchDialog
          open
          onClose={() => undefined}
          onDone={onDone}
          t={t}
          api={api as WorkloadImageSwitchApi}
          name="web-app"
          toVersion=""
          definitionIds={['c1', 'c2']}
          {...props}
        />
      </ToastProvider>,
    );
    return onDone;
  }

  it('previews the switch with live sessions', async () => {
    const preview = vi.fn(async () => [
      row({ live_instances: 2 }),
      row({
        definition_id: 'c2',
        definition_name: 'Agent',
        workload_type: 'agent',
        live_sessions: 2,
        live_instances: 1,
        ready_on_server: false,
        wait_reason: 'image.not_ready_on_server',
      }),
      row({
        definition_id: 'c3',
        definition_name: 'Blocked',
        refusal: 'image.not_allowed',
      }),
    ]);
    renderDialog({ previewWorkloadImageSwitch: preview }, { definitionIds: ['c1', 'c2', 'c3'] });
    const table = await screen.findByRole('table');
    expect(preview).toHaveBeenCalledWith({
      definition_ids: ['c1', 'c2', 'c3'],
      name: 'web-app',
      to_version: '',
    });
    const rows = within(table).getAllByRole('row');
    expect(within(rows[1]).getByText(/1\.0 → 2\.0/)).toBeInTheDocument();
    expect(within(rows[1]).getByText(t.workloadImageSwitchReady)).toBeInTheDocument();
    expect(within(rows[1]).getByText(t.workloadImageSwitchLiveEnds(2))).toBeInTheDocument();
    expect(within(rows[2]).getByText(t.workloadImageSwitchWaitsCopy)).toBeInTheDocument();
    expect(within(rows[2]).getByText(t.workloadImageSwitchLiveSessionsEnd(2))).toBeInTheDocument();
    expect(within(rows[3]).getByText(messages[locale].errorImageNotAllowed)).toBeInTheDocument();
    expect(
      within(rows[3]).getByText(t.workloadImageRolloutRemedyAllow('op-images.invalid/web-app')),
    ).toBeInTheDocument();
  });

  it('shows an idle agent definition as having no live work', async () => {
    const preview = vi.fn(async () => [
      row({ definition_id: 'c2', workload_type: 'agent', live_sessions: 0 }),
    ]);
    renderDialog({ previewWorkloadImageSwitch: preview }, { definitionIds: ['c2'] });
    const table = await screen.findByRole('table');
    const rows = within(table).getAllByRole('row');
    expect(within(rows[1]).getByText(t.workloadImageSwitchNoLive)).toBeInTheDocument();
    expect(within(rows[1]).queryByText(/Ends 0|Beendet 0/)).not.toBeInTheDocument();
  });

  it('confirms and shows queued when not ready', async () => {
    const preview = vi.fn(async () => [row({ ready_on_server: false })]);
    const apply = vi.fn(async () => [recorded({ state: 'queued', applied_at: null })]);
    const onDone = renderDialog(
      { previewWorkloadImageSwitch: preview, applyWorkloadImageSwitch: apply },
      { definitionIds: ['c1'], toVersion: '2.0' },
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    expect(await screen.findByText(t.workloadImageSwitchStateQueued)).toBeInTheDocument();
    expect(apply).toHaveBeenCalledWith({
      definition_ids: ['c1'],
      name: 'web-app',
      to_version: '2.0',
    });
    expect(onDone).toHaveBeenCalled();
  });

  it('offers switch now for a switch waiting for idle', async () => {
    const forced = vi.fn(async () => recorded({ state: 'applied' }));
    renderDialog(
      {
        previewWorkloadImageSwitch: vi.fn(async () => [row({ live_sessions: 1 })]),
        applyWorkloadImageSwitch: vi.fn(async () => [
          recorded({ state: 'waiting_idle', applied_at: null }),
        ]),
        forceWorkloadImageSwitch: forced,
      },
      { definitionIds: ['c1'] },
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    expect(await screen.findByText(t.workloadImageSwitchStateWaitingIdle)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageSwitchForce }));
    // Ending live work needs a second click.
    expect(forced).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageSwitchForceConfirm }));
    await waitFor(() => expect(forced).toHaveBeenCalledWith('sw1'));
    expect(await screen.findByText(t.workloadImageSwitchStateApplied)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.workloadImageSwitchForce })).toBeNull();
  });

  it('shows a refused force by its code text', async () => {
    const forced = vi.fn(async () => {
      throw new PortalApiError(409, 'workload_image.switch_not_waiting', 'x');
    });
    renderDialog(
      {
        previewWorkloadImageSwitch: vi.fn(async () => [row({})]),
        applyWorkloadImageSwitch: vi.fn(async () => [
          recorded({ state: 'waiting_idle', applied_at: null }),
        ]),
        forceWorkloadImageSwitch: forced,
      },
      { definitionIds: ['c1'] },
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchForce }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageSwitchForceConfirm }));
    expect(
      await screen.findByText(
        `workload_image.switch_not_waiting: ${t.errorWorkloadImageSwitchNotWaiting}`,
      ),
    ).toBeInTheDocument();
  });

  it('renders a force refused because the target is not ready', async () => {
    const forced = vi.fn(async () => {
      throw new PortalApiError(409, 'image.not_ready_on_server', 'x');
    });
    renderDialog(
      {
        previewWorkloadImageSwitch: vi.fn(async () => [row({})]),
        applyWorkloadImageSwitch: vi.fn(async () => [
          recorded({ state: 'waiting_idle', applied_at: null }),
        ]),
        forceWorkloadImageSwitch: forced,
      },
      { definitionIds: ['c1'] },
    );
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }));
    fireEvent.click(await screen.findByRole('button', { name: t.workloadImageSwitchForce }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageSwitchForceConfirm }));
    expect(
      await screen.findByText(`image.not_ready_on_server: ${t.errorImageNotReadyOnServer}`),
    ).toBeInTheDocument();
  });

  it('shows a preview error and keeps confirm disabled for a refusal-only preview', async () => {
    renderDialog(
      {
        previewWorkloadImageSwitch: vi.fn(async () => {
          throw new PortalApiError(404, 'workload_image.not_found', 'x');
        }),
      },
      { definitionIds: ['c1'] },
    );
    expect(
      await screen.findByText(`workload_image.not_found: ${t.errorWorkloadImageNotFound}`),
    ).toBeInTheDocument();
    cleanup();
    renderDialog(
      { previewWorkloadImageSwitch: vi.fn(async () => [row({ refusal: 'image.no_platform' })]) },
      { definitionIds: ['c1'] },
    );
    expect(
      await screen.findByRole('button', { name: t.workloadImageSwitchConfirm }),
    ).toBeDisabled();
  });

  it('rolls back', async () => {
    const rollback = vi.fn(async () =>
      recorded({
        id: 'sw2',
        mode: 'rollback',
        from_version: '2.0',
        to_version: '1.0',
        state: 'applied',
      }),
    );
    const onDone = renderDialog(
      { rollbackWorkloadImageSwitch: rollback },
      {
        name: 'web-app',
        definitionIds: ['c1'],
        definitionName: 'Web',
        rollback: {
          id: 'sw1',
          mode: 'manual',
          from_version: '1.0',
          to_version: '2.0',
          from_image: OLD,
          to_image: NEW,
        },
      },
    );
    expect(screen.getByText(t.workloadImageRollbackIntro('1.0', '2.0'))).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.workloadImageRollbackConfirm }));
    await waitFor(() => expect(rollback).toHaveBeenCalledWith('sw1'));
    expect(await screen.findByText(t.workloadImageSwitchStateApplied)).toBeInTheDocument();
    // The result names the definition, never its container id.
    expect(screen.getByText('Web')).toBeInTheDocument();
    expect(screen.queryByText('c1')).toBeNull();
    expect(onDone).toHaveBeenCalled();
  });
});
