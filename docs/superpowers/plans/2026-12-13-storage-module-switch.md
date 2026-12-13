# Storage Module Switch Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Storage becomes a system-settings module (`storage_enabled`) with the storage mirror as its sub-switch (`mirror_enabled`); off pauses the feature end to end (portal, API, agent documents, NetBird) without deleting anything.

**Architecture:** Two `system_settings` keys read through lenient parsers (absent = off), a raw accessor that returns read errors, and a 5 s invalidatable cache for the document and policy paths. Guards sit in the gateway HTTP handlers right after the scope check (master error wins); the transfer document drops the storage, target and mirror parts; the settings PUT refuses switching off while work is active and republishes documents and policy families after a flip. Migration 137 seeds both switches on where the feature is in use.

**Tech Stack:** Go (gateway/backend: portal, gateway, store), React/TypeScript (gateway/frontend, vitest), Markdown docs.

**Spec:** `docs/superpowers/specs/2026-12-13-storage-module-switch-design.md`

## Global Constraints

- Keys exactly `storage_enabled` and `mirror_enabled`; default off; absent/blank/unparseable = off. Effective mirror = `storage_enabled AND mirror_enabled`.
- Error codes exactly: `storage.module_disabled` (409), `mirror.module_disabled` (409), `storage.module_in_use` (409), `mirror.module_in_use` (409). Master is checked first: storage off answers `storage.module_disabled` on mirror routes too.
- Probe route exactly `GET /api/portal/storage/enabled` → `{"storage_enabled": bool, "mirror_enabled": bool}`, `mirror_enabled` = effective value; needs only `gateway:use`; answers while off; read fresh (raw accessor).
- Off never deletes: catalogs, packages, installed packages, mirror sources/profiles/caches, provisions, group rights and server roles stay stored.
- A module-flag read error never produces a reduced transfer document (the build returns the error) and never deletes NetBird policies (the pass is skipped).
- No agent change, no agent version bump.
- Migration number 137; next ADR number 146 (re-check both against `origin/main` before the PR).
- Repo text in English; no host names or LAN IPs; no Claude/AI mention or co-author trailer in commits.
- Gates per touched Go module: `golangci-lint fmt --diff` and `golangci-lint run` (use `--allow-parallel-runners` if another run holds the lock); Sonar cognitive complexity ≤ 15 per new function (put new logic in helpers, never grow `UpdateSystemSettings`' own branches beyond one call per helper). Frontend: `npm run test`, `npm run build`, `npm run lint`, `npm run format:check`; no ES2023 lib methods (`findLast`, `toSorted`, …). Docs: `scripts/check-docs.sh`.
- Store work runs the Postgres leg: `OP_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable` (check the env var name the store tests read in `store/*_test.go` and use it).

## Review Focus

1. An upgraded install whose storage servers already run: after migration 137 storage (and mirror, when sources exist) is on, nothing disappears — pinned in Task 3.
2. A transient settings read error while an agent fetches its document: the agent must get the "not ready" error, not a document without its storage part (which would drop staging) — pinned in Task 4.
3. Switching storage off while a copy runs: refused with `storage.module_in_use`, nothing written — pinned in Task 2.
4. The mirror switch saved on while storage is off: probe reports `mirror_enabled=false`, mirror routes answer `storage.module_disabled`, documents carry no mirror part — pinned in Tasks 1, 4, 5.
5. An admin with an existing storage-role server and storage off: editing other roles of that server keeps the storage role (only adding it is refused) — pinned in Task 5.

---

### Task 1: Module flags core and system settings fields

**Files:**
- Create: `gateway/backend/internal/portal/service_storage_module.go`
- Create: `gateway/backend/internal/portal/service_storage_module_test.go`
- Modify: `gateway/backend/internal/portal/service.go` (sentinels near `ErrVendorAccountsDisabled` ~:213; cache field near `vendorSharingFlags` ~:1085)
- Modify: `gateway/backend/internal/portal/service_system_settings.go` (GET DTO ~:959, PUT DTO ~:1166, GET fill ~:1727, PUT writes ~:1930, `persistSystemSettings` :1846 invalidation)
- Modify: `gateway/backend/internal/portal/api.go` (~:351) and regenerate `api_tracing_gen.go` (`cd gateway/backend/internal/portal && go generate ./...` only for that file; gowrap is at `~/go/bin/gowrap`)
- Test: existing system-settings tests that list every field (grep `vendor_account_sharing_enabled` in `gateway/backend/internal/**/*_test.go`)

**Interfaces:**
- Produces:
  - consts `storageEnabledKey = "storage_enabled"`, `mirrorEnabledKey = "mirror_enabled"`
  - `type StorageModuleFlags struct { Storage bool; Mirror bool }` where `Mirror` is the RAW stored sub-switch; method `func (f StorageModuleFlags) MirrorEffective() bool` (= Storage && Mirror)
  - `func ParseStorageModuleFlags(values map[string]string) StorageModuleFlags` (lenient, absent = false)
  - `func (s *Service) StorageModuleFlags(ctx context.Context) (StorageModuleFlags, error)` — raw read; no settings store → zero flags, nil error; read error → zero flags, the error. In `portal.API`.
  - `func (s *Service) storageModuleFlagsCached(ctx context.Context) (StorageModuleFlags, error)` — 5 s `ttlcache.Cache`, failed reads not cached (zero TTL) and returned as error; dropped by `persistSystemSettings` alongside `invalidateVendorSharingFlags`.
  - `func (s *Service) RequireStorageModule(ctx context.Context) error` → `ErrStorageModuleDisabled` when off or unreadable (fail closed); `func (s *Service) RequireMirrorModule(ctx context.Context) error` → master first, then `ErrMirrorModuleDisabled`. Both raw reads; both in `portal.API`.
  - sentinels `ErrStorageModuleDisabled = errors.New("storage.module_disabled")`, `ErrMirrorModuleDisabled = errors.New("mirror.module_disabled")`, `ErrStorageModuleInUse = errors.New("storage.module_in_use")`, `ErrMirrorModuleInUse = errors.New("mirror.module_in_use")`
  - `SystemSettingsDTO.StorageEnabled bool json:"storage_enabled"`, `.MirrorEnabled bool json:"mirror_enabled"` (raw stored value); `UpdateSystemSettingsRequest.StorageEnabled *bool`, `.MirrorEnabled *bool` with the same JSON names.

- [ ] **Step 1: Write failing tests** in `service_storage_module_test.go`:
  - `TestParseStorageModuleFlags` table: `{}`→`{false,false}`; `{"storage_enabled":"true"}`→`{true,false}`; `{"storage_enabled":" TRUE ","mirror_enabled":"1"}`→`{true,true}`; `{"storage_enabled":"yes"}`→`{false,false}`; `{"mirror_enabled":"true"}`→`{false,true}` with `MirrorEffective()==false`.
  - `TestStorageModuleFlagsReadError`: a settings store whose `SystemSettings` errors → `StorageModuleFlags` returns the error; `RequireStorageModule` returns `ErrStorageModuleDisabled`.
  - `TestRequireMirrorModuleMasterFirst`: storage off + mirror on → `ErrStorageModuleDisabled`; storage on + mirror off → `ErrMirrorModuleDisabled`; both on → nil.
  - `TestStorageModuleFlagsCacheInvalidatedOnSettingsWrite`: read cached (off), `UpdateSystemSettings` with `StorageEnabled=true`, cached read is on at once; a failed read is not retained (next call reads again).
  - `TestSystemSettingsStorageModuleRoundTrip`: PUT `storage_enabled=true, mirror_enabled=true` → GET returns both true; PUT with both nil keeps them.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ -run 'StorageModule|SystemSettingsStorageModule' -count=1` → FAIL (undefined).
- [ ] **Step 3: Implement** the Interfaces above in `service_storage_module.go`; the settings fields as one helper call each in GET/PUT (`appendStorageModuleWrites(writes []settingWrite, req UpdateSystemSettingsRequest) []settingWrite`). Update every Go test fixture that enumerates all settings fields.
- [ ] **Step 4: Run** the Step 2 command → PASS; then `go test ./internal/portal/ ./internal/gateway/ -count=1` → PASS; `golangci-lint fmt --diff && golangci-lint run ./...` in `gateway/backend` → clean.
- [ ] **Step 5: Commit** `feat(portal): storage and mirror module switches in the system settings`

### Task 2: Refuse switching off while work runs; republish on flip

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_module.go`
- Modify: `gateway/backend/internal/portal/service_system_settings.go` (one precheck call next to `checkDirectClusterSwitches` ~:1873; one flip call after `persistSystemSettings` ~:2605)
- Modify: `gateway/backend/internal/gateway/system_settings_endpoints.go` (409 rows for the two `*_in_use` errors next to the NetBird direct-cluster row)
- Test: `service_storage_module_test.go`, `gateway/backend/internal/gateway/system_settings_endpoints_test.go` (or the existing settings endpoint test file)

**Interfaces:**
- Consumes: Task 1 flags, sentinels, cache.
- Produces:
  - `func (s *Service) checkStorageModuleSwitches(ctx context.Context, req UpdateSystemSettingsRequest) (before StorageModuleFlags, err error)` — reads current flags RAW (read error → return it); computes the requested flags; storage on→off with any `routes.ActiveStorageJobs` → `ErrStorageModuleInUse`; effective mirror on→off with any `routes.ActiveMirrorPrefillRuns` or `routes.ActiveMirrorCacheDeletes` → `ErrMirrorModuleInUse`. Storage check first.
  - `func (s *Service) applyStorageModuleFlip(ctx context.Context, before StorageModuleFlags)` — after a successful write, re-reads flags; if `Storage` or `MirrorEffective()` changed: `transferDocumentChanged(id)` for every server from `routes.AIServers` (best effort, read error ignored — agents poll), `reconcileStoragePoliciesAsync()` and `reconcileMirrorPoliciesAsync()`.
- Messages (gateway rows): `storage.module_in_use` → "storage jobs are still queued or running; cancel them or wait before switching storage off"; `mirror.module_in_use` → "mirror prefill runs or cache deletes are still active; cancel them or wait before switching the mirror off".

- [ ] **Step 1: Write failing tests:**
  - `TestStorageSwitchOffRefusedWhileJobActive`: storage on, one queued copy job → PUT `storage_enabled=false` returns `ErrStorageModuleInUse` and the stored value stays `true`.
  - `TestMirrorSwitchOffRefusedWhilePrefillActive`: both on, one queued prefill run → PUT `mirror_enabled=false` → `ErrMirrorModuleInUse`; PUT `storage_enabled=false` with no storage job but the run active → `ErrMirrorModuleInUse` (storage off turns effective mirror off).
  - `TestStorageSwitchOffAllowedWhenIdle`: no active work → write succeeds.
  - `TestStorageModuleFlipRepublishesDocuments`: with a `SetTransferDocumentChangedHook` recorder and two servers, flipping storage on calls the hook for both; a PUT that changes neither flag calls it for none.
  - Endpoint test: PUT `/api/system/settings` with an active job → 409 `storage.module_in_use`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'StorageSwitch|MirrorSwitch|StorageModuleFlip|ModuleInUse' -count=1` → FAIL.
- [ ] **Step 3: Implement** the two helpers and the two call sites (one line each in `UpdateSystemSettings`), plus the gateway rows.
- [ ] **Step 4: Run** Step 2 → PASS; package tests and lint as in Task 1.
- [ ] **Step 5: Commit** `feat(portal): refuse switching storage or mirror off while work runs`

### Task 3: Migration 137 seeds the switches where the feature is in use

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (ledger entry after :171 `{version: 137, name: "storage_module_switch", up: migration137Up}`; `migration137Up` after `migration136Up` ~:5925)
- Create: `gateway/backend/internal/store/migration137_storage_module_switch_test.go`

**Interfaces:**
- Produces: `func migration137Up(ctx context.Context, tx *sql.Tx, dl dialect) error` — inserts `('storage_enabled','true',now)` into `system_settings` when any `ai_servers.roles` contains the `storage` role (roles is a comma-joined list of `ai`/`storage`; match `roles = 'storage' or roles like 'storage,%' or roles like '%,storage' or roles like '%,storage,%'`), and `('mirror_enabled','true',now)` when additionally any `mirror_sources` row exists. `insert ... select ... where exists (...) on conflict (key) do nothing` through `dl.rebind`; keep the sqlite `where` before `on conflict` (see the note at migrate.go ~:2316). Check the `system_settings` column names in its create statement.

- [ ] **Step 1: Write failing tests** with `forEachDialectMigratedTo(t, 136, …)`:
  - `TestMigration137SeedsStorageWhereInUse`: an `ai_servers` row with roles `ai,storage` and one `mirror_sources` row → after `Migrate`, `system_settings` holds `storage_enabled=true` and `mirror_enabled=true`.
  - `TestMigration137StorageWithoutMirrorSources`: storage-role server, no source → `storage_enabled=true`, no `mirror_enabled` row.
  - `TestMigration137FreshInstallSeedsNothing`: only an `ai` server and a mirror source (no storage role) → neither key present.
  - `TestMigration137KeepsExistingValue`: `storage_enabled=false` already stored + storage-role server → stays `false`; replaying `Migrate` is a no-op.
- [ ] **Step 2: Run** `go test ./internal/store/ -run Migration137 -count=1` → FAIL.
- [ ] **Step 3: Implement** `migration137Up` and the ledger entry.
- [ ] **Step 4: Run** Step 2 → PASS on sqlite AND with the Postgres DSN set (subtests must not skip; verify `-v` shows the postgres leg); `go test ./internal/store/ -count=1` → PASS.
- [ ] **Step 5: Commit** `feat(store): migration 137 switches storage and mirror on where already in use`

### Task 4: Transfer documents and NetBird policy families follow the switches

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_document.go` (`AgentTransferDocument` :554)
- Modify: `gateway/backend/internal/portal/service_mirror_document.go` (`addMirrorSections` :67)
- Modify: `gateway/backend/internal/portal/service_netbird_storage_policies.go` (`reconcileStoragePoliciesWith` :195), `service_netbird_mirror_policies.go` (`reconcileMirrorPoliciesWith` :146)
- Test: new `service_storage_module_document_test.go`

**Interfaces:**
- Consumes: `storageModuleFlagsCached` (Task 1).
- Produces: behaviour only. `AgentTransferDocument` reads the cached flags once per build (after the `AwaitsAgentFeatures` early return); read error → return it. Storage off → no `Storage`, no `Target`, no mirror parts. `addMirrorSections` gets the flags (add a parameter) and adds nothing unless `MirrorEffective()`. Storage reconcile: flags read error → Debug-log and return (no sync); storage off → `desired` empty map. Mirror reconcile: same with `MirrorEffective()`.

- [ ] **Step 1: Write failing tests:**
  - `TestTransferDocumentStorageOffDropsParts`: storage-role server with mirror_serve and a running upload, an AI server with storage_target and mirror_client; storage off → both documents have `Storage == nil`, `Target == nil`, `Mirror == nil`; storage on → present.
  - `TestTransferDocumentMirrorOffKeepsStorage`: storage on, mirror off → storage server's `Storage != nil` but `Storage.Mirror == nil`; AI server's `Mirror == nil`, `Target != nil`.
  - `TestTransferDocumentMirrorOnStorageOff`: stored `mirror_enabled=true`, storage off → no mirror parts.
  - `TestTransferDocumentFlagReadErrorFails`: settings read fails → `AgentTransferDocument` returns a non-nil error (not an empty document).
  - `TestStoragePoliciesEmptyWhenModuleOff` / `TestMirrorPoliciesEmptyWhenModuleOff`: with the existing NetBird fake used by the policy tests, a managed policy of the family exists; module off → it is deleted; flags read error → it stays.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'TransferDocument.*(Off|Error)|PoliciesEmptyWhenModuleOff' -count=1` → FAIL.
- [ ] **Step 3: Implement.** Existing document/policy tests that build documents must set `storage_enabled`/`mirror_enabled` on in their settings fixture (add a test helper `enableStorageModules(t, svc)` in the new test file's package and use it where needed).
- [ ] **Step 4: Run** Step 2 → PASS; `go test ./internal/portal/ ./internal/gateway/ -count=1` → PASS; lint.
- [ ] **Step 5: Commit** `feat(portal): transfer documents and NetBird policies follow the storage switches`

### Task 5: Portal API guards and the probe endpoint

**Files:**
- Modify: `gateway/backend/internal/gateway/portal_storage_endpoints.go` (rows :44; guard in `handlePortalStorageServerItem` :101 after the scope check — mirror subroutes use the mirror guard — and in the list handler and the `/api/portal/storage-jobs/` handler)
- Modify: `gateway/backend/internal/gateway/portal_mirror_endpoints.go` (rows; guard in `handlePortalMirror` :93)
- Modify: `gateway/backend/internal/gateway/portal_server_endpoints.go` (:105-131: `storage-jobs`, `installed-packages` → storage guard; `mirror`, `rotate-key` (mirror) → mirror guard)
- Modify: `gateway/backend/internal/gateway/resource_group_endpoints.go` (:117/:352 `storage-provisions` → storage guard)
- Modify: `gateway/backend/internal/gateway/server.go` (register `/api/portal/storage/enabled` near :1869)
- Modify: `gateway/backend/internal/portal/service_server_roles.go` (`SetServerRoles` :24: adding `storage` to a server that does not hold it while storage is off → `ErrStorageModuleDisabled`; keeping or removing it allowed) and the roles endpoint's error mapping
- Create: `gateway/backend/internal/gateway/portal_storage_module_endpoints.go` (probe handler + `func (s *Server) requireStorageModule(w http.ResponseWriter, r *http.Request) bool` and `requireMirrorModule` writing the 409 with the shared messages)
- Test: `gateway/backend/internal/gateway/portal_storage_module_endpoints_test.go`, `portal/service_server_roles_test.go`

**Interfaces:**
- Consumes: `Portal.RequireStorageModule`, `Portal.RequireMirrorModule`, `Portal.StorageModuleFlags` (Task 1).
- Produces: messages `storage.module_disabled` → "the storage module is switched off in the system settings"; `mirror.module_disabled` → "the storage mirror is switched off in the system settings". Probe handler `handlePortalStorageModuleEnabled`; a read error answers 200 with both false (fail closed, like the vendor probe).

- [ ] **Step 1: Write failing tests:**
  - `TestStorageRoutesRefusedWhenModuleOff` table over method+path: `GET /api/portal/storage-servers`, `GET /api/portal/storage-servers/s1/packages`, `POST /api/portal/storage-servers/s1/uploads`, `POST /api/portal/storage-jobs/j1/cancel`, `GET /api/portal/servers/a1/storage-jobs`, `GET /api/portal/servers/a1/installed-packages`, `GET /api/portal/resource-groups/rg1/storage-provisions` → 409 `storage.module_disabled` (check the real paths in the files above).
  - `TestMirrorRoutesRefusedWhenModuleOff` table: `GET /api/portal/mirror/sources`, `GET /api/portal/storage-servers/s1/mirror`, `POST /api/portal/storage-servers/s1/mirror/cache-deletes`, `GET /api/portal/servers/a1/mirror` → storage off: 409 `storage.module_disabled`; storage on + mirror off: 409 `mirror.module_disabled`.
  - `TestStorageModuleGuardAfterAuth`: unauthenticated `GET /api/portal/storage-servers` with module off → 401, not 409.
  - `TestStorageModuleProbe`: `{storage:true, mirror stored true}` → `{"storage_enabled":true,"mirror_enabled":true}`; storage off + mirror stored true → `mirror_enabled:false`; works while off.
  - `TestSetServerRolesStorageModuleOff`: server `ai` → set `ai,storage` with module off → `ErrStorageModuleDisabled`; server `ai,storage` → set `ai,storage` (unchanged) and `ai` both succeed.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/portal/ -run 'ModuleOff|StorageModuleGuard|StorageModuleProbe|SetServerRolesStorageModule' -count=1` → FAIL.
- [ ] **Step 3: Implement.** Existing endpoint tests for storage/mirror routes need the modules on in their fixtures (reuse one helper).
- [ ] **Step 4: Run** Step 2 → PASS; full `go test ./... -count=1` in `gateway/backend` → PASS (run `go test ./internal/archtest/ -count=1` explicitly); lint.
- [ ] **Step 5: Commit** `feat(gateway): storage and mirror routes answer 409 while their module is off`

### Task 6: Portal UI

**Files:**
- Create: `gateway/frontend/src/api/storageModule.ts` (`fetchStorageModule(): Promise<{storage_enabled: boolean; mirror_enabled: boolean}>` on `GET /api/portal/storage/enabled`, same client helper the vendor probe in `api/vendorAccounts.ts:494` uses)
- Modify: `gateway/frontend/src/App.tsx` (state + refresh like `refreshVendorAccountsModule` :307-329, re-run after a settings save :472, pass into view ctx :444 and NavSidebar :581)
- Modify: `gateway/frontend/src/components/views.tsx` (`ViewGateCtx` :66 gets `storageEnabled: boolean; mirrorEnabled: boolean`; `storageServers` gate → `ctx.storageEnabled`; `mirror` gate → `ctx.systemAdminMode && ctx.mirrorEnabled`)
- Modify: `gateway/frontend/src/components/NavSidebar.tsx` (:53-59 prop plumbing)
- Modify: `gateway/frontend/src/components/SystemSettings.tsx` (new "Storage" panel after the vendor panel :576-625; pending :87, effective :184, PUT body :298)
- Modify: `gateway/frontend/src/components/ServerList.tsx` (row actions :1264-1330: `copyJobs` only with storage; `server-mirror` and `storage-mirror` only with mirror; `SERVER_ROLES` :316 offers `storage` only with storage on unless the server already holds it) — props `storageEnabled`, `mirrorEnabled` from the view
- Modify: `gateway/frontend/src/components/GroupsView.tsx` (storage column :91-156/:504/:1012 hidden while storage off; stored flag sent unchanged)
- Modify: `gateway/frontend/src/components/ResourceGroupsView.tsx` (storage provisions :304-310/:423/:502 hidden while off)
- Modify: `gateway/frontend/src/i18n.ts` (de ~:4756, en ~:9929; error labels next to the other `storage.*`/`mirror.*` codes)
- Modify: test fixtures listing all settings fields: `SystemSettings.test.tsx:66`, `ServerList.test.tsx:63`, `NetbirdSettings.test.tsx:58`, `App.test.tsx` (~:1175, ~:3235)
- Test: `SystemSettings.test.tsx`, `ServerList.test.tsx`, `App.test.tsx`, `views` test if one exists

**Interfaces:**
- Consumes: settings fields `storage_enabled`, `mirror_enabled`; probe from Task 5.
- Copy (de / en):
  - panel title: "Storage" / "Storage"
  - `storage_enabled` label: "Storage aktivieren" / "Enable storage"; note: "Storage-Server, Paketkatalog, Uploads, Hugging-Face-Import und Kopien auf AI-Server. Ausschalten pausiert die Funktion; gespeicherte Pakete und Einstellungen bleiben erhalten." / "Storage servers, package catalog, uploads, Hugging Face import and copies onto AI servers. Switching it off pauses the feature; stored packages and settings are kept."
  - `mirror_enabled` label: "Paket-Mirror aktivieren" / "Enable package mirror"; note: "Spiegelt Paketquellen (pip, npm, apt, OCI …) auf Storage-Servern für Offline-Installationen. Nur wirksam, solange Storage aktiv ist." / "Mirrors package sources (pip, npm, apt, OCI …) on storage servers for offline installs. Only takes effect while storage is enabled."
  - error labels: `storage.module_disabled` "Storage ist in den Systemeinstellungen ausgeschaltet." / "Storage is switched off in the system settings."; `mirror.module_disabled` "Der Paket-Mirror ist in den Systemeinstellungen ausgeschaltet." / "The package mirror is switched off in the system settings."; `storage.module_in_use` "Storage-Jobs laufen noch. Abbrechen oder abwarten, dann ausschalten." / "Storage jobs are still running. Cancel them or wait, then switch off."; `mirror.module_in_use` "Mirror-Vorabfüllungen oder Cache-Löschungen laufen noch. Abbrechen oder abwarten, dann ausschalten." / "Mirror prefill runs or cache deletes are still running. Cancel them or wait, then switch off."

- [ ] **Step 1: Write failing tests:**
  - SystemSettings: the mirror checkbox is disabled while the storage checkbox is unchecked and enabled after checking it; saving sends `storage_enabled: true, mirror_enabled: true`; a 409 `storage.module_in_use` shows the de label.
  - views/App: with probe `{storage_enabled:false}` no "Storage-Server" nav entry; with `{storage_enabled:true, mirror_enabled:false}` storage entry shown and no "Mirror" entry even in system admin mode; with both true and system admin mode both shown; a failing probe hides both.
  - ServerList: with storage off, an AI row has no "Kopien und Installationen" action and the role editor offers no `storage` option for an `ai` server but still shows it for an `ai,storage` server; with storage on + mirror off, no server-mirror and storage-mirror actions.
  - GroupsView / ResourceGroupsView: storage column / section absent while off, present while on.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/SystemSettings.test.tsx src/components/ServerList.test.tsx src/App.test.tsx` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `npm run test`, `npm run build`, `npm run lint`, `npm run format:check` → all pass.
- [ ] **Step 5: Commit** `feat(portal-ui): storage and mirror switches in the system settings gate their views`

### Task 7: Architecture docs

**Files:**
- Modify: `docs/architecture/09-architecture-decisions.md` (ADR-146: storage is a system-settings module, mirror its sub-switch; off pauses via the existing role/document paths; migration seeds on where in use; in-use refusal; alternatives UI-only hide and delete-on-off rejected)
- Modify: `docs/architecture/cross-cutting/config-env.md` (system settings rows for both keys; fix any "N system settings" count it states)
- Modify: `docs/architecture/cross-cutting/api-surface.md` (settings row ~:2337; probe row near the vendor probe ~:1865; error table ~:1990 four codes; gating note on the storage and mirror route tables ~:388-415)
- Modify: `docs/architecture/cross-cutting/storage-servers.md` (intro + a "Module switch" subsection: what off does, never deletes, in-use refusal, roles kept, probe; link ADR-146)
- Modify: `docs/architecture/cross-cutting/storage-mirror.md` (§2: contrast the gateway's `mirror_enabled` with the agent's `mirror_client`; §12 portal; §13 NetBird; §15 codes)
- Modify: the data-model doc listing migrations (grep `migration 136` / `136` in `docs/architecture`) for migration 137
- Modify: `docs/architecture/cross-cutting/security-auth-rbac.md` only if it lists module flags (grep `vendor_accounts_enabled`)

- [ ] **Step 1:** Write the edits; every claim matches the code from Tasks 1–6 (names, codes, paths).
- [ ] **Step 2: Run** `scripts/check-docs.sh` → passes.
- [ ] **Step 3: Commit** `docs: storage and mirror module switches`
