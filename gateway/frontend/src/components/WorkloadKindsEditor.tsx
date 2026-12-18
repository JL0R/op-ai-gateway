// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, Checkbox, Chip, FormControlLabel, Typography } from '@mui/material';
import type {
  PortalServer,
  WorkloadKind,
  WorkloadKindName,
  WorkloadKindSelection,
  WorkloadKindState,
  WorkloadReason,
} from '../api';
import type { BadgeStatus, PortalApi, Translation } from './shared/types';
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
    case 'kvm_missing':
      return t.workloadReasonKvmMissing;
    case 'kvm_no_access':
      return t.workloadReasonKvmNoAccess;
    case 'qemu_binary_missing':
      return t.workloadReasonQemuBinaryMissing;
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
      return t.workloadStateHintAgentUnsupported;
    default:
      return undefined;
  }
}

// Edit-form panel of a workload-role server: which kinds (native, Docker, virtual
// machine) the operator wants it to run, each with its effective state badge and,
// when the agent's probe failed, the reason hint. Saved by its own button.
export function WorkloadKindsEditor({
  t,
  api,
  server,
  onSaved,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'setWorkloadKinds'>;
  server: PortalServer;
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
    </Panel>
  );
}
