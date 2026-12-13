# Storage as a system-settings module, mirror as its sub-switch — design

Status: approved by the user on 2026-12-13 (variant "the migration turns on what is already in use"; "leg los"). Calls marked **(call)** are the implementer-of-design's decisions, listed back to the user.

## Intent

Storage (storage servers, catalog, uploads, Hugging Face import, copies onto AI servers, install ledger and installed packages) becomes a module that an administrator switches on in the system settings, like the vendor accounts module. The storage mirror is a sub-switch that only takes effect while storage is on. With storage on and mirror off there is storage for binaries and models but no mirror. With storage off there is no storage (and no mirror).

Why: an installation that does not use storage should not show it; a storage installation that does not want package mirroring should not show or run it.

## Goals

- Two system settings: `storage_enabled` (master) and `mirror_enabled` (sub). Effective mirror = `storage_enabled AND mirror_enabled`.
- Off means **off, not hidden**: the portal hides the surfaces, the portal API refuses them, and the agents stop being given the work (no storage/target/mirror parts in their transfer documents, no NetBird policies for them).
- Off is a **pause**, never a deletion: catalogs, packages on disk, installed packages, mirror sources, profiles, caches, provisions, group rights and server roles stay stored; switching on again restores everything.
- Existing installations keep working across the upgrade: migration 137 seeds `storage_enabled=true` when a server already has the `storage` role, and `mirror_enabled=true` when a mirror source already exists (both `on conflict do nothing`). A new installation starts with both off.

## Non-goals

- No agent change (the agent already handles a document without storage, target or mirror parts; see behaviour below). No new agent feature or version.
- No change to the agent's local hard switches (`mirror_allow_internet`, `mirror_client`).
- No per-server or per-group module switches.

## Approaches considered

1. **UI-only hide** — hide nav and sections, leave APIs and agents running. Rejected: "off" would still run mirrors and copies; the user said with mirror off "there is no mirror".
2. **Pause through the existing paths (chosen)** — settings like `vendor_accounts_enabled`/`vendor_account_sharing_enabled`: portal guards answer 409, the transfer document drops the parts, NetBird policy families reconcile to nothing, the portal hides everything. Reuses the established module pattern and the agent's existing handling of role removal.
3. **Delete/disable data on switch-off** — rejected: destructive, surprising, and the user asked for a switch.

## Behaviour

### Settings
- `storage_enabled` (bool, default **off**, opt-in) and `mirror_enabled` (bool, default **off**). Absent/blank/unparseable reads off, like the vendor master flag.
- Both appear in `GET/PUT /api/system/settings` (PUT fields are pointers; nil keeps the stored value). The mirror switch is writable while storage is off but has no effect then **(call: same as the vendor sharing sub-switch)**; the portal shows the mirror checkbox disabled while the storage checkbox is off.
- **Switching off is refused while work would be cut** **(call)**: a PUT that turns `storage_enabled` from on to off answers `409 storage.module_in_use` while any storage job (upload, HF import, package delete, copy, installed-package delete) is queued or running; a PUT that turns effective mirror off (either switch) answers `409 mirror.module_in_use` while a prefill run is queued or running. Same reason as the existing `server.role_in_use`: those jobs would drop out of the agents' documents at once and fail only on their timeouts. The message tells the operator to cancel or wait.
- A probe `GET /api/portal/storage/enabled` (any `gateway:use` caller, answers while off) returns `{storage_enabled, mirror_enabled}` with `mirror_enabled` the **effective** value, read fresh — like `GET /api/portal/vendor-accounts/enabled` **(call: path)**.

### Portal API (gateway/backend)
- Every storage portal endpoint (the `/api/portal/storage-servers` list and item subtree, `/api/portal/storage-jobs/…`, `/api/portal/servers/{id}/storage-jobs`, `/api/portal/servers/{id}/installed-packages`, resource-group `storage-provisions`) answers `409 storage.module_disabled` while storage is off.
- Every mirror endpoint (`/api/portal/mirror/…`, `/api/portal/storage-servers/{id}/mirror…`, `/api/portal/servers/{id}/mirror…`) answers `409 storage.module_disabled` while storage is off (master first) and `409 mirror.module_disabled` while storage is on and mirror off.
- Server roles: adding the `storage` role while storage is off answers `409 storage.module_disabled`; existing storage roles are kept and removing one stays allowed (its existing rules apply) **(call)**.
- Group co-manager right `can_manage_storage_servers` and resource-group storage provisions: values are kept; writes of the storage provisions answer 409 while off; the group editor keeps accepting the stored flag unchanged **(call: no 409 on group writes, the column is just hidden in the UI)**.
- Agent-facing ingest (transfer reports, capability/inventory telemetry) keeps accepting input while off (harmless, keeps state current for switching back on).

