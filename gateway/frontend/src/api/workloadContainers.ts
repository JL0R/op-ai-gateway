// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import {
  type Fetcher,
  buildQueryString,
  request,
  requestNoContent,
  subscribeSSE,
} from './transport';
import type { PortalServer } from './servers';
import type { WorkloadImageFields } from './workloadImages';

export type WorkloadContainerMode = 'on_demand' | 'pinned' | 'manual';
// generic (the default) or mcp: a container an MCP server runs in.
export type WorkloadContainerType = 'generic' | 'mcp' | 'agent';
// How a definition runs: in a Docker container or in a microVM (the vm kind).
export type WorkloadIsolation = 'container' | 'vm';
export type WorkloadContainerAdminState = '' | 'force_running' | 'force_stopped';

// The agent's runtime states.
export type WorkloadContainerAgentState =
  | 'stopped'
  | 'pulling'
  | 'starting'
  | 'running'
  | 'stopping'
  | 'backoff'
  | 'start_failed'
  | 'crashed'
  | 'not_permitted'
  // An instanced definition (agent, per-user MCP) that is usable: it never runs
  // itself, its instances do.
  | 'ready';

// The gateway-side precedence states that win over the agent's state, plus
// `unknown` (the agent has not reported the container).
export type WorkloadContainerGatewayState =
  | 'server_missing_role'
  | 'docker_not_enabled'
  | 'agent_offline'
  | 'agent_unsupported'
  | 'docker_not_usable'
  | 'vm_not_enabled'
  | 'vm_required'
  | 'vm_not_usable'
  | 'unknown';

export type WorkloadContainerState = WorkloadContainerAgentState | WorkloadContainerGatewayState;

export const WORKLOAD_CONTAINER_STATES: readonly WorkloadContainerState[] = [
  'stopped',
  'pulling',
  'starting',
  'running',
  'stopping',
  'backoff',
  'start_failed',
  'crashed',
  'not_permitted',
  'ready',
  'server_missing_role',
  'docker_not_enabled',
  'agent_offline',
  'agent_unsupported',
  'docker_not_usable',
  'vm_not_enabled',
  'vm_required',
  'vm_not_usable',
  'unknown',
];

// Mirrors portal.WorkloadContainerDTO (internal/portal/service_workload_containers.go).
// One persistent volume of a container (portal.WorkloadVolumeDTO): an exclusive
// file area mounted at mount_path, snapshotted every sync_interval_seconds
// (10 to 86400). pause stops the container for the copy so every snapshot is
// consistent; pre_snapshot is an argv run in the container before it (a dump).
export type WorkloadVolume = {
  name: string;
  mount_path: string;
  pause: boolean;
  pre_snapshot: string[];
  sync_interval_seconds: number;
};

// The kind of a volume lease's holder (WorkloadContainer.lease_holder_kind).
export type WorkloadLeaseHolderKind = 'server' | 'restore' | 'other';

export type WorkloadContainer = WorkloadImageFields & {
  id: string;
  slug: string;
  name: string;
  server_id: string;
  server_name: string;
  image: string;
  port: number | null;
  health_path: string;
  args: string[];
  env: Record<string, string>;
  // Secret values and the registry credential are write-only: names and a flag.
  secret_names: string[];
  registry_auth_set: boolean;
  memory_mb: number;
  cpu_millis: number | null;
  // The definition's own setting and what it runs with (vm on a vm-only
  // server); vcpus is the effective vCPU count of a vm container.
  isolation: WorkloadIsolation;
  effective_isolation: WorkloadIsolation;
  vcpus?: number;
  mode: WorkloadContainerMode;
  admin_state: WorkloadContainerAdminState;
  workload_type: WorkloadContainerType;
  idle_timeout_seconds: number;
  startup_timeout_seconds: number;
  // "/containers/<slug>/", empty for a container without a port.
  url_path: string;
  state: WorkloadContainerState;
  reason?: string;
  // Running instances of an instanced definition (agent, per-user MCP); absent otherwise.
  instances_running?: number;
  // The agent's sync code for the container's own volumes
  // (sync.final_push_failed while a volume's final push is failing).
  sync?: string;
  // With reason volume_leased: who holds the volume's lease. server: a server
  // the caller may see, named by lease_holder_server_name (its final push is
  // pending); restore: an admin restore; other: a server the caller may not
  // see or a holder the gateway does not know (a system admin gets the raw id
  // of an unknown holder in lease_holder_server_name).
  lease_holder_kind?: WorkloadLeaseHolderKind;
  lease_holder_server_name?: string;
  since?: string;
  restarts: number;
  exit_code?: number;
  memory_bytes: number;
  resource_group_ids: string[];
  volumes?: WorkloadVolume[];
  created_at: string;
  updated_at: string;
};

// POST/PUT body (portal.WorkloadContainerRequest). slug is read on create only;
// registry_auth: omitted/null keeps the stored credential, "" clears it.
export type WorkloadContainerRequest = {
  slug?: string;
  name: string;
  server_id: string;
  image: string;
  port: number | null;
  health_path: string;
  args: string[];
  env: Record<string, string>;
  memory_mb: number;
  cpu_millis: number | null;
  mode: WorkloadContainerMode;
  idle_timeout_seconds: number;
  startup_timeout_seconds: number;
  registry_auth?: string | null;
  // Omitted keeps the stored isolation on update (container on create).
  isolation?: WorkloadIsolation;
  // Omitted keeps the stored type on update (generic on create).
  workload_type?: WorkloadContainerType;
  // Omitted keeps the stored volumes on update (none on create); [] removes
  // them (their areas stay).
  volumes?: WorkloadVolume[];
  // Omitted keeps the stored setting on update (off on create).
  image_auto_update?: boolean;
};

