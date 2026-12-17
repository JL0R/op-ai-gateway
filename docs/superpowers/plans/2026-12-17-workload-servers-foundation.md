# Workload Servers Foundation (Sub-project 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Servers can carry a third role `workload` with its own manager right, module switch and per-server kinds (`native`, `docker`, `vm`+`qemu`); the ServerAgent reports per-kind local opt-in and host availability; the portal shows the effective state per kind. Nothing is started.

**Architecture:** Mirror the storage-role pattern (role in `ai_servers.roles`, manager flag on `user_group_managers`, module switch in system settings, probe route) and add one new table `workload_server_kinds`. The agent's `workload` sample block is kept **in memory** on the gateway (absence = nothing allowed) and combined with the stored kinds into a derived per-kind state in the server DTO.

**Tech Stack:** Go (gateway module `op-ai-gateway`, agent module `op-ai-server-agent`), SQLite/Postgres via the shared `SQLStore` + `dialect`, memory store; React + TypeScript + Vite portal, vitest.

**Spec:** `docs/superpowers/specs/2026-12-17-workload-servers-design.md` (Part B; Part A is context). Read both.

## Global Constraints

- Branch `feat/workload-servers` in `.worktrees/workload-servers`; never commit to `main`.
- Commits: Conventional Commits, English, substantive body; **no `Co-Authored-By: Claude` or any Claude mention** in commits or PR text.
- Role vocabulary exactly `ai`, `storage`, `workload`; canonical order `ai, storage, workload`.
- Kind vocabulary exactly `native`, `docker`, `vm`; hypervisor vocabulary exactly `qemu`; hypervisor `''` for `native`/`docker`, required for `vm`.
- New stable error codes: `workload.module_disabled` (409), `workload.kind_unknown`, `workload.hypervisor_unknown`, `workload.hypervisor_required`, `workload.hypervisor_unexpected` (all 400).
- Effective states exactly: `usable`, `not_enabled`, `agent_offline`, `agent_unsupported`, `not_allowed`, `unavailable`.
- Agent reason codes exactly: `not_allowed`, `unsupported_os`, `docker_socket_missing`, `docker_no_access`, `docker_unreachable`, `kvm_missing`, `kvm_no_access`, `qemu_binary_missing`. Never paths or raw error text on the wire or in logs.
- Manager flag `can_manage_workload_servers` defaults **off** everywhere (SQL default, memory directory, frontend `DEFAULT_MANAGER_PERMS`); owners hold it implicitly.
- System setting `workload_enabled`, default off (absent = off).
- Agent settings (file + env only, **no flag form**): `workload_allow_native`, `workload_allow_docker`, `workload_allow_qemu` (bools, default false; env `OP_AGENT_WORKLOAD_ALLOW_NATIVE|DOCKER|QEMU`), `workload_docker_socket` (absolute path; env `OP_AGENT_WORKLOAD_DOCKER_SOCKET`).
- Agent feature `workload_role`, declared **unconditionally**; `Version` `0.34.2` → `0.35.0` once for the branch (re-check `main` before finalising).
- Agent probe cadence: at start, then every 5 minutes, cached; no Docker SDK dependency.
- Migration number 145 (`workload_servers_foundation`), append-only, re-run harmless; all three store drivers; Postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN`.
- i18n keys in German and English together; frontend TS lib predates ES2023 (no `findLast` & co.).
- Go: `golangci-lint fmt --diff` + `run` per module (gofumpt, gocritic) must pass; frontend: `npm run format:check`, `lint`, `build`, `test`.
- Update `docs/implementation-status.md` after every task.

## Review Focus

1. **Operator turns every agent opt-in off** → the next sample has no `workload` block → every enabled kind must read `not_allowed`, not the last `usable`. (Test in Task 6.)
2. **Gateway restarted, agent features not yet known** → enabled kinds read `agent_offline`, never `agent_unsupported`. (Test in Task 6.)
3. **Role `workload` removed and re-added** → kind configuration is empty after re-adding. (Test in Task 5.)
4. **Dual-role server (`ai,workload`) and a co-manager with only the AI right** → infra routes answer 403 `server.role_right_missing`, the kinds route answers 404. (Tests in Tasks 3 and 7.)
5. **Docker socket exists but permission is denied** (agent user not in `docker` group) → reason `docker_no_access`, not `docker_unreachable`. (Test in Task 9.)

---

## Phase 1 — Gateway backend

### Task 1: Role vocabulary `workload`

**Files:**
- Modify: `gateway/backend/internal/routing/server_roles.go`
- Test: `gateway/backend/internal/routing/server_roles_test.go` (create if absent; else extend)
- Create: `docs/implementation-status.md` (branch-local handoff file: phases, task status, next step)

**Interfaces:**
- Produces: `routing.ServerRoleWorkload = "workload"`; `NormalizeServerRoles` returns canonical `ai, storage, workload`.

- [ ] **Step 1: Write failing tests** `TestNormalizeServerRolesAcceptsWorkload`: `NormalizeServerRoles([]string{" Workload ","ai"})` → `[]string{"ai","workload"}`; `{"workload","storage","ai"}` → `{"ai","storage","workload"}`; `{"workload"}` → `{"workload"}`; `{"vm"}` → `ErrServerRoleUnknown`.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/routing -run TestNormalizeServerRoles` → FAIL.
- [ ] **Step 3: Implement**: add the const, a third case, capacity 3; update the doc comments ("ai, storage and workload").
- [ ] **Step 4: Run** the same test → PASS; also `go test ./internal/store -run ServerRoles` (store encoding is free text, must stay green).
- [ ] **Step 5: Create `docs/implementation-status.md`** listing Phases 1–4 and Tasks 1–14 with status; **commit** `feat(routing): add the workload server role to the role vocabulary`.

