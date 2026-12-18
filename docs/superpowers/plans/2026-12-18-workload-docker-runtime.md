# Workload Docker Runtime Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator defines a container in the portal; the ServerAgent on a workload server runs it (on demand, pinned or manually) under the local two-key rule. Callers reach it through a gateway URL gated by resource groups, and its CPU energy is measured and stored.

**Architecture:**
- **Gateway:** stores container definitions and derives a second agent document, `workload_config`, following the transfer document's delivery pattern. It proxies `/containers/<slug>/…` to a new agent workload router over the storage listener's TLS/mesh model, and prices per-minute container CPU buckets in the energy reconciler.
- **Agent:** a new workload runtime (own owner loop, Docker Engine API over the unix socket, own router, logs, CPU counters). It leaves the model runtime manager untouched.
- **Portal:** a Containers view.

**Tech Stack:**
- Go 1.26: gateway module `op-ai-gateway` in `gateway/backend`, agent module `op-ai-server-agent` in `server-agent`.
- `github.com/coder/websocket` (already used by both).
- React + TypeScript + Vite + vitest (`gateway/frontend`).
- sqlite + postgres through one `SQLStore`.

**Spec:** `docs/superpowers/specs/2026-12-18-workload-docker-runtime-design.md` (read it; this plan argues from it). Programme context: `docs/architecture/cross-cutting/workload-servers.md`.

## Global Constraints

- **Branch:** `feat/workload-docker-runtime`. Never commit to `main`. Commit messages and docs in English, with no `Co-Authored-By` trailer and no mention of Claude.
- **Migration:** exactly one new migration, **146** `workload_docker_runtime`. Append-only; idempotent (`create table if not exists`, `addColumnIfMissing`).
- **Agent version:** `Version` 0.35.0 → **0.36.0**, once on the branch. New feature flag **`workload_docker`**, `Since: "0.36.0"`, declared unconditionally.
- **Names (verbatim):**
  - Tables `workload_containers`, `workload_container_secrets`, `resource_group_containers`, `workload_container_energy`.
  - Server columns `ai_servers.workload_router_port`, `ai_servers.workload_router_token`.
  - WS frames `workload_config` (gateway→agent), `workload_log_config` (gateway→agent), `workload_log` (agent→gateway).
  - Agent endpoint `GET /api/agent/v1/workload-config`.
  - Container URL `/containers/<slug>/<path…>`; agent router path `/c/<id>/<path…>`.
  - Docker labels `op.workload=1`, `op.workload.container=<id>`, `op.workload.spec=<hash>`. Network name `op-wl-<id>`.
- **Agent settings** (file and env only, **no flag form**; env prefix `OP_AGENT_`):
  - `workload_docker_allowed_images` (string list)
  - `workload_docker_allow_gateway_images` (bool, default false)
  - `workload_docker_max_containers` (int)
  - `workload_router_bind` (string)
  - `workload_docker_memory_reserve_mb` (int)
- **Lifecycle values:**
  - Modes: `on_demand`, `pinned`, `manual`.
  - Admin states: `""`, `force_running`, `force_stopped`.
  - Agent states: `stopped`, `pulling`, `starting`, `running`, `stopping`, `backoff`, `start_failed`, `crashed`, `not_permitted`.
- **Effective-state precedence** (portal DTO): `server_missing_role` / `docker_not_enabled` → `agent_offline` → `agent_unsupported` → `docker_not_usable` → `not_permitted` → the agent state; `unknown` when the agent has not reported the container.
- **Error codes:**
  - 400: `container.image_digest_required`, `container.slug_invalid`, `container.slug_taken`, `container.port_required_for_on_demand`, `container.memory_required`.
  - 503: `container.unavailable` with reason (`start_timeout`, `no_port`, `agent_offline`, `docker_not_usable`, `force_stopped`, `not_permitted`).
  - 409: `workload.module_disabled` (existing).
  - 404: unknown slug or no grant (no existence leak).
- **Hard refusals:** the agent builds the container config itself:
  - It never sets `Privileged`, `CapAdd`, `Devices`, `DeviceRequests`, host network/PID/IPC/UTS, `SecurityOpt` relaxations, or host bind mounts.
  - It always sets `no-new-privileges`, a memory limit (swap = memory), a PIDs limit, NanoCPUs when `cpu_millis` is set, and the port published only on `127.0.0.1` with an ephemeral host port.
  - A start is refused with `limits_unsupported` when limits cannot be enforced.
- **Images:** digests are mandatory. An image is permitted only if its repository is in `workload_docker_allowed_images` or `workload_docker_allow_gateway_images` is on; otherwise `not_permitted` with reason `image_not_allowed`.
- **Secrets:**
  - Gateway: secret env values, registry auth and router token are sealed `enc:` through `capture.SealSecret` / `OpenSecret`. They are write-only in the API (DTO shows `*_set` booleans). They are decrypted only into the `workload_config` document.
  - Agent cache: `sealed:v1:` via `internal/cacheseal`.
  - Agent logs: masked with the runtime's secret masker.
  - Never logged anywhere, never in error strings.
- **Container URL auth:**
  - Bearer API tokens only, with scope `gateway:use` (users) or `llm:invoke` (services). No portal sessions, no system-admin bypass.
  - Grant: manager of the container's server on the workload side (`authorizeWorkloadServer` semantics, owners included), or provisioned into a linked resource group (`provisionedRGsForPrincipal`). `resource_provisioning_enforce` is not read.
  - Headers stripped before forwarding: `Authorization`, `Cookie`, `Proxy-Authorization`, all `X-OP-*`.
  - Headers set: `X-Forwarded-Prefix`, `-Proto`, `-Host`, `-For`.
  - Responses get `Content-Security-Policy: sandbox` (unless the container set a CSP) and `X-Content-Type-Options: nosniff`.
- **Timers on the container path:**
  - Response headers within `startup_timeout_seconds` + 600 s.
  - After headers, no total deadline. Idle timeout (no bytes either way) defaults to 30 min, gateway setting `workload_container_idle_timeout_seconds`.
  - Not subject to the model path's stream idle watchdog.
  - The agent router never commits a response early (no heartbeats, no synthetic 200).
- **Accounting:** no `usage_events` rows, no principal limits, no capture for container traffic. One structured access-log line per HTTP request / WebSocket session: principal id, container id, method, status, bytes in/out, duration. Never the query string or a body.
- **Router transport (gateway→agent):**
  - The router serves TLS with the agent's leaf when present. It accepts plaintext only when both addresses are loopback or both are inside the mesh prefix (copy `internal/storage/listener.go` `peerAllowed`).
  - Every request carries `Authorization: Bearer <router_token>`.
  - The NetBird access policy opens `workload_router_port` while the server has the role, `docker` enabled and the agent declares `workload_docker`.
- **Energy:**
  - Per-minute buckets (UTC).
  - share = container CPU seconds / host busy CPU seconds in the bucket.
  - Measured: PUE × CPU package watts, else PUE × system watts.
  - Estimated: `EstimatedWatts` × PUE.
  - Otherwise `unpriced`.
  - Marginal subtracts the idle share.
  - The AI reconciler subtracts priced container energy on hosts where containers ran, and is unchanged elsewhere.
- **Docker client:** no Docker SDK. `net/http` over a unix dialer, no proxy, no redirects, capped JSON bodies (1 MiB), the socket path never logged.
- **Platform:** Linux supported, macOS best-effort, Windows refuses (`unsupported_os`).
- **UI:** DE and EN for every string (typed parity in `i18n.ts`).
- **Verification:** postgres leg for every store change (`OP_AI_GATEWAY_TEST_POSTGRES_DSN`). Regenerate tracing wrappers when `routing.Store` or `portal.API` change (`go generate ./internal/tracing/...`, no diff left). `archtest` green in both modules.
- **Templates:** keep the three agent-config templates byte-identical (`server-agent/testdata/server-agent.config.jsonc`, `gateway/backend/internal/gateway/agent_binaries.go` `buildAgentConfigJSON`, `gateway/frontend/src/components/AgentTokenSection.tsx`).
- **Before the PR:** `docs/superpowers/**` and `docs/implementation-status.md` are removed.

## Review Focus

1. **Agent restart while containers run.** It adopts containers whose id and spec hash match the cached document, removes stale labelled ones with their networks, and never touches unlabelled containers. → Task 8.
2. **A container that never becomes ready, or exits at once.** The caller gets 503 `container.unavailable`/`start_timeout` within the startup timeout, not a hang. The container goes to `backoff`, never a tight restart loop. → Tasks 8 and 9.
3. **A quiet long-lived SSE stream or WebSocket (> 120 s without bytes).** It stays open through both hops until the 30 min idle timeout. A slow cold start (> 120 s before headers) is not cut. → Task 12 (gateway) and Task 9 (agent router).
4. **A secret value printed to stdout by the container.** It appears masked in the portal log stream. Secrets never appear in DTOs, error bodies or the access log. → Tasks 10 and 2.
5. **CPU counter reset (container restart, new Docker id) or missing samples.** These never produce negative or inflated CPU seconds or Wh. A bucket with host busy time 0 yields share 0. → Task 13.

