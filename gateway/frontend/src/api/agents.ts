// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request, requestNoContent } from './transport';
import type { AgentSession } from './agentsModule';
import type { WorkloadContainerState, WorkloadIsolation } from './workloadContainers';
import type { WorkloadImageFields } from './workloadImages';

export type AgentApproval = 'agent' | 'auto_reject';

// The container definition behind a template, shown to whoever manages it
// (portal.AgentTemplateContainerDTO). The registry credential is write-only.
export type AgentTemplateContainer = WorkloadImageFields & {
  server_id: string;
  server_name: string;
  image: string;
  args: string[];
  env: Record<string, string>;
  secret_names: string[];
  registry_auth_set: boolean;
  memory_mb: number;
  cpu_millis: number | null;
  startup_timeout_seconds: number;
  // The definition's own setting and what it runs with (vm on a vm-only server).
  isolation: WorkloadIsolation;
  effective_isolation: WorkloadIsolation;
};

// How the area working copies of a template's sessions follow the storage server:
// auto (live on a fast direct path, else interval), live, interval or start_end.
export type AgentSyncMode = 'auto' | 'live' | 'interval' | 'start_end';

// An agent template (portal.AgentTemplateDTO). state is the container's effective
// state; agent_unsupported (reason agents.agent_unsupported) means the server's
// agent lacks workload_agent. container and resource_group_ids are set for a manager.
export type AgentTemplate = {
  id: string;
  slug: string;
  name: string;
  description: string;
  container_id: string;
  owner_user_id: string | null;
  personal: boolean;
  repo_url: string;
  repo_ref: string;
  repo_user_editable: boolean;
  repo_hosts: string[];
  max_sessions: number;
  idle_timeout_seconds: number;
  max_session_seconds: number;
  approval: AgentApproval;
  bind_run_token_address: boolean;
  catalog_allow_http: boolean;
  approval_wait_seconds: number;
  task_permission_wait_seconds: number;
  initial_mode: string;
  default_model: string;
  sync_mode: AgentSyncMode;
  sync_interval_seconds: number;
  workspace_uid: number;
  workspace_gid: number;
  state_dir: string;
  state: WorkloadContainerState;
  reason?: string;
  // Active sessions of the template; sent in manager views only.
  instances_running?: number;
  container?: AgentTemplateContainer;
  resource_group_ids: string[];
  created_at: string;
  updated_at: string;
};

// POST/PATCH body (portal.AgentTemplateInput). slug and personal are read on create
// only. On update, args/env/repo_hosts left out keep the stored value; registry_auth
// omitted keeps the stored credential, "" clears it.
export type AgentTemplateRequest = {
  slug?: string;
  personal?: boolean;
  name: string;
  description: string;
  repo_url: string;
  repo_ref: string;
  repo_user_editable: boolean;
  repo_hosts: string[];
  max_sessions: number;
  idle_timeout_seconds: number;
  max_session_seconds: number;
  approval: AgentApproval;
  bind_run_token_address: boolean;
  catalog_allow_http: boolean;
  approval_wait_seconds: number;
  task_permission_wait_seconds: number;
  initial_mode: string;
  default_model: string;
  sync_mode: AgentSyncMode;
  sync_interval_seconds: number;
  workspace_uid: number;
  workspace_gid: number;
  state_dir: string;
  server_id: string;
  image: string;
  args: string[];
  env: Record<string, string>;
  memory_mb: number;
  cpu_millis: number | null;
  startup_timeout_seconds: number;
  registry_auth?: string | null;
  // Omitted keeps the stored isolation on update (container on create).
  isolation?: WorkloadIsolation;
  // Omitted keeps the stored setting on update; on create it defaults to on for a
  // catalog image.
  image_auto_update?: boolean;
};

// A workload server a personal template may be created on (id and name only).
// A server a template may run on; isolation_policy vm (a vm-only server) fixes
// the template's isolation to VM in the editor.
export type AgentServerRef = { id: string; name: string; isolation_policy?: WorkloadIsolation };

const base = '/api/portal/agents';
const item = (id: string) => `${base}/${encodeURIComponent(id)}`;

export function agentsApi(fetcher: Fetcher) {
  return {
    // The templates the caller manages (operator templates on its servers, its own personal ones).
    listAgentTemplates: () => request<AgentTemplate[]>(fetcher, base),
    createAgentTemplate: (body: AgentTemplateRequest) =>
      request<AgentTemplate>(fetcher, base, { method: 'POST', body }),
    updateAgentTemplate: (id: string, body: Partial<AgentTemplateRequest>) =>
      request<AgentTemplate>(fetcher, item(id), { method: 'PATCH', body }),
    deleteAgentTemplate: (id: string) => requestNoContent(fetcher, item(id), { method: 'DELETE' }),
    setAgentTemplateResourceGroups: (id: string, rgIds: string[]) =>
      request<AgentTemplate>(fetcher, `${item(id)}/resource-groups`, {
        method: 'PUT',
        body: { resource_group_ids: rgIds },
      }),
    // The servers a personal template may be created on (the caller's own-agents right).
    myAgentServers: () =>
      request<{ data: AgentServerRef[] }>(fetcher, '/api/portal/me/agent-servers').then(
        (r) => r.data,
      ),
    // Sets one config option (model, mode, effort, ...) of the caller's own live session.
    setAgentSessionConfig: (id: string, configId: string, value: string) =>
      request<{ ok: boolean }>(fetcher, `${base}/sessions/${encodeURIComponent(id)}/config`, {
        method: 'POST',
        body: { config_id: configId, value },
      }),
    // All sessions of the templates the caller manages (a system admin: every one), metadata only.
    managedAgentSessions: () => request<AgentSession[]>(fetcher, `${base}/sessions?all=1`),
    // Stops a live session (the owner, a manager of the template or a system admin).
    stopAgentSession: (id: string) =>
      request<AgentSession>(fetcher, `${base}/sessions/${encodeURIComponent(id)}/stop`, {
        method: 'POST',
      }),
  };
}
