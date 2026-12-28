// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type PortalServer, type WorkloadKind } from '../api';
import { messages } from '../i18n';
import { formatPortalError } from './shared/format';
import { ToastProvider } from './shared/ToastProvider';
import { WorkloadKindsEditor } from './WorkloadKindsEditor';

afterEach(cleanup);

describe.each(['de', 'en'] as const)('WorkloadKindsEditor [%s]', (locale) => {
  const t = messages[locale];

  function serverWith(
    kinds: WorkloadKind[],
    routerPort?: number,
    userAgentsAllowed = false,
    extra: Record<string, unknown> = {},
  ): PortalServer {
    return {
      id: 'srv1',
      name: 'S',
      roles: ['workload'],
      workload: {
        kinds,
        router_port: routerPort,
        user_agents_allowed: userAgentsAllowed,
        ...extra,
      },
    } as PortalServer;
  }

  function routerApi() {
    return {
      setServerWorkloadRouterPort: vi.fn(async (_id: string, port: number) => serverWith([], port)),
      rotateServerWorkloadRouterToken: vi.fn(async (_id: string) => {}),
    };
  }

  function renderEditor(
    kinds: WorkloadKind[],
    opts: {
      routerPort?: number;
      router?: ReturnType<typeof routerApi>;
      agentsEnabled?: boolean;
      userAgentsAllowed?: boolean;
      workload?: Record<string, unknown>;
    } = {},
  ) {
    const setWorkloadKinds = vi.fn(async (_id: string, _k: unknown) => serverWith(kinds));
    const setServerUserAgentsAllowed = vi.fn(async (_id: string, allowed: boolean) =>
      serverWith(kinds, opts.routerPort, allowed),
    );
    const setServerWorkloadIsolation = vi.fn(async (_id: string, isolation: 'container' | 'vm') => {
      const s = serverWith(kinds);
      s.workload = { ...s.workload!, isolation_policy: isolation };
      return s;
    });
    const router = opts.router ?? routerApi();
    const onSaved = vi.fn();
    render(
      <ToastProvider>
        <WorkloadKindsEditor
          t={t}
          api={{
            setWorkloadKinds,
            setServerUserAgentsAllowed,
            setServerWorkloadIsolation,
            ...router,
          }}
          server={serverWith(
            kinds,
            opts.routerPort,
            opts.userAgentsAllowed ?? false,
            opts.workload,
          )}
          agentsEnabled={opts.agentsEnabled}
          onSaved={onSaved}
        />
      </ToastProvider>,
    );
    return {
      setWorkloadKinds,
      setServerUserAgentsAllowed,
      setServerWorkloadIsolation,
      onSaved,
      ...router,
    };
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

  it('shows no user-agents switch while the agents module is off', () => {
    renderEditor(baseKinds, { agentsEnabled: false });
    expect(
      screen.queryByRole('checkbox', { name: t.serverUserAgentsLabel }),
    ).not.toBeInTheDocument();
  });

  it('switches the user-agents opt-in with its own call and reports the updated server', async () => {
    const { setServerUserAgentsAllowed, setWorkloadKinds, onSaved } = renderEditor(baseKinds, {
      agentsEnabled: true,
    });
    const box = screen.getByRole('checkbox', { name: t.serverUserAgentsLabel });
    expect(box).not.toBeChecked();
    expect(screen.getByText(t.serverUserAgentsHelp)).toBeInTheDocument();
    fireEvent.click(box);
    await waitFor(() => expect(setServerUserAgentsAllowed).toHaveBeenCalledWith('srv1', true));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(setWorkloadKinds).not.toHaveBeenCalled();
  });

  it('shows the stored opt-in as checked and turns it off', async () => {
    const { setServerUserAgentsAllowed } = renderEditor(baseKinds, {
      agentsEnabled: true,
      userAgentsAllowed: true,
    });
    const box = screen.getByRole('checkbox', { name: t.serverUserAgentsLabel });
    expect(box).toBeChecked();
    fireEvent.click(box);
    await waitFor(() => expect(setServerUserAgentsAllowed).toHaveBeenCalledWith('srv1', false));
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

  it('explains an unsupported Docker Engine API version', () => {
    renderEditor([
      { kind: 'native', enabled: false, state: 'not_enabled' },
      {
        kind: 'docker',
        enabled: true,
        state: 'unavailable',
        reason: 'docker_api_unsupported',
        version: '30.0.0',
      },
      { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
    ]);
    const row = screen.getByTestId('workload-kind-docker');
    expect(within(row).getByText(t.workloadReasonDockerApiUnsupported)).toBeInTheDocument();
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

  it('names the workload_vm version for an agent_unsupported vm row', () => {
    renderEditor([
      { kind: 'docker', enabled: true, state: 'usable' },
      { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'agent_unsupported' },
    ]);
    expect(
      within(screen.getByTestId('workload-kind-vm')).getByText(
        t.workloadStateHintAgentUnsupportedVm,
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
          api={{
            setWorkloadKinds: vi.fn(),
            setServerUserAgentsAllowed: vi.fn(),
            setServerWorkloadIsolation: vi.fn(),
            ...routerApi(),
          }}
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
  const dockerOn: WorkloadKind[] = [
    { kind: 'native', enabled: false, state: 'not_enabled' },
    { kind: 'docker', enabled: true, state: 'usable' },
    { kind: 'vm', hypervisor: 'qemu', enabled: false, state: 'not_enabled' },
  ];

  it('router port field saves and the rotate action calls the API', async () => {
    const { setServerWorkloadRouterPort, rotateServerWorkloadRouterToken, onSaved } = renderEditor(
      dockerOn,
      { routerPort: 8790 },
    );
    const port = screen.getByLabelText(t.workloadRouterPortLabel) as HTMLInputElement;
    expect(port.value).toBe('8790');

    // Below 1024 (and not 0) is refused before the round trip.
    fireEvent.change(port, { target: { value: '80' } });
    expect(screen.getByRole('button', { name: t.workloadRouterPortSave })).toBeDisabled();
    expect(screen.getByText(t.errorWorkloadRouterPortInvalid)).toBeInTheDocument();

    fireEvent.change(port, { target: { value: '9100' } });
    fireEvent.click(screen.getByRole('button', { name: t.workloadRouterPortSave }));
    await waitFor(() => expect(setServerWorkloadRouterPort).toHaveBeenCalledWith('srv1', 9100));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());

    // Rotation asks first.
    fireEvent.click(screen.getByRole('button', { name: t.workloadRouterTokenRotate }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadRouterTokenRotateConfirm)).toBeInTheDocument();
    expect(rotateServerWorkloadRouterToken).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: t.workloadRouterTokenRotate }));
    await waitFor(() => expect(rotateServerWorkloadRouterToken).toHaveBeenCalledWith('srv1'));
  });

  it('keeps Save router port disabled while the port is unchanged', () => {
    renderEditor(dockerOn, { routerPort: 8790 });
    const save = screen.getByRole('button', { name: t.workloadRouterPortSave });
    expect(save).toBeDisabled();
    const port = screen.getByLabelText(t.workloadRouterPortLabel);
    fireEvent.change(port, { target: { value: '0' } });
    expect(save).not.toBeDisabled();
    fireEvent.change(port, { target: { value: '8790' } });
    expect(save).toBeDisabled();
  });

  it('shows the backend refusal of a router port', async () => {
    const router = routerApi();
    const err = new PortalApiError(400, 'server.workload_router_port_invalid', 'taken');
    router.setServerWorkloadRouterPort.mockRejectedValueOnce(err);
    renderEditor(dockerOn, { routerPort: 8790, router });
    fireEvent.change(screen.getByLabelText(t.workloadRouterPortLabel), {
      target: { value: '9000' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.workloadRouterPortSave }));
    expect(await screen.findByText(formatPortalError(err, t))).toBeInTheDocument();
  });

  it('offers the router settings on a server with only the VM kind', () => {
    renderEditor(
      [
        { kind: 'native', enabled: false, state: 'not_enabled' },
        { kind: 'docker', enabled: false, state: 'not_enabled' },
        { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'usable' },
      ],
      { routerPort: 8790 },
    );
    expect(screen.getByLabelText(t.workloadRouterPortLabel)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: t.workloadRouterTokenRotate })).toBeInTheDocument();
  });

  it('offers the router settings only while Docker or VM is enabled', () => {
    renderEditor(baseKinds, { routerPort: 8790 });
    expect(screen.queryByLabelText(t.workloadRouterPortLabel)).not.toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: t.workloadRouterTokenRotate }),
    ).not.toBeInTheDocument();
  });
  const dockerAndVm: WorkloadKind[] = [
    { kind: 'native', enabled: false, state: 'not_enabled' },
    { kind: 'docker', enabled: true, state: 'usable' },
    { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'usable' },
  ];

  it('labels every new VM detection reason in de and en', () => {
    const codes = [
      ['machine_unsupported', t.workloadReasonMachineUnsupported],
      ['vhost_vsock_missing', t.workloadReasonVhostVsockMissing],
      ['vhost_vsock_no_access', t.workloadReasonVhostVsockNoAccess],
      ['virtiofsd_missing', t.workloadReasonVirtiofsdMissing],
      ['passt_missing', t.workloadReasonPasstMissing],
      ['guest_missing', t.workloadReasonGuestMissing],
      ['guest_mismatch', t.workloadReasonGuestMismatch],
    ] as const;
    for (const other of ['de', 'en'] as const) {
      for (const [code] of codes) {
        const key = `workloadReason${code
          .split('_')
          .map((p) => p[0].toUpperCase() + p.slice(1))
          .join('')}` as keyof typeof t;
        expect(String(messages[other][key]).length, `${other}.${key}`).toBeGreaterThan(0);
      }
    }
    for (const [code, text] of codes) {
      cleanup();
      renderEditor([
        ...baseKinds.slice(0, 2),
        { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'unavailable', reason: code },
      ]);
      expect(screen.getByText(text)).toBeInTheDocument();
      expect(screen.queryByText(t.workloadReasonUnknown(code))).not.toBeInTheDocument();
    }
  });

  async function choosePolicy(name: string) {
    fireEvent.mouseDown(screen.getByLabelText(t.workloadIsolationPolicyLabel));
    fireEvent.click(await screen.findByRole('option', { name }));
  }

  it('PUTs the isolation policy to /workload-isolation after the confirmation', async () => {
    const { setServerWorkloadIsolation, onSaved } = renderEditor(dockerAndVm, {
      workload: { isolation_policy: 'container' },
    });
    await choosePolicy(t.workloadIsolationPolicyVm);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadIsolationPolicyConfirmVm)).toBeInTheDocument();
    expect(setServerWorkloadIsolation).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole('button', { name: t.save }));
    await waitFor(() => expect(setServerWorkloadIsolation).toHaveBeenCalledWith('srv1', 'vm'));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
  });

  it('states the effect of a switch back to containers and sends nothing on cancel', async () => {
    const { setServerWorkloadIsolation } = renderEditor(dockerAndVm, {
      workload: { isolation_policy: 'vm' },
    });
    await choosePolicy(t.workloadIsolationPolicyContainer);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadIsolationPolicyConfirmContainer)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole('button', { name: t.cancel }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(setServerWorkloadIsolation).not.toHaveBeenCalled();
  });

  it('sends nothing when the policy is chosen again unchanged', async () => {
    const { setServerWorkloadIsolation } = renderEditor(dockerAndVm, {
      workload: { isolation_policy: 'container' },
    });
    await choosePolicy(t.workloadIsolationPolicyContainer);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(setServerWorkloadIsolation).not.toHaveBeenCalled();
  });

  it('warns that vm only stops every workload while the VM kind is off', async () => {
    renderEditor(dockerOn, { workload: { isolation_policy: 'container' } });
    await choosePolicy(t.workloadIsolationPolicyVm);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadIsolationPolicyVmNotEnabled)).toBeInTheDocument();
  });

  it('warns that vm only stops every workload while the agent lacks workload_vm', async () => {
    renderEditor(
      [
        { kind: 'native', enabled: false, state: 'not_enabled' },
        { kind: 'docker', enabled: true, state: 'usable' },
        { kind: 'vm', hypervisor: 'qemu', enabled: true, state: 'agent_unsupported' },
      ],
      { workload: { isolation_policy: 'container' } },
    );
    await choosePolicy(t.workloadIsolationPolicyVm);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(t.workloadIsolationPolicyVmUnsupported)).toBeInTheDocument();
  });

  it('warns that vm only stops every workload while the VM kind cannot run', async () => {
    const labels = {
      unavailable: t.workloadStateUnavailable,
      not_allowed: t.workloadStateNotAllowed,
      agent_offline: t.workloadStateAgentOffline,
    };
    for (const state of ['unavailable', 'not_allowed', 'agent_offline'] as const) {
      cleanup();
      renderEditor(
        [
          { kind: 'native', enabled: false, state: 'not_enabled' },
          { kind: 'docker', enabled: true, state: 'usable' },
          { kind: 'vm', hypervisor: 'qemu', enabled: true, state },
        ],
        { workload: { isolation_policy: 'container' } },
      );
      await choosePolicy(t.workloadIsolationPolicyVm);
      const dialog = await screen.findByRole('dialog');
      expect(
        within(dialog).getByText(t.workloadIsolationPolicyVmNotUsable(labels[state])),
      ).toBeInTheDocument();
    }
  });

  it('does not warn about vm only while the VM kind is usable', async () => {
    renderEditor(dockerAndVm, { workload: { isolation_policy: 'container' } });
    await choosePolicy(t.workloadIsolationPolicyVm);
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).queryByRole('alert')).not.toBeInTheDocument();
  });

  it('shows the policy mismatch notice', () => {
    renderEditor(dockerAndVm, {
      workload: { isolation_policy: 'container', require_vm: true, isolation_mismatch: true },
    });
    expect(screen.getByText(t.workloadIsolationMismatch)).toBeInTheDocument();
  });

  it('shows no mismatch notice while policy and agent agree', () => {
    renderEditor(dockerAndVm, { workload: { isolation_policy: 'vm', require_vm: true } });
    expect(screen.queryByText(t.workloadIsolationMismatch)).not.toBeInTheDocument();
    expect(screen.getByTestId('workload-isolation-policy')).toBeInTheDocument();
  });

  it('offers no isolation policy while neither Docker nor VM is enabled', () => {
    renderEditor(baseKinds);
    expect(screen.queryByTestId('workload-isolation-policy')).not.toBeInTheDocument();
  });
});