---

## Phase 1: Gateway foundation

### Task 1: Migration 146 and the container store

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (append migration 146 after line ~181; add `migration146Up` after `migration145Up`)
- Create: `gateway/backend/internal/routing/workload_containers.go` (types and the store interface)
- Create: `gateway/backend/internal/store/sqlite_workload_containers.go`
- Modify: `gateway/backend/internal/routing/memory_store.go` (memory twin; cascade on `DeleteAIServer` and resource-group delete)
- Modify: `gateway/backend/internal/routing/store.go` (embed `WorkloadContainerStore` in `Store`, ~line 3983; add `WorkloadRouterPort int`, `WorkloadRouterToken string` to `AIServer` and its SQL read/write)
- Test: `gateway/backend/internal/store/migration146_workload_docker_runtime_test.go`, store conformance tests next to the workload-kinds ones, `gateway/backend/internal/store/delete_ai_server_cascade_test.go`, `gateway/backend/internal/store/schema_column_coverage_test.go`
- Regenerate: `gateway/backend/internal/tracing/routingstore_gen.go`

**Interfaces:**
- Produces (package `routing`):
  - `type WorkloadContainer struct { ID, Slug, Name, ServerID, Image string; Port *int; HealthPath string; Args []string; Env map[string]string; MemoryMB int; CPUMillis *int; Mode, AdminState string; IdleTimeoutSeconds, StartupTimeoutSeconds int; RegistryAuth string /* enc: */; CreatedBy string; CreatedAt, UpdatedAt time.Time }`
  - `type WorkloadContainerSecret struct { Name, Value string /* enc: */ }`
  - Mode constants `WorkloadModeOnDemand = "on_demand"`, `WorkloadModePinned = "pinned"`, `WorkloadModeManual = "manual"`; admin-state constants `WorkloadAdminForceRunning`, `WorkloadAdminForceStopped`.
  - `type WorkloadContainerStore interface`:
    - `CreateWorkloadContainer(ctx, c WorkloadContainer) error` (slug conflict → `ErrConflict`)
    - `UpdateWorkloadContainer(ctx, c WorkloadContainer) error` (`ErrNotFound`)
    - `DeleteWorkloadContainer(ctx, id string) error`
    - `WorkloadContainer(ctx, id string) (WorkloadContainer, error)`
    - `WorkloadContainerBySlug(ctx, slug string) (WorkloadContainer, error)`
    - `WorkloadContainers(ctx) ([]WorkloadContainer, error)`
    - `WorkloadContainersByServer(ctx, serverID string) ([]WorkloadContainer, error)`
    - `WorkloadContainerSecrets(ctx, id string) ([]WorkloadContainerSecret, error)`
    - `ReplaceWorkloadContainerSecrets(ctx, id string, set map[string]string /* enc: values */, clear []string) error`
    - `SetResourceGroupContainer(ctx, rgID, containerID string) error` (idempotent)
    - `RemoveResourceGroupContainer(ctx, rgID, containerID string) error`
    - `ResourceGroupContainers(ctx, rgID string) ([]string, error)`
    - `ResourceGroupsByContainer(ctx, containerID string) ([]ResourceGroup, error)`
    - `ContainerIDsInResourceGroups(ctx, rgIDs []string) ([]string, error)`
    - `SetServerWorkloadRouter(ctx, serverID string, port int, sealedToken string) error`
  - The energy-table methods are added by Task 13; the table itself is created here.

- [ ] **Step 1: Write the migration test** `TestMigration146WorkloadDockerRuntime`.
  - On sqlite and postgres: all four tables exist with the columns from spec §6.1 and §6.7.
  - `workload_container_energy` additionally has `host_busy_seconds real not null default 0` and `container_name text`, `server_name text` (copied at first write), and `unique(container_id, bucket_start)`.
  - `ai_servers` has `workload_router_port integer not null default 0` and `workload_router_token text not null default ''`.
  - Re-running `migration146Up` on a migrated database is harmless.
- [ ] **Step 2: Write store conformance tests** (memory + sqlite + postgres):
  - `TestConformanceWorkloadContainerCRUD` (create, read by id and slug, update, delete; a duplicate slug → `ErrConflict`; unknown id → `ErrNotFound`).
  - `TestConformanceWorkloadContainerSecretsReplace` (set two, clear one, re-set one; values are returned as stored).
  - `TestConformanceResourceGroupContainers` (link idempotent, unlink, both lookups; deleting the resource group or the container removes the link).
  - `TestConformanceSetServerWorkloadRouter`.
- [ ] **Step 3: Extend the existing tests.**
  - `TestRoutingStoreDeleteAIServerCascadesEverything`: seed one container with a secret and a resource-group link, then `check("workload_containers", …)` and `check("workload_container_secrets", …)`. Energy rows are **not** deleted (no FK).
  - Classify every new column in `schema_column_coverage_test.go`.
- [ ] **Step 4: Run** `cd gateway/backend && go test ./internal/store/... -run 'Migration146|WorkloadContainer|ResourceGroupContainers|WorkloadRouter|Cascade|SchemaColumn' -count=1`. Expected: FAIL (undefined).
- [ ] **Step 5: Implement** the migration, the types, the SQL store (transactions for secrets replace; `dl.rebind`; JSON columns for `args`/`env`) and the memory twin. Then run `go generate ./internal/tracing/...`.
- [ ] **Step 6: Run** the Step 4 command, plus the postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set. `grep -E "^ +--- (PASS|FAIL|SKIP): .*/postgres"` shows PASS lines. Expected: PASS, and no diff from `go generate`.
- [ ] **Step 7: Commit** `feat(store): add migration 146 and the workload container store`.

### Task 2: Container definitions in the portal service and API

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_containers.go`
- Modify: `gateway/backend/internal/portal/api.go` (new methods), `gateway/backend/internal/portal/service.go` (error sentinels)
- Create: `gateway/backend/internal/gateway/portal_workload_container_endpoints.go`
- Modify: `gateway/backend/internal/gateway/server.go` (routes near line 1904), `gateway/backend/internal/gateway/error_map.go` (rows)
- Test: `gateway/backend/internal/portal/service_workload_containers_test.go`, `gateway/backend/internal/gateway/portal_workload_container_endpoints_test.go`
- Regenerate: `gateway/backend/internal/portal/api_tracing_gen.go`

**Interfaces:**
- Consumes: Task 1 store; `authorizeWorkloadServer(ctx, principal, id) (routing.AIServer, error)` (`service_server_access.go:160`); `RequireWorkloadModule`; `capture.SealSecret(s.cipher, s.settingsVolatile, v)`.
- Produces (package `portal`):
  - `type WorkloadContainerRequest struct { Slug, Name, ServerID, Image string; Port *int; HealthPath string; Args []string; Env map[string]string; MemoryMB int; CPUMillis *int; Mode string; IdleTimeoutSeconds, StartupTimeoutSeconds int; RegistryAuth *string /* nil keep, "" clear */ }` — `Slug` is ignored on update.
  - `type WorkloadContainerDTO struct { ID, Slug, Name, ServerID, ServerName, Image string; Port *int; HealthPath string; Args []string; Env map[string]string; SecretNames []string; RegistryAuthSet bool; MemoryMB int; CPUMillis *int; Mode, AdminState string; IdleTimeoutSeconds, StartupTimeoutSeconds int; URLPath string /* "/containers/<slug>/" or "" without port */; State string; Reason string; ResourceGroupIDs []string; CreatedAt, UpdatedAt time.Time }`
  - API methods:
    - `ListWorkloadContainers(ctx, principal auth.Token) ([]WorkloadContainerDTO, error)` — containers on servers the principal manages on the workload side; system scope sees all.
    - `CreateWorkloadContainer(ctx, principal, req WorkloadContainerRequest) (WorkloadContainerDTO, error)`
    - `UpdateWorkloadContainer(ctx, principal, id string, req WorkloadContainerRequest) (WorkloadContainerDTO, error)` — moving servers needs the right on both.
    - `DeleteWorkloadContainer(ctx, principal, id string) error`
    - `SetWorkloadContainerSecrets(ctx, principal, id string, set map[string]string, clear []string) (WorkloadContainerDTO, error)`
    - `SetWorkloadContainerAdminState(ctx, principal, id string, action string /* start|stop|reset */) (WorkloadContainerDTO, error)`
  - Sentinels mapped to 400: `ErrContainerImageDigestRequired`, `ErrContainerSlugInvalid`, `ErrContainerSlugTaken`, `ErrContainerPortRequiredForOnDemand`, `ErrContainerMemoryRequired`. Plus `ErrContainerModeInvalid` (`container.mode_invalid`), `ErrContainerEnvInvalid` (`container.env_invalid`).
  - `State` here is the gateway-side part of the precedence only (`server_missing_role`, `docker_not_enabled`, `agent_offline`, `agent_unsupported`, `docker_not_usable`, else `unknown`). Task 11 adds agent states.
- Routes:
  - `GET, POST /api/portal/workload-containers`
  - `GET, PUT, DELETE /api/portal/workload-containers/{id}`
  - `PUT /api/portal/workload-containers/{id}/secrets` (body `{"set":{name:value},"clear":[names]}`)
  - `POST /api/portal/workload-containers/{id}/start|stop|reset`
  - All behind `requireWebScope(gateway:use)` + `requireWorkloadModule` (module guard before lookup).
- Validation values:
  - slug `^[a-z0-9][a-z0-9-]{1,62}$`
  - image must contain `@sha256:` followed by 64 lowercase hex characters
  - env and secret names `^[A-Za-z_][A-Za-z0-9_]{0,127}$`, and a secret name may not also be a plain env key
  - `memory_mb` ≥ 16
  - `on_demand` requires a port and `idle_timeout_seconds` > 0 (default 600 when 0)
  - `startup_timeout_seconds` default 120, max 3600
  - port 1–65535

- [ ] **Step 1: Write the service tests**:
  - `TestCreateWorkloadContainerValidation`: table rows for each error, including a tag-only image `nginx:1.27` → `ErrContainerImageDigestRequired`, slug `Bad_Slug` → `ErrContainerSlugInvalid`, and `on_demand` without port.
  - `TestWorkloadContainerRights`:
    - a manager of server A creates on A;
    - creating on B without the right → `ErrServerNotFound` (404);
    - moving A→B needs both;
    - a non-manager sees an empty list;
    - module off → `ErrWorkloadModuleDisabled`.
  - `TestWorkloadContainerSecretsWriteOnly`: after set, the DTO has `SecretNames` and no value anywhere (`json.Marshal(dto)` does not contain the value); the stored value starts with `enc:`.
  - `TestWorkloadContainerRegistryAuthKeepClearSet`.
  - `TestWorkloadContainerAdminState`: start → `force_running`, stop → `force_stopped`, reset → `""`.
  - `TestWorkloadContainerGatewayState`: rows for each gateway-side precedence state.
- [ ] **Step 2: Write the endpoint tests**:
  - `TestPortalWorkloadContainersRoutes`: status codes and error codes for each sentinel; 409 with module off; 404 for an unknown id.
  - `TestPortalWorkloadContainerSecretsNeverEchoed`: the response body and the error body do not contain the secret.
- [ ] **Step 3: Run** `go test ./internal/portal ./internal/gateway -run 'WorkloadContainer' -count=1`. Expected: FAIL.
- [ ] **Step 4: Implement** the service, the API wiring, the endpoints and the error rows. Regenerate the tracing wrappers.
- [ ] **Step 5: Run** the Step 3 command. Expected: PASS, and `go generate` leaves no diff.
- [ ] **Step 6: Commit** `feat: manage workload container definitions in the portal API`.

### Task 3: Resource-group links and the access grant

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_container_access.go`
- Modify: `gateway/backend/internal/portal/service_resource_groups.go` (manager-side setter, candidates, DTO field), `gateway/backend/internal/portal/api.go`
- Modify: `gateway/backend/internal/gateway/resource_group_endpoints.go` (dispatch ~line 123), `gateway/backend/internal/gateway/portal_workload_container_endpoints.go`
- Test: `gateway/backend/internal/portal/service_workload_container_access_test.go`, endpoint tests

