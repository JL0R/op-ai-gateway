# Implementation status: Workload Servers Foundation (Sub-project 1)

Branch-local handoff file. Removed before the pull request; never on `main`.

Plan: `docs/superpowers/plans/2026-12-17-workload-servers-foundation.md`

## Phases and tasks

### Phase 1: Gateway backend

- [x] Task 1: Role vocabulary `workload`
- [x] Task 2: Migration 145 and the manager right `can_manage_workload_servers`
- [x] Task 3: Access gates for the workload side
- [ ] Task 4: Module switch `workload_enabled` and probe route
- [ ] Task 5: Workload kinds in the store
- [ ] Task 6: Agent `workload` block in memory and the effective state
- [ ] Task 7: Server DTO, list route and kinds route

### Phase 2: ServerAgent

- [ ] Task 8: Agent settings
- [ ] Task 9: Workload probe package
- [ ] Task 10: Feature flag, version bump, sample wiring

### Phase 3: Portal

- [ ] Task 11: API layer, probe, i18n
- [ ] Task 12: Portal UI

### Phase 4: Documentation and finish

- [ ] Task 13: Architecture documentation
- [ ] Task 14: Full verification, cleanup, pull request

## Notes for the next task

- Task 1 added `routing.ServerRoleWorkload = "workload"`. `NormalizeServerRoles` returns canonical `ai, storage, workload`. The store keeps roles as free text, so no migration was needed for this task.
- The German error `Unbekannte Server-Rolle.` does not list the allowed roles, so it was left unchanged.
- Task 2 added migration 145 (column `user_group_managers.can_manage_workload_servers`, table `workload_server_kinds` with cascade; DDL only, no store methods) and the flag through store, memory directory, portal service/DTOs and the group endpoint. Task 5 must add the store methods and the cascade test content; `delete_ai_server_cascade_test.go` was not touched.
- Task 3 added the workload gates in `service_server_access.go`: `workloadManageGroupIDs`, `serverAccess.Workload`, `authorizeWorkloadServer`, `workloadManagedServers` (no caller until Task 7; shares `managedServers` with the storage variant), and a three-role `authorizeServerInfra`. `manageGroupsForRoles` handles `workload`, so `CreateServer`, `checkAddedRoleRights`, `holdsRoleRight`, `ServerAdminGroupCandidates` and `validateAdminGroupIDs` needed no change. No module-switch check yet (Task 4) and no role-in-use check for removing `workload`.

## Next step

Task 4 (see the plan, Phase 1).