export type WorkloadContainerEnergyDay = {
  date: string;
  energy_wh: number;
  energy_marginal_wh: number;
  cost_eur: number;
  source: string;
};

// Mirrors portal.WorkloadContainerEnergyDTO.
export type WorkloadContainerEnergy = {
  days: WorkloadContainerEnergyDay[];
  last_24h_wh: number;
  last_30d_wh: number;
  last_24h_cost_eur: number;
  last_30d_cost_eur: number;
};

export type WorkloadContainerLogEntry = {
  at?: string;
  stream: string;
  text?: string;
  event?: string;
  exit_code?: number;
  dropped_bytes?: number;
};

export type WorkloadContainerLogBatch = {
  entries: WorkloadContainerLogEntry[];
  scrollback?: boolean;
};

export type WorkloadContainerLogState = 'streaming' | 'unsupported' | 'offline';

const base = '/api/portal/workload-containers';
const item = (id: string) => `${base}/${encodeURIComponent(id)}`;

export function workloadContainersApi(fetcher: Fetcher) {
  return {
    listWorkloadContainers: () => request<WorkloadContainer[]>(fetcher, base),
    getWorkloadContainer: (id: string) => request<WorkloadContainer>(fetcher, item(id)),
    createWorkloadContainer: (body: WorkloadContainerRequest) =>
      request<WorkloadContainer>(fetcher, base, { method: 'POST', body }),
    updateWorkloadContainer: (id: string, body: WorkloadContainerRequest) =>
      request<WorkloadContainer>(fetcher, item(id), { method: 'PUT', body }),
    deleteWorkloadContainer: (id: string) =>
      requestNoContent(fetcher, item(id), { method: 'DELETE' }),
    // Write-only secrets: set maps name -> value, clear lists names to remove.
    setWorkloadContainerSecrets: (id: string, set: Record<string, string>, clear: string[]) =>
      request<WorkloadContainer>(fetcher, `${item(id)}/secrets`, {
        method: 'PUT',
        body: { set, clear },
      }),
    startWorkloadContainer: (id: string) =>
      request<WorkloadContainer>(fetcher, `${item(id)}/start`, { method: 'POST' }),
    stopWorkloadContainer: (id: string) =>
      request<WorkloadContainer>(fetcher, `${item(id)}/stop`, { method: 'POST' }),
    resetWorkloadContainer: (id: string) =>
      request<WorkloadContainer>(fetcher, `${item(id)}/reset`, { method: 'POST' }),
    setWorkloadContainerResourceGroups: (id: string, rgIds: string[]) =>
      request<WorkloadContainer>(fetcher, `${item(id)}/resource-groups`, {
        method: 'PUT',
        body: { resource_group_ids: rgIds },
      }),
    workloadContainerEnergy: (id: string, days: number) =>
      request<WorkloadContainerEnergy>(
        fetcher,
        `${item(id)}/energy${buildQueryString({ days: String(days) })}`,
      ),
    // Live stdout/stderr of one container: a `status` frame first, then a `log`
    // frame per agent flush (retained scrollback first). Subscribing is what
    // makes the agent stream; the returned unsubscribe turns it off again.
    subscribeWorkloadContainerLogs: (
      id: string,
      onBatch: (batch: WorkloadContainerLogBatch) => void,
      onState: (state: WorkloadContainerLogState) => void,
      onStatus?: (status: 'open' | 'error') => void,
    ): (() => void) =>
      subscribeSSE(
        `${item(id)}/logs`,
        {
          status: (e: MessageEvent) => {
            try {
              const parsed = JSON.parse(e.data) as { state?: WorkloadContainerLogState };
              if (parsed.state) onState(parsed.state);
            } catch {
              // ignore a malformed frame
            }
          },
          log: (e: MessageEvent) => {
            try {
              const parsed = JSON.parse(e.data) as Partial<WorkloadContainerLogBatch>;
              onBatch({ ...parsed, entries: parsed.entries ?? [] });
            } catch {
              // ignore a malformed frame
            }
          },
        },
        { onOpen: () => onStatus?.('open'), onError: () => onStatus?.('error') },
      ),
    // port 0 = the default router port.
    setServerWorkloadRouterPort: (id: string, port: number) =>
      request<PortalServer>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(id)}/workload-router`,
        { method: 'PUT', body: { port } },
      ),
    // The server's isolation policy: container (containers allowed) or vm (VM only).
    setServerWorkloadIsolation: (id: string, isolation: WorkloadIsolation) =>
      request<PortalServer>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(id)}/workload-isolation`,
        { method: 'PUT', body: { isolation } },
      ),
    // The server opt-in for personal agent templates (user_agents_allowed).
    setServerUserAgentsAllowed: (id: string, allowed: boolean) =>
      request<PortalServer>(fetcher, `/api/portal/servers/${encodeURIComponent(id)}/user-agents`, {
        method: 'PUT',
        body: { allowed },
      }),
    rotateServerWorkloadRouterToken: (id: string) =>
      requestNoContent(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(id)}/workload-router/rotate`,
        { method: 'POST' },
      ),
  };
}