**Interfaces:**
- Consumes: Task 1 link methods; `provisionedRGsForPrincipal(ctx, principal) (map[string]bool, error)` (`service_resource_group_provisions.go:132`); `authorizeResourceGroup`; `authorizeWorkloadServer`.
- Produces:
  - `SetWorkloadContainerResourceGroups(ctx, principal, id string, rgIDs []string) (WorkloadContainerDTO, error)` — container right, and for each added or removed group the resource-group manage right (`authorizeResourceGroup`, 404 no-leak).
  - `SetResourceGroupContainers(ctx, principal, rgID string, containerIDs []string) (ResourceGroupDTO, error)` — the manager-side twin; an add needs `authorizeWorkloadServer` on the container's server.
  - `ResourceGroupContainerCandidates(ctx, principal, rgID string) ([]WorkloadContainerDTO, error)`
  - `ResourceGroupDTO.ContainerIDs []string`
  - `ContainerAccess(ctx context.Context, principal auth.Token, slug string) (routing.WorkloadContainer, error)` — on `portal.API`. It returns `ErrServerNotFound`-class not-found (→ 404) when the slug is unknown **or** the grant fails. Grant: `authorizeWorkloadServer(ctx, principal, c.ServerID)` succeeds, or `provisionedRGsForPrincipal` ∩ `ResourceGroupsByContainer` is non-empty. It is pure over the store (no open pool), and fails closed on any store error (returns the error, which maps to 500).
- Routes: `PUT /api/portal/workload-containers/{id}/resource-groups` (`{"resource_group_ids":[…]}`), `PUT /api/portal/resource-groups/{id}/containers`, `GET /api/portal/resource-groups/{id}/container-candidates`.

- [ ] **Step 1: Write the tests**:
  - `TestContainerAccessGrant` (rows):
    - unknown slug → not found;
    - manager of the server → ok;
    - user directly provisioned into a linked RG → ok;
    - user via a provisioned user group → ok;
    - service provisioned → ok;
    - user provisioned into an unlinked RG → not found;
    - store error → error.
  - `TestContainerAccessIgnoresProvisioningEnforce`: with `resource_provisioning_enforce` off, an unprovisioned user is still not found.
  - `TestSetWorkloadContainerResourceGroupsRights`: missing RG right → 404, no link written.
  - `TestResourceGroupDTOCarriesContainerIDs`.
- [ ] **Step 2: Run** `go test ./internal/portal ./internal/gateway -run 'ContainerAccess|ContainerResourceGroups|ResourceGroupContainers' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; regenerate the tracing wrappers.
- [ ] **Step 4: Run** the Step 2 command. Expected: PASS.
- [ ] **Step 5: Commit** `feat: link workload containers to resource groups and grant access through them`.

### Task 4: The workload document, its delivery and the router port

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_document.go`
- Create: `gateway/backend/internal/gateway/agent_workload.go`
- Modify: `gateway/backend/internal/gateway/server.go` (agent route list ~line 2025; `workloadPush runtimeConfigPusher` field ~line 926), `gateway/backend/internal/gateway/agent_stream_registry.go` (`NotifyWorkloadDocument`, frame `workload_config`), `gateway/backend/internal/gateway/agent_ingest.go` (push on a `workload_docker` feature flip, like `PushTransferDocument` at ~2534), `gateway/backend/cmd/gateway/main.go` (hook wiring)
- Modify: `gateway/backend/internal/portal/service_netbird_policies.go` (`activeAppPorts`: add `workload_router_port` to `extra`)
- Modify: `gateway/backend/internal/portal/service_workload_servers.go` (`AgentFeatureWorkloadDocker = "workload_docker"`; router-port setter; trigger the document hook on kinds or role change)
- Test: `gateway/backend/internal/portal/service_workload_document_test.go`, `gateway/backend/internal/gateway/agent_workload_test.go`, NetBird policy test next to the storage-port case

