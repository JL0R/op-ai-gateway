// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { WorkloadContainerState, WorkloadIsolation } from '../../api';
import type { MessageKey, Translation } from './types';

// Badge text and one-line explanation per container state.
export const workloadContainerStateKeys: Record<
  WorkloadContainerState,
  { label: MessageKey; hint: MessageKey }
> = {
  stopped: { label: 'workloadContainerStateStopped', hint: 'workloadContainerStateHintStopped' },
  pulling: { label: 'workloadContainerStatePulling', hint: 'workloadContainerStateHintPulling' },
  starting: {
    label: 'workloadContainerStateStarting',
    hint: 'workloadContainerStateHintStarting',
  },
  running: { label: 'workloadContainerStateRunning', hint: 'workloadContainerStateHintRunning' },
  stopping: {
    label: 'workloadContainerStateStopping',
    hint: 'workloadContainerStateHintStopping',
  },
  backoff: { label: 'workloadContainerStateBackoff', hint: 'workloadContainerStateHintBackoff' },
  start_failed: {
    label: 'workloadContainerStateStartFailed',
    hint: 'workloadContainerStateHintStartFailed',
  },
  crashed: { label: 'workloadContainerStateCrashed', hint: 'workloadContainerStateHintCrashed' },
  not_permitted: {
    label: 'workloadContainerStateNotPermitted',
    hint: 'workloadContainerStateHintNotPermitted',
  },
  ready: { label: 'workloadContainerStateReady', hint: 'workloadContainerStateHintReady' },
  server_missing_role: {
    label: 'workloadContainerStateServerMissingRole',
    hint: 'workloadContainerStateHintServerMissingRole',
  },
  docker_not_enabled: {
    label: 'workloadContainerStateDockerNotEnabled',
    hint: 'workloadContainerStateHintDockerNotEnabled',
  },
  agent_offline: {
    label: 'workloadContainerStateAgentOffline',
    hint: 'workloadContainerStateHintAgentOffline',
  },
  agent_unsupported: {
    label: 'workloadContainerStateAgentUnsupported',
    hint: 'workloadContainerStateHintAgentUnsupported',
  },
  docker_not_usable: {
    label: 'workloadContainerStateDockerNotUsable',
    hint: 'workloadContainerStateHintDockerNotUsable',
  },
  vm_not_enabled: {
    label: 'workloadContainerStateVmNotEnabled',
    hint: 'workloadContainerStateHintVmNotEnabled',
  },
  vm_required: {
    label: 'workloadContainerStateVmRequired',
    hint: 'workloadContainerStateHintVmRequired',
  },
  vm_not_usable: {
    label: 'workloadContainerStateVmNotUsable',
    hint: 'workloadContainerStateHintVmNotUsable',
  },
  unknown: { label: 'workloadContainerStateUnknown', hint: 'workloadContainerStateHintUnknown' },
};

// The hint key of a definition's state: the container one, except that an
// agent_unsupported definition that runs in a VM names the version that brought
// workload_vm (0.42.0), not the one that brought workload_docker.
export function workloadContainerStateHintKey(
  state: WorkloadContainerState,
  effectiveIsolation: WorkloadIsolation | undefined,
): MessageKey {
  if (state === 'agent_unsupported' && effectiveIsolation === 'vm') {
    return 'workloadContainerStateHintAgentUnsupportedVm';
  }
  return (workloadContainerStateKeys[state] ?? workloadContainerStateKeys.unknown).hint;
}

// Reason code -> text, for the reasons the agent and the gateway report. An
// unlisted code falls back to t.workloadReasonUnknown(code).
export const workloadContainerReasonKeys: Record<string, MessageKey> = {
  image_digest_required: 'workloadContainerReasonImageDigestRequired',
  image_not_allowed: 'workloadContainerReasonImageNotAllowed',
  unsupported_os: 'workloadContainerReasonUnsupportedOs',
  admission_wait: 'workloadContainerReasonAdmissionWait',
  start_timeout: 'workloadContainerReasonStartTimeout',
  force_stopped: 'workloadContainerReasonForceStopped',
  manual: 'workloadContainerReasonManual',
  idle: 'workloadContainerReasonIdle',
  exited: 'workloadContainerReasonExited',
  oom_killed: 'workloadContainerReasonOomKilled',
  no_port: 'workloadContainerReasonNoPort',
  not_permitted: 'workloadContainerReasonNotPermitted',
  docker_not_usable: 'workloadContainerReasonDockerNotUsable',
  agent_offline: 'workloadContainerReasonAgentOffline',
  docker_unreachable: 'workloadContainerReasonDockerUnreachable',
  docker_no_access: 'workloadContainerReasonDockerNoAccess',
  docker_api_unsupported: 'workloadContainerReasonDockerApiUnsupported',
  image_pull_failed: 'workloadContainerReasonImagePullFailed',
  limits_unsupported: 'workloadContainerReasonLimitsUnsupported',
  not_found: 'workloadContainerReasonNotFound',
  docker_error: 'workloadContainerReasonDockerError',
  upstream_unreachable: 'workloadContainerReasonUpstreamUnreachable',
  not_allowed: 'workloadContainerReasonNotAllowed',
  volume_leased: 'workloadContainerReasonVolumeLeased',
  volume_unavailable: 'workloadContainerReasonVolumeUnavailable',
  volume_lease_lost: 'workloadContainerReasonVolumeLeaseLost',
  volumes_unsupported: 'workloadContainerReasonVolumesUnsupported',
  vm_required: 'workloadContainerReasonVmRequired',
  vm_not_enabled: 'workloadContainerReasonVmNotEnabled',
  vm_not_usable: 'workloadContainerReasonVmNotUsable',
  rootfs_prepare_failed: 'workloadContainerReasonRootfsPrepareFailed',
  guest_mismatch: 'workloadContainerReasonGuestMismatch',
  start_failed: 'workloadContainerReasonStartFailed',
  volume_unpause_failed: 'workloadContainerReasonVolumeUnpauseFailed',
};

// The vCPU count a VM definition gets: no CPU limit is 1, otherwise the limit
// rounded up to whole CPUs, at least 1 (mirrors the backend's vmVCPUs). Fractional
// CPU is not enforced in a VM.
export function vmVcpus(cpuMillis: number | null): number {
  if (cpuMillis === null || !Number.isFinite(cpuMillis)) return 1;
  return Math.max(1, Math.ceil(cpuMillis / 1000));
}

// The instance-count caption of a definition's state cell, or null when none
// shows: the count must be reported, and is shown for a ready definition (even at
// 0) or when at least one instance runs.
export function workloadInstanceCountText(
  t: Translation,
  state: WorkloadContainerState,
  instancesRunning: number | undefined,
): string | null {
  if (instancesRunning === undefined) return null;
  if (state !== 'ready' && instancesRunning <= 0) return null;
  return t.workloadContainerInstancesRunning(instancesRunning);
}