### Task 2: Migration 145 and the manager right `can_manage_workload_servers`

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (registry row `{version: 145, name: "workload_servers_foundation", up: migration145Up}` after 144; function at file end)
- Modify: `gateway/backend/internal/store/models.go` (`UserGroupManagerPerm.CanManageWorkloadServers bool`)
- Modify: `gateway/backend/internal/store/sqlite_user_groups.go` (`UserGroupManagerPerms` SELECT/scan, `SetUserGroupManagerPermissions` UPDATE)
- Modify: `gateway/backend/internal/portal/memory_directory.go` (`userGroupManagerEntry.canManageWorkloadServers`, default false in `SetUserGroupManager`, read/write)
- Modify: `gateway/backend/internal/portal/service_user_groups.go` (`UserGroupDTO`/`UserGroupMemberDTO` field `json:"can_manage_workload_servers"`, principal-relative computation incl. owner-implicit, `ManagerPermissions`, `PromoteManager`, `SetManagerPermissions`)
- Modify: `gateway/backend/internal/gateway/group_endpoints.go` (`groupManagerRequest.CanManageWorkloadServers`, `perms()`)
- Test: `gateway/backend/internal/store/migration145_workload_servers_foundation_test.go`, `gateway/backend/internal/store/workload_servers_conformance_test.go`, extend `service_user_groups` tests

**Interfaces:**
- Produces: column `user_group_managers.can_manage_workload_servers integer not null default 0`; table `workload_server_kinds(server_id text not null references ai_servers(id) on delete cascade, kind text not null, hypervisor text not null default '', created_at <dl.timestampType()> not null, primary key (server_id, kind, hypervisor))` — both created in `migration145Up` via `addColumnIfMissing` / `create table if not exists`.
- Produces: `store.UserGroupManagerPerm.CanManageWorkloadServers`, `portal.ManagerPermissions.CanManageWorkloadServers`.

- [ ] **Step 1: Failing tests**: `TestMigration145CreatesWorkloadFoundation` (`forEachDialectMigratedTo` 145: column exists, table exists, re-running `migration145Up` is harmless); `TestConformanceManagerWorkloadFlagDefaultsOff` (mirror `TestConformanceManagerStorageFlagDefaultsOff`: new co-manager reads false; set true round-trips; setting it does not change `CanManageStorageServers`/`CanManageServers`); service test: owner reads `can_manage_workload_servers=true`, co-manager false until promoted with the flag.
- [ ] **Step 2: Run** `go test ./internal/store -run 'Migration145|ManagerWorkloadFlag'` and the portal test → FAIL.
- [ ] **Step 3: Implement** migration and the flag through all layers listed above.
- [ ] **Step 4: Run** the tests → PASS; run the Postgres leg: `OP_AI_GATEWAY_TEST_POSTGRES_DSN=… go test ./internal/store -run 'Migration145|ManagerWorkloadFlag'`; run `go test ./internal/store -run SchemaColumnCoverage`.
- [ ] **Step 5: Commit** `feat(store): add migration 145 with the workload manager right and kinds table`.

### Task 3: Access gates for the workload side

**Files:**
- Modify: `gateway/backend/internal/portal/service_server_access.go`
- Modify: `gateway/backend/internal/portal/service_server_roles.go` (`holdsRoleRight`, `checkAddedRoleRights` via `manageGroupsForRoles`)
- Modify: `gateway/backend/internal/portal/service.go` (`CreateServer` per-role check, `ServerAdminGroupCandidates`/`validateAdminGroupIDs` accept `workload`)
- Test: `gateway/backend/internal/portal/service_server_access_test.go` (extend), `service_server_roles_test.go`

**Interfaces:**
- Produces: `func (s *Service) workloadManageGroupIDs(ctx, principal auth.Token) (map[string]bool, error)`; `serverAccess{AI, Storage, Workload bool}`; `func (s *Service) authorizeWorkloadServer(ctx, principal auth.Token, id string) (routing.AIServer, error)`; `func (s *Service) workloadManagedServers(ctx, principal auth.Token) ([]routing.AIServer, error)`.