**Interfaces:**
- Consumes: Tasks 1–3; the `runtimeConfigPusher` (`runtime_config_push.go:38`), `notify(serverID, spacing, pass)`; `etagMatches`; `authenticateAgent`; `capture.OpenSecret`.
- Produces:
  - `type AgentWorkloadDocumentDTO struct { ETag string; RouterPort int; RouterToken string; Containers []AgentWorkloadContainerDTO; AwaitsAgentFeatures bool \`json:"-"\` }`
  - `AgentWorkloadContainerDTO`: every runtime field of `WorkloadContainer`, plus `Secrets map[string]string` (decrypted), `RegistryAuth string` (decrypted), and `SpecHash string` (sha256 over the container's runtime-relevant fields, including secret values).
  - `Service.AgentWorkloadDocument(ctx, serverID string) (AgentWorkloadDocumentDTO, error)`:
    - It carries containers only while the server has the `workload` role and `docker` enabled.
    - `RouterToken` is generated on first need (32 random bytes, hex) and stored sealed through `SetServerWorkloadRouter`.
    - `RouterPort` comes from the server (default **8790** when 0).
    - The ETag is the blank-and-hash scheme of `agentTransferDocumentETag`.
    - It sets `AwaitsAgentFeatures` while features are unknown.
    - A decrypt failure fails the derivation (500), never an empty document.
  - `Service.SetWorkloadContainerDocumentChangedHook(fn func(serverID string))`, fired on every container, secret, admin-state, kinds, role or router change (resource-group links do not change the document).
  - `Service.SetServerWorkloadRouterPort(ctx, principal, serverID string, port int) (ServerDTO, error)` and `Service.RotateServerWorkloadRouterToken(ctx, principal, serverID string) error`, both behind `authorizeWorkloadServer`.
  - Gateway:
    - `Server.handleAgentWorkloadConfig` (`GET /api/agent/v1/workload-config`): 500 `workload_config.read_failed`, 503 `workload_config.agent_features_pending` with `Retry-After: 1`, ETag/304.
    - `Server.PushWorkloadDocument(serverID string)`
    - `pushWorkloadDocumentPass(serverID) bool`, gated on `AgentFeatures.Has(serverID, "workload_docker")`
    - `AgentStreamRegistry.NotifyWorkloadDocument(serverID string, b []byte) int`
  - Portal routes `PUT /api/portal/servers/{id}/workload-router` (`{"port":N}`) and `POST /api/portal/servers/{id}/workload-router/rotate`.
  - `ServerWorkloadDTO.RouterPort int`.

- [ ] **Step 1: Write the tests**:
  - `TestAgentWorkloadDocumentContent`: secrets and registry auth decrypted; the token stable across calls; the ETag changes when a secret changes; no containers when docker is not enabled or the role is missing.
  - `TestAgentWorkloadDocumentDecryptFailureFails`.
  - `TestAgentWorkloadDocumentAwaitsFeatures`.
  - `TestHandleAgentWorkloadConfig`: 200 with ETag, 304 on match, 503 while awaiting, the server id taken only from the agent principal.
  - `TestPushWorkloadDocumentGatedOnFeature`: no frame without `workload_docker`; a frame of type `workload_config` with it.
  - `TestWorkloadDocumentHookFires` for each trigger.
  - `TestServerAccessPolicyOpensWorkloadRouterPort`: the port is present only with role + docker enabled + feature declared.
- [ ] **Step 2: Run** `go test ./internal/portal ./internal/gateway -run 'WorkloadDocument|AgentWorkloadConfig|WorkloadRouter' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; wire the hook in `cmd/gateway/main.go`; regenerate the tracing wrappers.
- [ ] **Step 4: Run** the Step 2 command, plus `go test ./internal/portal -run NetBird -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: derive and deliver the workload document and open the router port`.

## Phase 2: ServerAgent

### Task 5: Agent settings, feature flag and version 0.36.0

**Files:**
- Modify: `server-agent/internal/config/config.go` (`Config`, `fileConfig`, `Load` with `resolveStringList`/`resolveBool`/`resolveInt`/`resolveTrimmed`, `Validate`, warnings), `server-agent/main.go` (`resolvedConfigAttrs`: log the list length and the bools, never image names)
- Modify: the three templates (byte-identical), `server-agent/README.md` agent settings rows, `docs/architecture/reference/config-env.md` (five rows, "no flag form") so `make lint-docs` check 4 passes
- Modify: `server-agent/internal/agent/features.go` (`FeatureWorkloadDocker = "workload_docker"`, `sinceWorkloadDocker = "0.36.0"`, registry entry), `server-agent/internal/agent/agent.go` (`Version = "0.36.0"` and a history paragraph "0.35.0 -> 0.36.0 is the single bump for the workload Docker runtime"), `server-agent/internal/agent/features_test.go` (pinned versions), `gateway/frontend/src/i18n.ts` (the "0.35.0 or newer" texts for `agent_unsupported` stay; add nothing yet)
- Test: `server-agent/internal/config/config_test.go`, `server-agent/internal/agent/features_test.go`

**Interfaces:**
- Produces:
  - `Config.WorkloadDockerAllowedImages []string`, `WorkloadDockerAllowGatewayImages bool`, `WorkloadDockerMaxContainers int` (default **8**, min 1), `WorkloadRouterBind string`, `WorkloadDockerMemoryReserveMB int` (default **1024**, min 0).
  - Env names `OP_AGENT_WORKLOAD_DOCKER_ALLOWED_IMAGES` (comma-separated), `OP_AGENT_WORKLOAD_DOCKER_ALLOW_GATEWAY_IMAGES`, `OP_AGENT_WORKLOAD_DOCKER_MAX_CONTAINERS`, `OP_AGENT_WORKLOAD_ROUTER_BIND`, `OP_AGENT_WORKLOAD_DOCKER_MEMORY_RESERVE_MB`.
  - Validation: an allowed-images entry containing `@` or a tag (`:` after the last `/`) is a startup error naming the setting, not the value.
  - `FeatureWorkloadDocker`.

- [ ] **Step 1: Write the tests**:
  - `TestWorkloadDockerSettingsFromFileAndEnv`: env overrides file; defaults 8 and 1024.
  - `TestWorkloadDockerAllowedImagesRejectsTagOrDigest`: the error text does not contain the entry.
  - `TestFeaturesDeclareWorkloadDocker` (`Since == "0.36.0"`).
  - Move every pinned `Version` assertion to 0.36.0.
  - The golden-template tests pass with the new keys.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/config ./internal/agent -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**. Update all three templates identically (keys after `workload_docker_socket`), with short comments: allowed images are repository references without a tag; the allow-gateway switch permits any digest the gateway names; Docker group membership is root-equivalent; rootless Docker is safer.
- [ ] **Step 4: Run** the Step 2 command, `cd gateway/backend && go test ./internal/gateway -run AgentConfig -count=1`, `cd gateway/frontend && npx vitest run src/components/AgentTokenSection.test.tsx`, and `make lint-docs`. Expected: PASS. `lint-docs` may fail only on the branch-local-files check.
- [ ] **Step 5: Commit** `feat(agent): add the workload Docker settings and the workload_docker feature (0.36.0)`.

### Task 6: Docker Engine client and the container policy

**Files:**
- Create: `server-agent/internal/wlrt/docker/client.go` (Engine API client), `server-agent/internal/wlrt/policy.go` (image policy + container config builder)
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/wlrt/docker": {}`, `"internal/wlrt": {…}`)
- Test: `server-agent/internal/wlrt/docker/client_test.go` (a fake Engine API on a real unix socket in `t.TempDir()`), `server-agent/internal/wlrt/policy_test.go`

**Interfaces:**
- Produces (package `docker`, API version path prefix `/v1.41`):
  - `type Client struct{…}`; `New(socket string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *Client` — clones `http.DefaultTransport`, `Proxy=nil`, redirects refused, JSON bodies capped at 1 MiB, per-call timeouts (API calls 10 s; pull 10 min; logs/streams none).
  - Methods:
    - `Pull(ctx, image, registryAuth string) error` — `POST /images/create?fromImage=` with `X-Registry-Auth` base64 JSON when set; the stream is read to its end, and an `error` line becomes an error.
    - `CreateNetwork(ctx, name string, labels map[string]string) (id string, err error)`
    - `RemoveNetwork(ctx, id string) error`
    - `Create(ctx, name string, cfg CreateConfig) (id string, err error)`
    - `Start(ctx, id string) error`
    - `Stop(ctx, id string, grace time.Duration) error`
    - `Remove(ctx, id string) error` (force)
    - `Inspect(ctx, id string) (ContainerInfo, error)` — state, exit code, host port, image digest
    - `ListLabelled(ctx, label string) ([]ContainerSummary, error)`
    - `Logs(ctx, id string, since time.Time) (io.ReadCloser, error)` — demultiplexed with `Demux(r io.Reader, w func(stream string, b []byte)) error`
    - `Stats(ctx, id string) (Stats{CPUTotalNanos, MemoryBytes uint64}, error)` — one-shot
    - `RemoveImage(ctx, ref string) error`
  - `CreateConfig` is the exact Engine JSON subset the builder fills (`Image`, `Cmd`, `Env`, `Labels`, `ExposedPorts`, `HostConfig{Memory, MemorySwap, NanoCPUs, PidsLimit, SecurityOpt:["no-new-privileges"], PortBindings{"<port>/tcp":[{HostIp:"127.0.0.1",HostPort:""}]}, NetworkMode:<network name>}`).
  - Errors carry a reason class (`docker_unreachable`, `docker_no_access`, `image_pull_failed`, `limits_unsupported`, `not_found`), never raw daemon text in `Error()`.
- Produces (package `wlrt`):
  - `func ImagePermitted(image string, allowed []string, allowGateway bool) (bool, reason string)` — requires an `@sha256:<64 hex>` digest; normalises `docker.io/library/` and `docker.io/` for the comparison.
  - `func BuildCreateConfig(spec ContainerSpec, network string, pidsLimit int64) docker.CreateConfig` (`pidsLimit` default **512**).
  - `type ContainerSpec` mirrors `AgentWorkloadContainerDTO` from Task 4 (same JSON names).

- [ ] **Step 1: Write the tests**:
  - `TestImagePermitted` rows: a tag-only image → false/`image_digest_required`; listed repository with digest → true; unlisted with `allowGateway=false` → `image_not_allowed`; unlisted with `allowGateway=true` → true; `nginx@sha256:…` matches the entry `docker.io/library/nginx`.
  - `TestBuildCreateConfigHardRefusals`: marshal to JSON; assert the absence of the keys `Privileged`, `CapAdd`, `Devices`, `DeviceRequests`, `Binds`, `Mounts`, `PidMode`, `IpcMode`, `UTSMode`; assert `NetworkMode == network`, `MemorySwap == Memory`, `SecurityOpt == ["no-new-privileges"]`, and the port binding host IP `127.0.0.1`.
  - Fake-daemon tests: `TestClientPullSendsRegistryAuth`, `TestClientPullStreamError`, `TestClientCreateStartInspect`, `TestClientNoAccessReason` (socket mode 000 → `docker_no_access`), `TestClientErrorsCarryNoDaemonText`, `TestDemuxSplitsStreams`, `TestStatsParsesCPU`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/wlrt/... -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; add the archtest entries.