### Transfer documents
- Storage off: a document carries no `storage`, no `target` and no `mirror` part — exactly what a server without the storage role and without the target/mirror-client features gets today. Storage on, mirror off: the `storage` part carries no `mirror` serve section, and AI servers' documents carry no client `mirror` part.
- Safety: an empty storage section makes the agent drop the staging of every job — the in-use refusal above guarantees no job is active when the parts disappear.
- **A settings read error never produces a reduced document** **(call)**: building a document whose module flags cannot be read fails the build (the agent gets the existing "not ready, retry" answer), so a transient store error cannot strip parts.
- On every switch flip the gateway republishes the documents of all servers with the storage role and of AI servers with a target or mirror-client section, and reconciles the NetBird storage and mirror policy families.
- The document path reads the flags through a short-TTL cache (like the vendor sharing flags, 5 s), dropped on every settings write.

### Agent behaviour this relies on (existing, documented)
- Without a client mirror section, the AI server's forwarder stops, the agent-owned package-manager files are removed and the environment is cleared (storage-mirror §6).
- Without a mirror serve section, the storage server serves no source; sources that leave keep their store entries until a cache delete (`server-agent/internal/mirror/serve/service.go` `Apply`, verified 2026-12-13).
- Without a storage section, no upload, import, list or delete runs; the catalog and packages on disk are untouched — only the staging of jobs that left the document is removed (`internal/storage/server.go` `Apply`, verified). Without a target section, copy and installed-delete jobs are cancelled and their staging removed; installed packages stay (`internal/install/lifecycle.go` `Apply`, verified). The in-use refusal guarantees no such job is active at the flip.

### NetBird
- Storage off: the storage policy family's desired rules are empty, so its managed policies are removed; mirror off (effective): the mirror family's likewise. Switching on restores them via the same reconcile.

### Background work
- The storage sweeper keeps running (with no active jobs it does nothing). Mirror prefill reconcile does nothing while mirror is effectively off.

### Portal UI (gateway/frontend)
- System settings: a "Storage" panel with the `storage_enabled` checkbox and, nested under it, the `mirror_enabled` checkbox (disabled while storage is unchecked), each with a note; German and English.
- Nav: "Storage-Server" only when storage is on; "Mirror" only for system admins when effective mirror is on. Gates go through `ViewGateCtx` so nav and content cannot diverge.
- AI server rows: "Kopien und Installationen" only when storage is on; the server-mirror action only when effective mirror is on. Storage server rows: the mirror action only when effective mirror is on.
- Role editor: the `storage` role option is offered only when storage is on (an existing storage role still shows).
- Groups: the `can_manage_storage_servers` column hidden while storage is off. Resource groups: the "Storage-Zugriff" section hidden while off.
- App state: the probe is read on login and after a system settings save (like `refreshVendorAccountsModule`); a failed read hides the surfaces.
- Error labels for `storage.module_disabled`, `mirror.module_disabled`, `storage.module_in_use`, `mirror.module_in_use`.

### Docs
- New ADR (next free number), config-env system-settings rows, api-surface (settings row, probe row, error codes, the storage and mirror route tables' gating note), storage-servers (intro, §1 roles, §6 portal, a "module switch" subsection), storage-mirror (§2 contrast with the new gateway switch, §12 portal, §13 NetBird, §15 codes), data-model (migration 137), security-auth-rbac if it lists module flags.

## What is left to the builder
- Exact file layout (e.g. a `service_storage_module.go` with keys, parsers, accessors, guards, cache).
- Where each guard is placed (service method vs. handler) as long as every listed endpoint is covered and the master error wins.
- Test layout; one table test per guard family is fine.