- [ ] **Step 1: Failing tests**:
  - `TestAuthorizeWorkloadServer`: workload-role server + co-manager with workload flag → ok; same without flag → `ErrServerNotFound`; an `ai`-only server → `ErrServerNotFound` for every caller, system scope included (the role is checked before the side).
  - `TestAuthorizeServerInfraDualRoleWorkload` (**Review Focus 4**): server `ai,workload`, caller with only `can_manage_servers` → `ErrServerRoleRightMissing`; with both → ok; with none → `ErrServerNotFound`.
  - `TestAuthorizeServerViewWorkloadSide`: workload-only right sees a `workload` server.
  - `TestManageGroupsForRolesWorkload`: `[]string{"workload"}` returns the groups where the flag is held; `{"ai","workload"}` the intersection.
  - `TestSetServerRolesAddWorkloadNeedsRight`: adding `workload` without the right → `ErrServerRoleRightMissing`.
- [ ] **Step 2: Run** `go test ./internal/portal -run 'Workload'` → FAIL.
- [ ] **Step 3: Implement** following the storage branches exactly (system and owners get all three sides; resolve the workload side only when the role is carried).
- [ ] **Step 4: Run** → PASS; `go test ./internal/portal` stays green.
- [ ] **Step 5: Commit** `feat(portal): add the workload-side access gates`.

### Task 4: Module switch `workload_enabled` and probe route

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_module.go`
- Modify: `gateway/backend/internal/portal/service.go` (`ErrWorkloadModuleDisabled = errors.New("workload.module_disabled")`, cache field next to `storageModuleFlags`)
- Modify: `gateway/backend/internal/portal/service_system_settings.go` (`SystemSettingsDTO.WorkloadEnabled json:"workload_enabled"`, `UpdateSystemSettingsRequest.WorkloadEnabled *bool`, fill, write, invalidate)
- Modify: `gateway/backend/internal/portal/service_server_roles.go` + `service.go` `CreateServer` (`checkWorkloadRoleAddition`)
- Modify: `gateway/backend/internal/portal/api.go` (`RequireWorkloadModule`, `WorkloadModuleEnabled`) and regenerate `internal/portal/api_tracing_gen.go` (`go generate ./internal/tracing/...` per `internal/tracing/generate.go`)
- Create: `gateway/backend/internal/gateway/portal_workload_module_endpoints.go` (`codeWorkloadModuleDisabled`, `msgWorkloadModuleDisabled`, `(s *Server) requireWorkloadModule(w, r) bool`, `handlePortalWorkloadModuleEnabled`)
- Modify: `gateway/backend/internal/gateway/error_map.go` (shared row 409), `server.go` (register `/api/portal/workload/enabled`)
- Test: `service_workload_module_test.go`, `portal_workload_module_endpoints_test.go`, system-settings test extension

**Interfaces:**
- Produces: `const workloadEnabledKey = "workload_enabled"`; `func (s *Service) WorkloadModuleEnabled(ctx) (bool, error)` (5 s cached like storage); `func (s *Service) RequireWorkloadModule(ctx) error` (fail closed → `ErrWorkloadModuleDisabled`); `func (s *Service) checkWorkloadRoleAddition(ctx, server routing.AIServer, desired []string) error`; probe body `{"enabled": bool}`.

- [ ] **Step 1: Failing tests**:
  - `TestWorkloadModuleDefaultsOff`, `TestRequireWorkloadModuleFailsClosed` (settings read error → disabled).
  - `TestSetServerRolesAddWorkloadWhileModuleOff` → `ErrWorkloadModuleDisabled`; keeping or removing `workload` while off → allowed; `TestCreateServerWithWorkloadRoleWhileModuleOff` → `ErrWorkloadModuleDisabled`.
  - `TestSystemSettingsWorkloadEnabledRoundTrip` (DTO shows value; update writes it; cache invalidated so `WorkloadModuleEnabled` is true immediately after).
  - Endpoint: `GET /api/portal/workload/enabled` with any `gateway:use` principal → 200 `{"enabled":false}`; non-GET → 405; a route gated by `requireWorkloadModule` answers 409 with code `workload.module_disabled`.
- [ ] **Step 2: Run** the tests → FAIL.
- [ ] **Step 3: Implement** mirroring `service_storage_module.go` / `portal_storage_module_endpoints.go` (no switch-off guard: switching off is always allowed and keeps roles and kinds).
- [ ] **Step 4: Run** → PASS; `go test ./internal/portal ./internal/gateway` green.
- [ ] **Step 5: Commit** `feat: add the workload module switch and its probe route`.

### Task 5: Workload kinds in the store

**Files:**
- Create: `gateway/backend/internal/routing/workload_kinds.go`
- Modify: `gateway/backend/internal/routing/store.go` (embed `WorkloadKindsStore` in `Store`)
- Create: `gateway/backend/internal/store/sqlite_workload_kinds.go`
- Modify: `gateway/backend/internal/store/sqlite_server_roles.go` (`UpdateServerRoles` in a transaction; deletes kinds when `workload` is absent from the new set)
- Modify: `gateway/backend/internal/routing/memory_store.go` (map `workloadKinds map[string][]WorkloadKind`; `UpdateServerRoles` and `DeleteAIServer` clear it)
- Regenerate: `gateway/backend/internal/tracing/routingstore_gen.go`
- Test: `gateway/backend/internal/routing/workload_kinds_test.go`, extend `internal/store/workload_servers_conformance_test.go`, `internal/store/delete_ai_server_cascade_test.go`

**Interfaces:**
- Produces:
  ```go
  const (WorkloadKindNative = "native"; WorkloadKindDocker = "docker"; WorkloadKindVM = "vm"; HypervisorQEMU = "qemu")
  type WorkloadKind struct { Kind string `json:"kind"`; Hypervisor string `json:"hypervisor,omitempty"` }
  var ErrWorkloadKindUnknown, ErrWorkloadHypervisorUnknown, ErrWorkloadHypervisorRequired, ErrWorkloadHypervisorUnexpected error // *ServerRoleError-style typed errors, German messages
  func NormalizeWorkloadKinds(in []WorkloadKind) ([]WorkloadKind, error) // trim+lowercase, dedupe, canonical order native, docker, vm(by hypervisor); empty input → empty slice, nil error
  type WorkloadKindsStore interface {
      WorkloadKinds(ctx context.Context, serverID string) ([]WorkloadKind, error)               // canonical order; none → empty
      ReplaceWorkloadKinds(ctx context.Context, serverID string, kinds []WorkloadKind) error     // normalises again; unknown server → ErrNotFound
  }
  ```

- [ ] **Step 1: Failing tests**:
  - `TestNormalizeWorkloadKinds`: `{vm,qemu},{docker},{Docker}` → `{docker},{vm,qemu}`; `{vm}` → `ErrWorkloadHypervisorRequired`; `{docker,qemu}` → `ErrWorkloadHypervisorUnexpected`; `{vm,kvm}` → `ErrWorkloadHypervisorUnknown`; `{podman}` → `ErrWorkloadKindUnknown`; `nil` → empty, nil.
  - Conformance (memory + sqlite + postgres via `forEachRoutingStore`/`forEachDialect`): replace/read round-trip in canonical order; replace with empty clears; unknown server → `ErrNotFound`.
  - `TestConformanceRemovingWorkloadRoleClearsKinds` (**Review Focus 3**): roles `ai,workload` + kinds `{docker}` → `UpdateServerRoles(ai)` → kinds empty → `UpdateServerRoles(ai,workload)` → kinds still empty.
  - Delete cascade: deleting the server removes its kinds (extend the cascade walk test with `workload_server_kinds`).
- [ ] **Step 2: Run** `go test ./internal/routing ./internal/store -run 'WorkloadKind|WorkloadRole|Cascade'` → FAIL.
- [ ] **Step 3: Implement**; SQL `ReplaceWorkloadKinds` = one transaction (`delete` then `insert` rows, `s.dl.rebind`, `created_at` = now); `UpdateServerRoles` moves to `BeginTx` and adds `delete from workload_server_kinds where server_id = ?` when the new set lacks `workload`. Regenerate the tracing wrapper.
- [ ] **Step 4: Run** → PASS, incl. Postgres leg; `go test ./internal/tracing ./internal/archtest`.
- [ ] **Step 5: Commit** `feat(store): store the workload kinds per server`.

### Task 6: Agent `workload` block in memory and the effective state

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_servers.go` (caps types, in-memory registry, state computation)
- Modify: `gateway/backend/internal/portal/service.go` (field `workloadCaps` registry on `Service`; `const AgentFeatureWorkloadRole = "workload_role"` next to the storage feature constants)
- Modify: `gateway/backend/internal/portal/api.go` (`NoteWorkloadCaps`) + regenerate `api_tracing_gen.go`
- Modify: `gateway/backend/internal/gateway/agent_ingest.go` (`agentTelemetryRequest.Workload *json.RawMessage json:"workload"`; after `AgentFeatures.Set`, call `s.Portal.NoteWorkloadCaps(serverID, parsed)` on **every** sample — nil when absent or invalid)
- Test: `service_workload_servers_test.go`, extend `agent_ingest` tests