- [ ] **Step 4: Run** `go test ./internal/wlrt/... ./internal/archtest -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): add the Docker Engine client and the workload container policy`.

### Task 7: Workload document client and wiring

**Files:**
- Create: `server-agent/internal/wlrt/source.go` (modelled on `internal/transfer/source.go`), `server-agent/internal/wlrt/cache_seal.go`, `server-agent/internal/wlrt/document.go`
- Modify: `server-agent/internal/client/ws.go` (`readLoop`: `"workload_config"` → `wakeWorkloadConfig`; `WorkloadUpdates()`; and `"workload_log_config"` → `wakeWorkloadLogWatch`; `WorkloadLogWatchUpdates()`), `server-agent/internal/agent/agent.go` (a `workloadWake` select case, `triggerWorkloadSync` single-flight, `newWorkloadTicker` 60 s, `Deps.WorkloadRuntime`), `server-agent/main.go` (build the source with `agentKey.Subkey(agentkey.PurposeWorkloadCache)` and cache path `cfg.WorkloadCachePath()`, only when `cfg.WorkloadAllowDocker`)
- Modify: `server-agent/internal/agentkey/agentkey.go` (`PurposeWorkloadCache = "op-ai-gateway/workload-cache/v1"`), `server-agent/internal/config/config.go` (`WorkloadCachePath()` beside `TransferCachePath()`), archtest
- Test: `server-agent/internal/wlrt/source_test.go`, agent wiring test

**Interfaces:**
- Produces:
  - `type Document struct { ETag string \`json:"etag"\`; RouterPort int \`json:"router_port"\`; RouterToken string \`json:"router_token"\`; Containers []ContainerSpec \`json:"containers"\` }`
  - `NewGatewaySource(gatewayURL, token string, client *http.Client, cachePath string, cacheKey []byte) *GatewaySource`
  - `(*GatewaySource) Load(ctx) (Document, bool, error)`, `ApplyPushed(raw []byte) (Document, bool, error)`, `Held() bool`
  - The cache seals `RouterToken`, every `Secrets[*]` and `RegistryAuth` with AAD `"<container id>/<field>"`. An unopenable value clears the etag, so the next load refetches.
  - Path `"/api/agent/v1/workload-config"`.
  - `type Runtime interface { Apply(doc Document); Close() }` — consumed by Task 8. The agent calls `Apply` only when `changed || !applied`.

- [ ] **Step 1: Write the tests**:
  - `TestWorkloadSourceConditionalGet` (If-None-Match uses the document etag; 304 keeps the current document).
  - `TestWorkloadSourceCacheSealsSecrets`: the cache file does not contain the secret, the token or the registry auth; it reloads from the cache with the key; a wrong key → etag cleared.
  - `TestWorkloadSourceApplyPushedEqualETag`.
  - `TestAgentWorkloadFrameTriggersSync` (a WS frame `workload_config` → `Apply` once).
  - `TestAgentNoWorkloadRuntimeWithoutOptIn`.
- [ ] **Step 2: Run** `go test ./internal/wlrt/... ./internal/agent ./internal/client -run 'Workload' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the Step 2 command plus `./internal/archtest`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): receive and cache the workload document`.

### Task 8: The workload runtime owner loop

**Files:**
- Create: `server-agent/internal/wlrt/runtime.go` (owner goroutine, commands), `server-agent/internal/wlrt/lifecycle.go` (start, health, stop, backoff, idle), `server-agent/internal/wlrt/admit.go`, `server-agent/internal/wlrt/adopt.go`, `server-agent/internal/wlrt/status.go`
- Modify: `server-agent/internal/sample/sample.go` (`WorkloadCaps.Containers []WorkloadContainerStatus`, `WorkloadCaps.HostCPUBusyNanos uint64`), `server-agent/main.go` (`Deps.WorkloadRuntime`), `server-agent/internal/agent/agent.go` (`collectOnce` merges runtime status into `s.Workload`; transitions doorbell → immediate sample)
- Test: `server-agent/internal/wlrt/runtime_test.go` (with a fake `dockerAPI` interface and an injected clock)

