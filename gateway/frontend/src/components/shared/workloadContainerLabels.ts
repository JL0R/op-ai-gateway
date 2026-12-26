// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { WorkloadContainerState } from '../../api';
import type { MessageKey } from './types';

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
  unknown: { label: 'workloadContainerStateUnknown', hint: 'workloadContainerStateHintUnknown' },
};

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
  volume_unpause_failed: 'workloadContainerReasonVolumeUnpauseFailed',
};