**Interfaces:**
- Produces:
  ```go
  type WorkloadKindCaps struct { Allowed, Available bool; Reason, Version string; Rootless bool } // json: allowed, available, reason,omitempty, version,omitempty, rootless,omitempty
  type WorkloadCaps struct { Native, Docker, QEMU *WorkloadKindCaps }                           // json: native, docker, qemu
  func ParseWorkloadCaps(raw json.RawMessage) (*WorkloadCaps, bool) // reason must match ^[a-z_]{1,64}$, version ≤ 64 printable chars; invalid → (nil,false)
  func (s *Service) NoteWorkloadCaps(serverID string, caps *WorkloadCaps) // replaces the in-memory value (nil clears)
  type WorkloadKindDTO struct { Kind string `json:"kind"`; Hypervisor string `json:"hypervisor,omitempty"`; Enabled bool `json:"enabled"`; State string `json:"state"`; Reason string `json:"reason,omitempty"`; Version string `json:"version,omitempty"`; Rootless bool `json:"rootless,omitempty"`; Available *bool `json:"available,omitempty"` }
  func workloadKindStates(enabled []routing.WorkloadKind, caps *WorkloadCaps, online, featuresKnown, hasFeature bool) []WorkloadKindDTO
  ```
  Caps key per kind: `native`→`Native`, `docker`→`Docker`, `vm`+`qemu`→`QEMU`.
  Listing: every enabled kind, plus every kind with `caps.X.Allowed` (as `not_enabled`, carrying `Available`, `Reason`, `Version`, `Rootless`). Canonical order native, docker, vm.
  Precedence for an **enabled** kind: `!online || !featuresKnown` → `agent_offline`; `!hasFeature` → `agent_unsupported`; caps nil or `!Allowed` → `not_allowed`; `!Available` → `unavailable` (+`Reason`); else `usable` (+`Version`, `Rootless`).