**Interfaces:**
- Consumes: Task 6 client (behind `type dockerAPI interface` with the client's methods), `ImagePermitted`, `BuildCreateConfig`; Task 7 `Document`.
- Produces:
  - `type Options struct { Docker dockerAPI; AllowedImages []string; AllowGatewayImages bool; MaxContainers int; MemoryReserveMB int; AvailableMemoryMB func() int; GOOS string; Now func() time.Time; Logs *LogSink /* Task 10 */ }`
  - `New(o Options) *Runtime`
  - `(*Runtime) Apply(doc Document)`
  - `(*Runtime) Ensure(ctx, id string) (hostAddr string, release func(), err error)` — blocks until running or the startup timeout; error classes `ErrNotFound`, `ErrStartTimeout`, `ErrUnavailable{Reason}`.
  - `(*Runtime) Open(id string) (release func())` — pins an open connection for the idle scan.
  - `(*Runtime) Status() []sample.WorkloadContainerStatus`
  - `(*Runtime) Transitions() <-chan struct{}`
  - `(*Runtime) Close()`
  - `sample.WorkloadContainerStatus{ ID, State, Reason string; Since time.Time; Restarts int; ExitCode *int; ImageDigest, DockerID string; MemoryBytes, CPUNanos uint64 }` (CPU from Task 10).
- Behaviour values:
  - Backoff doubles from 1 s to a 60 s cap and resets after a 60 s stable run.
  - The idle scan runs every 15 s.
  - Stop grace is 10 s.
  - Health polling is every 500 ms (HTTP GET `health_path` 2xx, else TCP connect).
  - Admission: running count < `MaxContainers`, and `memory_mb` ≤ `AvailableMemoryMB() - MemoryReserveMB`. Otherwise the container waits in `starting` with reason `admission_wait` up to its startup timeout, then `start_failed`.
  - Windows → every container `not_permitted`/`unsupported_os`.
  - An opt-in off or an image not permitted → `not_permitted` with the policy reason.
  - A spec-hash change restarts the container; the same hash never does.
  - Removing a container from the document stops and removes it, its network, and an image this runtime pulled that no other spec references.

- [ ] **Step 1: Write the tests** (fake docker + fake clock):
  - `TestPinnedStartsOnApply`, `TestManualRunsOnlyWhenForced`, `TestForceStoppedStops`.
  - `TestOnDemandStartsOnEnsureAndIdlesOut` (the open-connection pin prevents the idle stop).
  - `TestEnsureTimesOutWhenNeverHealthy` (`ErrStartTimeout` within the startup timeout; then `backoff`).
  - `TestCrashBackoffEscalatesAndResets`.
  - `TestAdmissionWaitThenStartFailed`.
  - `TestImageNotPermitted`.
  - `TestSpecHashChangeRestartsOnlyOnChange`.
  - `TestRemoveFromDocumentCleansUp`.
  - **Review Focus 1:** `TestAdoptMatchingAndRemoveStale` — at `New` plus the first `Apply`: a labelled container with the matching id+hash is adopted without restart; one with a stale hash and one with an unknown id are removed with their networks; an unlabelled container is untouched.
- [ ] **Step 2: Run** `go test ./internal/wlrt -run 'Pinned|Manual|ForceStopped|OnDemand|Ensure|Crash|Admission|ImageNot|SpecHash|RemoveFrom|Adopt' -count=1 -race`. Expected: FAIL.
- [ ] **Step 3: Implement**: a single owner goroutine; Docker calls run in goroutines and post result commands back (the `rt.Manager` pattern: `postCmd`, `scheduleAfter`).
- [ ] **Step 4: Run** the Step 2 command, plus `go test ./internal/agent ./internal/archtest -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): run workload containers with an owner loop, admission, backoff and adoption`.

### Task 9: The workload router

**Files:**
- Create: `server-agent/internal/wlrt/router.go`, `server-agent/internal/wlrt/listener.go` (copy of the storage listener's `meshOrLoopbackOnly`/`peerAllowed` with a comment naming the origin)
- Modify: `server-agent/main.go` (bind host `cfg.WorkloadRouterBind`, else `proxy.DeriveBindHost(cfg.CertDir)`; `GetCertificate` from the installed leaf holder; start on the document's `RouterPort`, restart on a port change)
- Test: `server-agent/internal/wlrt/router_test.go`, `server-agent/internal/wlrt/listener_test.go`

**Interfaces:**
- Consumes: Task 8 `Ensure`, `Open`; the document's `RouterToken`, `RouterPort`.
- Produces:
  - `NewRouter(rt *Runtime, token func() string) http.Handler`
  - `(*Runtime) StartRouter(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error` — idempotent, rebinds on a port change.
- Behaviour:
  - Path `/c/<id>/<rest>`.
  - The bearer is compared in constant time; missing or wrong → 401 `router.unauthorized` (the token is never logged).
  - `Ensure` errors map to 503 JSON `{"code":"container.unavailable","reason":…}`; an unknown id → 404.
  - It then reverse-proxies to `http://<hostAddr>/<rest>` with streaming (`FlushInterval: -1`) and WebSocket upgrade pass-through (hijack and copy both ways, the connection pinned via `Open` until closed).
  - It never writes a status before the container's response: no heartbeats.
  - The incoming `Authorization` header is removed before forwarding.

- [ ] **Step 1: Write the tests**:
  - `TestRouterRejectsWrongToken`.
  - `TestRouterProxiesAndStripsAuthorization`.
  - **Review Focus 2:** `TestRouterNeverHealthyGives503StartTimeout` (status 503, reason `start_timeout`, no body bytes before that).
  - `TestRouterPassesContainerStatusAndHeaders` (a container answering 202 with `Mcp-Session-Id` arrives unchanged).
  - **Review Focus 3, agent hop:** `TestRouterSSEQuietStreamStaysOpen` (SSE silent for longer than a shortened test idle threshold of the gateway side; the router adds no own deadline).
  - `TestRouterWebSocketEcho` (via `coder/websocket`, the connection pinned while open).
  - `TestListenerPlaintextOnlyFromMeshOrLoopback`.
- [ ] **Step 2: Run** `go test ./internal/wlrt -run 'Router|Listener' -count=1 -race`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the Step 2 command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): serve workload containers through an authenticated mesh router`.

### Task 10: Container logs and CPU counters

**Files:**
- Create: `server-agent/internal/wlrt/logs.go` (a `LogSink` per container, reusing `internal/runtime`'s ring buffer and secret masker where exported, or copied with origin comments), `server-agent/internal/wlrt/cpu.go`
- Modify: `server-agent/internal/client/ws.go` (`PostWorkloadLog(ctx, raw)`, frame `workload_log`), `server-agent/internal/agent/agent.go` (log ticker drains `DrainLogFrames()`; watch updates from `WorkloadLogWatchUpdates()`), `server-agent/internal/collector` or `wlrt/cpu.go` (host busy CPU via gopsutil `cpu.TimesWithContext(ctx, false)`: busy = total − idle − iowait)
- Test: `server-agent/internal/wlrt/logs_test.go`, `server-agent/internal/wlrt/cpu_test.go`

**Interfaces:**
- Produces:
  - `(*Runtime) SetLogWatch(raw json.RawMessage) error` — the same `{spec_ids, epochs}` shape as `runtime_log_config`, capped at 64 ids.
  - `(*Runtime) DrainLogFrames() []json.RawMessage` — batches `{container_id, scrollback, more, entries:[{at, stream, text, event?, exit_code?}]}`.
  - Every 10 s the runtime fills `WorkloadContainerStatus.CPUNanos` (cumulative, from `Stats`) and `MemoryBytes`. The sample gets `WorkloadCaps.HostCPUBusyNanos` (cumulative).
  - Log text is masked with every secret value of that container (minimum masked length 8, as in the runtime masker).

- [ ] **Step 1: Write the tests**:
  - **Review Focus 4:** `TestLogsMaskSecrets` — a container prints its secret split across two writes; the drained frame contains the mask, not the value.
  - `TestLogWatchScrollbackAndEpoch`.
  - `TestLogFramesNotSentWithoutWatch`.
  - `TestCPUCountersCumulativeInSample`.
  - `TestHostBusyExcludesIdleAndIOWait`.
- [ ] **Step 2: Run** `go test ./internal/wlrt ./internal/agent ./internal/client -run 'Logs|LogWatch|LogFrames|CPU|HostBusy|WorkloadLog' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; update archtest if `internal/wlrt` imports `internal/runtime`. Prefer extracting the ring buffer and masker into a small shared package if both fit without model-specific branches; otherwise copy them.
- [ ] **Step 4: Run** the Step 2 command, plus `./internal/archtest` and `./internal/runtime` (unchanged behaviour). Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): stream masked container logs and report CPU counters`.

## Phase 3: Gateway runtime side

### Task 11: Container status, effective state and log streaming in the gateway

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_servers.go` (`WorkloadCaps.Containers`, `HostCPUBusyNanos`, `ParseWorkloadCaps` validation, `cloneWorkloadCaps`), `gateway/backend/internal/portal/service_workload_containers.go` (merge agent status into the DTO with the full precedence)
- Create: `gateway/backend/internal/gateway/workload_logs.go` (a registry parallel to `runtimeLogRegistry`, keyed `(serverID, containerID)`; `NotifyWorkloadLogWatch` sends `workload_log_config`; `ingestWorkloadLog` clamps and sanitizes and publishes)
- Modify: `gateway/backend/internal/gateway/agent_stream.go` (a `case "workload_log"`; restate the watch set on connect), `gateway/backend/internal/gateway/agent_stream_registry.go`, `gateway/backend/internal/gateway/portal_workload_container_endpoints.go` (SSE `GET /api/portal/workload-containers/{id}/logs`, gate = container right, events `status`/`log` like the runtime logs)
- Test: `gateway/backend/internal/portal/service_workload_containers_test.go` (state rows), `gateway/backend/internal/gateway/workload_logs_test.go`

**Interfaces:**
- Produces:
  - `portal.WorkloadContainerStatus{ID, State, Reason string; Since time.Time; Restarts int; ExitCode *int; ImageDigest string; MemoryBytes, CPUNanos uint64}`.
    - Validation: state in the agent-state list, reason `^[a-z_]{1,64}$`, at most 256 entries. An invalid entry drops that entry only, logged once with the server id.
  - `WorkloadContainerDTO` gains `State`, `Reason`, `Since`, `Restarts`, `ExitCode`, `MemoryBytes` from the agent.
  - The SSE log route emits `status` (`streaming` | `unsupported` | `offline`) and `log` (`{entries, scrollback}`).

- [ ] **Step 1: Write the tests**:
  - `TestWorkloadContainerEffectiveStatePrecedence`: a row for each precedence level, plus `unknown` when the agent omits the container.
  - `TestParseWorkloadCapsContainersDropsInvalidEntryOnly`.
  - `TestWorkloadLogsSubscribeSendsWatchFrame`.
  - `TestIngestWorkloadLogPublishesSanitized`.
  - `TestWorkloadLogsRouteRequiresContainerRight` (404 otherwise).
  - `TestWorkloadLogsStatusOfflineAndUnsupported`.
- [ ] **Step 2: Run** `go test ./internal/portal ./internal/gateway -run 'WorkloadContainerEffective|ParseWorkloadCaps|WorkloadLog' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; regenerate the tracing wrappers if `portal.API` changed.
- [ ] **Step 4: Run** the Step 2 command. Expected: PASS.
- [ ] **Step 5: Commit** `feat: show container state and stream container logs in the gateway`.

### Task 12: The container URL proxy

**Files:**
- Create: `gateway/backend/internal/gateway/container_proxy.go`
- Modify: `gateway/backend/internal/gateway/server.go` (mount `/containers/` on the main mux), `gateway/backend/internal/portal/service_system_settings.go` (setting `workload_container_idle_timeout_seconds`, default 1800, min 60)
- Test: `gateway/backend/internal/gateway/container_proxy_test.go`

**Interfaces:**
- Consumes: Task 3 `ContainerAccess`; Task 4 router port and token (`AIServer.WorkloadRouterPort/Token`, opened with `capture.OpenSecret`); Task 11 state; the server's mesh address and the leaf-verifying transport the storage copy path uses toward agents (reuse the same TLS client config builder).
- Produces: `Server.handleContainerProxy(w, r)`:
  1. Parse the slug.
  2. Bearer auth via `authenticateCredential` (sessions refused: no `Authorization` header → 401 `auth.invalid_token`).
  3. Require scope `gateway:use` or `llm:invoke`.
  4. `requireWorkloadModule`.
  5. `ContainerAccess` (→ 404).
  6. Runnable checks → 503 `container.unavailable` + reason.
  7. Proxy to `https://<mesh addr>:<router_port>/c/<id>/<rest>` (plain http only when the agent has no leaf), with the header rules and the timer model from the Global Constraints, and WebSocket pass-through.
  8. One access-log line per request or session (`slog.Info("container access", …)`).

- [ ] **Step 1: Write the tests** (a fake agent router via `httptest`):
  - `TestContainerProxyAuthMatrix`: no token, a session cookie only, a token without scope, a user with `gateway:use`, a service with `llm:invoke`, an ungranted principal → 404, module off → 409.
  - `TestContainerProxyStripsAndSetsHeaders`: the upstream sees no `Authorization`/`Cookie`/`X-OP-*`; it does see the `X-Forwarded-*` headers and its own bearer router token.
  - `TestContainerProxyResponseHardening`: CSP sandbox added unless present; `nosniff` set.
  - `TestContainerProxyUnavailableReasons`.
  - **Review Focus 3, gateway hop:** `TestContainerProxyQuietSSEOutlivesStreamWatchdog` (silence longer than the model stream idle timeout, set short in the test, stays open; the container idle timeout, set short, closes it); `TestContainerProxySlowColdStartHeaders` (headers after more than the model watchdog but within startup + 600 s, scaled down in the test, arrive).
  - `TestContainerProxyWebSocket`.
  - `TestContainerAccessLogHasNoQueryOrBody`.
- [ ] **Step 2: Run** `go test ./internal/gateway -run ContainerProxy -count=1 -race`. Expected: FAIL.
- [ ] **Step 3: Implement**. Timers are injectable fields on `Server` for the tests.
- [ ] **Step 4: Run** the Step 2 command. Expected: PASS.
- [ ] **Step 5: Commit** `feat: proxy container URLs through the gateway with resource-group access`.

### Task 13: Per-minute container CPU buckets and their energy

**Files:**
- Create: `gateway/backend/internal/routing/workload_energy.go` (types + `WorkloadEnergyStore` embedded in `Store`), `gateway/backend/internal/store/sqlite_workload_energy.go`, the memory twin in `routing/memory_store.go`
- Create: `gateway/backend/internal/gateway/workload_energy.go` (ingest accumulation + pricing), and wire pricing into `reconcileEnergyOnce` (`energy_reconciler.go:81`) **before** the AI events
- Modify: `gateway/backend/internal/gateway/agent_ingest.go` (after `NoteWorkloadCaps`, feed the accumulator)
- Test: store conformance, `gateway/backend/internal/gateway/workload_energy_test.go`
- Regenerate the tracing wrappers.

**Interfaces:**
- Produces:
  - `routing.WorkloadEnergyBucket{ ContainerID, ContainerName, ServerID, ServerName string; BucketStart time.Time; CPUSeconds, HostBusySeconds, EnergyWh, EnergyMarginalWh float64; EnergySource string }`
  - Store methods:
    - `AddWorkloadEnergyCPU(ctx, b WorkloadEnergyBucket) error` — upsert-add CPU and host-busy seconds into an **unpriced** (`energy_source=''`) bucket.
    - `UnpricedWorkloadEnergyBuckets(ctx, notBefore, notAfter time.Time, limit int) ([]WorkloadEnergyBucket, error)`
    - `PriceWorkloadEnergyBucket(ctx, containerID string, bucketStart time.Time, wh, marginalWh float64, source string) error`
    - `WorkloadEnergyBuckets(ctx, serverID string, from, to time.Time) ([]WorkloadEnergyBucket, error)`
    - `WorkloadEnergyDaily(ctx, containerID string, from, to time.Time) ([]WorkloadEnergyBucket /* one per UTC day, summed */, error)`
  - Gateway in-memory accumulator `workloadCPUAccumulator` keyed by server: it keeps the last `(DockerID, CPUNanos, at)` per container and the last host busy reading.
    - Delta rule: a new Docker id, a smaller counter, or a gap over 5 min → no delta (new series).
    - A delta spanning a minute boundary is split by time proportion.
    - Each delta adds to the bucket via `AddWorkloadEnergyCPU`.
  - `priceWorkloadEnergyBucket(b, samples, cfg ServerEnergyConfig, idleW, sysPue) (wh, marginal float64, source string)`:
    - share = `CPUSeconds / HostBusySeconds`, clamped to [0, 1], with 0 when host busy is 0.
    - Measured: share × ∫ PUE × `CPUPowerW` (else PUE × `SystemPowerW`) over the minute, with the existing coverage rule (`maxSampleGap` = 2 s).
    - Estimated: share × `EstimatedWatts` × PUE × 60 s.
    - Marginal subtracts share × idle × PUE × 60 s, floored at 0.
    - Otherwise `unpriced`: stamped, and retried while inside the backfill window by keeping `energy_source=''` until the window passes, then stamping `unpriced`.
  - Buckets are priced only after the minute has ended plus the existing settle delay.

- [ ] **Step 1: Write the tests**:
  - Store conformance for add/upsert, price and daily sums (postgres leg).
  - **Review Focus 5:** `TestCPUAccumulatorCounterResetAndGaps` (a new Docker id, a decreasing counter and a 6-minute gap all produce no negative or inflated seconds); `TestPriceBucketZeroHostBusy` (share 0, 0 Wh).
  - `TestCPUAccumulatorSplitsAcrossMinutes`.
  - `TestPriceBucketMeasuredUsesCPUPackage`, `TestPriceBucketFallsBackToSystemWatts`, `TestPriceBucketEstimated`, `TestPriceBucketMarginalSubtractsIdle`.
  - `TestPriceBucketUnpricedRetriedThenStamped`.
  - `TestEnergyHistorySurvivesContainerDelete`.
- [ ] **Step 2: Run** `go test ./internal/store/... ./internal/gateway -run 'WorkloadEnergy|CPUAccumulator|PriceBucket|EnergyHistory' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**; regenerate the tracing wrappers.
- [ ] **Step 4: Run** the Step 2 command, plus the postgres leg. Expected: PASS.
- [ ] **Step 5: Commit** `feat: store per-minute container CPU and price its energy`.

### Task 14: No double counting with AI requests, and the energy read API

**Files:**
- Modify: `gateway/backend/internal/gateway/energy_reconciler.go` (`hostEnergyInput` and the member-part input: subtract container power), `gateway/backend/internal/gateway/energy_engine.go` (a pure helper)
- Modify: `gateway/backend/internal/portal/service_workload_containers.go` (energy summary), `gateway/backend/internal/gateway/portal_workload_container_endpoints.go` (`GET /api/portal/workload-containers/{id}/energy?days=N`, N in 1..90, default 30)
- Test: `gateway/backend/internal/gateway/energy_reconciler_workload_test.go`, portal tests

**Interfaces:**
- Produces:
  - `func subtractContainerPower(samples []routing.TelemetrySample, buckets []routing.WorkloadEnergyBucket, pue float64) []routing.TelemetrySample` — for each sample it lowers `CPUPowerW` (and `SystemPowerW` when that is the measured source) by the containers' average watts in that sample's minute (`EnergyWh × 60 / pue`), floored at 0. It returns copies.
  - The AI event waits (stays unpriced) while any container bucket on its server overlapping its window is still unpriced and inside the backfill window.
  - With no container buckets in the window, the input is passed through unchanged (identity).
  - Estimated (Tier 2) AI events subtract the containers' estimated share the same way, from `EstimatedWatts`.
  - `WorkloadContainerEnergyDTO{ Days []{Date string; EnergyWh, EnergyMarginalWh, CostEUR float64; Source string}; Last24hWh, Last30dWh, Last24hCostEUR, Last30dCostEUR float64 }`.
    - Cost = Wh / 1000 × the server price resolved like `resolveUsagePrice`, read at request time.
    - `Source` is the weakest in the day (`measured` > `estimated` > `unpriced`).

- [ ] **Step 1: Write the tests**:
  - `TestAIEnergyUnchangedWithoutContainers`: an identical `EnergyResult` for a fixture run with and without the feature code path (byte for byte).
  - `TestAIEnergySubtractsContainerShare`: AI Wh + container Wh = host Wh over the window, within 1 %.
  - `TestAIEventWaitsForUnpricedContainerBuckets`.
  - `TestClusterMemberPartSubtractsContainers`.
  - `TestContainerEnergyAPI` (rights 404; sums; cost from the server price; `days` bounds 400 `container.days_invalid`).
- [ ] **Step 2: Run** `go test ./internal/gateway ./internal/portal -run 'AIEnergy|AIEvent|ClusterMember|ContainerEnergy' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the Step 2 command, plus the whole `go test ./internal/gateway -run Energy -count=1` (no regressions). Expected: PASS.
- [ ] **Step 5: Commit** `feat: keep AI and container energy disjoint and expose container energy`.

## Phase 4: Portal

### Task 15: API layer, view registration and translations

**Files:**
- Create: `gateway/frontend/src/api/workloadContainers.ts` (`workloadContainersApi(fetcher)`), spread into `createPortalApi` (`src/api.ts:66`)
- Modify: `src/components/shared/types.ts` (the `View` union gets `workloadContainers`), `src/components/views.tsx` (entry after `workloadServers`: `href: '/workload-containers'`, gate `ctx.workloadEnabled`), `src/i18n.ts` (DE+EN keys), `src/components/shared/format.ts` (error codes), `src/api/resourceGroups.ts` (`containerIds`)
- Test: `src/api/workloadContainers.test.ts`, `src/i18n.test.ts` spot checks, `src/components/NavSidebar.test.tsx`

**Interfaces:**
- Produces (TS):
  - Types: `WorkloadContainerMode = 'on_demand'|'pinned'|'manual'`, `WorkloadContainerState` (the agent states plus the gateway precedence states plus `unknown`), `WorkloadContainer` (mirrors `WorkloadContainerDTO`, snake_case wire), `WorkloadContainerRequest`, `WorkloadContainerEnergy`.
  - Functions:
    - `listWorkloadContainers()`, `getWorkloadContainer(id)`, `createWorkloadContainer(req)`, `updateWorkloadContainer(id, req)`, `deleteWorkloadContainer(id)`
    - `setWorkloadContainerSecrets(id, set, clear)`
    - `startWorkloadContainer(id)`, `stopWorkloadContainer(id)`, `resetWorkloadContainer(id)`
    - `setWorkloadContainerResourceGroups(id, rgIds)`
    - `workloadContainerEnergy(id, days)`
    - `subscribeWorkloadContainerLogs(id, onBatch, onState, onStatus)` (`subscribeSSE` on `/api/portal/workload-containers/{id}/logs`)
    - `setServerWorkloadRouterPort(id, port)`, `rotateServerWorkloadRouterToken(id)`
  - i18n keys `workloadContainers*`: the view title and intro, column and field labels, every state badge plus a one-line explanation per state, every reason, the error labels for each `container.*` code, and the action labels.

- [ ] **Step 1: Write the tests**:
  - Request paths, methods and bodies for each function (mocked `Fetcher`).
  - The nav shows the entry only with `workloadEnabled`.
  - i18n: every state and reason has a non-empty DE and EN text, and a state explanation exists for each `WorkloadContainerState`.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/api/workloadContainers.test.ts src/components/NavSidebar.test.tsx src/i18n.test.ts`. Expected: FAIL.
- [ ] **Step 3: Implement**. The view renders a placeholder until Task 16 (a `WorkloadContainersView` stub with the title).
- [ ] **Step 4: Run** the Step 2 command, `npm run build`, `npm run lint` and `npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): add the workload container API layer, view entry and translations`.

### Task 16: Containers list and editor

**Files:**
- Create: `src/components/WorkloadContainersView.tsx` (list + create/edit form), `src/components/WorkloadContainerSecrets.tsx` (write-only secret rows; pattern from `VendorAccountsView.tsx` l.360-371 / `ApplicationSection.tsx` l.1085-1110)
- Modify: `src/components/WorkloadKindsEditor.tsx` (a router-port field for servers with `docker` enabled, plus a "rotate router token" action)
- Test: `src/components/WorkloadContainersView.test.tsx`, `src/components/WorkloadContainerSecrets.test.tsx`

**Interfaces:**
- Consumes: Task 15 api and types.
- Behaviour:
  - **List:** `Panel` + `ListTable` with columns name, server, state badge (`StatusChip` + explanation tooltip), mode, image (short digest: the first 12 hex characters after `sha256:`), URL (copy button; empty without port). `storageKey="op.workloadContainers"`.
  - **Row actions:** edit, start, stop, reset, logs, delete (`ConfirmDialog`).
  - **Editor:**
    - slug (create only), name, target server (`SelectField` of workload servers the user manages, from `listWorkloadServers`), image, port, health path, args (one per line), env (key/value rows), secrets (Task 16 component);
    - memory MB, CPU millis, mode with idle timeout (shown for `on_demand`), startup timeout;
    - registry credentials (write-only user + token, sent as one `registry_auth` JSON string, with clear).
  - Validation errors show `formatPortalError`.

- [ ] **Step 1: Write the tests** (DE and EN via `describe.each`):
  - `creates a container with the exact payload` (env and secret split; registry auth omitted when untouched).
  - `rejects a tag-only image with the translated error` (the API rejects with `container.image_digest_required`).
  - `secret rows never render stored values and send clear/replace correctly`.
  - `shows the URL only for containers with a port`.
  - `start/stop/reset call the API and refresh`.
  - `state badge shows the explanation for each state`.
  - `router port field saves and the rotate action calls the API`.
- [ ] **Step 2: Run** `npx vitest run src/components/WorkloadContainersView.test.tsx src/components/WorkloadContainerSecrets.test.tsx src/components/WorkloadKindsEditor.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the Step 2 command, `npm run build`, `npm run lint` and `npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): list and edit workload containers`.

