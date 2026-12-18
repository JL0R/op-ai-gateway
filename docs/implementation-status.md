# Implementation status: Workload Servers Foundation (Sub-project 1)

Branch-local handoff file. Removed before the pull request; never on `main`.

Plan: `docs/superpowers/plans/2026-12-17-workload-servers-foundation.md`

## Phases and tasks

### Phase 1: Gateway backend

- [x] Task 1: Role vocabulary `workload`
- [x] Task 2: Migration 145 and the manager right `can_manage_workload_servers`
- [x] Task 3: Access gates for the workload side
- [x] Task 4: Module switch `workload_enabled` and probe route
- [x] Task 5: Workload kinds in the store
- [x] Task 6: Agent `workload` block in memory and the effective state
- [x] Task 7: Server DTO, list route and kinds route

### Phase 2: ServerAgent

- [x] Task 8: Agent settings
- [x] Task 9: Workload probe package
- [x] Task 10: Feature flag, version bump, sample wiring

### Phase 3: Portal

- [x] Task 11: API layer, probe, i18n
- [x] Task 12: Portal UI

### Phase 4: Documentation and finish

- [x] Task 13: Architecture documentation
- [ ] Task 14: Full verification, cleanup, pull request

## Notes for the next task

- Task 1 added `routing.ServerRoleWorkload = "workload"`. `NormalizeServerRoles` returns canonical `ai, storage, workload`. The store keeps roles as free text, so no migration was needed for this task.
- The German error `Unbekannte Server-Rolle.` does not list the allowed roles, so it was left unchanged.
- Task 2 added migration 145 (column `user_group_managers.can_manage_workload_servers`, table `workload_server_kinds` with cascade; DDL only, no store methods) and the flag through store, memory directory, portal service/DTOs and the group endpoint. Task 5 must add the store methods and the cascade test content; `delete_ai_server_cascade_test.go` was not touched.
- Task 3 added the workload gates in `service_server_access.go`: `workloadManageGroupIDs`, `serverAccess.Workload`, `authorizeWorkloadServer`, `workloadManagedServers` (no caller until Task 7; shares `managedServers` with the storage variant), and a three-role `authorizeServerInfra`. `manageGroupsForRoles` handles `workload`, so `CreateServer`, `checkAddedRoleRights`, `holdsRoleRight`, `ServerAdminGroupCandidates` and `validateAdminGroupIDs` needed no change. No module-switch check yet (Task 4) and no role-in-use check for removing `workload`.

## Next step