- [ ] **Step 1: Failing tests** (table-driven `TestWorkloadKindStates`):
  - enabled `{docker}`, online, known, feature, caps docker allowed+available v`27.3.1` → `usable`, version set.
  - **Review Focus 1:** enabled `{docker}`, online, feature, caps `nil` → `not_allowed`.
  - **Review Focus 2:** enabled `{docker}`, online, `featuresKnown=false` → `agent_offline`.
  - feature missing → `agent_unsupported`; offline → `agent_offline`; allowed but `available=false, reason=docker_no_access` → `unavailable` with reason.
  - not enabled, caps qemu allowed+unavailable `kvm_missing` → one `{vm,qemu,enabled:false,state:not_enabled,available:false,reason:kvm_missing}`.
  - not enabled and not allowed → not listed.
  - `TestParseWorkloadCaps`: valid block parses; reason `"/var/run/docker.sock"` → invalid.
  - Ingest: a sample with the block then one without → `NoteWorkloadCaps` called with caps then with `nil`.
- [ ] **Step 2: Run** `go test ./internal/portal -run 'WorkloadKindStates|ParseWorkloadCaps'` and the ingest test → FAIL.
- [ ] **Step 3: Implement**; the registry is a `sync.RWMutex`-guarded `map[string]*WorkloadCaps`; online = `agentStatus(...) == "active"`; features via `s.agentFeatures.Known/Has`.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat: keep the agent workload block in memory and derive the kind states`.

### Task 7: Server DTO, list route and kinds route

**Files:**
- Modify: `gateway/backend/internal/portal/service.go` (`ServerDTO.Workload *ServerWorkloadDTO json:"workload,omitempty"`; fill in `serverDTOWith` only when the server carries the role)
- Modify: `gateway/backend/internal/portal/service_workload_servers.go` (`ListWorkloadServers`, `SetWorkloadKinds`)
- Modify: `gateway/backend/internal/portal/api.go` + regenerate `api_tracing_gen.go`
- Modify: `gateway/backend/internal/gateway/portal_server_endpoints.go` (`handlePortalWorkloadServers`; `PUT /api/portal/servers/{id}/workload-kinds` dispatch in `handlePortalServerItem`; error rows for the four kind errors → 400 with their codes)
- Modify: `gateway/backend/internal/gateway/server.go` (register `/api/portal/workload-servers`)
- Test: portal service tests + endpoint tests

**Interfaces:**
- Consumes: Task 3 `authorizeWorkloadServer`, `workloadManagedServers`; Task 4 `RequireWorkloadModule`; Task 5 store; Task 6 `workloadKindStates`.
- Produces: `type ServerWorkloadDTO struct { Kinds []WorkloadKindDTO `json:"kinds"` }`; `func (s *Service) ListWorkloadServers(ctx, principal auth.Token) (ServerListResponse, error)`; `func (s *Service) SetWorkloadKinds(ctx, principal auth.Token, id string, kinds []routing.WorkloadKind) (ServerDTO, error)`; request body `{"kinds":[{"kind":"…","hypervisor":"…"}]}`.

- [ ] **Step 1: Failing tests**:
  - `TestServerDTOWorkloadBlock`: `ai`-only server → `Workload == nil`; `workload` server with kinds `{docker}` → `Workload.Kinds[0].Kind == "docker"`, `Enabled == true`; roles DTO contains `"workload"`.
  - `TestListWorkloadServers`: lists only workload-role servers the caller manages on the workload side; system sees all.
  - `TestSetWorkloadKinds`: happy path returns DTO with kinds; `{vm}` → `routing.ErrWorkloadHypervisorRequired`; non-manager → `ErrServerNotFound`; **Review Focus 4:** dual-role server, caller with AI right only → `ErrServerNotFound`; module off → `ErrWorkloadModuleDisabled`.
  - Endpoints: `GET /api/portal/workload-servers` → 200 list, 409 `workload.module_disabled` when off; `PUT …/workload-kinds` → 200 / 400 `workload.hypervisor_required` / 400 `workload.kind_unknown` / 404 / 409.
- [ ] **Step 2: Run** → FAIL.
- [ ] **Step 3: Implement**; the route handler order is scope → `requireWorkloadModule` → method → service.
- [ ] **Step 4: Run** `go test ./internal/portal ./internal/gateway` → PASS; `golangci-lint fmt --diff` and `golangci-lint run` in `gateway/backend` clean; `go test ./internal/archtest`.
- [ ] **Step 5: Commit** `feat: expose workload servers and their kinds in the portal API`.

## Phase 2 — ServerAgent

### Task 8: Agent settings

**Files:**
- Modify: `server-agent/internal/config/config.go` (`Config.WorkloadAllowNative/Docker/QEMU bool`, `Config.WorkloadDockerSocket string`; `fileConfig` pointer bools `json:"workload_allow_native"` etc. and `WorkloadDockerSocket string json:"workload_docker_socket"`; resolution with `resolveBool(false, false, getenv(...), file...)` and `resolveTrimmed`; `Validate` rejects a relative `workload_docker_socket`; `func (c Config) WorkloadConfigured() bool` = any opt-in true)
- Modify: `server-agent/testdata/server-agent.config.jsonc`, `server-agent/README.md` (document each key), `gateway/backend/internal/gateway/agent_binaries.go` (`buildAgentConfigJSON`), `gateway/frontend/src/components/AgentTokenSection.tsx` (template) — byte-identical to the golden
- Modify: `server-agent/main.go` (startup log line listing the workload opt-ins, no socket path)
- Test: `server-agent/internal/config/config_test.go`, `gateway/backend/internal/gateway/agent_binaries_test.go`

- [ ] **Step 1: Failing tests**: `TestLoadWorkloadSettings` (defaults false/empty; file true; env `OP_AGENT_WORKLOAD_ALLOW_DOCKER=false` overrides file true; socket from env); `TestValidateRejectsRelativeWorkloadDockerSocket`; the existing golden/README coverage tests fail until the artifacts are updated.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/config` and `cd gateway/backend && go test ./internal/gateway -run AgentConfig` → FAIL.
- [ ] **Step 3: Implement** settings and the four coupled artifacts.
- [ ] **Step 4: Run** → PASS; frontend `npx vitest run src/components/AgentTokenSection` green.
- [ ] **Step 5: Commit** `feat(agent): add the workload opt-in settings`.