### Task 17: Logs, resource groups and energy in the container view

**Files:**
- Modify: `src/components/RuntimeLogView.tsx` (generalise the subscription prop so a container source fits: an optional `subscribe` function prop replacing `api.subscribeRuntimeLogs` + `serverId`/`specId`; the existing call sites unchanged), `src/components/WorkloadContainersView.tsx`
- Create: `src/components/WorkloadContainerResourceGroupsSection.tsx` (pattern of `VendorAccountResourceGroupsSection.tsx`), `src/components/WorkloadContainerEnergy.tsx` (`formatEnergyWh` from `StatTiles.tsx:19`, `formatCost` from `currency.ts:47`)
- Modify: `src/components/ResourceGroupsView.tsx` (a containers column/editor on the manager side)
- Test: the component tests for each, plus `RuntimeLogView.test.tsx` (existing behaviour unchanged)

**Interfaces:**
- Consumes: Task 15 `subscribeWorkloadContainerLogs`, `setWorkloadContainerResourceGroups`, `workloadContainerEnergy`, `ResourceGroup.containerIds`.

- [ ] **Step 1: Write the tests**:
  - `opens the live log panel and renders masked entries as received`.
  - `RuntimeLogView keeps its runtime behaviour` (the existing tests stay green).
  - `links and unlinks a resource group`.
  - `energy section shows 24h and 30d energy and cost, with the em dash for zero`.
  - `resource group editor lists linked containers`.