Task 8 (see the plan, Phase 2).
- Task 4 added `service_workload_module.go` (`workloadEnabledKey`, cached `WorkloadModuleEnabled`, raw-read fail-closed `RequireWorkloadModule`, `checkWorkloadRoleAddition` wired into `SetServerRoles` and `CreateServer`), `ErrWorkloadModuleDisabled`, the `workload_enabled` system setting (DTO, request, write, cache invalidation; classified in `nonReconcileFields`), the `portal.API` methods (wrapper regenerated), and `gateway/portal_workload_module_endpoints.go` (`requireWorkloadModule`, probe `GET /api/portal/workload/enabled` -> `{"enabled": bool}`, shared 409 row). Nothing calls `requireWorkloadModule` yet: Task 7 uses it on the workload routes. `newAccessFixture` now switches the workload module on (like storage), so role-right tests see rights errors, not the module guard.
- Task 5 added `routing.WorkloadKind`, `NormalizeWorkloadKinds`, four typed errors (`*ServerRoleError`, German) and `WorkloadKindsStore` (`WorkloadKinds`, `ReplaceWorkloadKinds`), embedded in `routing.Store`; SQL in `store/sqlite_workload_kinds.go`, memory map `workloadKinds`. `UpdateServerRoles` is now one transaction (SQL) and clears the kinds when `workload` leaves the role set (memory too); `DeleteAIServer` clears the memory map, cascade test reads kinds. Tracing wrapper regenerated. Kinds are not validated against the server's role in the store: Task 7's route must require the workload role.
- Task 6 added `portal/service_workload_servers.go`: `AgentFeatureWorkloadRole`, `WorkloadCaps`/`ParseWorkloadCaps`, in-memory registry (`Service.workload`, `NoteWorkloadCaps` in `portal.API`, `workloadCapsOf(serverID)` returns a copy), `workloadAgentState(ctx, server, values, settingsOK) (online, featuresKnown, hasFeature)`, `WorkloadKindDTO` and `workloadKindStates(enabled, caps, online, featuresKnown, hasFeature)`. Ingest notes the block on every sample (nil when absent/invalid). Task 7 wires these into the server DTO (use `workloadCapsOf`); the agent does not send the block yet (Task 10).
- Task 7 added `ServerDTO.Workload` (`ServerWorkloadDTO{Kinds}`, only on servers carrying the role; filled in `serverDTOWith` via `serverWorkloadDTO`), `ListWorkloadServers`, `SetWorkloadKinds` (module guard, then `authorizeWorkloadServer`, then `ReplaceWorkloadKinds`), both in `portal.API` (wrapper regenerated), routes `GET /api/portal/workload-servers` and `PUT /api/portal/servers/{id}/workload-kinds` (order scope, module, method, service), four 400 error rows for the kind errors. `DeleteServer` now clears the in-memory workload caps. Two review rows added to `TestWorkloadKindStates`. Note: a Service with a nil `AgentFeatureReader` reports `agent_unsupported` for enabled kinds.
- Task 8 added the agent settings `workload_allow_native|docker|qemu` (pointer bools, env `OP_AGENT_WORKLOAD_ALLOW_*`) and `workload_docker_socket` (env `OP_AGENT_WORKLOAD_DOCKER_SOCKET`, absolute; its validation error never echoes the path) to `config.Config`/`fileConfig`, plus `Config.WorkloadConfigured()`. No flag form. The three template copies (golden, `buildAgentConfigJSON`, `AgentTokenSection.tsx`) and README rows are updated (keys sit after `install_wsl_helpers`). The startup "resolved config" line logs the three opt-ins and `workload_docker_socket_set` (bool), never the path. Task 9 reads `cfg.WorkloadAllow*` / `cfg.WorkloadDockerSocket`. Version bump and feature flag are Task 10.
- Task 9 added `server-agent/internal/workload` (`New(Options)`, `(*Prober).Caps(ctx) *sample.WorkloadCaps`, `ResolveDockerSocket(setting, getenv)`, reason constants) and `sample.WorkloadCaps`/`WorkloadKindCaps` + `Sample.Workload`. No build tags; GOOS/GOARCH come from Options. Docker client is a copy of the collector's local-client pattern (no import). The archtest allowlist has an `internal/workload: {internal/sample}` entry; Task 10 must add `internal/workload` to the `internal/agent` allowlist (and `main` if it imports it), because the check fails on an entry that production code does not import. Task 10: build the Prober with `DockerSocket: workload.ResolveDockerSocket(cfg.WorkloadDockerSocket, os.Getenv)`, `GOOS/GOARCH` from runtime, then set `Sample.Workload = prober.Caps(ctx)` when `cfg.WorkloadConfigured()`. Also reworded the QEMU template comment in all copies (no "root-equivalent" claim for kvm).
- Task 10 declared `workload_role` (Since 0.35.0, unconditional, no capabilities-template bit), bumped `Version` to 0.35.0 (history block in agent.go; the pinned-version tests in features_test.go moved to 0.35.0), added `Deps.Workload` (`workloadHook`, nil without an opt-in) and `s.Workload = a.workload.Caps(ctx)` in `collectOnce`. `main.go` builds the prober when `cfg.WorkloadConfigured()`, so the archtest edge is `main -> internal/workload` (the agent package does not import it). Folded in: docker transport `CloseIdleConnections`, `cmd.WaitDelay` 1s in `runVersion`, refused-dial docker_unreachable test. Re-check `main` for the version before finalising.
- Task 11 added the portal API layer: `ServerRole` gains `workload`; types `WorkloadKindName|WorkloadKindState|WorkloadReason|WorkloadKind|WorkloadKindSelection`, `PortalServer.workload?.kinds`; `listWorkloadServers()`, `setWorkloadKinds(id, kinds)`, `workloadModuleEnabled()` (api/workloadModule.ts, returns `{enabled}`). App holds `workloadEnabled` (probe on auth + `onSystemSettingsSaved`) and passes it in `gateCtx`; `ViewGateCtx.workloadEnabled` is declared optional in views.tsx (Task 12: make it required if wanted and feed NavSidebar). `canManageWorkloadServers` is in `ManagerPerms` (default false) and GroupsView passes it through on permission patches, but there is no workload column/flag UI yet (Task 12). `SystemSettings.workload_enabled` is in the DTO/update request, no switch UI yet. i18n keys per the brief: states `workloadState*`, reasons `workloadReason*` (CamelCase of the wire code), `workloadKind*`, `workloadRootless`; ServerList role-label map got `workload: serverRoleWorkload` only (role checkbox visibility is Task 12).
- Task 12 added the portal UI: view `workloadServers` (`/workload-servers`, gate `workloadEnabled`, now required in `ViewGateCtx`, fed to NavSidebar) rendering `ServerList section="workload"` (own rows via `listWorkloadServers`); `workload` role checkbox hidden while the module is off (create + edit unless held); `WorkloadKindsEditor.tsx` (edit-form panel: Native/Docker/VM, QEMU preselected, state chips, reason hints, rootless chip, save via `setWorkloadKinds`); `workloadReasonNotAllowed` is now a function `(setting) => text` naming `workload_allow_native|docker|qemu`; GroupsView column `perm-workload-servers` (gated by `workloadEnabled`, prop now required); SystemSettings Workload panel (`workload_enabled`). New i18n keys: `workloadKindsTitle|Hint|Save|Saved`, `workloadHypervisorLabel`, `systemWorkloadTitle`. Remaining: Task 13 docs.
- Task 13 added `docs/architecture/cross-cutting/workload-servers.md`, ADR-158/159, index, data-model (migration 145, heading now "145 migrations"), api-surface, openapi, config-env, security, agent-runtime-manager (feature `workload_role`, 0.35.0), deployment view and glossary. `make lint-docs` fails only on the branch-local-reference check (files under docs/superpowers and docs/implementation-status.md, deleted before the PR); every other check passes. Epic link still to be inserted (see Task 13 report).