### Task 9: Workload probe package

**Files:**
- Create: `server-agent/internal/workload/probe.go`, `docker.go`, `qemu.go`, `probe_test.go`, `docker_test.go`, `qemu_test.go`
- Modify: `server-agent/internal/sample/sample.go` (`Sample.Workload *WorkloadCaps json:"workload,omitempty"`; `type WorkloadCaps struct{ Native, Docker, QEMU *WorkloadKindCaps }` with json `native`, `docker`, `qemu`; `type WorkloadKindCaps struct{ Allowed, Available bool; Reason, Version string; Rootless bool }` with json `allowed`, `available`, `reason,omitempty`, `version,omitempty`, `rootless,omitempty`)
- Modify: `server-agent/internal/archtest` allowlist for the new package

**Interfaces:**
- Produces:
  ```go
  type Options struct {
      AllowNative, AllowDocker, AllowQEMU bool
      DockerSocket string                      // resolved: setting → DOCKER_HOST unix:// → /var/run/docker.sock
      GOOS, GOARCH string
      Getenv   func(string) string
      Dial     func(ctx context.Context, network, addr string) (net.Conn, error)
      Stat     func(string) (fs.FileInfo, error)
      OpenRW   func(string) (io.Closer, error)
      LookPath func(string) (string, error)
      Version  func(ctx context.Context, bin string) (string, error) // runs `<bin> --version` with a timeout
      Now      func() time.Time
  }
  func New(o Options) *Prober            // nil-safe defaults for unset funcs
  func (p *Prober) Caps(ctx context.Context) *sample.WorkloadCaps // nil when no opt-in; cached 5 min; first call probes synchronously, later stale reads return the cached value and refresh once in the background
  func ResolveDockerSocket(setting string, getenv func(string) string) string
  ```
  Reason constants in `probe.go` exactly as in Global Constraints. When any opt-in is set, all three kinds are present; a non-allowed kind is `{Allowed:false, Available:false, Reason:"not_allowed"}` and is not probed.
  Docker: `GET http://docker/version` (field `Version`) and `GET /info` (`SecurityOptions` contains `name=rootless` → `Rootless`), 3 s timeout, reuse the unix-dialer pattern of `internal/collector/helper_client.go` (`newLocalHTTPClient`) — copy, don't import, if the archtest forbids the edge. Error mapping: socket path missing (`Stat` ENOENT) → `docker_socket_missing`; dial `EACCES`/`EPERM` → `docker_no_access`; any other failure or non-2xx → `docker_unreachable`. GOOS `windows` → `unsupported_os`.
  QEMU (GOOS `linux` only, else `unsupported_os`): `/dev/kvm` missing → `kvm_missing`; `OpenRW` fails → `kvm_no_access`; `LookPath("qemu-system-"+qemuArch(GOARCH))` (`amd64`→`x86_64`, `arm64`→`aarch64`) fails → `qemu_binary_missing`; version = first line of `--version` trimmed to 64 chars.
  Native: `Available = Allowed`.