- [ ] **Step 2: Run** `npx vitest run src/components/WorkloadContainer*.test.tsx src/components/RuntimeLogView.test.tsx src/components/ResourceGroupsView.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement**.
- [ ] **Step 4: Run** the Step 2 command, `npm run build`, `npm run lint` and `npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): show container logs, resource groups and energy`.

## Phase 5: Documentation and finish

### Task 18: Architecture documentation

**Files:**
- Create: `docs/architecture/cross-cutting/workload-containers.md`. Mirror the layout of `workload-servers.md`:
  - intent;
  - definitions and rights;
  - the document and delivery;
  - the agent runtime (policy, hard refusals, lifecycle, admission, adoption);
  - the router and its transport;
  - the container URL (auth, grant, headers, timers, accounting);
  - logs;
  - energy;
  - API;
  - portal;
  - operator notes (docker group root-equivalent, rootless and cgroup v2 delegation, secrets visible to `docker inspect` for anyone in the docker group, image GC);
  - failure and restart behaviour.
- Modify:
  - `docs/architecture/README.md` (index)
  - `09-architecture-decisions.md`: four ADRs after the highest on `main`, today ADR-160..163:
    - *Containers run in a separate workload runtime built on the runtime manager's pattern*
    - *The agent builds every container config itself: digests, a local image policy and hard refusals*
    - *Container URLs: bearer-only, resource-group grant, no token passthrough, an own timer model*
    - *Container energy is priced per minute by CPU share, and AI energy excludes it*
  - `reference/data-model.md` (migration 146, four tables, two server columns)
  - `reference/api-surface.md`, `reference/openapi.yaml` (every route of Tasks 2–4, 11, 12, 14)
  - `reference/config-env.md` (the system setting `workload_container_idle_timeout_seconds`; the agent rows from Task 5 refined)
  - `cross-cutting/security-auth-rbac.md` (the container URL threats and defences)
  - `cross-cutting/agent-runtime-manager.md` §7 (feature `workload_docker`, 0.36.0)
  - `cross-cutting/telemetry-usage-observability.md` §8.4.4 (container buckets and the AI subtraction)
  - `cross-cutting/workload-servers.md` (point to the new chapter)
  - `07-deployment-view.md` (router port, NetBird)
  - `12-glossary.md` (container definition, workload router, container URL)
- [ ] **Step 1:** Write the docs from the code as built (the code wins over the spec where they differ; list differences in the report).
- [ ] **Step 2: Run** `make lint-docs`. Expected: everything passes except the branch-local-files check.
- [ ] **Step 3: Commit** `docs: document workload containers, the workload router and container energy`.

### Task 19: Full verification, cleanup, issues, pull request

- [ ] **Step 1:** `git fetch origin main && git merge origin/main`. Re-check the agent `Version` against main, the highest ADR number and the highest migration number, and fix collisions.
- [ ] **Step 2: Run** `make lint`, `make test-go`, the postgres leg for `./internal/store/...`, `cd gateway/frontend && npm run build && npm run lint && npm run format:check && npx vitest run` (in the background; about 5 min), and `go test ./internal/archtest` in both modules. Expected: all green.
- [ ] **Step 3: Run** `make sonar-gate`, then `make sonar-findings && make sonar-branch-findings`. Fix branch-attributed findings.
- [ ] **Step 4:** Fold anything durable into `docs/architecture/`, then delete `docs/superpowers/` and `docs/implementation-status.md`. `git diff --name-only origin/main...HEAD` shows neither.
- [ ] **Step 5:** Show the operator the texts first, then file them: the follow-up issue *Total-cost statistic: workload energy plus AI cost* (spec §15), and a comment on #508 with the portal agent-session note (spec §14).
- [ ] **Step 6:** Push over SSH, then open the PR. The PR text is in English, says `Closes #506` and links epic #504, and has no Claude mention. Bind the PR and enable Auto-fix.
