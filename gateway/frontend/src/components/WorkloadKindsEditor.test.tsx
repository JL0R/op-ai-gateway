// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { PortalServer, WorkloadKind } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { WorkloadKindsEditor } from './WorkloadKindsEditor';

afterEach(cleanup);

describe.each(['de', 'en'] as const)('WorkloadKindsEditor [%s]', (locale) => {
  const t = messages[locale];

  function serverWith(kinds: WorkloadKind[]): PortalServer {
    return { id: 'srv1', name: 'S', roles: ['workload'], workload: { kinds } } as PortalServer;
  }

  function renderEditor(kinds: WorkloadKind[]) {
    const setWorkloadKinds = vi.fn(async (_id: string, _k: unknown) => serverWith(kinds));
    const onSaved = vi.fn();
    render(
      <ToastProvider>
        <WorkloadKindsEditor
          t={t}
          api={{ setWorkloadKinds }}
          server={serverWith(kinds)}
          onSaved={onSaved}
        />
      </ToastProvider>,
    );
    return { setWorkloadKinds, onSaved };
  }

  const baseKinds: WorkloadKind[] = [
    { kind: 'native', enabled: false, state: 'not_enabled' },
    { kind: 'docker', enabled: false, state: 'not_enabled' },
    { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
  ];

  it('preselects QEMU and sends {kind:vm, hypervisor:qemu} when VM is enabled', async () => {
    const { setWorkloadKinds, onSaved } = renderEditor(baseKinds);
    fireEvent.click(screen.getByRole('checkbox', { name: t.workloadKindVm }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadKindsSave }));
    await waitFor(() =>
      expect(setWorkloadKinds).toHaveBeenCalledWith('srv1', [{ kind: 'vm', hypervisor: 'qemu' }]),
    );
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
  });

  it('offers QEMU as the only hypervisor', () => {
    renderEditor(baseKinds);
    expect(screen.queryByText(t.workloadHypervisorQemu)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: t.workloadKindVm }));
    expect(screen.getByText(t.workloadHypervisorQemu)).toBeInTheDocument();
  });

  it('sends the selected kinds in canonical order', async () => {
    const { setWorkloadKinds } = renderEditor(baseKinds);
    fireEvent.click(screen.getByRole('checkbox', { name: t.workloadKindDocker }));
    fireEvent.click(screen.getByRole('checkbox', { name: t.workloadKindNative }));
    fireEvent.click(screen.getByRole('button', { name: t.workloadKindsSave }));
    await waitFor(() =>
      expect(setWorkloadKinds).toHaveBeenCalledWith('srv1', [
        { kind: 'native' },
        { kind: 'docker' },
      ]),
    );
  });

  it('shows a state badge per kind and unchecked boxes for not_enabled kinds', () => {
    renderEditor([
      { kind: 'native', enabled: true, state: 'usable' },
      { kind: 'docker', enabled: true, state: 'agent_offline' },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-native')).getByText(t.workloadStateUsable),
    ).toBeInTheDocument();
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText(t.workloadStateAgentOffline),
    ).toBeInTheDocument();
    expect(
      within(screen.getByTestId('workload-kind-vm')).getByText(t.workloadStateNotEnabled),
    ).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: t.workloadKindNative })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: t.workloadKindVm })).not.toBeChecked();
  });

  it('shows the group and rootless hint for docker_no_access', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      { kind: 'docker', enabled: true, state: 'unavailable', reason: 'docker_no_access' },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    const row = screen.getByTestId('workload-kind-docker');
    expect(within(row).getByText(t.workloadStateUnavailable)).toBeInTheDocument();
    expect(within(row).getByText(t.workloadReasonDockerNoAccess)).toBeInTheDocument();
  });

  it('names the concrete agent setting in the not_allowed hint', () => {
    renderEditor([
      { kind: 'native', enabled: true, state: 'not_allowed' },
      { kind: 'docker', enabled: true, state: 'not_allowed' },
      { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'not_allowed' },
    ]);
    for (const [kind, setting] of [
      ['native', 'workload_allow_native'],
      ['docker', 'workload_allow_docker'],
      ['vm', 'workload_allow_qemu'],
    ] as const) {
      const hint = within(screen.getByTestId(`workload-kind-${kind}`)).getByText(
        t.workloadReasonNotAllowed(setting),
      );
      expect(hint.textContent).toContain(setting);
      expect(hint.textContent).not.toMatch(/[<>]/);
    }
  });

  it('explains agent_offline and agent_unsupported rows, which carry no reason', () => {
    renderEditor([
      { kind: 'native', enabled: true, state: 'agent_offline' },
      { kind: 'docker', enabled: true, state: 'agent_unsupported' },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-native')).getByText(t.workloadStateHintAgentOffline),
    ).toBeInTheDocument();
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText(
        t.workloadStateHintAgentUnsupported,
      ),
    ).toBeInTheDocument();
  });

  it('shows the reason hint of a not_enabled row that carries one', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      {
        kind: 'docker',
        enabled: false,
        state: 'not_enabled',
        available: false,
        reason: 'docker_socket_missing',
      },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText(
        t.workloadReasonDockerSocketMissing,
      ),
    ).toBeInTheDocument();
  });

  it('names an unknown reason code instead of leaving the caption empty', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      {
        kind: 'docker',
        enabled: true,
        state: 'unavailable',
        reason: 'podman_exploded' as WorkloadKind['reason'],
      },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText(
        t.workloadReasonUnknown('podman_exploded'),
      ),
    ).toBeInTheDocument();
  });

  it('shows the reported version next to the badge', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      { kind: 'docker', enabled: true, state: 'usable', version: '27.3.1', rootless: true },
      {
        kind: 'vm',
        hypervisor: 'qemu',
        enabled: false,
        state: 'not_enabled',
        available: true,
        version: 'QEMU emulator version 9.1.0',
      },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText('27.3.1'),
    ).toBeInTheDocument();
    expect(
      within(screen.getByTestId('workload-kind-vm')).getByText('QEMU emulator version 9.1.0'),
    ).toBeInTheDocument();
  });

  it('marks a rootless kind', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      { kind: 'docker', enabled: true, state: 'usable', rootless: true },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-docker')).getByText(t.workloadRootless),
    ).toBeInTheDocument();
  });

  it('follows new server props when re-rendered', () => {
    const ui = (kinds: WorkloadKind[]) => (
      <ToastProvider>
        <WorkloadKindsEditor
          t={t}
          api={{ setWorkloadKinds: vi.fn() }}
          server={serverWith(kinds)}
          onSaved={vi.fn()}
        />
      </ToastProvider>
    );
    const { rerender } = render(ui(baseKinds));
    expect(screen.getByRole('checkbox', { name: t.workloadKindDocker })).not.toBeChecked();
    rerender(
      ui([
        { kind: 'native', enabled: true, state: 'usable' },
        { kind: 'docker', enabled: true, state: 'usable' },
        { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
      ]),
    );
    expect(screen.getByRole('checkbox', { name: t.workloadKindDocker })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: t.workloadKindNative })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: t.workloadKindVm })).not.toBeChecked();
  });
});