- [ ] **Step 1: Failing tests**:
  - `TestCapsNilWithoutOptIn`.
  - `TestDockerUsable`: fake unix listener serving `/version` `{"Version":"27.3.1"}` and `/info` `{"SecurityOptions":["name=seccomp","name=rootless"]}` → available, version, rootless.
  - **Review Focus 5:** `TestDockerNoAccess`: `Dial` returns `&net.OpError{Err: os.NewSyscallError("connect", syscall.EACCES)}` → `docker_no_access`.
  - `TestDockerSocketMissing`, `TestDockerUnreachable` (listener returns 500), `TestDockerWindowsUnsupported`.
  - `TestQEMU*`: kvm missing / no access / binary missing / usable (fake funcs), non-linux → `unsupported_os`.
  - `TestNotAllowedKindIsNotProbed` (probe funcs panic if called).
  - `TestCapsCachedFiveMinutes` (injected `Now`; second call within 5 min does not dial; after 5 min a background refresh runs once).
  - `TestResolveDockerSocket`: setting wins; `DOCKER_HOST=unix:///run/user/1000/docker.sock` → that path; `tcp://…` → default.
  - No reason ever contains `/` (assert across all cases).
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/workload` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** → PASS; `go test ./internal/archtest`; Linux-tagged parts in the local `golang:1.26` container (module cache mounted, `GOPROXY=off`).
- [ ] **Step 5: Commit** `feat(agent): probe Docker, QEMU and native workload capabilities`.

### Task 10: Feature flag, version bump, sample wiring

**Files:**
- Modify: `server-agent/internal/agent/features.go` (`sinceWorkloadServers = "0.35.0"`; `{Name: FeatureWorkloadRole, Since: sinceWorkloadServers}` with a comment that it is declared unconditionally; `const FeatureWorkloadRole = "workload_role"`)
- Modify: `server-agent/internal/agent/agent.go` (`Version = "0.35.0"` + bump-history comment; construct `workload.New(...)` from config when `WorkloadConfigured()`; in `collectOnce` set `s.Workload = a.workload.Caps(ctx)`)
- Test: `server-agent/internal/agent/features_test.go`, agent sample test

- [ ] **Step 1: Failing tests**: `TestFeaturesDeclareWorkloadRole` (present in `FeatureNames()` and in `capabilitiesJSON` for a config with every opt-in off); sample test: opt-in docker set → sample has `workload.docker`; no opt-in → `Workload == nil`.
- [ ] **Step 2: Run** `go test ./internal/agent -run 'WorkloadRole|Workload'` → FAIL (`TestFeatureRegistry` also fails until `Version` is bumped).
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./...` in `server-agent` → PASS; `golangci-lint fmt --diff` + `run` clean.
- [ ] **Step 5: Commit** `feat(agent): declare workload_role and report the workload block (0.35.0)`.

## Phase 3 — Portal

### Task 11: API layer, probe, i18n

**Files:**
- Modify: `gateway/frontend/src/api/servers.ts` (`ServerRole = 'ai' | 'storage' | 'workload'`; types `WorkloadKindName = 'native' | 'docker' | 'vm'`, `WorkloadKindState = 'usable' | 'not_enabled' | 'agent_offline' | 'agent_unsupported' | 'not_allowed' | 'unavailable'`, `WorkloadKind { kind; hypervisor?: 'qemu'; enabled; state; reason?; version?; rootless?; available? }`, `PortalServer.workload?: { kinds: WorkloadKind[] }`; `listWorkloadServers()`, `setWorkloadKinds(id, kinds: {kind, hypervisor?}[])`)
- Create: `gateway/frontend/src/api/workloadModule.ts` (`workloadModuleApi(fetcher).workloadModuleEnabled()` → `{enabled: boolean}`)
- Modify: `gateway/frontend/src/App.tsx` (`refreshWorkloadModule` alongside `refreshStorageModule`: on auth and in `onSystemSettingsSaved`)
- Modify: `gateway/frontend/src/api/groups.ts` (`canManageWorkloadServers`, default false, wire mapping `can_manage_workload_servers`)
- Modify: `gateway/frontend/src/api/system.ts` (`workload_enabled` in DTO and update request)
- Modify: `gateway/frontend/src/components/shared/format.ts` (map the five new error codes to i18n keys)
- Modify: `gateway/frontend/src/i18n.ts` (DE + EN keys: `workloadServers`, `workloadServersIntro`, `workloadServerListTitle`, `serverRoleWorkload`, `workloadKindNative|Docker|Vm`, `workloadHypervisorQemu`, one key per state, one per reason (incl. the group/rootless hint for `docker_no_access` and `kvm_no_access`), `workloadRootless`, `systemWorkloadEnabledLabel`, `systemWorkloadEnabledNote`, `groupsPermWorkloadServers`, `errorWorkloadModuleDisabled`, `errorWorkloadKindUnknown`, `errorWorkloadHypervisorUnknown`, `errorWorkloadHypervisorRequired`, `errorWorkloadHypervisorUnexpected`)
- Test: `api.test.ts`/module tests, `i18n.test.ts` (parity)

