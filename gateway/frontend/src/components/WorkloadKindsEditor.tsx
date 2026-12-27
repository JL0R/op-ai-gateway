// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  Divider,
  FormControlLabel,
  FormHelperText,
  Typography,
} from '@mui/material';
import type {
  PortalServer,
  WorkloadKind,
  WorkloadKindName,
  WorkloadKindSelection,
  WorkloadKindState,
  WorkloadIsolation,
  WorkloadReason,
} from '../api';
import type { BadgeStatus, PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { Field } from './shared/Field';
import { formatPortalError } from './shared/format';
import { Panel } from './shared/Panel';
import { SelectField } from './shared/SelectField';
import { StatusChip } from './shared/StatusChip';
import { useToast } from './shared/ToastProvider';

// The kinds in canonical (wire) order; the agent setting that allows each one.
const KINDS: WorkloadKindName[] = ['native', 'docker', 'vm'];
const ALLOW_SETTING: Record<WorkloadKindName, string> = {
  native: 'workload_allow_native',
  docker: 'workload_allow_docker',
  vm: 'workload_allow_qemu',
};

// The agent's container router port: 0 (the default port) or an unprivileged
// port; the backend also refuses one another port of the server uses.
function routerPortValid(value: string): boolean {
  const n = Number(value);
  return value.trim() !== '' && Number.isInteger(n) && (n === 0 || (n >= 1024 && n <= 65535));
}

function kindLabel(t: Translation, kind: WorkloadKindName): string {
  switch (kind) {
    case 'native':
      return t.workloadKindNative;
    case 'docker':
      return t.workloadKindDocker;
    case 'vm':
      return t.workloadKindVm;
  }
}

function stateLabel(t: Translation, state: WorkloadKindState): string {
  switch (state) {
    case 'usable':
      return t.workloadStateUsable;
    case 'not_enabled':
      return t.workloadStateNotEnabled;
    case 'agent_offline':
      return t.workloadStateAgentOffline;
    case 'agent_unsupported':
      return t.workloadStateAgentUnsupported;
    case 'not_allowed':
      return t.workloadStateNotAllowed;
    case 'unavailable':
      return t.workloadStateUnavailable;
  }
}

function stateBadge(state: WorkloadKindState): BadgeStatus {
  switch (state) {
    case 'usable':
      return 'active';
    case 'not_enabled':
      return 'standby';
    case 'agent_offline':
    case 'agent_unsupported':
      return 'watch';
    case 'not_allowed':
    case 'unavailable':
      return 'error';
  }
}

// The operator-facing hint for the probe's reason code; the not_allowed hint
// names the concrete agent setting of the kind.
function reasonHint(t: Translation, kind: WorkloadKindName, reason: WorkloadReason): string {
  switch (reason) {
    case 'not_allowed':
      return t.workloadReasonNotAllowed(ALLOW_SETTING[kind]);
    case 'unsupported_os':
      return t.workloadReasonUnsupportedOs;
    case 'docker_socket_missing':
      return t.workloadReasonDockerSocketMissing;
    case 'docker_no_access':
      return t.workloadReasonDockerNoAccess;
    case 'docker_unreachable':
      return t.workloadReasonDockerUnreachable;
    case 'docker_api_unsupported':
      return t.workloadReasonDockerApiUnsupported;
    case 'kvm_missing':
      return t.workloadReasonKvmMissing;
    case 'kvm_no_access':
      return t.workloadReasonKvmNoAccess;
    case 'qemu_binary_missing':
      return t.workloadReasonQemuBinaryMissing;
    case 'machine_unsupported':
      return t.workloadReasonMachineUnsupported;
    case 'vhost_vsock_missing':
      return t.workloadReasonVhostVsockMissing;
    case 'vhost_vsock_no_access':
      return t.workloadReasonVhostVsockNoAccess;
    case 'virtiofsd_missing':
      return t.workloadReasonVirtiofsdMissing;
    case 'passt_missing':
      return t.workloadReasonPasstMissing;
    case 'guest_missing':
      return t.workloadReasonGuestMissing;
    case 'guest_mismatch':
      return t.workloadReasonGuestMismatch;
    default:
      // The gateway forwards any short lowercase code an agent reports.
      return t.workloadReasonUnknown(String(reason));
  }
}

// The short explanation under a kind row: the probe's reason when the row
// carries one (unavailable, or not_enabled with the last report), else the hint
// of the state itself (the backend sends no reason for these).
function rowHint(t: Translation, kind: WorkloadKindName, row: WorkloadKind): string | undefined {
  if (row.reason) {
    return reasonHint(t, kind, row.reason);
  }
  switch (row.state) {
    case 'not_allowed':
      return t.workloadReasonNotAllowed(ALLOW_SETTING[kind]);
    case 'agent_offline':
      return t.workloadStateHintAgentOffline;
    case 'agent_unsupported':
      // The vm kind needs workload_vm (0.42.0), a later feature than workload_role.
      return kind === 'vm'
        ? t.workloadStateHintAgentUnsupportedVm
        : t.workloadStateHintAgentUnsupported;
    default:
      return undefined;
  }
}

// The container router of a server with Docker or VM enabled (it fronts both):
// its port (own save button) and the rotation of the gateway-to-agent router
// token.
function WorkloadRouterSettings({
  t,
  api,
  server,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'setServerWorkloadRouterPort' | 'rotateServerWorkloadRouterToken'>;
  server: PortalServer;
  onSaved: (updated: PortalServer) => void;
}>) {
  const { showSuccess } = useToast();
  const stored = server.workload?.router_port;
  const [port, setPort] = useState(stored === undefined ? '0' : String(stored));
  useEffect(() => {
    setPort(stored === undefined ? '0' : String(stored));
  }, [stored]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [confirmRotate, setConfirmRotate] = useState(false);
  const valid = routerPortValid(port);
  // Unchanged: saving would pin the shown (effective) port, the default included.
  const unchanged = Number(port) === (stored ?? 0);

  async function savePort() {
    setBusy(true);
    setError('');
    try {
      onSaved(await api.setServerWorkloadRouterPort(server.id, Number(port)));
      showSuccess(t.workloadRouterPortSaved);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function rotate() {
    setConfirmRotate(false);
    setBusy(true);
    setError('');
    try {
      await api.rotateServerWorkloadRouterToken(server.id);
      showSuccess(t.workloadRouterTokenRotated);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box data-testid="workload-router" sx={{ display: 'grid', gap: 1.5 }}>
      <Box sx={{ display: 'flex', gap: 1, alignItems: 'flex-start', flexWrap: 'wrap' }}>
        <Field
          id="workload-router-port"
          type="number"
          size="small"
          label={t.workloadRouterPortLabel}
          value={port}
          onChange={(e) => setPort(e.target.value)}
          error={!valid}
          helperText={valid ? t.workloadRouterPortHelp : t.errorWorkloadRouterPortInvalid}
          inputProps={{ min: 0, max: 65535, step: 1 }}
          sx={{ minWidth: 240 }}
        />
        <Button
          type="button"
          variant="outlined"
          disabled={busy || !valid || unchanged}
          onClick={() => void savePort()}
        >
          {t.workloadRouterPortSave}
        </Button>
      </Box>
      <Box>
        <Button
          type="button"
          variant="outlined"
          color="secondary"
          disabled={busy}
          onClick={() => setConfirmRotate(true)}
        >
          {t.workloadRouterTokenRotate}
        </Button>
        <FormHelperText>{t.workloadRouterTokenRotateHelp}</FormHelperText>
      </Box>
      {error && <Alert severity="error">{error}</Alert>}
      <ConfirmDialog
        open={confirmRotate}
        title={t.workloadRouterTokenRotateConfirm}
        body={t.workloadRouterTokenRotateHelp}
        confirmLabel={t.workloadRouterTokenRotate}
        cancelLabel={t.cancel}
        onConfirm={() => void rotate()}
        onCancel={() => setConfirmRotate(false)}
      />
    </Box>
  );
}

// The opt-in for personal agent templates: users holding the own-agents right
// may create their own templates on this server only while it is on. Saved at
// once by its own call (the workload right on the server).
function UserAgentsSetting({
  t,
  api,
  server,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'setServerUserAgentsAllowed'>;
  server: PortalServer;
  onSaved: (updated: PortalServer) => void;
}>) {
  const { showSuccess } = useToast();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  async function toggle(allowed: boolean) {
    setBusy(true);
    setError('');
    try {
      onSaved(await api.setServerUserAgentsAllowed(server.id, allowed));
      showSuccess(t.serverUserAgentsSaved);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box data-testid="workload-user-agents">
      <FormControlLabel
        control={
          <Checkbox
            checked={server.workload?.user_agents_allowed ?? false}
            disabled={busy}
            onChange={(e) => void toggle(e.target.checked)}
          />
        }
        label={t.serverUserAgentsLabel}
      />
      <FormHelperText sx={{ ml: 0, mt: 0.25 }}>{t.serverUserAgentsHelp}</FormHelperText>
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
    </Box>
  );
}

// The server's isolation policy (containers allowed or VM only), saved by its
// own call after a confirmation that states the effect (workloads recreated,
// agent sessions end) and, for VM only, warns while the stored VM kind is off or
// the agent lacks workload_vm or the kind is in any other state than usable
// (every workload would stop); plus the notice when
// the agent's own workload_require_vm disagrees with it.
function IsolationPolicySetting({
  t,
  api,
  server,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'setServerWorkloadIsolation'>;
  server: PortalServer;
  onSaved: (updated: PortalServer) => void;
}>) {
  const { showSuccess } = useToast();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [pending, setPending] = useState<WorkloadIsolation | null>(null);
  const current: WorkloadIsolation = server.workload?.isolation_policy ?? 'container';
  const vmRow = server.workload?.kinds?.find((k) => k.kind === 'vm');
  let vmWarning: string | undefined;
  if (!vmRow?.enabled) {
    vmWarning = t.workloadIsolationPolicyVmNotEnabled;
  } else if (vmRow.state === 'agent_unsupported') {
    vmWarning = t.workloadIsolationPolicyVmUnsupported;
  } else if (vmRow.state !== 'usable') {
    // unavailable, not_allowed, agent_offline: no VM can start either.
    vmWarning = t.workloadIsolationPolicyVmNotUsable(stateLabel(t, vmRow.state));
  }

  function choose(isolation: WorkloadIsolation) {
    if (isolation !== current) setPending(isolation);
  }

  async function change(isolation: WorkloadIsolation) {
    setBusy(true);
    setError('');
    try {
      onSaved(await api.setServerWorkloadIsolation(server.id, isolation));
      showSuccess(t.workloadIsolationPolicySaved);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box data-testid="workload-isolation-policy" sx={{ display: 'grid', gap: 1 }}>
      <SelectField
        id="workload-isolation-policy"
        label={t.workloadIsolationPolicyLabel}
        value={current}
        size="small"
        disabled={busy}
        helperText={t.workloadIsolationPolicyHelp}
        onChange={(e) => choose(e.target.value === 'vm' ? 'vm' : 'container')}
      >
        <option value="container">{t.workloadIsolationPolicyContainer}</option>
        <option value="vm">{t.workloadIsolationPolicyVm}</option>
      </SelectField>
      <ConfirmDialog
        open={pending !== null}
        title={t.workloadIsolationPolicyConfirmTitle}
        body={
          pending === 'vm'
            ? t.workloadIsolationPolicyConfirmVm
            : t.workloadIsolationPolicyConfirmContainer
        }
        extra={
          pending === 'vm' && vmWarning ? (
            <Alert severity="warning" sx={{ mt: 1 }}>
              {vmWarning}
            </Alert>
          ) : undefined
        }
        confirmLabel={t.save}
        cancelLabel={t.cancel}
        onConfirm={() => {
          const next = pending;
          setPending(null);
          if (next) void change(next);
        }}
        onCancel={() => setPending(null)}
      />
      {server.workload?.isolation_mismatch && (
        <Alert severity="warning">{t.workloadIsolationMismatch}</Alert>
      )}
      {error && <Alert severity="error">{error}</Alert>}
    </Box>
  );
}

// Edit-form panel of a workload-role server: which kinds (native, Docker, virtual
// machine) the operator wants it to run, each with its effective state badge and,
// when the agent's probe failed, the reason hint. Saved by its own button. A
// server with Docker or VM enabled also shows its container router settings.
export function WorkloadKindsEditor({
  t,
  api,
  server,
  agentsEnabled = false,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    | 'setWorkloadKinds'
    | 'setServerWorkloadRouterPort'
    | 'rotateServerWorkloadRouterToken'
    | 'setServerUserAgentsAllowed'
    | 'setServerWorkloadIsolation'
  >;
  server: PortalServer;
  /** The effective agents switch: the user-agents opt-in shows only while it is on. */
  agentsEnabled?: boolean;
  onSaved: (updated: PortalServer) => void;
}>) {
  const { showSuccess } = useToast();
  const rows = server.workload?.kinds ?? [];
  const rowOf = (kind: WorkloadKindName): WorkloadKind | undefined =>
    rows.find((r) => r.kind === kind);
  const [enabled, setEnabled] = useState<Record<WorkloadKindName, boolean>>(() => ({
    native: rowOf('native')?.enabled ?? false,
    docker: rowOf('docker')?.enabled ?? false,
    vm: rowOf('vm')?.enabled ?? false,
  }));
  // QEMU is the only hypervisor and is preselected.
  const [hypervisor, setHypervisor] = useState<'qemu'>(rowOf('vm')?.hypervisor ?? 'qemu');
  // Follow the server prop (a refresh or a save changes the stored kinds): re-seed the
  // local selection whenever the stored kinds' content changes.
  const kindsSignature = rows.map((r) => `${r.kind}:${r.enabled}:${r.hypervisor ?? ''}`).join(',');
  useEffect(() => {
    setEnabled({
      native: rowOf('native')?.enabled ?? false,
      docker: rowOf('docker')?.enabled ?? false,
      vm: rowOf('vm')?.enabled ?? false,
    });
    setHypervisor(rowOf('vm')?.hypervisor ?? 'qemu');
    // rowOf is derived from the same rows the signature encodes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [kindsSignature]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  async function save() {
    const kinds: WorkloadKindSelection[] = KINDS.filter((k) => enabled[k]).map((k) =>
      k === 'vm' ? { kind: k, hypervisor } : { kind: k },
    );
    setBusy(true);
    setError('');
    try {
      onSaved(await api.setWorkloadKinds(server.id, kinds));
      showSuccess(t.workloadKindsSaved);
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Panel
      titleId="server-workload-kinds-heading"
      title={t.workloadKindsTitle}
      subtitle={t.workloadKindsHint}
    >
      <Box sx={{ display: 'grid', gap: 1.5 }}>
        {KINDS.map((kind) => {
          const row = rowOf(kind);
          // A kind the operator has not selected shows the host state it would have.
          const state: WorkloadKindState = row?.state ?? 'not_enabled';
          const hint = row ? rowHint(t, kind, row) : undefined;
          return (
            <Box key={kind} data-testid={`workload-kind-${kind}`}>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
                <FormControlLabel
                  control={
                    <Checkbox
                      id={`workload-kind-${kind}`}
                      checked={enabled[kind]}
                      onChange={(e) => setEnabled((cur) => ({ ...cur, [kind]: e.target.checked }))}
                    />
                  }
                  label={kindLabel(t, kind)}
                />
                <StatusChip status={stateBadge(state)} label={stateLabel(t, state)} />
                {row?.version && (
                  <Typography variant="caption" color="text.secondary">
                    {row.version}
                  </Typography>
                )}
                {row?.rootless && (
                  <Chip size="small" variant="outlined" label={t.workloadRootless} />
                )}
                {kind === 'vm' && enabled.vm && (
                  <SelectField
                    id="workload-hypervisor"
                    label={t.workloadHypervisorLabel}
                    value={hypervisor}
                    size="small"
                    onChange={() => setHypervisor('qemu')}
                  >
                    <option value="qemu">{t.workloadHypervisorQemu}</option>
                  </SelectField>
                )}
              </Box>
              {hint && (
                <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                  {hint}
                </Typography>
              )}
            </Box>
          );
        })}
      </Box>
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
      <Box sx={{ mt: 2 }}>
        <Button type="button" variant="contained" disabled={busy} onClick={() => void save()}>
          {t.workloadKindsSave}
        </Button>
      </Box>
      {(rowOf('docker')?.enabled || rowOf('vm')?.enabled) && (
        <>
          <Divider sx={{ my: 2 }} />
          <WorkloadRouterSettings t={t} api={api} server={server} onSaved={onSaved} />
        </>
      )}
      {(rowOf('docker')?.enabled || rowOf('vm')?.enabled) && (
        <>
          <Divider sx={{ my: 2 }} />
          <IsolationPolicySetting t={t} api={api} server={server} onSaved={onSaved} />
        </>
      )}
      {agentsEnabled && (
        <>
          <Divider sx={{ my: 2 }} />
          <UserAgentsSetting t={t} api={api} server={server} onSaved={onSaved} />
        </>
      )}
    </Panel>
  );
}