- [ ] **Step 1: Failing tests**: API functions hit the right paths and methods; `DEFAULT_MANAGER_PERMS.canManageWorkloadServers === false`; group mapping round-trips; error code → key mapping.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/api src/i18n.test.ts` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** → PASS; `npm run build` (type-checked i18n parity).
- [ ] **Step 5: Commit** `feat(portal): add the workload server API layer and translations`.

### Task 12: Portal UI

**Files:**
- Modify: `gateway/frontend/src/components/views.tsx` (`ViewGateCtx.workloadEnabled`; view `workloadServers`, href `/workload-servers`, `gate: ctx => ctx.workloadEnabled`, renders `<ServerList section="workload" …/>`), `components/shared/types.ts` (`View` union), `NavSidebar.tsx` if gating needs it
- Modify: `gateway/frontend/src/components/ServerList.tsx` (`section?: 'ai' | 'storage' | 'workload'`; list via `listWorkloadServers`; `SERVER_ROLES` + labels; `hiddenRoles` hides `workload` while the module is off; workload section of a server with a kind editor and state badges)
- Create: `gateway/frontend/src/components/WorkloadKindsEditor.tsx` (checkboxes Native / Docker / VM; VM with hypervisor select showing only QEMU; save → `setWorkloadKinds`; per-kind badge with state text and reason hint; "rootless" marker)
- Modify: `gateway/frontend/src/components/GroupsView.tsx` (`ManagePermFlag` + column `perm-workload-servers`, gated by `workloadEnabled`)
- Modify: `gateway/frontend/src/components/SystemSettings.tsx` (Workload panel with the switch, like the Storage panel)
- Test: `WorkloadKindsEditor.test.tsx`, extend `ServerList`/`GroupsView`/`SystemSettings`/`views` tests

- [ ] **Step 1: Failing tests**:
  - Editor: enabling VM without choosing a hypervisor sends `{kind:'vm', hypervisor:'qemu'}` (QEMU preselected); badge texts per state; `not_enabled` kinds show as unchecked with the host state; `unavailable` with `docker_no_access` shows the group/rootless hint.
  - `views`: `workloadServers` nav item hidden when `workloadEnabled=false`.
  - ServerList create form: `workload` role checkbox hidden while the module is off.
  - GroupsView: workload column hidden when module off; toggling sends `can_manage_workload_servers`.
  - SystemSettings: switch sends `workload_enabled`.
- [ ] **Step 2: Run** `npx vitest run` on those files → FAIL.
- [ ] **Step 3: Implement** within the existing server-list design.
- [ ] **Step 4: Run** `npm test`, `npm run build`, `npm run lint`, `npm run format:check` → all green.
- [ ] **Step 5: Commit** `feat(portal): show workload servers and edit their kinds`.

## Phase 4 — Documentation and finish

### Task 13: Architecture documentation

**Files:**
- Create: `docs/architecture/cross-cutting/workload-servers.md` (intent and the programme context in one paragraph with the epic link; role, right, gates; module switch and probe; kinds and their store; agent opt-ins, who probes (agent process, `docker`/`kvm` groups, rootless option, helper not involved), detection and reason codes; in-memory block and effective-state precedence; API; portal)
- Modify: `docs/architecture/README.md` (index entry), `09-architecture-decisions.md` (two ADRs after the highest on `main` — today ADR-158 *Workload is one server role with kinds* and ADR-159 *A workload kind needs both keys: portal enablement and an agent opt-in, probed by the agent process itself*), `reference/data-model.md` (migration 145 row, table, manager flag), `reference/api-surface.md` (three routes, role DTO, gating), `reference/openapi.yaml`, `reference/config-env.md` (four agent settings, **no flag form**; `workload_enabled` under system settings), `cross-cutting/security-auth-rbac.md` (the right), `cross-cutting/agent-runtime-manager.md` §7 (feature `workload_role`, 0.35.0), `07-deployment-view.md` (groups / rootless / helper), `12-glossary.md` (workload server, kind)
- Modify: `README.md` only if a screenshot or feature claim is affected (feature list line)

- [ ] **Step 1:** Write the docs.
- [ ] **Step 2: Run** `make lint-docs` → PASS (links, anchors, index reachability, openapi refs).
- [ ] **Step 3: Commit** `docs: document workload servers, kinds and the agent opt-ins`.

### Task 14: Full verification, cleanup, pull request

- [ ] **Step 1:** Merge `origin/main`; re-check agent `Version` and the highest ADR number; fix collisions.
- [ ] **Step 2: Run** `make lint`, `make test-go`, `cd server-agent && go test ./...`, Postgres leg for `./internal/store`, `cd gateway/frontend && npm test && npm run build && npm run lint && npm run format:check`, `go test ./internal/archtest` (both modules) → all green.
- [ ] **Step 3: Run** the local Sonar gate (`make sonar-gate`, then `make sonar-findings && make sonar-branch-findings`); fix branch-attributed findings.
- [ ] **Step 4:** Fold anything durable left in `docs/superpowers/` and `docs/implementation-status.md` into `docs/architecture/`; delete both; `git diff --name-only main...HEAD` shows neither.
- [ ] **Step 5:** File the epic and sub-issues (texts approved by the operator); push over SSH; open the PR (English, links the epic and sub-issue 1, no Claude mention); enable Auto-fix.
