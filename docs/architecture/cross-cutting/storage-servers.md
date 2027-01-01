# Storage Servers: Roles, Rights, Catalog, Transfers, Installed Packages and Disk Telemetry

A server can carry the role `storage` beside (or instead of) `ai`, the management
right for it is separate from the right to manage AI servers, a resource group can
grant storage access independently of routing, and the ServerAgent reports the
volumes behind its storage and install directories. On top of that the gateway
keeps a **catalog** of the packages (binaries and models) on each storage server and
the agent of a storage server stores them: files arrive through a **chunked browser
upload** or a **Hugging Face import**, both driven by a per-agent **transfer
document** that the agent reports against. A package can then be **copied from a
storage server onto AI servers** ([§16](#16-copy-jobs)): the target pulls it under a
per-job secret, verifies it against the gateway's catalog and installs it into its
install directory. The target records every install in its **install ledger**
([§17](#17-the-install-ledger)); with the agent-local opt-in
`runtime_allow_installed_binaries` an installed binary may run without an allowlist
entry, bound to the ledger's hashes of its whole package and re-verified before every
start ([§18](#18-installed-binaries-the-local-opt-in)), and the AI server's managers see
the installed packages and can delete them through the ledger
([§19](#19-installed-packages-and-their-deletion)). A binary package may also be an **install
package** ([§20](#20-install-packages-descriptor-scripts-and-snapshots)): an `op-package.json` descriptor names its platform, an optional `sh`
install script and the entry points that may start. Under a second agent-local opt-in,
`install_allow_scripts`, the target runs the script at the package's final path, seals the
resulting tree read-only and records a snapshot of it, natively on Linux and macOS or inside a
WSL distro of a Windows agent through a stateless helper (the Linux agent binary); the start
check runs off the runtime's event loop. A storage server with a mirror directory also serves
**package indexes, Hugging Face repositories, plain file downloads, apt archives, OCI
registries, npm registries, Maven repositories and conda channels** to the AI servers as a pull-through cache, reached through a
local forwarder on each AI server: the [Storage Mirror](storage-mirror.md) chapter describes it
([§24](#24-storage-mirror)).

The whole area is a **module**: an administrator switches `storage_enabled` on in the system
settings, and the mirror is a sub-switch (`mirror_enabled`) that takes effect only while storage
is on. Both are off on a new installation. Off is a pause, never a deletion: the portal hides the
surfaces, its API refuses them, and the agents are no longer given the work, but every stored
catalog, package, role and right stays ([§25](#25-the-module-switch)).

Decision records: [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)
(roles and the infrastructure rule),
[ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)
(storage-access provisions),
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(jobs are desired state, results are reported upward),
[ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)
(upload bytes stream through the gateway and are never stored there),
[ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)
(the copy target pulls, verifies against the catalog and renames atomically) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger)
(storage copy reachability is a gateway-managed NetBird family with a 24 h linger) and
[ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)
(installed binaries run only under the agent-local opt-in, bound to the ledger hashes of
the whole package and re-verified before every start) and
[ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)
(install packages run an `sh` script at the final path under a local opt-in, are sealed and
snapshotted, and are verified off the event loop; WSL targets use the Linux agent binary as a
stateless helper) and
[ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)
(the storage mirror, [Storage Mirror](storage-mirror.md)) and
[ADR-146](../09-architecture-decisions.md#adr-146--storage-is-a-system-settings-module-and-the-mirror-its-sub-switch-off-pauses-through-the-existing-role-and-document-paths-and-is-refused-while-work-is-running)
(storage is a system-settings module and the mirror its sub-switch).

## Intent, guarantees and the approaches taken

Before the feature every model file and every model-server binary was put onto each AI
server by hand; a runtime spec only referenced a path. Storage servers hold binaries and
models in one managed place, an operator fills them from the portal (upload, or a Hugging
Face download) and copies packages onto the AI servers they manage, the copy running
directly between the two agents with live progress in the portal.

The overriding requirement is that **nobody can put anything onto an AI server** except an
authorized operator, only a catalogued package, only into directories the AI server itself
allows, and protected against manipulation by checksums. The design therefore treats these
as failures even if everything else works:

- any path by which the gateway alone, without an agent-local opt-in on the AI server, can
  make a new binary executable there ([§18](#18-installed-binaries-the-local-opt-in)), or make an
  install script run there ([§20](#20-install-packages-descriptor-scripts-and-snapshots));
- an install script running as root, natively or in WSL;
- any write by the target agent outside its locally configured install directories, or at a
  path chosen by the gateway or the storage server ([§16.4](#164-the-target-pulls-verifies-and-installs));
- a file becoming visible at its final path before its hash was verified;
- model bytes flowing through the gateway on the copy path;
- a Hugging Face token stored in the gateway ([§11](#11-hugging-face-import)).

**Not in scope:** discovering files an operator placed into a storage directory by hand
(only uploaded or imported packages are catalogued), copying between AI servers or back to a
storage server, replicating packages between storage servers, the package mirror itself (a
chapter of its own, [Storage Mirror](storage-mirror.md); install scripts receive its
environment, [§20](#20-install-packages-descriptor-scripts-and-snapshots)), native Windows install scripts, updating or re-running a script in
place (a new version is a new package), sources other than Hugging Face, and wiring installed packages into runtime specs automatically: there is no
`${MODELS_DIR}` placeholder (the placeholder rules pass such a token through literally), the
portal shows the absolute installed path to paste instead ([§19](#19-installed-packages-and-their-deletion)).

| Question | Chosen | Rejected, and why |
|---|---|---|
| How a storage server exists | A **role** on the existing `ai_servers` row ([§1](#1-server-roles), [ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)): enrollment, NetBird peers and policies, certificates, resource groups and telemetry are reused, and one host can do both jobs | A separate `storage_servers` entity: every one of those would have been duplicated or generalized, and a host doing both jobs would need two enrollments |
| Transport of a copy | The **target pulls** from a listener on the storage agent ([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)): an AI server opens no new port and takes only what a gateway job asked for | Storage pushes (a listener on every AI server); a relay through the gateway (bandwidth, and the gateway is not on the data path); external object storage (upload, import and telemetry must live in the agent) |
| Multi-file packages | **Models as individual files, binaries as one archive** (`zip` or `tar.gz`) unpacked on the AI server ([§7](#7-the-storage-catalog)) | Packing 100+ GB of model files: too slow, and double disk space |
| Making a copied binary runnable | **A local opt-in on the AI server** bound to the ledger hashes ([§18](#18-installed-binaries-the-local-opt-in), [ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)) | Only a hand-edited allowlist (safe, but a copy is never enough on its own; it stays the behaviour with the opt-in off); the gateway marking binaries allowed (breaks [ADR-024](../09-architecture-decisions.md#adr-024--managed-runtime-the-gateway-specifies-the-launch-the-ai-server-permits-it)) |
| Python-environment engines (vLLM, SGLang) | **A descriptor and an `sh` install script inside the archive**, run at the final path under the local opt-in `install_allow_scripts`, the result sealed and snapshotted ([§20](#20-install-packages-descriptor-scripts-and-snapshots), [ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)); in WSL through the Linux agent binary as a stateless helper | Shell commands through `wsl.exe` (a second, drifting implementation of the archive and tree checks); a separate agent inside the distro (two servers sharing GPUs unknowingly); running the script in staging (a venv bakes its own path in) |
| How the gateway asks agents for work | **Desired-state entries** of a per-agent document, results reported upward ([§8](#8-the-transfer-document-and-reports), [ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)) | One-shot commands over the WebSocket: a lost frame loses the command |

The whole feature ships behind named feature flags ([Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)):
an older agent declares none of them and is delivered nothing, so it is byte-identical on the
wire and the portal hides what it cannot do. `storage_versions` (agent 0.34.0) gates the packages
that carry a version, a variant or a platform at paths of their own
([ADR-152](../09-architecture-decisions.md#adr-152--packages-carry-version-variant-and-platform-set-fields-add-path-segments-that-never-nest)):
a copy of one onto an agent without it is `copy.agent_too_old`, and a legacy package stays
deliverable to every agent exactly as before. `storage_content_store` (agent 0.34.0) states that
the storage server keeps byte-identical files once, in a content store of hard links
([§7](#7-the-storage-catalog), [ADR-153](../09-architecture-decisions.md#adr-153--storage-servers-keep-a-per-volume-content-store-of-hard-links)),
and gates the extract into a shared package ([§7.2](#72-compare-and-extract)). `storage_shared_packages` (agent 0.34.0) gates shared
packages and their dependants on a copy target ([§7.1](#71-shared-packages),
[§16.4](#164-the-target-pulls-verifies-and-installs)). `storage_images` (agent 0.43.0) gates the package
kind `image` on a storage server: the gateway sends an image upload only to an agent declaring it
([Workload Images](workload-images.md)). `workload_images` (agent 0.43.0) gates image copies onto a
workload server: a copy of an image package goes only to an agent declaring it, else
`copy.agent_too_old`, and only through the Workload images rollout
([Workload Images §8](workload-images.md#8-rollout-to-workload-servers)). The security model as a whole is summarized in
[Security: storage servers, threats and defences](security-auth-rbac.md#storage-servers-threats-and-defences).

## 1. Server roles

`ai_servers.roles` ([migration 126](../reference/data-model.md#4-migration-history-177-migrations))
is a comma-joined list in canonical order, `text not null default 'ai'`. The
vocabulary is exactly `ai` and `storage`; a server carries at least one. Every
row that existed before the migration reads back as `ai` only, so an AI-only
installation behaves exactly as before.

| Writer | Effect |
|---|---|
| `CreateAIServer` (`POST /api/portal/servers`, optional `roles`) | Sets the roles at creation; absent means `ai`. |
| `UpdateServerRoles` (`PUT /api/portal/servers/{id}/roles`) | The only later writer. The full-row `UpdateAIServer` never writes `roles`, so an unrelated edit cannot change them. |

`PUT .../roles` takes `{"roles":[...]}` and answers the server DTO.
Removing a role that is still in use is refused with `409 server.role_in_use`:
`ai` while the server still has applications, `storage` while the server is the
source of a queued or running storage job (an upload, import or package delete, or
a copy it serves), because those jobs would drop out of its agent's transfer
document at once and fail only on their timeouts. An empty list is `400 server.roles_empty`, a name
outside the vocabulary `400 server.role_unknown`. A server whose roles are
`storage` only is not an AI server: the AI listing, routing and application
surfaces do not offer it, and `GET /api/portal/storage-servers` lists the
storage-role servers the caller manages on the storage side.

While the storage module is off ([§25](#25-the-module-switch)) a server cannot be created with
the `storage` role and the role cannot be added to a server (`409 storage.module_disabled`).
A server that already holds it keeps it, and removing it stays allowed.

## 2. Rights

Two co-manager flags exist side by side on `user_group_managers`
(`can_manage_servers` for the `ai` role, `can_manage_storage_servers` for the
`storage` role). Neither grants the other. The new flag defaults **off**, unlike
the older ones, also for the memory directory and the portal's default
permission set: a new write right is granted explicitly. Owners of the group
hold it implicitly, like the other flags
([Security §12](security-auth-rbac.md#12-delegated--resource-scoped-authorization)).

The gates live in `internal/portal/service_server_access.go`. System scope and
`server_owners` always pass every gate.

| Gate | Passes when | Otherwise |
|---|---|---|
| `authorizeServer` | the server carries `ai` and the caller holds the AI side | 404 `ErrServerNotFound` |
| `authorizeStorageServer` | the server carries `storage` and the caller holds the storage side | 404 |
| `authorizeServerView` | the caller holds the side of **any** role the server carries | 404 |
| `authorizeServerInfra` | the caller holds the right of **every** role the server carries | 404 when none is held (no existence leak); 403 `server.role_right_missing` when some are held |

Server infrastructure uses `authorizeServerInfra`: update, admin-group links,
delete, energy configuration, agent-token generate/revoke, the NetBird key, the
certificate and HTTPS-switch overrides, resource-group membership, and role
changes. A caller who can see a dual-role server through one right but lacks the
other gets the 403, because a dual-role server's infrastructure is shared by
both roles. For an `ai`-only server every gate reduces to what it was before.

The server-admin-group candidates route
(`GET /api/portal/server-admin-group-candidates`) takes an optional `roles`
query (`ai,storage`): the offered groups are those where the caller holds the
right of every named role. A name outside the vocabulary is
`400 server.role_unknown`.

**Catalog view versus manage.** The package catalog of a storage server has two
audiences, decided in `internal/portal/service_storage_catalog.go`:

| Gate | Passes when | Otherwise |
|---|---|---|
| `authorizeStorageCatalog` (read) | the caller passes `authorizeStorageServer`, **or** reaches the server through a storage-access provision (`StorageVisibleServerIDs`: the servers they manage plus the storage servers of resource groups whose storage provisions name them) | 404 |
| `authorizeStorageManage` (write) | the read gate passes **and** the caller holds the storage right | 403 `storage.manage_forbidden` for a viewer, 404 for a stranger |

A viewer reads `GET .../packages` (the same catalog; `can_manage` is `false` and
`hf_token_configured` is hidden). Everything else is behind the manage gate: the
job list, deleting a package, creating and relaying an upload, the Hugging Face
listing and import routes, and cancelling a job. `GET /api/portal/storage-servers`
still lists the servers the caller **manages**; a viewer reaches a catalog by its
server id.

## 3. Storage-access provisions

`resource_group_storage_provisions` (migration 126) holds the same
`(resource_group_id, target_kind, target_id)` shape as the routing provisions,
in its own table, with cascade on the resource group.

- `GET /api/portal/resource-groups/{id}/storage-provisions` lists the targets
  (same gate and body as `/provisions`).
- `PUT /api/portal/resource-groups/{id}/storage-provisions` replaces the set.
  The caller must manage the resource group **and** pass
  `authorizeStorageServer` on at least one storage-role server in it; otherwise
  `403 resource_group.storage_provision_forbidden`. System scope bypasses the
  second check. Targets are validated against the caller's visible landscape
  before anything is written.

The two sets never imply each other: a routing provision grants routing and no
storage access, a storage provision grants storage access and no routing. A
storage server that is in no resource group is visible only to its managers,
whatever `resource_provisioning_enforce` says. The set is recorded and editable,
and the one thing that consumes it is the read gate of the catalog
([§2](#2-rights)); nothing consumes it to authorize a transfer.

## 4. Agent directories

The ServerAgent (0.28.0, features `disk_telemetry`, `storage_role`, `storage_target` and
`runtime_installed_binaries`; 0.29.0 adds `install_scripts` and `install_wsl_targets`,
[§20](#20-install-packages-descriptor-scripts-and-snapshots), [Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation))
takes four optional absolute directories:

| Config key | Env | Kind on the wire |
|---|---|---|
| `storage_binaries_dir` | `OP_AGENT_STORAGE_BINARIES_DIR` | `storage_binaries` |
| `storage_models_dir` | `OP_AGENT_STORAGE_MODELS_DIR` | `storage_models` |
| `install_binaries_dir` | `OP_AGENT_INSTALL_BINARIES_DIR` | `install_binaries` |
| `install_models_dir` | `OP_AGENT_INSTALL_MODELS_DIR` | `install_models` |

They resolve from the file and the environment only; there is no flag form, and
a relative path is a startup error. All four drive disk telemetry. The two
`storage_*` directories also switch on the **storage role** of the agent
(`storage.New` in `server-agent/internal/storage`): with either one set the agent
opens it, keeps the packages in it and starts the listener
([§9](#9-the-storage-listener)). Inside it the agent creates `.catalog` (the manifests) and
`.staging` (work in progress) at start, and `.blobs` (the content store) with the first file it
links; after the start it adopts the packages already there into the content store in the
background ([§7](#7-the-storage-catalog)). The two `install_*` directories switch on the
**copy-target role** (`install.New` in `server-agent/internal/install`): with either
one set the agent opens it (`<dir>/.staging` is created inside) and installs the
packages that copy jobs pull onto it ([§16](#16-copy-jobs)), recording each in its install
ledger ([§17](#17-the-install-ledger)). Every 0.28.0 agent declares `storage_target` and
`runtime_installed_binaries` (features are static); whether the role is configured travels in
the `install` block of its telemetry sample,
`{binaries_dir, models_dir, max_concurrent_transfers, allow_installed_binaries, platform?,
allow_scripts?, targets?}`, which the gateway validates (concurrency 1 to 16, else the block is
ignored; an unknown platform is cleared, and a malformed `targets` list, more than 9 rows, not
exactly one `native` row, a repeated target, a bad distro name, platform or helper status, is
dropped while the rest of the block is kept) and keeps in `server_transfer_capabilities.install_json`. `allow_installed_binaries` is the
**effective** opt-in of [§18](#18-installed-binaries-the-local-opt-in)
(`runtime_allow_installed_binaries` on **and** an install binaries directory configured); the
portal only shows it. A 0.29.0 agent adds the host's package `platform` (`linux-x86_64`,
`linux-aarch64`, `darwin-arm64` or `windows-x86_64`, absent on any other host), the effective
script opt-in `allow_scripts` (`install_allow_scripts` on, an install binaries directory
configured, the agent not running as uid 0, never on Windows) and `targets`: `{target:"native",
platform}` first, then one row per WSL install root ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).
A 0.43.0 agent adds `images_dir: true` while a workload image root is open, the target of image
copies ([Workload Images §9](workload-images.md#9-the-copy-on-the-workload-server)); the installer
then runs even without an install directory. If either
role fails to start the agent logs it and carries on with its other roles.

**Storage and install directories must not overlap.** Both roles keep per-job
staging under `<dir>/.staging`, and each role's first-document sweep removes every
staging entry that is not one of its own jobs. `config.Validate` therefore refuses a
storage directory that is equal to, or nested in (or around), an install directory,
compared after cleaning and case-insensitively on Windows and macOS; so do two
directories of one role that are strictly nested (equal ones are fine). An operator who
wants both roles on one disk uses two sibling directories. A violation is a startup
error. When both roles run, they share one space tracker (`diskspace.Reservations`), so
neither overcommits a volume the other writes to.

Six more keys configure the role. They too resolve from the file and the
environment only (no flag form):

| Config key | Env | Meaning | Default |
|---|---|---|---|
| `storage_listen` | `OP_AGENT_STORAGE_LISTEN` | Bind host of the storage listener | empty, see below |
| `storage_listen_port` | `OP_AGENT_STORAGE_LISTEN_PORT` | Its TCP port, 1 to 65535 | `8700` |
| `storage_hf_token_env` | `OP_AGENT_STORAGE_HF_TOKEN_ENV` | The **name** of the environment variable that holds the Hugging Face token (`[A-Za-z_][A-Za-z0-9_]*`); the token itself is never configured | unset |
| `storage_hf_endpoint` | `OP_AGENT_STORAGE_HF_ENDPOINT` | Hugging Face base URL: absolute `http(s)`, no credentials, query or fragment | `https://huggingface.co` |
| `storage_github_token_env` | `OP_AGENT_STORAGE_GITHUB_TOKEN_ENV` | The **name** of the environment variable that holds the optional GitHub token ([§11.1](#111-github-releases); `[A-Za-z_][A-Za-z0-9_]*`); the token itself is never configured, and without it GitHub is used unauthenticated | unset |
| `storage_max_concurrent_transfers` | `OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS` | Hugging Face and GitHub imports and served copies counted at the source, and copies pulled at a target, at once; 1 to 16 | `2` |
| `storage_max_transfer_mbps` | `OP_AGENT_STORAGE_MAX_TRANSFER_MBPS` | Aggregate rate cap in Mbit/s, `0` = unlimited | `0` |

An explicit `0` for the port or the concurrency is a startup error.
`storage_max_concurrent_transfers` is also the copy-target role's own cap of copies
it pulls at once (the installer runs no more, and reports the surplus as `queued`),
reported in the `install` block. `storage_max_transfer_mbps` is a cap on the transfers
the storage server **serves**, the copies of [§16](#16-copy-jobs): one token bucket
shared by every served copy response (burst 1 MiB, writes paced in 64 KiB steps) holds
their sum to `mbps * 125 000` bytes per second. It limits neither uploads nor Hugging
Face imports.

**The copy-target role has one more key**, on its runtime side:
`runtime_allow_installed_binaries` / `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES` (bool, file
or environment only, no flag form, default `false`) lets an installed binary start without a
`runtime_allowed_binaries` entry, under the conditions of [§18](#18-installed-binaries-the-local-opt-in).
It takes effect only together with `install_binaries_dir`. The **install ledger path** is not
a setting: it is derived from `runtime_cache` ([§17](#17-the-install-ledger)).

**Install packages add four keys** (0.29.0, file or environment only, no flag form; any
violation is a startup error that names the setting), described in [§20](#20-install-packages-descriptor-scripts-and-snapshots):

| Config key | Env | Meaning | Default |
|---|---|---|---|
| `install_allow_scripts` | `OP_AGENT_INSTALL_ALLOW_SCRIPTS` | The opt-in for install scripts, natively and in WSL | `false` |
| `install_script_timeout` | `OP_AGENT_INSTALL_SCRIPT_TIMEOUT` | Upper bound of one script's run, `1m` to `24h` | `2h` |
| `install_wsl_roots` | `OP_AGENT_INSTALL_WSL_ROOTS` | Install roots inside WSL distros, `wsl://<distro>/<absolute clean path>` (not `/`), at most one per distro (compared case-insensitively) | none |
| `install_wsl_helpers` | `OP_AGENT_INSTALL_WSL_HELPERS` | The helper binary per root's distro, same form, exactly one per root and none without one | none |

A WSL root needs `runtime_wsl_exe`, a `runtime_wsl_user` other than root and `install_binaries_dir`
or `install_models_dir` (WSL copies stage natively).

The **bind host is resolved once, when the agent starts.** An explicit
`storage_listen` wins; when it is empty and a `cert_dir` is configured the agent
derives the host the way the runtime router does (the gateway-issued leaf's own
identity, [Agent runtime §4.6](agent-runtime-manager.md#46-the-bind-host-is-operator-controlled)); with neither it binds
all interfaces and logs a startup warning. A changed network interface or leaf
therefore needs an agent restart. A failed bind is not fatal: the agent reports
`listening: false` and the rescan loop retries the bind every 5 minutes.

The agent reports its role state in the telemetry sample's `storage` block:
`{binaries_dir, models_dir, listen_port, listening, tls, hf_token_configured,
max_concurrent_transfers, max_transfer_mbps}`, booleans for the directories (never
the paths) and for whether the token variable is set. The gateway ignores a block
whose port is outside 1 to 65535, whose concurrency is outside 1 to 16 or whose
cap is negative, stores a valid one in `server_transfer_capabilities.storage_json`
and derives the **storage status** the portal shows from it. A role is
**effective** when the agent declared `storage_role`, reported capabilities and has
at least one storage directory. The token lives only on the storage server: the
portal shows "token configured" yes or no, never a value, and hides even that from
a viewer.

## 5. Disk telemetry

Each telemetry sample may carry `disks[]`, one entry per volume:
`{volume, dirs, total_bytes, free_bytes, read_bytes?, write_bytes?}`. `dirs`
lists the kinds (never the paths) that live on the volume, `volume` is the
mount point or drive.

The kinds are the four of [§4](#4-agent-directories), `storage_mirror`, `storage_areas`, and
since agent 0.43.0 `workload_images` (a workload server's image root, `workload_image_dir`) and
`docker_root` (Docker's data root as the daemon's `/info` names it, reported only when the agent
can read it as a directory). The gateway reads `workload_images` for the space verdict of an image
rollout ([Workload Images §8](workload-images.md#8-rollout-to-workload-servers)). Known limitation:
with Docker Desktop for Linux the daemon's data root is a path inside its VM, so a host directory of
the same name makes `docker_root` name the wrong disk.

Agent side:

- Directories on one volume are merged into one entry. A directory belongs to
  the partition with the longest mount point that contains it
  (`diskspace.LongestMountPoint`, also the volume key of the space
  reservations). On Windows the comparison ignores case, accepts either
  separator and takes a bare drive as gopsutil reports it (`C:`) as the drive
  root. Go's `filepath.Clean("C:")` is the drive-relative `C:.`, which
  contains no absolute path, so the match uses plain string rules
  (`LongestMountPointFor`) that are tested with Windows inputs on every host.
- The mount table is the whole table (`diskspace.Partitions`, gopsutil with
  `all = true`), not gopsutil's physical-only view. On Linux that view drops
  every `nodev` filesystem (overlay, tmpfs, NFS, CIFS, FUSE) and every bind
  mount. A container's overlay root and its volumes (binds) then went
  unresolved, and a directory on a tmpfs, network or bind mount on a host
  was attributed to the block-device mount beneath it, for telemetry and for
  the space reservations alike. Pseudo filesystems in the table (`/proc`,
  `/sys`) are harmless: no configured directory lies beneath them.
- I/O counters (read/write) belong only to a block device: a partition whose
  device is not under `/dev/` (or a drive on Windows) carries none, so an NFS
  or CIFS source such as `nas:/export/sda` never borrows the counters of a
  local disk with the same base name.
- A directory whose volume cannot be resolved is reported as
  `volume = "unresolved:<kind>"`, one entry per kind, without I/O counters (read/write). The
  portal shows it as unknown rather than guessing.
- A failing or hung directory is skipped: each call is bounded by the collect
  timeout, so one stalled mount cannot delay the sample.

Gateway ingest (`internal/gateway/agent_ingest.go`) sanitizes the list before it
is stored in `server_telemetry_samples.disks_json`
([migration 127](../reference/data-model.md#4-migration-history-177-migrations),
default `'[]'`, so older rows read as no disks): entries with `free > total`,
`total == 0`, an empty volume or no known kind are dropped; unknown kinds are
stripped from `dirs`; a duplicate volume keeps its first entry; at most 16
entries are kept. The performance history and live view expose them as `disks`
([Telemetry §8.2.9](telemetry-usage-observability.md#829-disk-telemetry)).

## 6. Portal

- A **Speicher** panel in the performance section of a server shows capacity,
  free space and I/O per volume.
- The **Storage-Server** section at `/storage-servers` lists the servers from
  `GET /api/portal/storage-servers`; the AI server list no longer shows
  storage-only servers. A storage server opens into two sections:
  - `StorageCatalogSection` shows the status of the role, the packages (state,
    kind, size, source) and the actions of a manager: upload, Hugging Face import
    and delete. It reloads every 2 s while any package is ingesting or deleting.
  - `StorageJobsSection` shows the active jobs with live progress (phase, bytes,
    rate, ETA, current file) and a cancel action, polled every second while a job
    is active (backing off to 5 s on failures), and the history below it, which
    can be extended.
- `StorageUploadDialog` and the engine in `api/storageUpload.ts` send a package
  chunk by chunk ([§10](#10-chunked-uploads)); `HFImportDialog` requests a
  listing, polls it once a second for at most a minute and imports the chosen
  files ([§11](#11-hugging-face-import)).
- An AI server's row action **Kopien und Installationen** ("Copies and installations") opens
  one sub-view with `InstalledPackagesSection` above the server-scope `StorageJobsSection` (the
  copy jobs onto the server, [§16.5](#165-outcomes-cancel-and-progress)). The installed
  packages ([§19](#19-installed-packages-and-their-deletion)) are listed with kind, category,
  name, version, size, install time and the **absolute installed path** with a copy button (to
  paste into a runtime spec), a delete action behind a confirmation that names the package and
  states that only files the agent installed are removed, and the state of a running or failed
  delete inline (`install.package_in_use` stays visible until the next delete). For an agent that
  declares `installed_verify` each row also has a **Verify** action (no confirmation: it changes
  nothing on disk) and shows the newest verify inline: running, "verified: unchanged" with when
  it finished, cancelled, or a mismatch naming the differing path relative to the package root
  ([§19](#19-installed-packages-and-their-deletion)); the list is polled while a verify runs,
  and Delete is unavailable meanwhile. A warning banner
  says that installed binaries run only once `runtime_allow_installed_binaries` is enabled on
  the agent, shown while the agent supports installed packages but reports the opt-in off; an
  agent that does not declare `runtime_installed_binaries` and `storage_target` gets a note
  that it is too old instead. The view also shows the free space of the volumes holding the
  install directories (from the performance history). It polls once a second while a delete is
  active and until the deleted row leaves the next inventory (at most 120 polls).
- The **Kopieren** dialog labels `copy.already_present` ("bereits vorhanden") and
  `copy.collision` per target ([§16.1](#161-creating-copies)). It lists one row per AI server and
  copy target, a WSL target labelled `<server> · WSL <distro>`, shows the platform warning, the
  refusal reason and, for a stopped distro whose helper was ok at its last run, that the copy
  starts it, and posts `targets` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).
- The catalog shows a binary's platform (or unknown), a script badge, the entry points and the
  `network` flag. The job lists label the `scripting` phase and a copy's WSL target and show a scripted copy's log to those who
  manage its target, in a collapsible block as plain text with terminal escape sequences
  stripped. The installed packages show their target and, when the witness says the state
  changed, a **State changed** marker whose tooltip names the verification class, since when it
  holds and whether the snapshot digest differs from the install's.
- The co-manager editor offers **Storage-Server verwalten**
  (`can_manage_storage_servers`).
- The resource-group provision editor has a **Storage-Zugriff** entry that reads
  and writes the storage provisions.
- All of this follows the module switch ([§25](#25-the-module-switch)): while storage is off the
  **Storage-Server** navigation entry, the **Kopien und Installationen** row action, the
  `storage` option of the role editor (unless the server already holds the role), the
  co-manager column and the **Storage-Zugriff** section are hidden; while the mirror is off
  the mirror actions of the rows and the **Mirror** entry are hidden.

## 7. The storage catalog

The gateway holds the catalog; the agent keeps a manifest of what is on its disk.
Four tables carry it ([Data Model](../reference/data-model.md#storage-servers),
[migration 128](../reference/data-model.md#4-migration-history-177-migrations)):
`storage_packages`, `storage_package_files`, `storage_jobs` and
`server_transfer_capabilities`.

**A package** is a binary, a model or an image on one storage server.

| | Binary | Model | Image |
|---|---|---|---|
| Key (unique per server) | `(name, version, variant, platform)` | `(category, name, version, variant)` | `(name, version)` |
| `category` | none | `chat`, `embedding`, `reranker`, `image`, `asr`, `tts` or `other` | none |
| `version` | required, a safe segment | optional, a safe segment (free text; an import defaults it to the first 12 characters of the commit when the storage agent declares `storage_versions`, else it stays empty) | required, a safe segment (an operator label; the portal defaults it to the upload time) |
| `variant` | optional, a safe segment other than `_` (the build flavour, such as `cuda-12.4`) | optional, a safe segment other than `_` (the quantisation, such as `Q8_0`); needs a version, else `400 storage.variant_requires_version` | none |
| `platform` | optional: one of `linux-x86_64`, `linux-aarch64`, `darwin-arm64`, `windows-x86_64` (else `400 storage.invalid_platform`); a descriptor's platform overrides the requested one when the upload finishes | none | none (the platform set is metadata) |
| Files | exactly one archive; the server names its `rel_path` (relative to `<binaries_dir>/<name>`) `<version>.zip` or `<version>.tar.gz` when variant and platform are both empty, otherwise `<version>/<platform\|_>/<variant\|_>.zip` (or `.tar.gz`) | 1 to 64 files for an upload, up to 2000 for an import, each a relative path of 1 to 8 safe segments | exactly one OCI archive, named `image.tar` by the server (archive format `oci`, at most 64 GiB); the installed files are the canonical layout `oci-layout`, `index.json` and `blobs/sha256/<hex>` |
| On disk (agent) | `<binaries_dir>/<name>/<version>/<platform\|_>/<variant\|_>.<zip\|tar.gz>` (`_` stands for an empty platform or variant); the legacy `<binaries_dir>/<name>/<version>.<zip\|tar.gz>` when both are empty | `<models_dir>/<category>/<name>[/<version>[/<variant>]]/<rel_path>` | `<binaries_dir>/.images/<name>/<version>/` |

An **image** is a multi-platform OCI container image kept as a canonical OCI layout: its upload, the
agent's verification, its metadata (`storage_packages.image_json`), the catalog across storage servers
and its retention are described in [Workload Images](workload-images.md) (feature `storage_images`, agent
0.43.0; an image upload is `409 storage.images_unsupported` for an older agent).

An empty string means unset in every key part. The recorded file `rel_path` is the truth
after an upload: a descriptor that overrides the platform changes only the catalog key,
never the archive's path on disk. A package whose descriptor reports a
platform that makes its key equal to another package's fails its ingest closed with
`archive.platform_conflict`: the package becomes `deleting` and is removed from the
storage server like any rejected ingest.

The agent also keeps `.catalog/<package id>.json` (the manifest: files with size,
SHA-256 and mtime) and `.staging/<job id>/` (work in progress) inside each storage
directory. Every filesystem operation below a storage directory goes through an
`os.Root` opened once, and every path is computed from validated segments, never
taken from a document. The agent never creates symlinks; a symlink planted inside
the directory by someone who can write there is accepted residual risk (it can
redirect a delete or a stat inside the same root, never outside it). A model owns
its whole final directory (`<category>/<name>[/<version>[/<variant>]]`): an install
refuses a directory that holds anything but the package's own files, and refuses with
`storage.target_nested` a model directory that lies inside, or would contain, the
directory of another catalogued model (segment-wise: `chat/qwen` and `chat/qwen/v2`
nest, `chat/qwen` and `chat/qwen2` do not).

**Downgrading a storage agent below 0.34.0** is not supported while it holds versioned models or
binaries with a variant or platform: an older agent computes a model's directory without its
version and variant, so every versioned model reads as missing and its delete removes only the
manifest (the files stay orphaned), a binary stored at `<version>/<platform|_>/<variant|_>` fails
its delete, and nothing sweeps `.blobs`. Delete those packages first, or keep 0.34.0 or later; blobs an older agent leaves behind are swept at the
next start of a 0.34.0 or later agent.

**Content store.** Byte-identical files are stored once per storage directory
(`blobStore` in `server-agent/internal/storage/blobs.go`; one store per `os.Root`, so
binaries and models on different volumes have one each). The store is
`<dir>/.blobs/sha256/<aa>/<sha256>`, where `<aa>` is the first two hex characters of the
file's SHA-256; a package segment never starts with a dot, so `.blobs` cannot collide with a
package path, and nothing lists the storage directory itself (the catalog reads `.catalog`,
nesting checks read the manifests, a model's ownership walk reads only its own directory).
Every package path of the table above is a **hard link** to its blob; binaries stay one
archive, so dedup works on whole archives (the identical `cudart` zip of every build).
The agent declares `storage_content_store` ([ADR-153](../09-architecture-decisions.md#adr-153--storage-servers-keep-a-per-volume-content-store-of-hard-links)).

- **Placing a file** (the install of [§10](#10-chunked-uploads) and [§11](#11-hugging-face-import), and
  the recovery of an interrupted one) uses the SHA-256 the agent computed itself over the
  staged bytes, never one only claimed by the gateway. When the blob is absent the staged
  file is renamed into the store and the package path linked to it; when it is present the
  package path is linked and the staged file dropped afterwards. A blob is written once and
  never opened for writing again; a package path is never truncated. A file of one package
  that appears twice in it links one blob twice. A present blob of the staged file's size is
  hashed before it is linked: an install, and the recovery of an interrupted one, hash it before
  they take the server's install lock (an extract while it prepares, before its commit), so other
  installs, deletes, extract commits and the adopt pass do not wait for the read. A new install
  first runs its refusal checks (the package id, its place in the layout) without the lock too,
  so a place another job took since the setup costs no read. Under the lock the agent only checks
  that the blob is still the file that read saw (identity, size and modification time), whether
  the read found its bytes intact or damaged. A blob that read could not read (an I/O error) is no
  damaged blob: it is read again under the lock, and when that fails too the install fails as an
  I/O error and the blob stays as it is; a file whose bytes an earlier file of the same
  locked step linked already (a package that lists one file twice, two byte-identical repacked
  archives of an extract) links that blob without a read. Only a blob that appeared or changed in
  between is hashed under the lock. A dedup hit costs one read of the file. A shutdown during
  that hash leaves the job to resume after the restart (before the lock nothing moved; under it
  the intent completes the install), never fails it; an extract stopped by a shutdown reports no
  failure either ([§7.2](#72-compare-and-extract)). The recovery of an interrupted install checks
  its staged files and existing destinations under the lock, as before. A present blob whose size or bytes differ from the verified staged file is
  damaged: it is replaced by the staged file (logged as a warning) and the package path links
  the replacement, so a package path always holds the bytes its manifest records; packages
  still linking the old inode keep it, and the inventory reports a size mismatch
  ([§13](#13-drift)), a copy target's digest check any other damage.
- **Link counts must be trustworthy.** The store reads a link count of 1 as "no package path
  links this blob" (a rollback reclaims such a blob into staging, the sweep removes it). Before
  its first link the store links a probe file in `.blobs` and requires it to count two links;
  on a volume that accepts the link but reports one link for every file (some FUSE and network
  mounts), or whose probe link count cannot be read, it makes no links at all, logs one warning,
  and keeps every package path a plain file, as on a volume without hard links. The first probe
  that decides (no hard links, counts not trusted, counts trusted) is kept for the store's
  lifetime; only a probe that could not be made at all is repeated at the next placement.
- **Fallback.** Where a link fails because the filesystem has no hardlinks between the two
  paths (`EXDEV`, `EPERM`, `ENOTSUP`, `EOPNOTSUPP`; on Windows `ERROR_NOT_SAME_DEVICE`,
  `ERROR_NOT_SUPPORTED`, `ERROR_INVALID_FUNCTION`, `ERROR_ACCESS_DENIED`) or the blob reached the filesystem's link
  limit (`EMLINK`, `ERROR_TOO_MANY_LINKS`), the package path holds a regular file as before:
  the staged file is renamed there (a new blob is renamed on, so no blob is left), or, when
  the staged file is already gone (the recovery below), the blob's bytes are copied into a
  temporary file next to the staged path and renamed into place (a stop part-way leaves only
  that temporary file, which the next copy replaces; the recovery still verifies the intact
  blob). Only that file loses its dedup; the agent logs it at debug level with the
  reason. Any other link failure fails the install and returns the staged file.
- **Delete** unlinks the manifest's files, then **sweeps** their blobs (by the manifest's
  SHA-256, so a delete costs its own files): a blob with link count 1 (no package path left)
  is removed, and so is a shard directory it empties. A full sweep of the store runs at start
  (a stop between a delete and its sweep, or an orphan left by a rollback) and after a
  discarded partial install. A blob named by an `intent.json` in staging is kept, and an unreadable
  intent skips the sweep, since an interrupted install may still need it. Place, adopt and sweep
  are serialized per store, so a sweep never removes a blob that an install has found present and
  is about to link.
- **Crash safety.** The install writes its intent, with every file's SHA-256, before the first
  file moves. A stop after a staged file became a new blob and before its link leaves the
  staged file gone and the blob holding the bytes; the recovery finds the destination absent
  and the staged file gone, hashes the blob of the intended SHA-256 (size and hash must match,
  else the job fails), and links the package path from it. A stop after a link is the case of a
  destination that already holds the intended bytes (adopted).
- **Adopting existing packages.** Packages stored before the store existed are plain files. After
  every start the agent runs one adopt pass over the catalogued packages of each storage
  directory (`adoptCatalog` in `server-agent/internal/storage/adopt.go`) in the background: the
  start, the listener, uploads, imports, copies and deletes do not wait for it, and stopping the
  agent cancels it mid-file. It first removes any `<file>.op-adopt` that an interrupted pass left
  next to a package file of that directory (a delete removes them too, so they never keep a
  package directory); the blobs such a link alone held are swept when the directory's pass ends.
  Then, when a probe file in `.blobs` shows the volume supports hard links at all, it takes every
  manifest file: a file that is missing, not a regular file or of another size is left alone (the
  inventory reports it, [§13](#13-drift)); a file that already is its blob with the manifest's
  mtime is done without hashing, so a second pass costs no file reads. Any other file is hashed
  without a lock; a file whose SHA-256 differs from the manifest's is left as it is (logged as a
  warning). The match is then adopted **per file under the install lock** (the lock of installs,
  deletes and undos), after re-reading the manifest and checking that the file is still the one
  hashed (identity, size and mtime), so a package deleted or changed meanwhile is never touched
  and an install or delete waits for one link and rename at most, never for a hash. When the blob
  is absent the file is linked into the store as the blob (its inode and mtime stay); when the
  blob is another inode a link to it is placed at `<file>.op-adopt` and renamed over the file, so
  the package path always names a complete file. Before a file is replaced, a blob of the same
  size whose bytes this pass has not verified is hashed once: a blob whose bytes do not match its
  name is never linked over a verified file but replaced by it (logged as a warning), as is a
  blob of another size; packages still linking the damaged inode keep it, and the inventory or a
  copy's verification reports them. A blob counts as verified for the rest of the pass only once
  its bytes were hashed or the verified file became it. A replaced file carries the blob's mtime,
  so the manifest's mtime for it is rewritten at once; serving therefore keeps trusting the
  recorded SHA-256 ([§13](#13-drift)). Where links fail (the fallback errors above) the file stays
  a plain file, and every later pass hashes it again; on a volume without hard links, or one
  whose link counts are wrong, the probe skips the whole directory, so nothing is hashed there. The rename uses POSIX semantics and the
  agent's own handles share delete access, so a file the agent is serving is replaced like any
  other; only a file in use by another process that opened it without delete sharing (Windows,
  `ERROR_SHARING_VIOLATION` or `ERROR_LOCK_VIOLATION`) is skipped for this pass, logged at debug
  level. Any other per-file failure is counted, and the pass ends with one warning that counts
  them. The pass is idempotent and resumable: each step leaves every package path holding its
  bytes, and the next start continues where the last one stopped. **The first pass after an
  upgrade reads every byte of every package once, unthrottled**: on a storage server with large
  models that is hours of disk reads competing with serving, uploads and imports; later passes
  read only files that are not yet adopted.
- **Rollback** of a failed install unlinks the package paths it linked; a blob left without
  any other link goes back to staging as the job's file unless another job's intent names it
  (an interrupted identical install recovers from it, so it stays in the store), and a regular
  file is moved back (one whose link count cannot be read is kept in place). A
  staging file is reopened for writing when a job resumes, so staging never receives an inode
  that a package or the store also links: a file whose blob is shared stays absent from
  staging (its bytes are kept by the blob, the job is failed).
- **Sizes.** A package's `size_bytes` and the inventory's file sizes stay logical (the sum of
  its own files, counted in full for every package). Free space, disk telemetry and the space
  reservation of [§10](#10-chunked-uploads) read the volume ([§5](#5-disk-telemetry)), which counts a shared file once;
  nothing sums file sizes against a limit, so a hardlinked file is never counted twice against
  one. An upload still reserves its full remaining bytes even when its file will be linked.
- **Residual risk.** A blob shares its inode with every package that links it: a write that
  bypasses the agent (by an account that can write the directory) changes every one of them.
  Serving verifies against the manifest's size and mtime, and a copy target verifies every
  file's SHA-256, so such a change fails the copy instead of spreading.

**States.** `ingesting` (a job is bringing the files), `ready`, `failed` (the
`error` column holds a code), `deleting` (a delete job is running) and `missing`
(the files left the disk, [§13](#13-drift)). A package that is not `failed` blocks
its key (`409 storage.package_exists`); a `failed` one is replaced by the next
upload or import of the same key, unless its files may still be on the agent's disk
(`upload.result_mismatch`, `hf.result_mismatch`, `github.result_mismatch`,
`archive.platform_conflict`, `job.cancelled_installed`, `extract.result_invalid`), in
which case only a delete through the agent frees the name. (`archive.descriptor_invalid`
is not on that list: the agent also reports it for an archive it refused before installing
anything, so a gateway-side descriptor rejection whose clean-up delete failed is replaced like
a file-less package.) A key whose package is
`deleting` is `409 storage.package_busy`. A binary of another key that records the same
archive path (a descriptor platform changes a package's key but not its path) refuses an
upload or import too, whether it is shared or not (the storage server's layout ignores the
shared flag, so a plain binary whose recorded path equals a new shared one's collides with it,
and the other way round), before anything is sent: `409 storage.package_exists`, or
`409 storage.package_busy` while it is being deleted; a `failed` one whose files are not on
disk does not count.

**IDs.** A package id is `spk_`, a job id `sjb_`, a Hugging Face list request
`hfl_`, each followed by 16 random bytes in lowercase hex (32 characters). The
agent accepts only ids matching `^[a-z0-9][a-z0-9_-]{0,63}$` for manifests, staging
directories and job ids. An upload's session secret is 32 random bytes, sealed in
`storage_jobs.secret_sealed` like other secrets
([ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)).
On a disk-backed store without the gateway's encryption key an upload is refused with
`409 storage.secret_key_required` (the in-memory store keeps it as `plain:`).

**Routes** (all on the portal API, `gateway:use`, behind the gates of
[§2](#2-rights); [HTTP API Surface](../reference/api-surface.md)):

- `GET /api/portal/storage-servers/{id}/packages` returns
  `{packages, can_manage, status}`, packages sorted, each with `id`, `kind`,
  `category`, `name`, `version`, `archive_format`, `source` (`upload` or
  `huggingface`), `hf_repo`, `hf_revision`, `state`, `error`, `size_bytes`,
  `unpacked_bytes`, `files[]` (`rel_path`, `size_bytes`, `sha256`), `entry_count`
  (a binary's archive entries), the descriptor of an install package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)):
  `platform` (`''` for a legacy package and a model), `install_script` (a boolean: whether
  the descriptor names one, never its path), `entrypoints` (always an array) and `network`,
  and `created_at`. The descriptor comes from the storage agent's ingest result; the gateway
  validates it again with its own copy of the rules and stores the re-marshalled document in
  `descriptor_json` with its `platform` (migration 130). A reported descriptor that fails that
  check fails the ingest closed with `archive.descriptor_invalid` (the package goes the way of a
  rejected ingest: `deleting`, then removed from the storage server); it is never stored as a
  legacy package, which would offer a script package as a plain archive past the script and
  platform gates (a newer storage agent's descriptor this gateway does not understand, for
  example).
- `PUT /api/portal/storage-servers/{id}/packages/{pkg}/dependencies` replaces the shared
  packages a package depends on ([§7.1](#71-shared-packages)). Each package of the catalog also
  carries `shared`, `dependencies` and `dependants` (always arrays).
- `DELETE /api/portal/storage-servers/{id}/packages/{pkg}` answers the delete job.
  A `ready`, `missing` or orphaned (`ingesting` or `deleting` with no queued or
  running job behind it, [§12](#12-ingest-jobs-progress-and-history)) package becomes `deleting` behind a
  `storage_delete` job whose snapshot records the state to return to; the agent
  removes exactly the files of its manifest and then the empty directories above
  them, and the outcome removes the row. A `failed` package with nothing on disk
  is removed at once (a finished job is kept as the audit trail). A package with
  any queued or running job other than a copy is `409 storage.package_busy`, a shared package with
  dependants `409 storage.package_in_use`; a delete
  cancels the package's queued and running copies first (`copy.package_deleted`).

### 7.1 Shared packages

A **shared package** is an ordinary catalog entry (`kind` stays `binary` or `model`) marked
`shared`: a runtime library every CUDA build needs, a model's projector. The marker is set only
when the package is created (`shared: true` in an upload or a Hugging Face import request) and
never changes afterwards. A shared package is **immutable**: its key (kind, category, name,
version, variant, platform) is never replaced while the package exists in any state but `failed`
(the same `409 storage.package_exists` as every key); new content is a new version.

A package lists the shared packages it depends on (`dependencies`, ids, sorted); a shared
package lists its `dependants`. `PUT /api/portal/storage-servers/{id}/packages/{pkg}/dependencies`
with `{"dependencies":[ids]}` replaces the set (manage gate, answers the package). Every entry
must be a **ready shared package of the same storage server and kind**, and of the same platform
when both packages state one; a shared package depends on nothing. Anything else is `400
storage.invalid_dependency` (the message names the reason); an unknown package or dependency is
`404 storage.package_not_found`; a package being ingested or deleted is `409
storage.package_busy`. A refused call changes nothing.

Deleting a shared package that still has dependants is `409 storage.package_in_use`, checked
before anything is cancelled or marked. Deleting a dependant drops its dependency rows; deleting
a whole server removes both sides together.

Copying a shared package, or a package with dependencies, needs an agent that declares
`storage_shared_packages` (`copy.agent_too_old` otherwise, also when the agent withdraws it
while the job waits) and a **native** target: a WSL target gets no shared packages
(`copy.dependencies_unsupported`). The copy semantics are in [§16.1](#161-creating-copies).

### 7.2 Compare and extract

**Compare** answers which contents several packages share. `POST
/api/portal/storage-servers/{id}/compare` with `{"package_ids":[ids]}` (the catalog read gate:
whoever may see the server's catalog, a viewer included) lists every content, by SHA-256, that
**all** the packages hold, as `common: [{sha256, size, paths}]` where `paths` maps each package id
to the path of that content in it. A model compares its files (`storage_package_files`); a
binary compares the non-directory entries of its archive manifest (`entries_json`, whose entries
carry a SHA-256 and size), so the archive is never opened and a package without entry hashes
shares nothing. A content held under two paths of one package is reported at its smallest path.
The result is ordered by the first package's path. At least two and at most 16 distinct ready
packages of this server and one kind are required, else `400 storage.compare_invalid` (the
message names the reason: too few or too many, a duplicate, an unknown package, another server,
mixed kinds, a package that is not ready).

**Extract** moves contents several packages hold into one shared package, which they then
depend on ([ADR-155](../09-architecture-decisions.md#adr-155--extraction-creates-shared-packages-shared-packages-never-change-content)).
`POST /api/portal/storage-servers/{id}/extract` (manage gate) takes `{"package_ids":[ids],
"files":[sha256], "existing_shared_id"?, "new"?: {name, version, variant, platform, category}}`
and answers the created `storage_extract` job ([§12](#12-ingest-jobs-progress-and-history)).
Exactly one target is named. The packages (1 to 16 distinct, at least two for a new shared
package; the agent itself accepts up to 64) are ready, not shared, of this server and one kind;
the files (1 to 1024 distinct SHA-256) are contents **all** of them hold (the compare's common
contents), never a binary's `op-package.json`, and every package keeps at least one content of
its own. A binary package also keeps what its descriptor names: an entry point or install
script that is an extracted file, or a library directory that would hold no entry afterwards, is
refused (the repacked archive would fail its own inspection). An existing target is a ready
shared package every package may depend on ([§7.1](#71-shared-packages)) that **already holds
every file**: a ready shared package never changes content, so a content it lacks needs a new
shared package. It is also refused while the storage server's newest inventory in this gateway
process lacks one of its catalogued files or reports one at another size (before its row turns
`missing`): the packages' own copies would be released onto files that may not be there. A
target that inventory does not list at all is accepted, as before the first inventory: normally
it is a shared package that turned ready through its transfer report after the inventory was
stored, which the inventory has not judged yet. It can also be one whose files are gone while
the inventory's verdict pass failed on a store error or skipped it for an active extract; the
guard for every accepted target is the agent, which refuses an existing shared package it does
not hold (`extract.files_missing`) and hashes the target's files before it changes anything. A new one is created `ingesting` (source `extract`, shared) under the operator's
name, version, variant and platform (for a model, also a category; a model names no platform;
the platform must suit every binary package), its files are the extracted contents at the first
package's paths (a model) or one archive of the first package's format (a binary), and its key
is checked like an upload's (`409 storage.package_exists`, a `storage_versions` agent for a
versioned key). A **binary** shared package without a named platform inherits the one every
package states, and its archive carries a descriptor (`op-package.json`) with that platform and,
as `library_dirs`, the directories below the archive root of every entry of the first package
that holds an extracted content (a content at two paths, or empty files sharing one digest,
count every path), so a dependant finds them on its library path
([§18](#18-installed-binaries-the-local-opt-in)); the job carries them to the agent, which
derives its own by the same rule and fails the extract before changing anything when they
differ. Extracted files in more than 16 directories, in a directory whose name `library_dirs`
cannot hold, or below the root with no platform to write a descriptor for, are refused. An
existing **binary** target must hold every extracted file at its root or in one of its own
descriptor's `library_dirs`, else a dependant could not load it. Anything else, an unknown package or target included (a package of another server is
answered like an unknown one), is `400 storage.extract_invalid` (the message names the reason);
an agent without `storage_content_store` is `409 storage.agent_too_old`. A package an active job
works on is `409 storage.package_busy`, and while the extract runs its packages and its target
are busy for a delete, a dependency change, a copy and another extract, and an inventory leaves
them alone (the extract changes their files on disk before its outcome reaches the catalog); the
job itself cannot be cancelled (`409 storage.package_busy`), because it stops only at a
consistent layout.

The agent ([§8](#8-the-transfer-document-and-reports), `extracts[]`) works on the storage
server's own files: a **model** content is relinked, the shared package's path becoming one
more hard link to the existing content-store blob, so nothing is copied, and the extracted
paths leave the packages; a **binary** is repacked: each package's archive is rewritten without
the extracted entries (zip entries copied without recompression), and the shared archive is built
from the first package's archive holding only those entries (and the descriptor above), with
free space reserved first (`extract.no_space`). Into an **existing** shared package the agent
first hashes what the packages will rely on once their copies are released: the shared model
package's own file of every extracted content, or the shared binary package's archive against its
manifest; a file that is missing or does not match (a separate copy damaged at the same size, say)
fails the extract with `extract.failed` before anything changes, so the packages keep the only
good copy. The agent writes an intent file before it changes
the layout, swaps every archive and manifest under its install lock, keeps the replaced archives
until every manifest is written, and releases the old model paths only after that. A failure
undoes every step (`extract.failed`, the packages unchanged); an undo that fails is tried once
more at once, and when that fails too the message says so and the agent completes or undoes it at
its next start. A crash is rolled forward at the next start when every manifest is already new
(the completed extract's done outcome is then kept and reported like a timely one), and rolled
back otherwise. A shutdown fails no extract: one stopped while it prepares reports nothing
(nothing changed; its staging goes), one stopped during its commit keeps its intent as a crash
would and is rolled forward or back at the next start; until the agent exits it stays reported
installing, and the entry, still in the document, then runs again. A completed extract keeps its done outcome before it removes its intent, so a
restart at any step reports it. A package that holds none of the files while the shared package exists is
a finished extract, so a re-delivered entry reports done again; a package holding some of them
is refused (`extract.files_missing`). The done result carries `packages[]`, `{id, files[],
entries?, unpacked_bytes?, descriptor?}` for the new shared package and every package. The
gateway checks it against the job (a model package's files are its files without the extracted
ones, a repacked archive holds exactly the kept entries, a new shared package exactly the planned
files or entries and the planned descriptor; else `extract.result_invalid`), then makes the
shared package ready with its descriptor, stores every package's new files (their content
history grows, see below) and adds the shared package to their dependencies. A repacked
archive's file keeps the digest it had at ingest as `upstream_sha256` (the first one, across
later repacks), so its origin stays traceable. A failed extract fails its new shared package; the
packages keep their content.

**A late result.** The agent keeps reporting a finished extract's outcome, also after the job
left the document and across a restart (a done outcome is kept as `outcome.json` in the
extract's staging), until the document acknowledges it (`extract_acks`). The gateway
acknowledges every outcome it has settled. When it failed the job itself while the agent may
have completed it (the sweeper's `job.agent_silent`, or a withdrawn `storage_content_store`), a
late done result that matches the job is applied exactly as a timely one would have been: the
packages get their new files and the dependency (also when an inventory marked them missing
meanwhile) and the new shared package becomes ready; the job keeps its failed state. This holds
too for a done outcome whose report read the job running just before the sweeper failed it.
Until then that shared package counts as possibly on disk: an upload of its key does not replace
it, and its delete goes through the agent. A delete of that shared package or of one of the
packages is refused (`409 storage.package_busy`) until the storage server has sent a transfer
report whose ingest began after the failure and that does not report the job running (the agent
reports an extract it still runs as `installing`, also after its job left the document): such a
report carries any outcome the agent kept, which is settled first. The gateway keeps this in
memory; after a restart every such extract holds its packages until the server's first report
(the server's job history is read once for them, at the first delete, and each held job is
re-read by id afterwards).
An agent sends no transfer report before it has applied a document (a cached one included), so a
report from an agent that just restarted already lists an extract its document restarted as
`installing`, and cannot lift the hold on an extract the agent is about to run again.
An agent with nothing to report still sends an empty report once a minute
([§8](#8-the-transfer-document-and-reports)), so the wait ends. A late result that does not match
the job, whose shared package was deleted meanwhile, or one of whose packages is neither ready
nor missing (being deleted, say) is logged and left alone.

**Suggestions.** Every package in the catalog answer carries `shared_suggestions: [{shared_id,
files}]`: the ready shared packages of the same server and kind (and, when both state one, the
same platform) that already hold at least one of its contents and that it does not depend on yet;
`files` are the SHA-256 of those contents. A shared package and a package that is not ready get
an empty list. The list is computed from the catalog read the answer is built from: one index of
the shared packages' content hashes, then a lookup per package, linear in the catalog's files and
without a query per package.

**Content history.** `storage_package_contents` ([data model](../reference/data-model.md#1-current-tables-by-area))
keeps the package digest of every content a package had; `SetStoragePackageReady` records the new
file list's digest in the same transaction, so every path that makes a package ready (ingest, an
extract) grows the history and none can lose it. It lets the copy verdict ([§16.1](#161-creating-copies)) tell an installed earlier
content from a collision, and the installed view flag it: an installed-package row whose `package_id`
names a catalog package whose history holds the row's digest, but whose current digest differs, carries
`installed_earlier: true` (shown as "Earlier package content"). The history is read at most once per
distinct package per listing.

## 8. The transfer document and reports

Storage work is **desired state**, never a command ([ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)).
The gateway derives one **transfer document** per agent from its running jobs and
the agent reports upward against it. The delivery is the runtime-config one
([Agent runtime §8.1](agent-runtime-manager.md#81-gateway-mode-push-poll-and-a-disk-cache)):
a complete document with its `etag` as a WebSocket `transfer_config` frame, the
authoritative `GET /api/agent/v1/transfers` (ETag-conditional, `Cache-Control:
no-store`, `304` on a match, a static `500 transfers.read_failed` when the
derivation fails so the agent keeps what it applied) at start, on every reconnect
and as a 60 s poll backstop, and an on-disk last-known-good cache
(`server-agent-transfers.cache.json`, beside the runtime cache) read before any
gateway contact. A WebSocket push is one worker per server, like the runtime
config's, and is sent only to an agent that declared `storage_role`, `storage_target` or
`mirror_client` (the last one for the storage mirror's client section,
[Storage Mirror §11](storage-mirror.md#11-documents-reports-and-budgets)).

**Feature negotiation.** The gateway declares `storage_transfers` (gateway-only);
the agent fetches and applies nothing while the gateway does not. The agent
declares `storage_role` (it can be a storage server) and `storage_target` (it can be a
copy target), both agent-only, and the gateway delivers and accepts nothing for an
agent that declared neither; the document's `target` section is derived only for an
agent that declared `storage_target`. The agent applies the **first** document it holds as
authoritative for its staging, so the driver never applies before a real document
(cache, a `200` or a valid push) is held, and the gateway never serves a document
it did not derive: an empty one would make the agent delete the staging of every
job.

**Held documents.** The gateway answers `GET /api/agent/v1/transfers` with
`503` and `Retry-After: 1` instead of a document in two cases, and never pushes a
held document:

- `transfers.agent_features_pending`: the agent's feature declaration is not known yet
  (after a gateway start, until its first telemetry sample). Whether the document has a
  `target` section depends on `storage_target`, and an agent handed a document without
  one drops every copy and deletes its staging. When the declaration becomes known, or
  `storage_role`, `storage_target`, `mirror_serve` or `mirror_client` flips, the ingest pushes
  the document (the same place the runtime config is pushed); a flip of `mirror_serve` also
  publishes the documents of the AI servers that route to that server's mirror.
- `transfers.copy_derivation_pending`: a running copy of the agent's cannot be derived
  and there is no earlier derivation to fall back on ([§16](#16-copy-jobs), derivation
  grace), so the document is held for the same grace instead of omitting the copy.

The agent keeps the document it applied (or its cache) on every status but `200`, so a
`503` changes nothing on the agent.

**The document** is `{etag, storage?, target?}`. `storage` is present only while the
server carries the `storage` role and holds the arrays below (`extracts`, `extract_acks`,
`github_lists` and `github_imports` only when not empty):

| Array | Entry |
|---|---|
| `uploads` | `{job_id, secret_sha256, package, expected_sha256?}`: one browser upload the agent accepts; `expected_sha256` is an optional map from a file's `rel_path` to its expected SHA-256. Only the SHA-256 of the session secret travels, never the secret. |
| `hf_lists` | `{request_id, repo, revision}`: a repository to list |
| `hf_imports` | `{job_id, package, repo, commit, files[]}`: one import; each file `{path, rel_path, size, lfs_sha256?, blob_id?}` |
| `deletes` | `{job_id, package_id}`: a package to remove |
| `grants` | `{job_id, package_id, files[], requester_addrs[], secret_sha256, expires_at}`: a running copy the storage listener serves ([§16](#16-copy-jobs)); `files` is the gateway manifest (`rel_path`, `size`, `sha256`) and only the secret's hash travels |
| `extracts` | `{job_id, shared, existing?, packages[], files[], library_dirs?}`: an extract into the shared package `shared` (a package spec with its planned files; `existing: true` when it is already ready), `packages` the package ids, `files` the extracted SHA-256 and `library_dirs` the planned library directories of a new binary shared package's descriptor ([§7.2](#72-compare-and-extract)) |
| `extract_acks` | job ids, sorted: finished extracts whose outcome the gateway has settled; the agent stops reporting them ([§7.2](#72-compare-and-extract)) |
| `github_lists` | `{id, repo}`: a GitHub repository whose releases to list ([§11.1](#111-github-releases)) |
| `github_imports` | `{job_id, package_id, repo, tag, asset_id, asset_name, size, sha256, name, version, variant?, platform?, shared?}`: one GitHub release asset to download as a binary package ([§11.1](#111-github-releases)) |

`target` is present only for an agent that declared `storage_target` and holds
`copies[]`, one `{job_id, package, entries?, unpacked_bytes?, source, secret,
expires_at, target?, dependencies?, as_dependency?, image?}` per running copy onto this server: `package` is `{id, kind, category,
name, version, variant, platform, archive_format, files[], shared?}` with the gateway manifest
(`shared: true` for a shared package, [§7.1](#71-shared-packages)), `dependencies` the shared
packages it depends on by key and digest and `as_dependency: true` on a copy the gateway created
only for a dependant ([§16.1](#161-creating-copies), [§16.4](#164-the-target-pulls-verifies-and-installs)), `image` (on a
copy of an image package only) `{index_digest, platform, manifest_digest, config_digest, bytes}`, the
platform variant the target pulls ([Workload Images §8](workload-images.md#8-rollout-to-workload-servers)), `entries` and
`unpacked_bytes` (binary only) come from the job's snapshot, `source` is `{host, port,
tls, server_name?}` and `secret` is the plaintext copy secret (the target needs it to
authenticate; see the cache seal below). `target` is `wsl:<distro>` for a copy into a WSL install
root and absent for the agent's own host; a non-native target is only ever named to an agent
that declares `install_wsl_targets` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). A copy past its pull (the last phase its target
reported to this gateway process is `installing`, `scripting`, `importing` or `preparing`) keeps its entry when the network
path or the secret can no longer be derived or its source server is gone, with the last good
derivation or else without a source endpoint ([§16.3](#163-network-path-and-transport)); the
target ignores any source change, an invalid one included, for a job from `verifying` on. It also holds `deletes[]`, one `{job_id,
install_job_id}` per running `delete_installed` job of this server
([§19](#19-installed-packages-and-their-deletion)), and `verifies[]`, the same shape per running
`installed_verify` job ([§19.1](#191-verifying-an-installed-package-on-demand)); all three arrays
are always present, possibly empty.

Entries come from the **running** jobs whose source is this server (a queued
import is not delivered until it starts) plus the pending list requests; a running copy
adds a `grants` entry to its source and a `copies` entry to its target. A job
whose package snapshot cannot be read is failed (`job.snapshot_invalid`) instead of
blocking the others.

**On-disk cache and the copy secret.** The last known-good document is cached beside the
runtime cache (`server-agent-transfers.cache.json`). A `target.copies[].secret` is a
bearer credential, so with an `agent_key` configured it is **AES-256-GCM sealed** in the
cache file (`sealed:v1:` prefix, key = the `op-ai-gateway/transfer-cache/v1` subkey of
the agent key, AAD = the job id, so a secret moved to another job does not open); the
in-memory document keeps the plaintext. The seal is the shared leaf package
`internal/cacheseal`, which the runtime-config cache uses for its `api_token` too
([Agent runtime §8.1](agent-runtime-manager.md#81-gateway-mode-push-poll-and-a-disk-cache));
each cache walks its own document. Without an `agent_key` the secret is stored plaintext
in the cache file, which is written `0600`. An old plaintext cache is read as is and
resealed on the next write. A sealed secret that cannot be opened (another key, no key, a
corrupt payload, a secret moved to another job) is **dropped to empty** with a Warn that
never carries the value: the copy stays in the document but is **not runnable**, so it
neither dials nor fails and stays `queued` until the next gateway document replaces it
with one that carries the secret, and the cached document's ETag is cleared, so the first
fetch goes out without `If-None-Match` (a conditional one would get `304` for the unchanged
document and never deliver the secret again) and counts as changed. The `grants` of a
storage agent carry only a hash and are cached as they are.

**The report** goes upward as the WebSocket frame `transfer_report` or, for a POST
transport, `POST /api/agent/v1/transfer-report`, the same payload: `{jobs[],
hf_lists?[], github_lists?[]}` (GitHub listing results, [§11.1](#111-github-releases)). The agent posts it every second while it has anything to say, and, once it has
applied a document, an empty report (`{"jobs":[]}`) when it has said nothing for a minute, so
the gateway learns that it holds no outcome of a job the gateway finished
([§7.2](#72-compare-and-extract)). Each
`jobs[]` entry is `{job_id, phase, bytes_done, bytes_total, rate_bps,
current_file?, error_code?, error_message?, result?, script_log?}`; the phases are `queued`,
`transferring`, `verifying`, `extracting`, `installing`, `scripting` (an install script runs at
the final path, [§20](#20-install-packages-descriptor-scripts-and-snapshots)), `importing` and
`preparing` (an image copy's hand-over to the workload server's image store,
[Workload Images §9](workload-images.md#9-the-copy-on-the-workload-server)) and the terminal `done`, `failed`, `cancelled`. A `result` is
`{files[], entries?, unpacked_bytes?, descriptor?, path?, snapshot_digest?, packages?}`: `packages` is an extract's per-package result ([§7.2](#72-compare-and-extract)), `descriptor` is an
ingested binary's `op-package.json`, `snapshot_digest` the digest over a scripted copy's sealed
tree. `script_log` is the tail (at most 16 KiB of UTF-8) of a scripted install's output, the one
free-text field of a report, sent with every report while the script runs and with the outcome.
One report must fit one WebSocket frame (1 MiB): when it would not, the agent cuts every script
log to an equal share of the room left, keeping each log's end.
A terminal outcome is **repeated** every report until the job leaves the document,
so a lost frame or a gateway store error retries by itself.

The gateway (`RecordTransferReport`) accepts an entry only for a **running** job
that names this server as its reporting server; an unknown, finished or foreign job
is dropped, except the late-done case of [§12](#12-ingest-jobs-progress-and-history). A report beyond 1024 jobs or
64 list results is `400 agent.transfer_report_invalid` (a bad WebSocket frame is
skipped and the stream continues); a store failure is `500
agent.transfer_report_failed` (on the WebSocket it is logged and the stream goes on); success answers `{"accepted":true,"server_id":...}`.
Error codes and messages from an agent are clamped (128 and 512 bytes, on a rune
boundary) and a result is stored only up to 1 MiB. A copy's script log is stored only with its
outcome (live progress does not carry it), NUL bytes dropped, invalid UTF-8 replaced and
clamped to its last 16 KiB.

## 9. The storage listener

Bytes never travel in the document. The storage agent runs an HTTP **listener** for
uploads on `storage_listen:storage_listen_port`. It serves two routes:
`GET /v1/uploads/{job}` (status: `{files:[{rel_path, received_bytes, complete}],
state, error_code?}` with state `receiving`, `finalizing`, `done` or `failed`) and
`PUT /v1/uploads/{job}/files/{index}?offset=N`; it serves a third route,
`GET` and `HEAD /v1/copies/{job}/files/{index}`, to copy targets ([§16](#16-copy-jobs)), and with
`mirror_dir` set a fourth, `GET` and `HEAD /v1/mirror/{source}/{path...}`, to mirror clients
under a read or peer key ([Storage Mirror §3.1](storage-mirror.md#31-routes-and-authorization)). With
`storage_areas_dir` set (feature `area_store`) it also serves the file-area routes under `/v1/areas/{area}/...`
with per-area bearer secrets ([File Areas §5](file-areas.md#5-the-wire-protocol)), including the lease routes
(`/lease/*`) and the snapshot-mark routes (`/snapshots`) of exclusive areas; the area document's grants carry an
`exclusive` flag for a holder that needs the lease ([File Areas §15](file-areas.md#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)).
Every upload request carries the session
secret as a bearer token; the agent compares its SHA-256 with the hash from the
document in constant time, answering `404 upload.session_unknown` for a job that is
not in its document and `401 upload.unauthorized` for a wrong secret, and reveals
no other state before the secret is checked.

**Transport rule.** The listener decides per accepted connection. When the agent
has loaded its gateway-issued server leaf (`cert_dir`), every new connection is
served **TLS** (minimum 1.2) from that leaf, and a leaf that arrives later switches
new connections to TLS without a rebind (`ReloadCert`). Without a leaf it serves
**plaintext only to peers where both the local and the remote address are in the
NetBird range `100.64.0.0/10`, or both are loopback**, and closes every other
connection at once. The gateway mirrors the rule when it picks where to dial
(`storageDialAddress`): the server's NetBird address when it has one, else its
effective LAN address, and plaintext only to a mesh or loopback address; otherwise
`409 storage.no_secure_path`. A TLS target is verified against the system roots
plus the gateway's CA bundle, for the server's certificate domain. No transport
reads a proxy from the environment.

**Access policy.** The NetBird access policy of the server
(`op-gw-access-<id>`) opens the listener's port while the role is effective, so
the gateway can reach it ([Networking & Mesh §4](networking-mesh.md#4-peers-groups-and-policies)).
A copy target reaches it over the mesh through the separate family `op-gw-storage-<id>`
([§16](#16-copy-jobs), [Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage)),
mirror clients and peer storage servers through `op-gw-mirror-<id>`
([Networking & Mesh §14](networking-mesh.md#14-storage-mirror-policies-op-gw-mirror)).
A capabilities report that changes the port reconciles the policy in the
background, so an upload does not wait for the periodic reconcile.

**Timeouts.** There is deliberately no overall read or write timeout: a chunk may
take minutes on a slow link. The header read is 10 s, an idle connection 60 s, and
a request **body** that stops flowing is cut after 60 s (the deadline is re-armed on
every read).

## 10. Chunked uploads

An upload sends the files of a package from the browser through the gateway to the
agent's listener ([ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)).
The gateway holds at most one chunk in flight per request and **stores nothing**.

1. **Create.** `POST /api/portal/storage-servers/{id}/uploads` takes `{kind,
   category, name, version, variant, platform, archive_format, files:[{rel_path, size,
   expected_sha256}]}` (the request is validated like the agent validates it; a
   file is 1 byte to 1 TiB, `expected_sha256` is 64 lowercase hex digits and
   optional) and answers `201 {job_id, package_id, chunk_bytes, files}`. The gateway
   first checks that the role is effective with a directory for the kind (`409
   storage.dir_not_configured`), that the listener is listening (`502
   storage.agent_unreachable`), that the newest telemetry sample of the last 10
   minutes naming the target directory has the bytes plus a margin free
   (`storage.space_unknown`, `storage.space_insufficient`; margin `max(1 GiB,
   bytes/50)`) and that it has a secure path to the listener. It then writes the
   `ingesting` package and a **running** `upload` job, seals a fresh session secret
   and pushes the document. The browser never sees the secret.
2. **Send.** The browser sends each file **sequentially**, in chunks of at most
   `chunk_bytes` (8 MiB), as `PUT .../uploads/{job}/files/{index}?offset=N` with a
   `Content-Length`. The gateway relays the body as it arrives without buffering,
   and answers the listener's `{received_bytes, complete}`. The offset must equal
   the bytes the agent already holds (`409 upload.offset_mismatch`, with
   `received_bytes` to resume from); an exact re-send of the last chunk after a lost
   answer is answered without writing; a chunk beyond the file's size is `409
   upload.size_exceeded`, a body over 8 MiB `413 upload.chunk_too_large`, a full
   volume `507 upload.no_space`.
3. **Resume.** `GET .../uploads/{job}` relays the agent's status document. The
   browser engine (`api/storageUpload.ts`) retries transient failures with a backoff
   of 1 s doubling to 30 s (`Retry-After` wins), at most 10 attempts in a row, and
   re-reads the status after an offset mismatch.

**Durability.** The agent writes each file into `.staging/<job>/files/<index>`
(flat and index-named, so no `rel_path` can collide) through an append-only file
whose **SHA-256 state is checkpointed** with the byte offset after every chunk
(`internal/resumable`). A restart reopens the file, truncates it to the checkpoint
and carries on, and the final hash equals a single pass over the whole file. The
agent reserves the free space it still needs per volume and fails closed when it
cannot tell.

**Finalize.** When every file is complete the session verifies (a file's hash
against its `expected_sha256` fails the session at once, `upload.hash_mismatch`; a
binary archive is inspected completely, [§14](#14-archive-compatibility)) and
**installs**: under one server-wide install lock the agent writes `intent.json` into
the staging directory durably, places the files into the layout (links into the content
store, [§7](#7-the-storage-catalog)) and writes the
manifest, and removes the staging. An interrupted install is **recovered** from the
intent on the next start (destinations that match by size and SHA-256 are adopted,
nothing is asked for again), and a job that leaves the document has its partial
install undone through the same intent. A failure undoes what it placed (see the rollback
of the content store, [§7](#7-the-storage-catalog)).

**Outcome check.** A done report is checked against the job's snapshot before the
package becomes `ready`: exactly the snapshot's files with their sizes, a
lowercase hex SHA-256 each, equal to the expected one where the snapshot has one.
A mismatch fails the job with `upload.result_mismatch`, but the agent has already
installed the files, so the package becomes `deleting` behind a new `storage_delete`
job and **the agent removes it**; the delete outcome removes the row, or
restores `failed` with the code if the delete fails. A `ready` binary also keeps the
archive's entry listing and unpacked size.

**Relay failures.** The gateway relays the listener's codes verbatim in the error
envelope (`error.code`, plus top-level `code`, `received_bytes`, `error_code`): a
`404 upload.session_unknown` (the agent has not applied the document yet) is `409
storage.upload_pending` with `Retry-After: 1`; the listener's 400, 409, 413 and 507
keep their status; its 500 `upload.io_failed` and 401 `upload.unauthorized` become
502 with the same code (a 401 from a portal route would read as a lost session);
no answer at all is `502 storage.agent_unreachable`; an answer without a code is
`502 storage.agent_bad_response`. The relay is **per-read deadlined**: the
gateway's 30 s whole-request timeouts are lifted for this route only, the body read
deadline is re-armed before every read (60 s), and a browser body that stalls or
breaks is `408 storage.chunk_incomplete`, told apart from a listener failure. A
missing `Content-Length` is `411 storage.length_required`.

**Deployment.** The bundled nginx has a dedicated location for the route
(`client_max_body_size 9m`, `proxy_request_buffering off`), see
[Deployment View](../07-deployment-view.md).

## 11. Hugging Face import

The storage **agent** lists and downloads; the gateway only puts requests into the
transfer document and the token never leaves the storage server (it is read from the
environment variable named by `storage_hf_token_env` at every request and sent only
to the endpoint's host).

**Listing.** `POST .../hf/listings` takes `{repo, revision}` (`[owner/]name`;
revision defaults to `main`; anything outside Hugging Face's alphabet is `400
storage.hf_invalid_repo`; the role must be effective with a models directory) and
answers `201` with a listing `{request_id, state, repo, revision, commit, error_code,
files[], truncated}`, `state` being `pending`, `ready` or `failed`. The request is
cached **in the gateway's memory** for 5 minutes and put into the server's
document; the agent resolves the revision to a commit and lists the tree at that
commit through the paginated tree API (at most 2000 files, then `truncated`). The
browser polls `GET .../hf/listings/{rid}` (`no-store`) for the result; a failed
listing is final and a retry is a new request. At most 8 listings per server are
pending, 64 are cached overall, and answered listings are bounded per server (4)
and by memory (32 MiB); an unknown or expired listing is `410
storage.hf_listing_expired`, a pending or failed one at import time `409
storage.hf_listing_not_ready`, too many `429 storage.hf_listing_limit`. A failed
listing keeps one of `hf.invalid_repo`, `hf.invalid_request`, `hf.not_found`,
`hf.unauthorized`, `hf.rate_limited`, `hf.unavailable` or `hf.bad_response`; the
gateway validates a result (a full commit id, at most 2000 distinct well-formed
files, an LFS SHA-256 or a git blob id each) and fails an unusable one as
`hf.bad_response`. A file is `importable` only if its repository path is a valid
package `rel_path` (`.gitattributes`, for example, is not).

**Import.** `POST .../hf/imports` takes `{request_id, category, name, version, variant, paths[]}`
(`201` with the job; the request is limited to 4 MiB, `400 storage.hf_import_invalid`
names a violated field) and imports the chosen files of a **ready** listing as a
model: each file keeps its repository path as `rel_path`, the package records the
repository and the **commit** (not the revision), and the volume must hold the files
plus the bytes of this server's queued and running imports plus the margin. The job
is **queued**; the server releases queued imports oldest first while the running
ones are below the server's cap (`storage_max_concurrent_transfers`; uploads never
count and never queue). The agent downloads each file with `Range` resume (a `206`
continues, a `200` starts over), checkpointing the hash state like an upload,
retrying with a backoff.

**Verification.** An LFS file is checked against its LFS SHA-256, a non-LFS file
against its git blob id (SHA-1 over `blob <size>\0` plus the content) and the size
bound; a mismatch is `hf.hash_mismatch` or `hf.size_mismatch`. The done report is
then checked against the snapshot like an upload's (the expected hashes are the
listing's LFS hashes; a mismatch is `hf.result_mismatch`, with the same agent-side
removal). Install is the same intent-and-rename path as an upload.

**Residuals (accepted).** The endpoint is trusted configuration.
- A redirect may target **any host** (also a loopback or link-local one) and is
  followed up to 10 times, refused only when it leaves https; it is followed
  **without the Authorization header** once the host differs. A download is bounded
  by the listed size and verified by hash before anything enters the layout; a
  listing JSON served by a redirect target could be reported, and it only carries
  names, sizes and ids.
- The `Link` header of a tree page is resolved against the **pre-redirect** URL, and
  a next page on another scheme or host than the endpoint is refused. A mirror that
  passes an upstream `Link` through (pointing at the original host) is therefore
  unsupported for repositories longer than one page.


### 11.1 GitHub releases

A storage agent that declares `storage_github` lists the releases of a GitHub repository and
downloads release assets as binary packages, verified by GitHub's per-asset SHA-256
([ADR-156](../09-architecture-decisions.md#adr-156--storage-servers-fetch-github-release-assets-verified-by-githubs-per-asset-sha-256)).
Both are transfer-document entries with results in the report (§8), sent only to an agent that
declares the feature; the gateway side (sources, listings, the asset picker) and the portal build on
them.

**Outbound policy.** The agent talks only to `api.github.com`, `github.com`,
`release-assets.githubusercontent.com` and `objects.githubusercontent.com`, https on the default port,
TLS 1.2 or later, never through an environment proxy, without transparent compression, following at
most 5 redirects. A request or a redirect to anything else is `github.host_not_allowed` and is never
sent. The optional token is read at every request from the environment variable named by
`storage_github_token_env` (file and environment only, `[A-Za-z_][A-Za-z0-9_]*`) and sent as
`Authorization: Bearer` only to `api.github.com` and `github.com`; it is dropped on every other host,
also after a redirect, and never logged, reported or put on a command line. Without one the agent is
unauthenticated (GitHub allows 60 API requests per hour).

**Listing.** A `github_lists` entry `{id, repo}` (`owner/name`) makes the agent fetch
`/repos/{owner}/{name}/releases?per_page=20` once (at most two listings, Hugging Face ones included,
run at a time) and keep the result until the entry leaves the document. The result `{id, releases[],
truncated?, error_code?, error_message?, rate_limit_reset?}` lists the releases newest first by
`published_at` (ties: the larger tag first), pre-releases included and drafts never; each release is
`{tag, published_at, prerelease?, assets[], assets_truncated?}` with at most 100 assets in the state
`uploaded`, each `{id, name, size, sha256?}`, where `sha256` is GitHub's `digest` when it is
`sha256:<64 hex>` and absent otherwise. A result encodes within 128 KiB (its oldest releases dropped,
`truncated`), and the GitHub results of one report within 256 KiB (a result that does not fit waits for
a later report). A failed listing keeps one of `github.invalid_request` (the repository is not
`owner/name` in GitHub's alphabet), `github.not_found`, `github.unauthorized`, `github.rate_limited`,
`github.unavailable`, `github.bad_response` or `github.host_not_allowed`. Any 429, and a 403 with
`x-ratelimit-remaining: 0` or a `Retry-After` (a secondary limit), is `github.rate_limited`; a
rate-limited listing carries the reset time when GitHub sent it (`x-ratelimit-reset`, or `Retry-After`).

**Import.** A `github_imports` entry `{job_id, package_id, repo, tag, asset_id, asset_name, size,
sha256, name, version, variant?, platform?, shared?}` is one job. The asset name must end in `.zip` or
`.tar.gz` (the archive format); the package is a binary at
`binaries/<name>/<version><ext>` or `binaries/<name>/<version>/<platform|_>/<variant|_><ext>`
(ADR-152). An entry without `sha256` fails at once with `github.asset_no_digest`, before any request;
any other invalid field is `github.invalid_request`. The agent downloads
`/repos/{owner}/{name}/releases/assets/{asset_id}` with `Accept: application/octet-stream`, which
redirects to an asset host; the download resumes with `Range` like a Hugging Face file (checkpointed
hash state, retries with backoff, `github.size_mismatch` for a body longer or shorter than `size`,
`github.no_space` and `github.io_failed` locally). The bytes must hash to `sha256`, else
`github.digest_mismatch`. The verified archive is inspected like an upload's ([§14](#14-archive-compatibility),
an `archive.*` code on refusal), so the done result carries `entries` with per-entry SHA-256 and the
descriptor, and it is installed through the same intent, content store and manifest as every other
ingest. A rate-limited download with a reset time waits until then (at most 65 minutes per wait and
24 hours in total per worker run, then it fails as `github.rate_limited`; a restart of the agent or of
the download starts the budget anew) without counting as a failed attempt; it gives its import slot
back while it waits, so other imports run, and reports `queued` with the reason `github.rate_limited`
in `error_code` (the reset time in `error_message`) until it holds a slot again. The gateway shows it
as the progress reason like `install.dependency_pending`, with the reset time as the bounded field
`progress.reset_at` (parsed from the message, which never reaches the portal); it is never a failure. Any other transient
failure, a 429 without a reset time included, counts like a Hugging Face one. The `tag` of an import is
informational: the asset is fetched by its id and verified by its digest, not checked against the tag.

**The gateway: sources.** `GET|POST /api/portal/storage-servers/{id}/github/sources` and
`PUT|DELETE .../github/sources/{sid}` (manage gate, like the Hugging Face endpoints) keep the
repositories a server follows in `storage_github_sources` (one row per server and repository, removed
with the server; [data model](../reference/data-model.md)). A source is `{repo, mode,
check_interval_seconds, keep_versions, tracked[]}`: `repo` is `owner/name` in GitHub's alphabet,
stored in lower case (GitHub's names are case-insensitive, so two spellings are one source) and
never changes after create; `mode` is `manual` (the default), `notify` or `auto`; the interval is 900
to 604800 seconds (default 21600); `keep_versions` 1 to 50 (default 3); `tracked` at most 64 entries
`{pattern, name, variant, platform, shared}`, each pattern a distinct asset name and the coordinates
valid package coordinates. A tracked entry must resolve without operator input: its pattern holds
`{build}` exactly once, and the pattern with a build in its place must give a `complete` guess (see
the asset guess below) whose version is that build and whose name, variant, platform and shared flag
are the entry's; for llama.cpp the asset `llama-b13335-bin-win-cuda-12.4-x64.zip` is tracked as that
name with `{build}` in place of `b13335`, with `llama`, `cuda-12.4` and `windows-x86_64`. A runtime
asset such as `cudart-llama-bin-…` (its name holds no build) and any asset of a repository without a
parser cannot be tracked; an automatic download attaches the runtime as a dependency instead.
Anything else is `400 storage.github_source_invalid` naming the field; a second source for the same
repository is `409 storage.github_source_exists`, an unknown one `404
storage.github_source_not_found`, more than 64 sources per server `400 storage.github_source_invalid`.
Creating a source needs an agent that declares `storage_github` (`409 storage.agent_too_old`
otherwise); listing, changing and deleting one do not. A source also carries `state`, `error` (a
code), `available_tag` and `last_checked_at`, which the scheduled check sets (below); switching a
source to `manual` clears `available_tag`, `state` and `error` (a manual source is never checked, so
they would never change again) and keeps `last_checked_at`.

**The gateway: listings.** `POST .../github/listings {repo}` (manage gate, `storage_github` required,
the role effective with a binaries directory) answers `201` with `{request_id, state, repo, error_code, rate_limit_reset,
truncated, releases[]}`; the id is `ghl_` plus 32 hex digits and the repository is lower-cased like a
source's. The request is cached **in the gateway's
memory** for 10 minutes and put into the document of the server (only an agent that declares
`storage_github` gets `github_lists`); the browser polls `GET .../github/listings/{rid}` (`no-store`).
The first result the agent reports for a request answers it, removes it from the document and pushes
the document; at most 8 listings per server are pending, 64 are cached overall and 4 answered ones per
server are kept (its oldest answered listing makes room), with `410 storage.github_listing_expired`,
`409 storage.github_listing_not_ready` and `429 storage.github_listing_limit` like a Hugging Face
listing. The GitHub results of a report count against the same limit of 64 list results per report as
the Hugging Face ones. The gateway validates a result (within the agent's 128 KiB per result, at most 100 releases with distinct valid tags,
at most 100 assets each with a distinct positive id, a valid name, a size within the upload bound and a
`sha256` of 64 lowercase hex digits or none) and fails an unusable one as `github.bad_response`. Each asset of a ready listing is
shown with `importable` (a GitHub SHA-256, a size and a `.zip` or `.tar.gz` name; nothing else can be
imported), a `guess` of its package coordinates and its `suggested_dependencies`.

**The asset guess.** `ParseReleaseAsset(repo, tag, asset)` pre-fills the picker and decides nothing.
For a repository named `llama.cpp` it reads `llama-<build>-bin-<os>-<variant…>-<arch>` as the package
`llama`, version `<build>`, the variant verbatim (empty when the name has none), and
`cudart-llama-bin-<os>-cuda-<X.Y>-<arch>` as the shared package `cudart-llama`, version `<X.Y>`,
variant `cuda-<X.Y>`. The platform maps `win` to `windows`, `ubuntu` and `linux` to `linux`, `macos`
to `darwin`, `x64` to `x86_64` and `arm64` to `aarch64` on Linux and `arm64` on macOS, as far as the
result is one of the platforms of [§7](#7-the-storage-catalog); any other combination (Windows arm64,
macOS x64) leaves the platform empty and the guess `complete: false`. Any other asset of the repository
is guessed as `llama` at the tag, and an asset of another repository as the repository name at the tag,
each only where the result is a valid segment. A suggested dependency is a shared asset of the same
release with the same variant and platform (`asset_id`), or, when the catalog already holds a ready
shared package with that asset's name, version, variant and platform from any source (an upload or an
extract too, which importing the asset again would collide with), that package (`shared_id`). A
release without such an asset suggests the ready shared packages imported from the repository with
the same variant and platform.

**The gateway: imports.** `POST .../github/imports {request_id, tag, assets[]}` (manage gate,
`storage_github` required, `storage_versions` for a variant or platform, a binaries directory; `201`
with the jobs) imports 1 to 100 importable assets of one release of a ready listing, each
`{asset_id, name, version, variant, platform, shared, depends_on_asset_ids, depends_on_shared_ids}`, as
binary packages: source `github`, the repository, tag and publication time of the release on the
package (`gh_repo`, `gh_tag`, `gh_published_at`, null when the release has no publication time), one archive file at the binary path with GitHub's
SHA-256 as its expected hash, and a queued `github_import` job each, shared assets first. Two choices
of the same package key, an asset chosen twice, or a dependency that is not another shared asset of the
request with a compatible platform is `400 storage.github_import_invalid` or `400
storage.invalid_dependency`; an existing shared dependency is checked like
[§7.1](#71-shared-packages), at most 32 per package and none for a shared one. The volume must hold the
assets plus this server's queued and running GitHub imports plus the margin, and every package key
follows the upload rules; a refused request creates nothing. The done report is checked against the
snapshot like a Hugging Face import's (the expected hash is GitHub's digest, a mismatch
`github.result_mismatch`).

**Dependency order.** A package that depends on an asset of the same request starts only once that
asset's job is done: the job snapshot records the dependency packages and their jobs, so the order
survives a gateway restart. While a dependency job is queued or running the import stays queued; when
one fails, is cancelled or is gone, the import and its package fail with `storage.invalid_dependency`.
When the import passes the server's cap and starts, its dependencies are checked again and recorded on
the package (a release pass that holds it back writes nothing); a failed import clears them, so a
failed package holds no dependency.

**Slots.** GitHub imports share the server's import cap with Hugging Face imports
(`storage_max_concurrent_transfers`); a running import whose newest report is `queued` with
`github.rate_limited` gave its slot back on the agent and does not count, so the next queued import is
released at once. This view is in memory only and is relearned from the next report after a gateway
restart. A GitHub import whose agent stops declaring `storage_github` fails with
`storage.agent_too_old` instead of being sent.

**The gateway: scheduled checks (`notify`, `auto`).** A gateway loop runs every minute
(`RunGitHubSourceChecks`) while the storage module is on. A source is **due** when its mode is
`notify` or `auto`, it tracks at least one asset, `check_interval_seconds` have passed since its
`last_checked_at` (never checked: at once) and since this gateway process last finished a check of it
(whatever the outcome), GitHub's reset time of a rate-limited check has passed, and neither a list
request of its own is outstanding nor its answer being applied. Only sources of servers whose agent
declares `storage_github`, with the role effective and a binaries directory, are checked. A due
source gets a list request through the same machinery as an operator's listing (the document's
`github_lists`, the 10-minute expiry), with two limits so operators are never starved: the scheduler
fills at most half of a server's 8 pending requests (4) and never pushes an answered listing out of
the 64-entry cache; when there is no room it skips the rest of the server's sources for this pass and
asks again on the next, without touching their state. An unanswered request that expires is simply
asked again. The agent's answer is applied when its report arrives; it never stays in the cache. An
answer that arrives while the storage module is off is dropped without an outcome (no import, no
state, no `last_checked_at`), and the first pass after the module is back asks again.
From the moment the answer is taken until its outcome is written the source counts as being applied,
so a pass meanwhile (an automatic download can take a while) does not ask GitHub again. The
in-process check times live in memory only and are dropped with their source (also a source removed
with its server, at the next pass); after a restart the persisted `last_checked_at` decides, so a
source whose last check failed is checked once at once.

- **A failed listing** sets `state` to `rate_limited` (for `github.rate_limited`) or `error` (any
  other `github.*` code), `error` to the code, and creates no job; `last_checked_at` and
  `available_tag` stay. The source is checked again one interval later, or at GitHub's reset time
  when that is later.
- **A ready listing** is judged per tracked asset: the asset of a release matches when its name is
  the pattern with a non-empty build in place of `{build}` and parses to the entry's coordinates at
  that build. The **newest** release carrying a match (by `published_at`, ties by the larger tag in
  byte order, the agent's order) is the candidate; older releases are never considered, so turning
  `auto` on never backfills and the first check takes only the newest release. The candidate is
  **new** unless a package of the server with source `github`, the source's repository and the
  entry's name, variant and platform, in any state but `failed`, has the candidate's tag or a
  release at least as new (`gh_published_at`, a missing one counting as the oldest; ties by tag). An
  imported package counts from the moment it is created (`ingesting`), so the next check does not
  fetch it again; a failed one does not, so a failed download is tried again at every check. A
  release imported by hand counts like an automatic one.
- **`notify`** sets `available_tag` to the newest new candidate's tag, or clears it when there is
  none. An operator's import of the noticed release clears it at once when that release then holds
  no candidate for any of the source's tracks (every tracked asset of it is catalogued); otherwise
  the notice goes at the first check after the release was downloaded.
- **`auto`** imports the new candidates, one import per release, through the gates, validation and
  admission of `POST .../github/imports` (the same planning, space check, collision rules, server
  cap and dependency order): each asset at its guess, with the suggested dependencies the picker
  would tick in advance (a ready shared package of the catalog by id, otherwise the release's
  runtime asset, imported once at its guess in the same request). The jobs have no initiating user
  (`initiated_by` is empty) and carry `"reason": "auto_download"` in their package snapshot
  ([§12](#12-ingest-jobs-progress-and-history)). An import that is refused
  (`storage.package_exists`, `storage.github_import_invalid`, `storage.space_insufficient` and the
  other admission codes) creates nothing and sets `state` `error` with that code, retried one
  interval later like a failed listing; imports of other releases made before it in the same check
  stay. `available_tag` is cleared. When a candidate's release already has a **failed** package of
  the asset (a download that failed before, which this check starts again), the check sets `state`
  `error` with that package's failure code, so a download that keeps failing stays visible; the
  first check after a successful download clears it.
- **A successful check** (notify, or auto with every import created or nothing new) clears `state`
  and `error` (except as just said) and sets `last_checked_at`, which is persisted, so a gateway
  restart does not check every source at once. A check whose catalog read fails changes nothing and
  is retried one interval later. A source switched to `manual` or deleted while its request was
  outstanding ignores the answer.

**The gateway: retention (`auto`).** The same scheduler pass removes old versions of the packages
an `auto` source downloaded (`applyRetention`); `manual` and `notify` sources, uploads and Hugging
Face imports are never cleaned up. The packages of a source are those with source `github` and the
source's repository in `gh_repo`, whether the scheduler or an operator imported them: a build
imported by hand counts in the order below and can be removed like an automatic one (exclude it to
keep it); a shared package needs more (below).

- **When.** Retention runs for an `auto` source in a pass when this process has not run it yet (so
  at the first pass after a gateway restart), when a job whose source is the storage server
  reported its outcome since the last run (an import, a copy, a done package delete; not a failed
  or cancelled delete, which is tried again at the next interval rather than at once), when an
  operator changed the source (a lower `keep_versions` or the switch back to `auto` applies at the
  next pass), when its last run waited (for imports or inventories) or failed, and otherwise once
  per check interval. It waits
  while a `github_import` of the repository on that server is queued or running, so a release is
  ranked only once all of its downloads have ended. Only servers that pass the scheduled check's
  gates (module on, `storage_github`, role effective with a binaries directory) are retained. The run
  marks live in memory only. Running it twice changes nothing: a package being deleted neither
  counts nor is deleted again.
- **Which versions stay.** Per track, the source's packages of one name, variant and platform that
  are not shared and are `ready` or `missing`, ordered newest first by `gh_published_at` (a missing
  publication time counting as the oldest, ties by the larger tag in byte order): the newest
  `keep_versions` **ready** ones stay, so a newer Vulkan build never pushes a CUDA build out. A
  `missing` package (drift) never fills a keep slot, so a build whose files went missing does not
  leave its track without a usable package; it goes only once it is older than the oldest ready
  package kept, and with fewer ready packages than `keep_versions` no package of the track goes. A `failed` package is the scheduler's retry
  and is never touched; an `ingesting` or `deleting` one is not counted.
- **What is never removed.** Of the older ones, a package stays when it is **installed** on any AI
  server, when it is **excluded from clean-up**, when a package that stays **depends** on it, and
  when a queued or running job works on it (a copy included: retention never cancels a copy, which
  an operator's delete would). Installed means a row of any AI server's installed-package inventory
  ([§19](#19-installed-packages-and-their-deletion)) whose `package_id` is the package's id: the agent's
  ledger record carries the id of the catalog package it was copied from, also after the package's
  content changed (an extract), so it is the inventory's most reliable key; a copy installs its
  shared dependencies under their own ids. Being installed counts whether or not an instance runs it.
- **Unknown inventories block everything.** An AI server that ever reported an install directory
  (the stored install capabilities; a copy needs one, so any other server holds no copied package)
  must have an inventory retention can trust: its agent declares `storage_target` and
  `runtime_installed_binaries`, this gateway process stored its inventory less than twice the
  agent's default report interval ago (60 minutes; the agent sends a changed inventory at once and
  an unchanged one every `system_report_interval`, 30 minutes by default), and every copy onto it
  reported `done` must be settled by a stored inventory: one that holds the copy (its rows'
  `install_job_id` is the copy job's id, so an inventory that arrived before the done report
  settles it at once), one stored after the done report with a row of the copied package on the
  copy's install target (an explicit copy of a shared package an earlier copy installed reports
  `done` with the earlier record, so no row carries its job id; a row stored before the done report
  may show a package removed since, and a native row says nothing about a copy into a WSL distro),
  or one stored more than 5 seconds after the done report that does not (the package was removed
  again; the grace covers an inventory sampled just before the install). Until then the done
  report may have run ahead of the inventory that shows the package. A copy that changes nothing in
  the agent's ledger sends no inventory at once: an explicit copy of a shared package the target
  already holds on its own (the gateway's inventory of it was stale) reports `done` with the
  earlier record, so the target blocks retention (`retention_blocked`) until the agent's next
  periodic report, up to 30 minutes with the default `system_report_interval`. A run reads a server's report
  time and its unsettled copies before its rows, so rows older than the report time a copy is
  judged by never settle it; storing an inventory drops the copies its time settles, and a copy
  older than twice the age limit is dropped when the next copy is noted (an inventory that old is
  stale and blocks by itself). The ingest stores one server's inventories one at a time and drops a
  report received before the newest stored one ([§19](#19-installed-packages-and-their-deletion)), so
  older rows never sit behind a newer report time. The receive times and the copy notes are taken
  from the monotonic clock, so a wall-clock step on the gateway host neither drops every later
  inventory as older nor lets an older inventory settle a newer copy; the order holds within one
  gateway process (the marks are memory only). A failed or cancelled copy the agent reports
  installed nothing (the agent undid it) and never blocks. A running copy the gateway gives up on
  itself (the sweeper fails it, for instance after 10 minutes of agent silence, or an operator
  cancels it) may still finish on its agent: its package counts as installed, without blocking the
  rest of the target, until an inventory stored more than 5 seconds after the gateway gave up
  settles it like a done copy (one that holds it keeps the package installed through its row; one
  without it ends the protection). Each later report in which the target still shows the copy
  running moves that point on (the 5 seconds then count from the newest such report), and a copy
  an inventory had already settled is noted again. If the agent finishes it, its late `done` turns
  it into a done copy; a late `failed` or `cancelled` (the agent undid it) drops its unsure note
  at once instead of waiting for an inventory, and never touches a done note; a cancel that races
  the `done` report never turns a done copy back into an unsure one. Residual: an agent that
  keeps running a given-up copy without reporting it (a long silence) is protected only until the
  first inventory stored more than 5 seconds after its last report. While any
  such server's inventory is unknown (not reported since the gateway started, or the agent's
  declaration is not known yet), unsupported or stale, the server counts as having every package
  installed: nothing is deleted, and the source shows `state` `retention_blocked` with `error`
  `storage.retention_blocked` until a run finds every inventory fresh. An offline copy target
  therefore stops all clean-up until it reports again or is removed from the gateway.
- **Shared packages.** After the builds, a shared package created from the source (source `github`,
  same repository) is removed when no package depends on it, it is not installed anywhere, not
  excluded and not busy, **and** retention released it: it was a dependency of a package a
  retention delete removed (the done delete job's snapshot lists the deleted package's
  `dependencies`), or the scheduler imported it (its `github_import` job carries `"reason":
  "auto_download"`). Both are read from the server's job history, so they hold across a gateway
  restart. A shared package an operator imported on purpose that never lost a dependant to retention
  is never removed by it, even when nothing depends on it. A dependant that is being deleted still
  depends on it, so the shared package goes on a later run, once the dependant's delete is done (the
  normal delete refuses a shared package with dependants). Shared packages from uploads, extracts or
  other repositories are never touched.
- **How.** Each removal is the normal package delete (`storage_delete` job, the package
  `deleting` until the agent confirms) with no initiating user and `"reason": "retention"` in the
  job's snapshot ([§12](#12-ingest-jobs-progress-and-history)). Every candidate is checked again
  under the catalog lock just before its delete (still not excluded, no job on it); a package the
  delete refuses then (`storage.package_busy`, among it a late extract result that may still change
  it, `storage.package_in_use`, or gone) is skipped for this run and logged, and the rest of the run
  goes on. A copy reported `done` after the run read the inventories stops the run's remaining
  deletes (the copied package may be among them, and the copy is noted before its job leaves the
  active set, so it is either still busy at the re-check or seen here); the next pass runs it again.
  A store error fails the run, which the next pass repeats. A change of a source after the pass
  read the server's sources keeps that source due: each source has a generation in memory that a
  change moves on, the pass reads the generations before the sources, and a run writes its mark
  only if its source's generation is still the one read then (also when the change lands while
  another source of the server is retained). The inventory marks of AI servers that no longer exist
  are dropped by the pass.
- **Source state precedence.** The source's `state` is shared with the scheduled check: a failed
  check (`rate_limited` or `error`) and a failing download (`error` with its code) come first and
  are never replaced by retention; `retention_blocked` is set only on a source without another
  state; a successful check clears its own states but keeps `retention_blocked`, which only a
  retention run that finds every inventory fresh clears; a successful retention never clears a
  check's state. Leaving mode `auto` clears `retention_blocked`.

**Excluding a package.** `PUT /api/portal/storage-servers/{id}/packages/{pkg}/exclude-from-cleanup
{"excluded": true|false}` (manage gate, like a delete; `excluded` is required) marks any package of
the server as excluded from the automatic retention, or lifts the mark, and answers the package
(`exclude_from_cleanup`, also in the catalog). The mark changes nothing else: an operator can still
delete an excluded package.

**The portal.** The catalog view of a storage server shows a **GitHub sources** section to a caller
with the manage right when the agent declares `storage_github` (the status' `github`). It adds a
repository (only the repository: a source added there is `manual` with the defaults) and removes one
after a confirmation (its packages stay). **Download** opens the asset picker: it requests a listing
and polls it once a second for at most a minute; a failed listing shows its code and, for
`github.rate_limited`, the reset time. The operator picks a release and ticks assets: an asset that
cannot be imported is shown disabled; a ticked asset's guessed name, version, variant, platform and
shared flag become editable. An incomplete guess needs a name and a variant typed before the request
can be sent; a complete guess without a variant (a CPU build such as `ubuntu-x64`) needs none. The
variant and platform show only when the agent declares `storage_versions`, the shared flag and the
suggested dependencies only with `storage_shared_packages`. The suggestions are ticked in advance;
ticking a suggested asset of the release ticks that asset for import too, and a dependency on an
asset that is not imported as a shared package is dropped from the request (its box is disabled,
with a hint, while that asset's shared flag is cleared). The jobs view labels a
`github_import` whose progress is `queued` with the reason `github.rate_limited` as waiting for the
GitHub rate limit, with `reset_at` in local time when present.

The sources table shows each source's mode and state: waiting for the GitHub rate limit
(`rate_limited`), the label of the code in `error` (`error`), clean-up waiting for the AI servers'
inventories (`retention_blocked`), or OK with the time of the last check (a `manual` source says it is
not checked automatically, a scheduled one that tracks nothing that nothing is checked). Only a `notify`
source shows its `available_tag` as "<tag> available", with a download action that opens the asset
picker at that release. The table reloads with the catalog's **Refresh** and after a download was
queued. **Settings** edits the mode, the check interval in hours (0.25 to 168, refused
in the browser outside these bounds; a refusal of the gateway shows its message), for `auto` the
versions kept per build (1 to 50) and the tracked assets, and saves them with one `PUT`. **Choose
assets** opens the asset picker in a track mode: only an asset with a `complete`, non-shared guess
whose version is the release tag, named in the asset once, can be ticked; its entry is the asset name
with that tag replaced by `{build}` and the guess's own coordinates (no operator overrides), and an
asset tracked already shows ticked. A shared runtime such as `cudart-llama-bin-…` cannot be ticked:
the automatic download attaches it as a dependency. The catalog shows **Exclude from clean-up** on
each GitHub package to a caller with the manage right (the gate of a delete) and updates the row from
the package the endpoint answers. The jobs view labels a job whose snapshot carries a `reason` as an
automatic download (`auto_download`) or as removed by retention (`retention`).

## 12. Ingest jobs, progress and history

A job is a row of `storage_jobs`: `kind` is `upload`, `hf_import`, `github_import` ([§11.1](#111-github-releases)), `storage_delete`,
`copy`, `delete_installed` ([§19](#19-installed-packages-and-their-deletion)) or `storage_extract`
([§7.2](#72-compare-and-extract); its `package_id` is the shared package, its snapshot also lists
the packages and files), `state` is `queued`, `running`, `done`, `failed` or
`cancelled`. The row carries the **package snapshot** (the package as it was when
the job was created), so the document is derived from the job alone and the history
survives the package. `GET /api/portal/storage-servers/{id}/jobs?active=1&limit=N`
(manage gate; `limit` default 50, at most 500, a bad value `400
storage.invalid_limit`) lists the jobs of the server newest first, each with
`id`, `kind`, `state`, `initiated_by(_name)`, `source_server_id`,
`target_server_id`, `package_id`, `error_code`, `error_message`, `package` (the
snapshot; a job the gateway created by itself has an empty `initiated_by` and the
snapshot's `reason`: `auto_download` for a scheduled GitHub download and `retention` for a
package delete of a source's automatic retention, whose snapshot also lists the deleted package's
`dependencies`, which releases them to retention's shared-package clean-up,
[§11.1](#111-github-releases)), `bytes_total`, `created_at`, `started_at`, `finished_at` and, while
running, `progress`. A server's list holds only the jobs whose **source** it is (filtered in
the store, `StorageJobsBySource`, so `limit` counts listed jobs only): its uploads, imports and
package deletes, and the copies it serves. Jobs that only **target** the server are AI-side
operations of a dual-role server and are not in this storage-scope list: a copy onto it is
listed in the server-scope list behind the AI gate, reduced when the caller cannot see the
source ([§16.5](#165-outcomes-cancel-and-progress)), and a `delete_installed` job (it has no
source) is shown by the installed-package view. Listing them here would hand a storage-side
manager a hidden source's id, files, hashes and Hugging Face origin.

**Progress** is volatile: the gateway keeps the newest report of each running job
in a registry in memory (`phase`, `bytes_done`, `bytes_total`, `rate_bps`,
`eta_seconds` derived from the rate and null while the rate is zero,
`current_file`, `updated_at`, each bounded, and while a GitHub import waits for a rate-limit reset
`reset_at`) and overlays it on the list. Only the
outcome is persisted. An entry is dropped when its job reaches a terminal report or
is cancelled, and pruned an hour after its last report.

**History is never pruned automatically.** The job rows, with their snapshots, are
the audit trail; the table has no foreign keys so it outlives packages and servers.

**Cancel.** `POST /api/portal/storage-jobs/{job}/cancel` (manage gate on the job's
server, for a copy the gate of [§16](#16-copy-jobs); `204`; `409 storage.job_finished` for a finished job; `409 storage.package_busy` for a running extract, which runs to its end) finishes a queued or
running job as `cancelled` and acts on the package: an `ingesting` package of
an upload or import becomes `failed` with `job.cancelled`, a `deleting` package
returns to the state its delete recorded (judged against the last inventory, or
`failed` for a rejected upload), a freed import slot starts the next queued import,
and the document is pushed, so the agent drops the job, removes its staging and
undoes a partial install.

**Late done reports.** If the agent finishes an upload or import **after** the
job was cancelled or failed by the sweeper (`job.agent_silent`, `upload.expired`),
its done report removes nothing by itself: the files are on disk but were never
verified or catalogued. The gateway creates one `storage_delete` job for it (its id
derived from the ingest job's id, so it is created once however often the agent
repeats the report, also across restarts) and marks the package `deleting` with
`job.cancelled_installed`; a failed delete restores `failed` with that code and the
name stays blocked until a delete through the agent succeeds. A cancel or sweep that
lands while a done outcome is being recorded takes the same path. A late extract result is settled instead
of removed: it is applied when it matches the job ([§7.2](#72-compare-and-extract)).

**The sweeper** runs every 30 s and fails a **running** job whose newest sign of
life is old: an agent-driven job (`hf_import`, `github_import`, `storage_delete`, `copy`, `delete_installed`, `storage_extract`) 10 minutes after
its start or last report (`job.agent_silent`), an `upload` 24 hours after its start
or its last relayed chunk (`upload.expired`; uploads are not judged by reports). The
silence is measured from **at least the gateway process start**, so a gateway
restart is never read as agent silence. The sweep also releases queued imports
and drops expired listings.

## 13. Drift

The agent rebuilds its on-disk inventory from its manifests **at start and every
5 minutes**: per package every catalogued file with its size, `-1` for a file that
is missing or not a regular file. It attaches the inventory to the telemetry sample
when it **changed**, and again with the periodic system report and after every
(re)connect. The gateway keeps the newest inventory of each server in memory and
judges the `ready` and `missing` packages against it: every catalogued file present
with the catalogued size is `ready`, anything else `missing` (`package.files_missing`).
A `missing` package is not copyable ([§16](#16-copy-jobs)) until it is deleted or its files
return, and the next inventory returns it to `ready`. Packages in another state are
changing and are left alone; an inventory id the catalog does not know is ignored.
A gateway restart with **no inventory yet** keeps the packages as they are: nothing
is judged until the agent reports. A package that leaves `deleting` without being
deleted is judged against the last inventory at once (no inventory: `missing` until
the next one). **Orphan packages**, an `ingesting` or `deleting` package with
no queued or running job, are deletable like a `missing` one; creation writes the
job before its package for exactly this reason.

Adopting a package into the content store ([§7](#7-the-storage-catalog)) never changes a file's
size, so it never moves a package to `missing`. A file replaced by a link to its blob carries the
blob's mtime; the adopt pass rewrites that file's mtime in the manifest at once, so serving, which
trusts the recorded SHA-256 only while size and mtime match ([§16.2](#162-queueing-grants-and-expiry)), does
not hash it afresh. A stop between the rename and the manifest write leaves the old mtime, and the
next pass hashes the file and refreshes it. The temporary `<file>.op-adopt` links are never in a
manifest, so neither the inventory nor the catalog sees them.

## 14. Archive compatibility

A binary is one archive, `zip` or `tar.gz`. The agent inspects it completely
(`internal/pkgfmt`): every entry is validated, every file streamed through a
size-capped reader that computes SHA-256 and CRC-32 (header sizes are never
trusted), symlinks, special files, unsafe paths and duplicates are refused, at most
10 000 entries and 32 GiB unpacked. The verdict does not depend on the host OS.
Packaging with a normal `zip`, `tar.exe -a` or `tar czf` works. Three deviations
matter in practice:

- A ZIP **root entry** (`./`) that is a pure empty directory is accepted, which is
  what `bsdtar` and Windows `tar.exe -a` write; a root entry that carries data is
  refused.
- Refused ZIP shapes: `bsdtar` writing to stdout (zero padding after the end of
  central directory record), Info-ZIP `zip -fz -` (malformed offsets), and Stored
  entries with a data descriptor whose content contains the descriptor signature
  `PK\x07\x08`.
- A `tar.gz` may carry up to 1 MiB of zero padding after the end marker, nothing
  else.

**Executable bits.** An entry is executable in the listing when its Unix mode has the owner
execute bit: a `tar.gz` header's mode, a ZIP entry's mode only when the ZIP's "version made by"
names a Unix or macOS creator (Go's `archive/zip`). A ZIP made on Windows (7-Zip,
`Compress-Archive`, `tar.exe -a`: creator FAT, NTFS or VFAT) carries no Unix mode, so **none** of
its entries is executable in the listing, not even an `.exe`. The listing stays this
host-independent verdict, because the gateway stores it with the package and the extraction on
the target requires it bit for bit ([§16.4](#164-the-target-pulls-verifies-and-installs)). A
Windows host derives executability from the name when it records the install
([§17](#17-the-install-ledger)).

**The descriptor.** A root entry `op-package.json` (a file, not a directory) makes the archive an
**install package**, and the inspection parses it with the same walk (`pkgfmt.ParseDescriptor`
and `Descriptor.CheckAgainst`): at most 64 KiB, one JSON object with no unknown field and no
trailing data, `platform` one of `linux-x86_64`, `linux-aarch64`, `darwin-arm64` and
`windows-x86_64`, an optional `install_script` that must be a file of the archive and is refused
for `windows-x86_64`, `entrypoints` (1 to 16 with a script, 0 to 16 without), each path a clean
relative archive name without a backslash, and an informational `network` flag. Without a
script every entry point must be an executable file of the archive (for `windows-x86_64` a
`.exe` counts as executable); with one the entry points name files of the tree the script leaves,
which are checked after it ran. A violation refuses the archive with `archive.descriptor_invalid`,
at ingest and again at extraction on the target. An archive without the file is a **legacy**
package. The gateway keeps its own copy of these rules (`internal/portal/storage_descriptor.go`;
it cannot import the agent's module) and checks a reported descriptor again before it stores it,
refusing the ingest with the same code when it does not validate ([§7](#7-the-storage-catalog)). What the target does with
it is [§20](#20-install-packages-descriptor-scripts-and-snapshots).

## 15. Runtime state and the single gateway process

The storage state that is **not** in the store lives in the memory of the one
gateway process: the Hugging Face listing cache, the relayed-chunk times of
uploads (the upload sweeper's measure), the last inventory of each server, the live
progress registry, the process start the sweeper measures silence from, the last
capability digest and access-policy port per server, the last good derivation of each running copy and when its
current run of failures began (with the opened copy secret, never logged), and the mutex that serializes
catalog changes and the import queue (`catalogMu`). The gateway is deliberately
deployed with `replicas: 1` (the shipped Kubernetes manifest requires it, also
for the peer identity of its mesh sidecar); a second replica would drop a
listing result that lands on another process and break the import cap. High
availability would have to move this state into the store.

## 16. Copy jobs

A copy job brings one `ready` package of a storage server onto an AI server. The
**target pulls** ([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)):
the gateway only decides, hands both agents their halves of the transfer document
([§8](#8-the-transfer-document-and-reports)) and records what they report; the bytes go
from the storage listener to the target and never through the gateway.

### 16.1 Creating copies

- `GET /api/portal/storage-servers/{id}/packages/{pkg}/copy-targets` answers
  `{"data":[{server_id, name, target, target_label, platform, platform_warning, eligible,
  reason?, fits?, free_bytes?, required_bytes?, distro_stopped?, keep?}]}`: one row per **copy
  target** of every AI server the caller manages (`authorizeServer`) except the source, with the
  verdict below. A server always has the row `native` (its own host); an agent that declares
  `install_wsl_targets` adds one row `wsl:<distro>` per WSL install root it reports
  ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). `target_label` is `native` or the distro, `platform` the target's package platform,
  `platform_warning` marks a package offered without a platform match (below), and
  `distro_stopped` a WSL target whose distro is stopped while its helper was ok when it last ran:
  a copy there starts the distro.
- `POST /api/portal/storage-servers/{id}/packages/{pkg}/copies` takes
  `{"targets":[{server_id, target}]}` (`target` `native`, also when empty, or `wsl:<distro>`), or
  the older `{"target_server_ids":[...]}`, which copies natively; both at once is `400
  storage.copy_invalid`. After a repeated target is collapsed into its first occurrence 1 to 32
  remain, each server id a safe segment and each target well formed, else `400
  storage.copy_invalid`; a duplicate is not an error. It answers `200 {"data":[{target_server_id,
  target, job?, error_code?}]}`, one result per target in request order: the queued job, or the
  code the target was refused with. Targets are independent: one refusal or store failure
  (`storage.copy_failed`) leaves the others queued.

**Authorization.** The source must be catalog-visible to the caller
(`authorizeStorageCatalog`, the read gate of [§2](#2-rights); else `404 server.not_found`),
the package must belong to it and be `ready` (a `missing`, `ingesting`, `failed` or
`deleting` one, or a binary whose entry manifest is unreadable, is `409
storage.package_not_ready`; another server's package is `404 storage.package_not_found`),
and every target must pass `authorizeServer` (an `ai`-role server the caller manages).
A target that fails it, does not exist, lacks the `ai` role or is the source itself
answers `server.not_found` as **its** result code, not a request error. A caller with
only the viewer tier can therefore see the catalog and start a copy onto a server they
manage; that is deliberate, the right to copy is the right to write to the target.
The job records the initiating user.

**Verdict per target**, in this order, each the `reason` of `copy-targets` and the
result `error_code` of `copies` (`copyVerdict` and `copyPackageVerdict` in
`internal/portal/service_storage_copies.go`):

| Code | Meaning |
|---|---|
| `copy.target_not_configured` | The target's agent did not declare `storage_target`, or reported no install directory; also a WSL target the agent does not report, or one of an agent that does not declare `install_wsl_targets` |
| `copy.kind_not_configured` | It has no **native** install directory for the package's kind (`install_binaries` for a binary, `install_models` for a model); a WSL target needs it too, because a WSL copy stages natively |
| `copy.helper_unavailable` | A WSL target whose helper is not `ok`, unless the distro is `stopped` and its last check of the running distro was `ok` |
| `copy.scripts_unsupported` | A script package onto an agent that does not declare `install_scripts` (it would install the archive and never run the script) |
| `copy.agent_too_old` | A package that lands at a path an older agent cannot represent or check (a non-empty variant, a model with a version, or a binary whose platform did not come from a descriptor) onto an agent that does not declare `storage_versions`; checked before the platform; a legacy package (all three empty) is never refused with it. A shared package, or one with dependencies, onto an agent that does not declare `storage_shared_packages` is refused with the same code, checked before the versions rule |
| `copy.dependencies_unsupported` | A shared package, or a package with dependencies, onto a WSL target ([§7.1](#71-shared-packages)); checked right after the helper check |
| `copy.platform_mismatch` | A binary whose platform (the descriptor's, else the package's own `platform` column) is not the target's; a binary without a descriptor into a WSL target |
| `copy.scripts_not_allowed` | A script package onto a target whose effective script opt-in is off (the `install` block's `allow_scripts` natively, the row's `allow_scripts` in WSL) |
| `copy.already_present` | The target's installed inventory ([§19](#19-installed-packages-and-their-deletion)) holds, **on that target**, a package with the same kind, category, name, version and variant **and** the same digest, unless that package is shared and held only as a dependency (`keep`, below) |
| `copy.collision` | It holds a package at the same coordinates on that target with a **different** digest; a copy never overwrites |
| `copy.installed_earlier` | The different digest is one this very catalog package had earlier (the row's `package_id` is the package and the digest is in its content history, [§7.2](#72-compare-and-extract)): the files were replaced since. Not a collision, but still no job: nothing is copied over the installed content |
| `copy.already_running` | A queued or running copy of this package onto this server and target exists (a native copy and one into a distro of the same server are independent; also re-checked under the catalog lock at insert time); a running copy that is a dependency job (`as_dependency`) does not refuse an explicit copy, which waits for it (`keep`, below) |
| `copy.no_network_path` | No allowed path ([§16.3](#163-network-path-and-transport)) |
| `copy.space_unknown` | A native target: no disk sample of the last 10 minutes names the install directory's kind |
| `copy.space_insufficient` | The free bytes are below `size + unpacked bytes + margin` (margin `max(1 GiB, bytes/50)` of that sum): natively the newest such sample's, in WSL the root's last reported `free_bytes` |

**Platform matching** applies to binaries only; a model goes to any platform. A legacy binary
goes natively only, offered with `platform_warning`. A binary without a descriptor but with a
`platform` column also goes natively only (only a package with a descriptor can go to a WSL
target): a target that reports another platform refuses it with `copy.platform_mismatch`, one
that reports the same takes it without a warning, one that reports none takes it with
`platform_warning`. A script-less binary with a descriptor
whose platform differs from the target's is `copy.platform_mismatch`, except natively on a
target that reports no platform (an agent before 0.29.0, or a host that is none of the four
platforms): it is offered with `platform_warning` like a legacy package, and such an agent
installs it as a plain archive without enforcing the descriptor's entry-point limit. A script
package always needs an exact platform match. A WSL target without a reported `free_bytes` (no
ok `statfs` yet) skips the space verdict and is eligible without `fits`: the agent reserves the
space at admission and fails closed (`install.no_space`, `install.space_unknown`).

The two inventory verdicts apply only to a target whose agent declares
`runtime_installed_binaries` and `storage_target` (it reports the inventory); for any other
target the agent's own admission check is the guard (`install.target_exists`,
[§16.4](#164-the-target-pulls-verifies-and-installs)). The **digest** is the agent's
`pkgfmt.PackageDigest` and the gateway's `catalogPackageDigest`, the same function: hex
SHA-256 over `rel_path NUL sha256 LF` for every file of the package, sorted by `rel_path`
(ties by hash); for a binary the files are its one archive, for a model its files. Neither
refusal creates a job. An equal digest anywhere among the rows at those coordinates wins over a
collision. Only rows of the package's own sharedness count (`shared` equal): a shared package
installs below `.shared/` and a plain one does not, so a plain row with a shared package's
coordinates and digest neither makes it present (its dependants would wait for it forever) nor
collides with it, and the agent likewise satisfies a dependency only with a shared record.

**Keep as an installed package.** A shared package the agent holds only as a dependency
(`shared` and `as_dependency` in its inventory row) disappears with its last dependant
([§19](#19-installed-packages-and-their-deletion)). An explicit copy of that same package (equal
coordinates **and** digest) onto that target is therefore not `copy.already_present`: the row is
`eligible` with `keep: true`, without a space verdict (nothing is pulled), and the copy creates a
job whose entry carries no `as_dependency`. The agent finds the identical package already
installed, clears its `as_dependency` mark and reports the job `done` without a pull, so the
package stays when its dependants go. A non-dependency row with an equal digest still answers
`copy.already_present`, and wins over a dependency row. The same holds while a dependency job of
the package onto that target is still queued or running: the explicit copy is `eligible` with
`keep: true`, its job waits for that dependency job like a dependant (it lists the job among the
jobs it waits for, fails with `copy.dependency_failed` if that job fails) and then clears the mark
the same way. A second explicit copy is `copy.already_running`, and a dependency job is never
created next to an active copy of the same package onto the same target. A `keep` row never hides
a `copy.collision` at other coordinates or a refusal checked before it (target, kind, helper,
scripts, agent version, platform, network path).

**The job** is a queued `storage_jobs` row of kind `copy` with `source_server_id`,
`target_server_id`, `install_target` (`native` or `wsl:<distro>`), the initiating user, `bytes_total` = the package's archive or file
size, a fresh 32-byte secret sealed like an upload's and a **package snapshot**. The
snapshot is the package as it was then; a binary also carries its archive `entries`
listing and `unpacked_bytes`, and both agents' entries are built from the snapshot,
never from the live package row, so the package changing later cannot change a running
copy. A script package's snapshot is marked `install_script`, and every delivery checks that the
target agent still declares what the copy needs: a target that withdrew `install_scripts` (for a
script package) or `install_wsl_targets` (for a WSL target) fails the job permanently with
`copy.scripts_unsupported` or `copy.target_not_configured`. Creating the job first runs the storage policy pass
([§16.6](#166-the-netbird-path)) and then releases the queued jobs of the source and every
target.

**Dependencies.** A package with dependencies is copied together with the shared packages it
needs. For each dependency the target's installed inventory is read like the verdict above: one
already installed there (same coordinates **and** digest) needs nothing, except one installed only
as a dependency while a delete of one of its dependants (an installed package listing it by key and
digest) is active on the target: the agent may remove it with that delete, so it counts as absent
and gets a dependency job (which the agent reports `done` at once while the package is still
installed; while the document carries that job the agent keeps the package, whichever runs first,
[§19](#19-installed-packages-and-their-deletion)); a queued or running copy
of it onto the same target is waited for (no second job); any other gets a copy job of its own,
created **before** the dependant's in the same request and judged like a direct copy (a
dependency the target cannot take refuses the dependant with that dependency's reason code, and a
different package at the dependency's coordinates is `copy.collision`). The dependant's job keeps
the dependency package ids, the ids of the jobs it waits for and the dependency references in its
snapshot. Its agent entry lists the dependencies as references by **key and digest**
(`dependencies: [{kind, category, name, version, variant, digest}]`, the digest being the
package digest the install record carries): package ids are per storage server and mean nothing
to the agent, and "installed" is judged by key and digest here as well. A shared package's entry
carries `shared: true`, and the entry of a dependency job the request created carries
`as_dependency: true` (kept in its snapshot, so a gateway restart keeps it): the agent removes
such a shared package again with its last dependant ([§19](#19-installed-packages-and-their-deletion)).
A shared package copied on its own, or one whose running copy a dependant waits for, carries no
mark. The
dependant is **not started** until every such job is `done`; when one ends `failed` or
`cancelled` (or its record is gone) the dependant fails with `copy.dependency_failed`, in the
release pass that every outcome, cancel and sweeper tick runs. A dependency that is not `ready` (or whose
manifest is unusable) refuses the whole copy request with `409 storage.package_not_ready`, like the
package itself; `GET .../copy-targets` judges the package only, never its dependencies. A queued
copy whose snapshot cannot be read fails closed with `job.snapshot_invalid`. The agent admits the dependant
only once a committed shared record with equal kind, category, name, version, variant and digest
exists for each reference.

### 16.2 Queueing, grants and expiry

A queued copy is **released** to `running` oldest first while **both** the source's
running Hugging Face imports plus running copies are below the source's
`max_concurrent_transfers` (the `storage` capability block, default 2) **and** the
target's running copies are below the target's own (the `install` block, default 2). The
release runs on creation, on every outcome and cancel, and in the sweeper, under the
catalog lock with a conditional `queued` to `running` transition, so two releases never
start one job twice nor exceed a cap. Releasing sets `expires_at = release + 24 h`
(`CopyGrantTTL`). A `queued` report from the target (it holds more entries than its local
cap runs) only updates live progress and counts as a sign of life; it never changes
the job's state.

A running copy appears in two documents:

- the **storage server's** `grants[]` entry: job id, package id, the gateway manifest
  (files with sizes and SHA-256), `requester_addrs` (the addresses the target will
  connect from), the SHA-256 of the secret and the expiry; and
- the **target's** `target.copies[]` entry ([§8](#8-the-transfer-document-and-reports)):
  the manifest, the source endpoint, the plaintext secret and the expiry.

**The storage listener serves a grant** on `GET`/`HEAD /v1/copies/{job}/files/{index}`
(`internal/storage/serve.go`). The checks run in this order and no byte is written before
all of them pass:

| # | Check | Refusal |
|---|---|---|
| 1 | The job is a grant of the current document | `404 copy.grant_unknown` |
| 2 | The grant has not expired | `410 copy.grant_expired` |
| 3 | The bearer's SHA-256 equals `secret_sha256`, compared in constant time | `401 copy.unauthorized` |
| 4 | The remote IP is one of `requester_addrs` | `403 copy.source_refused` |
| 5 | The file index is inside the manifest | `404 copy.file_unknown` |
| 6 | The package's local manifest exists and the file still has the grant's size and SHA-256 | `409 copy.source_changed` (an unreadable manifest is `500 copy.io_failed`) |

Step 6 trusts the file's recorded SHA-256 only while its size and mtime equal the local
manifest's; otherwise the file is **re-hashed before serving**. That hash is memoized and
single-flight: the memo holds **one entry per served file**, keyed by `(storage root,
rel path)`, and the entry records the size and mtime it was computed for. A request at the same
size and mtime joins or reuses it, so several requests, or the retries of one target, share one
pass over the file; a request that sees another size or mtime cancels the stale entry and
starts a new one. The memo is therefore bounded by the number of package files. A running
rehash outlives its first requester, so a retry finds it; it is cancelled only when no grant
references it any more or the server closes. It is the only check that can take long, which is why the target treats its
30 s header timeout as retryable. The response is a single range
(`bytes=N-` or `bytes=N-M`; anything else serves the whole file, a start beyond the end is
`416 copy.range_invalid`) with `Accept-Ranges: bytes` and `Cache-Control: no-store`. A grant
that leaves the document aborts the responses in flight on it (the connection is cut, so the
client sees a short body); expiry is not re-checked mid-stream. `storage_max_transfer_mbps`
paces the body ([§4](#4-agent-directories)). The sweeper fails a running copy whose
`expires_at` has passed with `copy.grant_expired`.

### 16.3 Network path and transport

The gateway picks the path per job (`copyNetworkPath`), mesh first:

1. **Mesh**, when both servers are NetBird-enabled with a tracking group and a known mesh
   address: the host is the source's `netbird_ip`, the requester the target's.
2. **LAN**, otherwise: the host is the source's effective LAN address (the `LANResolutionOf`
   rule of [Networking & Mesh §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc), or its
   domain), the requester addresses are the target's `LANResolutionOf(...).IdentityIPs`. It is
   allowed **only when the listener serves TLS, or the host and every requester address are
   loopback**.
3. Anything else, a listener that is not listening, or a TLS listener without a certificate
   row for the source is `copy.no_network_path`.

The path is derived again on every document, so an address that heals is picked up. For a
TLS listener the entry carries the certificate domain as `server_name`. The target adopts a
changed path for a copy that is queued or already running: the entry's `source` (host, port,
`tls`, `server_name`) of the latest document replaces the one the job was admitted with, and the
pull reads it for every request attempt. A running job therefore continues from the new endpoint
at its next attempt (a dropped connection, the next file), resuming its staged bytes with a
`Range` request, instead of retrying the old endpoint until `copy.source_unreachable`. This
covers a listener that switches to TLS when its first leaf arrives, a new mesh or LAN address and
a changed `storage_listen_port`. Every target check below runs again on each new endpoint.

The **target refuses independently**: plaintext only to a mesh (`100.64.0.0/10`) or
loopback address (`copy.plaintext_refused`), however the gateway's document says, for the
admitted endpoint and for every later one. TLS is
verified against the agent's trust store (`trust.Store.ClientTLSConfig`: system roots plus
the gateway's CA bundle) with `ServerName` set to the entry's `server_name`; this check
ignores `tls_insecure`, so a storage copy always verifies the storage server's certificate
([Certificates & TLS §8](certificates-tls.md#8-ca-trusting-outbound-transport-server-agent)).
A verification failure is terminal, `copy.tls_verify_failed`. The client follows no
redirect (it would bypass the plaintext rule and forward the secret) and reads no proxy
from the environment. The storage listener's own transport rule is
[§9](#9-the-storage-listener).

**Derivation grace.** A derivation can fail on a reported value that may heal (no
network path, an unopenable secret). For each running copy the gateway keeps the last good
derivation in memory (path with requester addresses, and the opened secret). While a fresh
derivation fails it keeps delivering the last good one, and the sweeper fails the job with
`copy.no_network_path` or `copy.secret_unavailable` only once the failure has lasted
`CopyDerivationGrace` = 5 minutes (the agent's retry budget), measured from the first
failure seen by this process. A gateway that restarted has no last good derivation: the
documents of the affected servers are then **held** (`503 transfers.copy_derivation_pending`)
for the same grace instead of omitting the copy, because an agent that receives a document
without it deletes the copy's staging. A permanent condition (a server deleted, an
unreadable snapshot, no expiry) fails the job at once. A derivation that heals pushes both
agents' documents. A sweeper also fails an active copy whose source or target no longer
exists (`job.server_deleted`) and a queued or running copy whose source lost the `storage`
role or whose target lost the role the copy needs (`server.not_found`): the `workload` role for
a copy of an image package (its snapshot's kind is `image`,
[Workload Images §8](workload-images.md#8-rollout-to-workload-servers)), the `ai` role for
every other copy. A copy whose snapshot cannot be read is judged by `ai` and fails on its
snapshot anyway.

**A copy past its pull no longer needs its source.** Once the target has reported `installing`,
`scripting`, `importing` or `preparing` (the phase is remembered in memory per running copy), a failure that concerns only the
pull, no network path, an unopenable secret or a deleted source server, neither fails the job nor
holds the documents: the copy is delivered with its last good derivation or without a source
endpoint, is exempt from the grace, and the sweeper skips its source. Failing it would cancel a
running install script ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

### 16.4 The target pulls, verifies and installs

`server-agent/internal/install` is the target side (a `transfer.Consumer`). Everything it
writes is below its configured install directories, through an `os.Root`; staging is
`<install_dir>/.staging/<job-id>/` and the final path is **computed by the agent** from its
config and validated segments, never received: `<install_binaries_dir>/<name>/<version>[/<variant>]/`
for a binary, `<install_models_dir>/<category>/<name>[/<version>[/<variant>]]/` for a model
(a model variant requires a version). Each set field adds one segment, so packages of
different versions or variants install side by side; a package without them keeps its
legacy path. The platform adds no segment: an AI server has one platform per install
directory. A final path that lies **inside, or would contain,** the directory of another
recorded package (committed or pending) is refused with `install.target_nested`, at
admission and again right before the rename (the ledger's `Begin` checks it under its
lock). Segments are compared, not string prefixes, and a path equal to a recorded one is
not nesting: it keeps the `install.target_exists` and re-install handling below.

1. **Admission.** A new entry is validated (kind, ids, a non-empty manifest of lowercase hex
   SHA-256s, no duplicate or nested `rel_path` compared case-insensitively, a binary with
   exactly one archive of a known format and a readable entry listing, the source port).
   The final path must not exist (`install.target_exists`, an existing path is never
   overwritten, whatever it holds), with one exception: when the ledger holds a **committed
   record of this very job** at exactly that final path and kind, the job is already installed
   (a done report was lost, or the install was reconciled at start, [§17](#17-the-install-ledger))
   and it reports `done` with the record's files instead. The volume must hold the missing
   bytes plus the unpacked size, for a binary the **larger** of the document's
   `unpacked_bytes` and the sum of the entry listing's file sizes (a document understating
   the unpacked size cannot undercut the reservation): the agent reserves the **padded**
   need (`diskspace.SafetyMargin`) per job before writing and fails closed (`install.no_space`, or `install.space_unknown` when
   the free space cannot be read). A refused job is reported `failed` and its staging
   removed. At most `storage_max_concurrent_transfers` admitted jobs run; the rest report
   `queued`. A copy without a secret (the sealed cache could not be opened,
   [§8](#8-the-transfer-document-and-reports)) is not runnable and waits for the document
   that carries it.
2. **Pull.** Each manifest file is pulled in order, **resumably**, into
   `.staging/<job>/files/<index>` (a model, index-named like uploads) or
   `.staging/<job>/archive.<zip|tar.gz>` (a binary), through an append-only file whose
   SHA-256 state is checkpointed every 64 MiB and at the end of each request
   (`internal/resumable`). A restart continues from the checkpoint with a `Range` request; a
   file already staged to its full size goes straight to verification. The bearer is the
   job's secret. Timeouts: dial 10 s, TLS handshake 10 s, response header 30 s, a body that
   stops flowing 60 s.
3. **Verify.** Each file's SHA-256 is compared with the **gateway manifest** in the
   document, never with a value the storage agent reports (`copy.hash_mismatch`, the staged
   file is discarded; `copy.size_mismatch` for more or fewer bytes than the manifest). The
   digest is the hash state carried along while the bytes were written (checkpointed and
   restored on resume); the staged file is not read again for it. A binary's files are hashed
   again by the extraction (step 4); a model's verified files are renamed into place without
   another read, so bytes changed inside `.staging` after they were written (bit rot, or a
   local account writing into the install directory) would be installed and recorded under the
   manifest hashes. `.staging` lies inside the install directory, so this is the same trust
   boundary as the installed-binary verification: the install directories must be writable only
   by the agent's account ([§18](#18-installed-binaries-the-local-opt-in)).
4. **Extract or assemble.** A binary's archive is inspected and extracted again by
   `pkgfmt.Extract` (the same walk and refusal rules as at ingest, [§14](#14-archive-compatibility))
   into `.staging/<job>/tree` through an `os.Root` anchored there, requiring **exactly** the
   entry listing in the document: same paths, kinds, executable bits, and for every file the
   same size and SHA-256 (`archive.listing_mismatch`, or the ingest refusals
   `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`,
   `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`,
   `archive.too_large`). Files are created with `O_EXCL`, links never, an executable entry
   `0755`, every other file and a model's files `0644`. Extraction is cancellable. A model's
   verified files are renamed into the `rel_path` tree.
5. **Rename and record.** Under one install lock the agent re-checks that the final path is
   absent, writes the ledger record as **pending** (`Begin`, persisted before anything moves; a
   failure is `install.record_failed` with nothing touched), creates the parent and renames the
   tree onto it, then **commits** the record (`Commit`). A package therefore becomes visible at
   its final path only after **every** file matched the manifest, in one step, and is
   recorded before it is visible. The report is then `done` with `result {path, files}`. A
   cancel that arrives during the rename, or a failed commit, moves the tree back into staging
   and drops the pending record (a failed commit reports `install.record_failed`); if the move
   back fails (a Windows open handle) and something remains at the final path, the pending
   record is **kept** for the reconcile at the next start ([§17](#17-the-install-ledger)).

**Install packages change the flow after step 4** ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). The target reads the descriptor
from its own extracted tree. A **scripted** package is checked first (`install.scripts_not_allowed`,
`install.platform_mismatch`, `install.script_root_refused`, `install.ledger_unavailable`, all
before anything moves), then step 5 writes the pending record in phase `scripting` and renames,
and the script runs at the final path (phase `scripting`); the tree is sealed and snapshotted and
the record committed only after it succeeded, and the `done` result carries the
`snapshot_digest`. Any failure removes the tree from the final path and drops the record. A
script-less package with a descriptor follows the steps above unchanged; its record keeps the
descriptor, which limits what may start to its declared entry points (none, when it declares
none). A copy into a **WSL** target pulls and verifies exactly
as above, natively, then streams into the distro through the helper ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

**Shared packages and dependants** ([§7.1](#71-shared-packages); agent feature
`storage_shared_packages`). A shared package (`package.shared`) installs **once**, natively,
below `.shared/` of its kind's install directory with the same segment rules:
`<install_binaries_dir>/.shared/<name>/<version>[/<variant>]/` or
`<install_models_dir>/.shared/<category>/<name>[/<version>[/<variant>]]/`
(`pkgfmt.ValidSegment` refuses a leading dot, so no package path can reach into `.shared`). Its
record carries `Shared`, and `AsDependency` when the entry carried `as_dependency`. A shared
copy whose final path already holds a committed shared record with the same key and digest
(installed by an earlier job) reports `done` with that record instead of
`install.target_exists`; an explicit copy (without `as_dependency`) clears the record's
`AsDependency`, so it is then kept after its last dependant. A copy with `dependencies` is
admitted at once (validation, final path, space) but **not started** while any reference lacks
a committed shared record with equal kind, category, name, version, variant and digest that is
not being deleted: it reports `queued` with `error_code` `install.dependency_pending` (a reason,
never a failure; the gateway treats any non-terminal phase as progress) and starts as soon as the
dependency commits. It waits only while that can happen: a reference that no committed record
satisfies (one being deleted counts, its delete may still be refused) and that no shared copy of
the current document installs fails the copy at once, at admission or at a later readiness
refresh, with `install.dependency_missing` and nothing pulled. The gateway releases a dependant
only once its dependency jobs are done and creates none for a package it believes installed, so
such a reference means the package was removed after the gateway last saw it (an auto-removal
with its last dependant inside the inventory window); the operator's retry then gets a dependency
job. The dependencies of a document's new copies are also protected from the moment the
document is applied, before any delete of the same document runs, until their admission counts
them as live dependants: a delete of the last installed dependant in the same document never
auto-removes a package a new copy needs. Likewise a package the current document carries a shared
copy of (the gateway's dependency job for a package it counts as absent while such a delete is
active, [§16.1](#161-creating-copies)) is never auto-removed while the document carries it, whichever
of the delete and the copy's admission runs first, so that copy is answered `done` with the
installed package. The scheduler and the report never ask the ledger under the installer's
state lock (the ledger may be writing its file): the job's readiness is cached, computed at
admission and refreshed outside that lock on every ledger change (committed set or deleting
mark) and after every document. Under the install lock, right before its `Begin`, the dependencies are
checked again: one deleted since the job started fails it `install.dependency_missing` with
nothing installed. From its `Begin` on the pending record counts as a dependant, so a delete of
the shared package refuses ([§19](#19-installed-packages-and-their-deletion)). The record keeps
the references (`Dependencies`). Defensively the agent refuses what the gateway never sends: a
shared package or a dependant into a WSL target (`install.dependencies_unsupported`), either
without a ledger (`install.ledger_unavailable`), and an inconsistent entry (`as_dependency`
without `shared`, a shared package with dependencies, more than 32, repeated or malformed
references, a binary reference with a category: `copy.invalid_job`).

Phases reported upward: `queued`, `transferring`, `verifying`, `extracting` (binary),
`installing`, `scripting` (a scripted package), `importing` and `preparing` (an image copy,
[Workload Images §9](workload-images.md#9-the-copy-on-the-workload-server)), then `done`, `failed` or `cancelled`. Retries: a connection error, a `5xx`, a
header timeout and `404 copy.grant_unknown` (the storage agent has not applied the grant yet,
the NetBird policy is not in force yet) are retried with a backoff of 2 s doubling to 30 s,
until 5 minutes have passed **without progress**, then `copy.source_unreachable`. Terminal on
the first answer: `401` and `403` and any other `4xx` (`copy.refused`), `410`
(`copy.grant_expired`), `409` and `416` (`copy.source_changed`), a certificate failure, an
oversized body. A job whose pull yields a malformed answer is `copy.bad_response`; a local
I/O failure `copy.io_failed`; a job the agent cannot admit `copy.invalid_job`; a copy
without a secret that cannot wait `copy.secret_missing`.

**Reservation and recovery.** The reservation shrinks as files are staged and is dropped
before the rename. A finished job (done or failed) removes its staging at once; a job that
**leaves the document** (cancelled, a failure recorded, the package deleted) has its worker
stopped, then its staging removed and its reservation released. On start, the **first**
document removes only staging directories of jobs no longer in it, and jobs still in it
resume from their staged bytes. A copy that fails **at the target** or is cancelled before its
rename leaves nothing outside `.staging`. The one outcome that leaves installed files is a copy
the target finished (`done`) whose report the **gateway** then rejects (`copy.result_invalid`,
[§16.5](#165-outcomes-cancel-and-progress)): the target has renamed and recorded the package, so
it is listed among the installed packages and is removed with an installed-package delete
([§19](#19-installed-packages-and-their-deletion)). An agent that crashes after the rename but
before it reported is recognized by its ledger: the pending record is reconciled at start, and
the job, still in the document, reports `done` instead of `install.target_exists`. A **scripted**
copy is the exception to "nothing outside `.staging`": once renamed, a failure or cancel removes its
tree from the final path; an agent that stops cleanly mid-script removes the tree too, keeps the
staged archive and runs the job again after its restart; an agent that crashes mid-script leaves
the pending `scripting` record, whose tree the reconcile at start removes, and the job fails
`install.script_interrupted` instead of running again ([§17](#17-the-install-ledger)).

### 16.5 Outcomes, cancel and progress

**Outcome.** The gateway accepts a copy report only from the job's **target**
(`StorageJobReportedBy`). A `done` outcome is checked against the snapshot before it is
recorded (defence in depth, nothing else in a report is trusted): a non-empty installed
path of at most 4096 bytes, and the installed files. A model installs exactly the
snapshot's files (path, size, SHA-256); a binary installs the files its archive manifest
lists, compared by path and size and by SHA-256 where the manifest has one. A mismatch fails
the job with `copy.result_invalid`. The files stay on the target, but the target recorded them
in its ledger, so they appear in its installed packages and an AI-server manager deletes them
there ([§19](#19-installed-packages-and-their-deletion)). The stored result is `{path, files, snapshot_digest}`
only, whatever the agent sent; a `snapshot_digest` must be 64 lowercase hex digits and is also
written to the job's `snapshot_digest` column, the install side of the witness
([§20](#20-install-packages-descriptor-scripts-and-snapshots)). A failure outcome keeps the agent's code (clamped, [§8](#8-the-transfer-document-and-reports)).
The script log of a scripted copy is stored with every outcome, a failure and a rejected `done`
included, and shown (`script_log` on the job) only to a caller who manages the copy's
**target** server (`authorizeServer`): it is free text from that server. Every copy job carries
its `install_target`.

**Cancel.** `POST /api/portal/storage-jobs/{job}/cancel` for a copy is admitted for the
**source's storage manager** (`authorizeStorageManage` on the source) **or** any caller who
passes `authorizeServer` on the **target**; anyone else gets the source's error (`404`, or
`403 storage.manage_forbidden` for a viewer). The job becomes `cancelled`, both documents
are pushed, so the target stops its worker and deletes its staging and the storage agent
drops the grant (and cuts responses in flight), and the freed slots release queued jobs of
both servers. Deleting the package cancels its queued and running copies with
`copy.package_deleted`.

**Progress and lists.** `GET /api/portal/servers/{id}/storage-jobs` (`active=1`, `limit` as in
[§12](#12-ingest-jobs-progress-and-history), gate `authorizeServer`, so whoever sees the AI
server sees the copies onto it) lists the copy jobs **onto** a server; the source storage
server's own storage-scope list ([§12](#12-ingest-jobs-progress-and-history)) holds the copies
it serves. A copy therefore appears once on each side: in the source's storage job list and in
the target's **Kopien und Installationen** view, never in the target's storage-scope list, even
when the target also carries the `storage` role. The portal's **Kopieren** dialog
(`CopyPackageDialog`, opened from the catalog of a ready package) lists the targets with their
verdicts and queues the copies; the target server's job section shows them with live progress,
and a copy job is a "Kopier-Job" in both lists.

**Server-scope job reduction.** A caller who manages the target but cannot see the
source's catalog gets a reduced job in the server-scope list: `id`, `kind`, `state`,
`progress`, `error_code` (not the free-text message, which may name an address or path),
timestamps, `initiated_by`, the target id, `bytes_total` and the package's
`kind`, `category`, `name` and `version` are kept; `source_server_id` and `package_id` are
blank and the
snapshot's files, hashes, Hugging Face origin and archive manifest are dropped, because they
are storage-side data. A caller who can see the source gets the full job. The current file
name in the live progress is kept (it lands in the target's own install directory).

### 16.6 The NetBird path

Under deny-by-default a copy over the mesh needs a rule from the target to the storage
listener's port. The gateway manages it as its own policy family, `op-gw-storage-<storage
server id>`, for the copies on the mesh path that are queued, running, or **started** and
finished less than `StorageCopyPolicyLinger` = 24 h ago: consecutive copies then do not
each wait for a reconcile. A copy cancelled while still queued never used the path and does
not linger. The pass runs synchronously when copies are created (before they are released, so
the rule exists before the target first connects), in the fleet pass, and in the background
when a storage server's capability digest changes (the listener coming up, a port or TLS
change). While a copy's fresh derivation fails, its last good mesh derivation stands in
for up to the 5-minute grace, so a blip does not delete the rule under a running copy. The
family never touches `op-gw-access-` or `op-gw-rpc-` policies, nor they its policies; see
[Networking & Mesh §13](networking-mesh.md#13-storage-copy-policies-op-gw-storage) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger).
On a LAN path the operator's firewall must allow the port.

## 17. The install ledger

The copy target records every package it installs in an **install ledger**
(`server-agent/internal/install/ledger.go`), the agent's own record of what it put onto the
host with the SHA-256 of every file. Everything later builds on it: the installed-binary
opt-in ([§18](#18-installed-binaries-the-local-opt-in)), the installed inventory and deletion
([§19](#19-installed-packages-and-their-deletion)), and the recognition of a crashed install.

**Where it lives.** `Config.InstallLedgerPath()` is
`<directory of runtime_cache>/server-agent-install-ledger.json`, beside the runtime cache in
the agent's own state directory; it is not a setting. The agent opens it only when an install
directory is configured. Because a file dropped into an install or storage directory could
otherwise forge it, `config.Validate` refuses a layout in which the ledger path lies **inside**
`install_binaries_dir`, `install_models_dir`, `storage_binaries_dir` or `storage_models_dir`
(compared after cleaning, case-insensitively on Windows and macOS), and a relative ledger
path while an install directory is configured; the startup error names the setting, never a
path.

**The file.** `{"version":1,"records":[…],"pending":[…]}`. A record carries the copy job id,
the catalog package id, kind, category, name, version, variant (omitted when empty), the package **digest**
(`pkgfmt.PackageDigest` over the gateway manifest, [§16.1](#161-creating-copies)), the absolute
final path, the installed files (relative path, size, SHA-256, executable flag; a binary's files
are its archive's file entries, a model's its manifest files) and the install time. An install
package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)) adds four fields: `Target` (`wsl:<distro>` for a package in a WSL distro, with
the distro spelled as configured and the path a Linux path there; absent natively), `Descriptor`
(the package's `op-package.json`, whose entry points are then the only files that may start),
`Phase` (on a pending record only: `scripting` while the tree is at its final path and the
script runs or ran there) and `SnapshotDigest` (a scripted install's digest over its sealed
tree). A shared-package install ([§16.4](#164-the-target-pulls-verifies-and-installs)) adds
three more, native only: `Shared` (the package lies below `.shared/`), `AsDependency` (a shared
record installed only for a dependant) and `Dependencies` (the references `{Kind, Category?,
Name, Version?, Variant?, Digest}` a dependant was admitted against). The ledger writes `"version":1` while no record (dormant ones included) uses one of them
and `"version":2` otherwise, so an agent downgraded below 0.29.0 keeps reading a ledger that holds
no install package; it reads both. A `Variant` adds no ledger version either: a ledger that holds a variant record cannot be read by an agent older than the one that introduced variants (the strict parse rejects the unknown field), so a downgrade after variant installs needs those packages deleted first. The shared-package
fields are the same: an agent older than 0.34.0 fails on a ledger that holds one, so delete the
shared packages and their dependants before downgrading. A binary's
file is executable when its listing entry is ([§14](#14-archive-compatibility)) and, **on a
Windows host**, also when its name ends in `.exe` (ASCII case-insensitive,
`pkgfmt.HasExeSuffix`, the same rule `Permit` applies there, [§18](#18-installed-binaries-the-local-opt-in)):
Windows runs a file by its name, not by a mode bit, and a ZIP made on Windows carries no mode at
all. Libraries and DLLs need no flag; they are verified as listed files of the package. Elsewhere
the listing alone decides, so a Linux or macOS host never marks a file it extracted `0644`.
The rule applies when the record is written: a Windows install recorded before it marks no
`.exe` of a Windows-made ZIP executable and needs a delete and a new copy. It is
written with mode `0600` through an atomic replace: a dot-prefixed temporary file in the same
directory, `fsync`, `chmod 0600`, rename, and a directory `fsync` outside Windows; stale
temporary files are removed at open. A write that fails rolls the in-memory change back, so
memory never runs ahead of the file. Every record (written or loaded) is validated: a job id,
an absolute and clean path of exactly the shape the agent computes (`<install_binaries_dir>/<name>/<version>[/<variant>]`
or `<install_models_dir>/<category>/<name>[/<version>[/<variant>]]`, the same below `.shared/` for a
shared record and only for one, and the same under the configured WSL root of its
distro for a WSL record), the shared fields only on a native record, `AsDependency` only on a
shared one, no dependencies on a shared record and at most 32 distinct, well-formed references
(a lowercase hex digest, the segments the agent accepts for the kind), at least one file,
each relative path local, clean and unique, a lowercase hex SHA-256, a size of at least 0, the
executable flag on binaries only; a second record with the same job id or path is a conflict.

**A corrupt ledger permits nothing and is never repaired from the disk.** A missing file is an
empty ledger. An unparsable file (malformed JSON, unknown fields, another version or trailing
data) makes the ledger **empty**, logged once, and is renamed aside at load. An unreadable file
(a read error other than "does not exist") also makes it empty and is logged once; it is
renamed aside just before the next write, so a transient read error never loses the file. The
aside name is `<path>.corrupt-<unixnano>-<random>`, created exclusively first, so an earlier
aside is never replaced; the agent never rebuilds
records from what lies in the install directories, because that would turn any file there into
a record. Nothing is then permitted or deletable through the ledger until new installs write a
fresh one. A single loaded record that fails validation (for example a forged path outside the
install directory) is kept dormant: it is written back unchanged and permits nothing.

**Snapshots live beside the ledger, not in it.** A scripted install's snapshot (every entry of
its sealed tree: path, type, mode, size and SHA-256, or the link target) is stored as
`<ledger dir>/server-agent-install-snapshots/<job id>.json` (mode `0600`, directory `0700`,
atomic replace), because the ledger is rewritten whole on every change and a snapshot may hold up
to 200,000 entries. It is read strictly, and its recomputed digest must equal the record's
`SnapshotDigest`; a missing, unreadable or different snapshot makes the record **dormant**
(it permits nothing and is not deletable through the ledger, as a record that fails validation).
Snapshots of records that no longer exist are removed.

**Two phases (Begin, Commit) and the reconcile at start.** The installer writes the record as
**pending** before the rename (`Begin`) and commits it after (`Commit`); a rollback drops it
(`Abort`). A pending record never permits a start, is never listed in the inventory and never
deletable. At open the ledger **reconciles** each pending record: when the final path is a real
directory, its tree passes the tree check of [§18](#18-installed-binaries-the-local-opt-in) (no
unlisted file, no link) and every listed file is a regular file with the recorded size and
SHA-256 (hashed afresh, no cache), and no committed record conflicts, the record is committed;
otherwise it is dropped and **the disk is not touched**. A rename is atomic, so a verified tree
at the recorded path is the install's own. The installer then answers the job, which is still
in the document, with `done` and the record's files instead of `install.target_exists`; the same
holds for any committed record of the job at its final path, so a done report lost before a
restart is not turned into a failure either.

**A pending `scripting` record is removed, not completed.** Its snapshot was never taken, so the
install cannot be finished: the reconcile removes the tree at the recorded final path and drops
the record, and the job reports `install.script_interrupted` and is not run again. This is the one
case where the reconcile touches the disk, and it is bounded: the path must still have the shape
the agent computes, must neither equal nor nest with the path of any other record, and every
directory from the install directory down to its parent must be a real directory; a link at the
final path is removed as a link, a directory is unsealed and removed with everything below it. A
failed check or removal keeps the record pending for the next start; a final path that does not
exist drops it. While a pending `scripting` record overlaps another record it stays pending until
that one is aborted or removed. WSL pending records are not settled at open: they wait for the
first call into their distro that may start it ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

**Hardlinked installs** ([ADR-157](../09-architecture-decisions.md#adr-157--ai-servers-may-hardlink-identical-installed-files-under-a-local-opt-in)). With the agent-local opt-in
`install_dedup_hardlinks` (file or environment only, default off; the agent declares the feature
`install_dedup_hardlinks`) the files of a **native package without an install script**, models
included, become hard links into a content store of their install root,
`<install dir>/.blobs/sha256/<aa>/<sha256>-x` (executable) or `-r` (not), so byte-identical files
of any packages there (the same `ggml-cuda.dll` in two llama.cpp builds, a shared package and a
dependant, the same GGUF under two names) are one inode. The binaries and the models directory
have a store each (one when both settings name the same directory); a link never crosses
volumes. Store entries are read-only (`0555`/`0444`; on Windows the read-only attribute), which
the package paths share. Never linked: a package whose descriptor names an install script, any
WSL target, and a file whose link fails because links are unsupported between the two paths (for
example a different volume mounted inside the install directory), whose entry is at its link
limit, or (Windows) whose rename is refused because another process holds the file; such a file
stays a plain file and only its dedup is lost. A record marks each linked file `"Linked": true`
(omitted otherwise), allowed only on a native record without a snapshot or pending phase; the
field adds no ledger version, so an agent older than the one that introduced it cannot read a
ledger holding one (delete linked packages before a downgrade).

The order, under the install lock: `Begin` records every file `Linked`; the tree is renamed onto
its final path; each file there is adopted: an absent entry is created by linking the verified
file into the store (the file never leaves its path) and made read-only; a present entry, whose
bytes were hashed against its name for this install before the install lock (never trusted from
an earlier install), is linked to
`.blobs/.tmp/link` and renamed over the file, so the package path always names a complete file
(a present entry of other bytes is replaced by the verified file). A file that is not its entry's
inode afterwards has its flag cleared (`SetLinked`), then `Commit`. A crash in between leaves the
pending record and a complete tree: the reconcile at open first sets each `Linked` flag from the
disk (a file is `Linked` exactly when it is its store entry's inode) and then verifies and commits
as for any pending record; one that does not verify but whose tree links store entries is kept
dormant rather than dropped (the disk is still not touched), so its paths keep counting for its
siblings and its entries are not swept until an operator removes the tree. Such a record has no
verified tree of its own and never starts, so it is no dependant of a shared package (a later start of it
would fail the dependency check); the same holds for a pending record loaded at a place a
committed record holds, which goes dormant unchanged (its flags are never set from the files
there, which are the committed record's). When the same version is installed again at its place,
the one directory entry there counts once, for the live record: a record at a place that a record
of another job already holds, earlier in the order committed, pending, dormant, dormant pending,
does not count at all, and each recorded path counts once; the installer's start removes a leftover `.blobs/.tmp` and sweeps
unlinked entries. A package file never exists only in the store. A rollback before `Commit`
first unshares the package's files (an entry only this package links is removed and the file gets
its private mode back; a file sharing its entry is removed), so staging never holds an inode another package links;
such a rollback fails the job, whose staging is then removed whole, and a later copy pulls and
extracts afresh. Linking changes a file's inode change time,
so a sibling's cached hash ([§18](#18-installed-binaries-the-local-opt-in)) goes cold once. The
installed inventory still counts each package's files in full. Models are not hashed at start with
the opt-in or without it; the operator-triggered verify of an installed package
([§19.1](#191-verifying-an-installed-package-on-demand)) re-hashes a linked file like a plain one,
by the bytes at its recorded path.

**Consumers.** The committed set, and every deleting mark set or cleared
([§19](#19-installed-packages-and-their-deletion)), signals changes per subscriber (one
latest-wins channel each):
the installed inventory ([§19](#19-installed-packages-and-their-deletion)), the binary
inventory and the hash prewarm ([§18](#18-installed-binaries-the-local-opt-in)); a changed
verification state of a snapshot package signals them too. The ledger lock
is a leaf: hashing and file system calls run outside it, and it calls nothing out.

## 18. Installed binaries: the local opt-in

An installed binary may run without a `runtime_allowed_binaries` entry only under the
agent-local opt-in `runtime_allow_installed_binaries`
([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start),
[Agent runtime §3.1.4](agent-runtime-manager.md#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in)).
[ADR-024](../09-architecture-decisions.md#adr-024--managed-runtime-the-gateway-specifies-the-launch-the-ai-server-permits-it)
stays intact: the setting comes from the agent's file or environment only, nothing the gateway
sends can turn it on or change the ledger, and with it off `LocalPolicy.Permit` behaves exactly
as before, including refusing everything on an empty allowlist.

**What permits a start.** The local policy gets the ledger as its verifier only when the opt-in
is on, `install_binaries_dir` is set and the ledger opened. A native spec's binary that is not
an exact allowlist entry is then permitted when **all** of this holds:

1. **The path is the recorded one, spelled canonically.** `spec.binary` is absolute and already
   clean (no `..` element, no trailing separator), lies under the install binaries directory and
   names an **entry point** of a record: for a package with a descriptor its declared entry
   points (in a snapshot package those the snapshot holds as executable regular files), for a
   legacy package every file the ledger marks executable ([§20](#20-install-packages-descriptor-scripts-and-snapshots)), compared exactly on Unix and with **ASCII-only**
   case folding on Windows and macOS (never Unicode folding). The path `Lstat`s to a regular file
   (no symlink) that is the same file (`os.SameFile`) as the recorded one, and every directory
   component below the install directory is a real directory and the same directory as the
   recorded one; the configured install directory itself may be a symlink (it is
   operator-trusted, like `runtime_allowed_dirs`). A hard-link or case alias of a package
   therefore does not verify. The runtime executes exactly this verified path (no `PATH` lookup,
   no symlink resolution); on Windows the binary must end in `.exe` (case-insensitive), so Go's
   extension search cannot substitute another file and `.bat`, `.cmd` and `.com` are refused.
   On Windows the ledger marks every `.exe` of a binary package executable, whatever mode bits
   the archive carried ([§17](#17-the-install-ledger)), so the `llama-server.exe` of a
   Windows-made release ZIP qualifies.
2. **The package is not being deleted** ([§19](#19-installed-packages-and-their-deletion)).
3. **The whole package is unchanged.** Every directory from the install directory down to the
   package is a real directory; the package tree is walked without following links, and a
   symlink, a special file or a **file not listed** by the record refuses (an unlisted real
   directory is allowed, since a directory carries no code; a file inside it is still
   unlisted). On-disk names are compared **byte-exactly** with the recorded ones. Every listed
   file, the binary and each shared library or DLL beside it, must be a regular file of the
   recorded size whose SHA-256 equals the record's, and has **one link**, unless it is recorded
   `Linked` ([§17](#17-the-install-ledger)): then it must be the inode of its store entry and its
   link count exactly 1 (the entry) plus the recorded `Linked` paths of the same SHA-256 and mode
   below the same install directory, in committed, pending and dormant records (each path once; a
   dormant record at a place a live record holds does not count), that are this inode
   now and are reached through real directories only (a symlinked parent never lets one recorded
   path count for another package's), plus the store's temporary adopt link in the instant it
   exists. Store entries are per install root, so records below another install directory, and WSL
   records, never count. Any other link is a hard link the agent did not make and refuses as
   `extra link`, with the hard-link
   opt-in on or off ([ADR-157](../09-architecture-decisions.md#adr-157--ai-servers-may-hardlink-identical-installed-files-under-a-local-opt-in)). Counting the recorded paths that link the inode
   now keeps a sibling's install or delete in flight from refusing this package. The link count is
   read again after counting; when a sibling's link change moved it meanwhile the count is taken
   once more, and a count that keeps moving refuses as `file changed` (the next start checks
   again). So a foreign link cannot hide behind a sibling's link change within one check, only
   behind link changes that exactly balance between its two reads. The same rule applies to shared
   packages a start re-verifies and to the reconcile at open. A **snapshot package** is checked against its
   snapshot instead ([§20](#20-install-packages-descriptor-scripts-and-snapshots)): every recorded entry must be there with its type and permission
   bits, a file with its size and SHA-256 and a symlink with its link target, and nothing else may
   be (an unlisted directory included).

A failure is `not_permitted` with `runtime: installed binary failed verification
(runtime_allow_installed_binaries): <class>`, the class being `file missing`, `file changed`,
`unexpected file`, `link changed` (a snapshot's symlink is gone, no longer a link or points
elsewhere), `extra link` (a listed file has a hard link the agent did not make; the link may lie
anywhere on the volume, so nothing unexpected shows in the package, [§21](#21-operator-notes)),
or `verification error` for anything else; the message never carries a path.
A binary that is not recorded at all gets the ordinary `is not in the allowed-binaries list`
refusal.

**Hashing, and where it runs.** A file's hash is cached by its identity, size and mtime, and on
Linux and macOS also its inode change time, for the ledger's files only (the cache is pruned on
every ledger change). The change time closes the cache against an in-place rewrite whose mtime
was set back: userland can set the mtime, never the ctime. On Windows the change time is
settable, so the key stays identity, size and mtime there. A **prewarm** goroutine keeps it
hot for binary packages (models are never hashed by the ledger), woken at start, after every
ledger change and every 10 minutes; the same goroutine re-verifies snapshot packages
([§20](#20-install-packages-descriptor-scripts-and-snapshots)), which have a cache of their own.

**No package walk on the event loop.** `Permit` runs on the runtime manager's event loop and
asks the ledger only `CheckInstalledEntrypoint` (`internal/runtime/policy_local.go`): the
deleting mark, then one `Lstat` of the entry point compared with the file the last off-loop check
saw, then that check's age. It permits only on a result whose check **ended** at most 30 s ago
(and not more than 30 s in the future); a check longer than 30 s still lets its start go. Anything
else is "cold" (or "entry point changed"), which is no refusal: the instance waits in a
**verifying** state before admission, queued, nothing evicted, while a goroutine
(`requestInstalledVerify`, one per binary however many instances wait) runs the warm check (a
stat walk of the package that takes hashes from the cache and answers cold for any file the
cache does not cover) and, when that finds the cache cold, the full verification. A failure
refuses every waiting instance with the class; a success wakes admission, which asks `Permit`
again in the turn that starts the process, so a delete that marked the package meanwhile is still
refused. If the entry point changed again right after a successful check, one more check runs,
and a second change in a row refuses the start as `file changed`. A burst instance does not wait:
it is refused with no capacity while the check runs, so the gateway's next attempt finds it warm.
The cost bound on the loop is therefore one `Lstat` per start; the warm check costs a `stat` per
package entry (up to 200,000 for a snapshot package) and the full check one package's bytes, both
off the loop, and request routing never waits for them ([Agent runtime
§3.1.4](agent-runtime-manager.md#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in)).
A change elsewhere in the tree within the 30 s window is caught by the next start's check and by
the background re-verification, not by this start. The waiting instance's admission timeout keeps
running, so a request that triggers a slow first full verification of a large cold package can
time out; the next one finds the cache warm.

**Shared libraries of a dependant** ([ADR-154](../09-architecture-decisions.md#adr-154--dependants-start-with-their-shared-libraries-on-the-library-path-re-verified-like-the-binary)).
The scope is **any start of a ledger file**, however the binary was permitted: the local policy
gets the ledger as its dependency resolver whenever the ledger opened, with or without the opt-in,
so an exact `runtime_allowed_binaries` entry that points into an installed package is covered as
well. Before every native start the runtime asks the ledger, in memory and without touching the
disk, whether the binary lies inside the directory of a committed native binary record that is
not being deleted (`Ledger.InstalledFile`); any other binary (not inside a record, a record being
deleted, a WSL spec, which never gets shared packages) pays only that lookup and starts with its
environment unchanged. For a ledger file the runtime then asks `Ledger.LibraryDirs`, which first
re-verifies the binary's **own whole package** exactly like a started package above, whatever
permitted the start (the opt-in or an exact allowlist entry); a failure refuses the start with
`runtime: installed package failed verification at start: <class>` (no code; it names no setting,
since the resolve runs whatever permitted the start). Only the canonical spelling of a
path below `install_binaries_dir` is recognised as a ledger file: an allowlist entry that reaches
an installed file through an unclean path (`/./`), a symlink or a Windows 8.3 short name is not
one, and starts as before this rule, unverified and without injection. A record without dependencies
([§7.1](#71-shared-packages)) then starts with its environment unchanged. For each dependency the
committed native shared record that satisfies it (same key and digest, not being deleted) is
verified exactly like a started package above (real
directories, no unlisted entry, every file's size and SHA-256 through the same hash cache, a
snapshot package against its snapshot), and its directories are collected: the shared package's
root, then each of its descriptor's `library_dirs` ([§20.1](#201-what-the-descriptor-limits)),
which must be a real directory below the root (no symlinked component). Every directory is
absolute, clean and strictly below `<install_binaries_dir>/.shared/`; the runtime additionally
refuses one that is not absolute and clean or contains the list separator. The directories are
prepended to `PATH` on Windows (the key matched case-insensitively, its spelling kept),
`LD_LIBRARY_PATH` on Linux and `DYLD_LIBRARY_PATH` on macOS, the existing value (the agent's, or the
spec's own `LD_LIBRARY_PATH`) kept after them, a directory already present not added again and no
trailing separator after an empty value. The reported command and the log masking see the
injected environment; the agent logs the injected directories, never the variable's value. A
dependency that is missing, being deleted or fails verification refuses the start `not_permitted`
with code `runtime.dependency_mismatch` and `runtime: a shared package the binary depends on failed
verification (runtime.dependency_mismatch): <class>` (the classes above, never a path). The resolve
runs off the event loop like the installed-binary check, the instance waiting before admission. An
instance takes only the answer of a resolve that began no earlier than its wait (a generation per
resolve): the instances already waiting when a resolve begins share it, a burst instance included,
while an instance that begins waiting while a resolve of its binary is already running waits for
the next one, which begins as soon as the running one answers. A wait begins when the instance is
first held for the resolve. It ends when the instance takes an answer, is refused, or nothing wants
it up any more: no queued request and no pin, `force_running` or `min_instances` floor (for a
cluster head: no queued cluster start), however that came about (a request withdrawn, timed out or
failed, an Apply withdrawing the floor or removing the instance); the agent ends such waits after
every event it handles. While a wait lasts, a re-ask (a new request for the instance, which joins
its wait, or a release, exit or Apply elsewhere) keeps its generation. An answer spent on an
admission that then evicts is not carried over the eviction: when the victim exits, the beneficiary
is asked first, waits for a fresh resolve and holds first refusal on the freed capacity for that one
wait: no other start, the victim's included, is admitted while it lasts (another claimant, such as
a second beneficiary of the same victim, is exempt: claimants compete for the slot as before). The
claim is the wait's: it
ends with it, however the wait ends, is never carried into a later wait of the beneficiary, and ends
at the latest 30 s after the exit if the resolve has not answered by then; the starts held for it
are then asked again. A stale answer, OK or failure, therefore never decides a wait that began after
the files were read, and routine traffic cannot push a waiting start back. The bound on the claim is
what keeps a resolve that never answers (a hung disk under a pinned beneficiary) from holding every
other start for ever; a warm-cache resolve answers in milliseconds and a cold one hashes the
packages once, so the bound is reached only by a resolve that is not worth waiting for. No result
outlives the start it was resolved for: every start of a ledger file re-runs
it, and what repeated starts save is exactly what the installed-binary check saves, the hash
cache keyed by file identity, size, mtime and ctime, so a file whose identity changed is hashed
again. Cost per start: on a warm cache a `stat` per file and a directory read per directory of the
dependant's package and of each shared package, on a cold one their bytes; the prewarm keeps
shared packages hot, also those whose descriptor declares no entry points. On the opt-in path the
dependant's own package is thus verified twice, once by the permit check and once here, the second
on a warm cache. Windows searches `PATH` after the application and system directories,
so a same-named DLL there still loads first. Under SafeDllSearchMode the current directory (the
spec's `work_dir`) is searched before `PATH` as well. A process that calls
`SetDefaultDllDirectories` or loads with `LOAD_LIBRARY_SEARCH_*` flags never consults `PATH`. macOS
drops `DYLD_LIBRARY_PATH` when the entry point is a script run through a protected system
interpreter, and a hardened-runtime binary without the `allow-dyld-environment-variables`
entitlement ignores it.

**What verification does not defend against: other writers of the install directory.** The
check before every start sees the disk as it is at that moment. A local account that can write
into the install binaries directory could replace a verified file after the check and before the
exec, or a library before the process loads it; on Windows an oplock makes that window
dependable. The install directories (`install_binaries_dir` and `install_models_dir`, `.staging`
included) must therefore be **writable only by the agent's account and administrators**; that is
an operator duty and an accepted residual, not something the agent can verify away. On Unix the
agent creates a missing install directory with mode `0700` and extracts files `0644`/`0755`, and
at start it logs a warning for each install directory that is group- or world-writable; the
warning names the setting (`install_binaries_dir`, `install_models_dir`), never the path. On
Windows the agent reads and sets no ACLs: a directory it creates inherits its parent's, and one
directly under a volume root commonly grants Authenticated Users the right to modify, so the
operator must restrict it.

**Work directory.** An installed binary is treated like an allowlisted one: an empty `work_dir`
runs it in its own (verified) package directory, `runtime_allowed_dirs` bounds a set one, and
`runtime_allow_binary_dirs` adds the verified binary's parent directory to the allowed set
([Agent runtime §3.1](agent-runtime-manager.md#31-the-agent-local-policy)).

**Binary inventory.** With the opt-in on, the telemetry's `binaries` list is the allowlist plus
the ledger's entry points under the install binaries directory (declared entry points, or every
executable file of a legacy package), and the entry points of WSL packages as
`wsl://<distro><path>` ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). An installed entry is
verified right before it is probed (`--version`, the RPC protocol banner) and probed at the very
path; one that fails verification is listed with `allowed: false`, no version, and is never
executed. The inventory rescans when the ledger changes. Version and RPC-protocol pairing then
work for installed binaries as for allowlisted ones; a runtime spec references the installed path
the portal shows ([§19](#19-installed-packages-and-their-deletion)).

## 19. Installed packages and their deletion

**The inventory.** The agent reports its committed ledger records as the telemetry sample's
`installed_packages`, a delta like `binaries`: absent means unchanged, `[]` means none, and the
list is sent on the first sample after start, after every ledger change (compared by hash), and
again on every reconnect and on the system-report cadence. An entry is `{job_id, package_id,
kind, category?, name, version?, variant?, digest, path, files, bytes, installed_at, target,
snapshot_digest?, verification?, shared?, as_dependency?, dependencies?}`, `files` being the count and `bytes` the sum of the sizes;
`target` is `native` or `wsl:<distro>` (a WSL package's `path` is a Linux path inside the
distro), and a snapshot package carries the witness of [§20](#20-install-packages-descriptor-scripts-and-snapshots): the digest recomputed from its
tree once it was checked, and `verification` `{state, class?, at}`. A shared package carries
`shared: true`, one held only as a dependency also `as_dependency: true`, and a dependant its
`dependencies` as `[{kind, category, name, version, variant, digest}]` (agent 0.34.0, all omitted
when unset); the gateway stores the three ([migration 142](../reference/data-model.md#4-migration-history-177-migrations)).
Pending records are never listed; a record that is being
deleted still is. The gateway (`agent_ingest_installed.go`) ignores a delta of more than 4096
entries whole and drops a malformed entry (a job id or name that is not a safe segment, a
variant that is the reserved `_` or not a safe segment, a model variant without a version, an
invalid category or kind, a digest or a non-empty `snapshot_digest` that is not 64 lowercase hex
digits, a target that is neither `native` nor `wsl:<distro>`, a malformed `verification` (an
unknown state, a class outside the allowlist, a class with `ok`, no time), a path that is not
absolute for its target (natively POSIX, a drive letter or UNC; in a distro POSIX only) or longer
than 4096 bytes, a repeated job id, `shared` or `as_dependency` outside a native target,
`as_dependency` without `shared`, dependencies on a shared package, more than 32 or repeated
dependencies, or a dependency the agent's ledger would not accept: kind `binary` or `model`, a
safe name, a 64-hex digest, a variant that is empty or a safe segment other than `_`; a binary
without a category and with a version, a model with a valid category and a version under a
variant; a missing target is native); it clamps negative counts to 0 and
replaces the server's rows in `server_installed_packages`
([migration 129](../reference/data-model.md#4-migration-history-177-migrations)) wholesale. One
server's inventory writes run one at a time (replace, then note the report time for retention,
[§11.1](#111-github-releases)), and a sample received before the newest inventory this process stored
for the server (an HTTP sample racing a WebSocket frame, or the old connection during a
reconnect) is dropped rather than stored behind it; the receive time is the monotonic clock's, so
a wall-clock step does not reorder samples, and the order holds per gateway process. The
list is driven by the agent's ledger, never by jobs: a package whose copy job ended `cancelled`
or was swept while the target still finished it is listed and deletable like any other. A
finished delete does not edit the rows; the next sample drops the package.

**Routes** (both behind `authorizeServer`, [Security](security-auth-rbac.md#12-delegated--resource-scoped-authorization)):

- `GET /api/portal/servers/{id}/installed-packages` answers `{supported,
  allow_installed_binaries, packages}`. `supported` is whether the agent declares
  `runtime_installed_binaries` **and** `storage_target` (an agent whose declaration is not known
  yet counts as not supporting), `allow_installed_binaries` the effective opt-in from the
  `install` block ([§4](#4-agent-directories)). Each package is `{install_job_id, package_id,
  kind, category, name, version, digest, path, files, bytes, installed_at, delete_job?, target,
  snapshot_digest, install_snapshot_digest, state_changed, verification?, shared, as_dependency,
  dependencies}` (`snapshot_digest` to `verification` are the display-only witness of
  [§20](#20-install-packages-descriptor-scripts-and-snapshots); `shared`, `as_dependency` and
  `dependencies`, always an array, are the stored inventory fields above);
  `delete_job` is the running delete of the package, or else the newest delete of it that failed
  or was cancelled, until a delete succeeds.
- `DELETE /api/portal/servers/{id}/installed-packages/{installJobId}` answers `202` with the
  delete job. An agent that is not `supported` is `409 storage.installed_packages_unsupported`;
  an install job id the inventory does not list is `404 storage.installed_package_not_found`; a
  delete already running for the package answers that job. A new delete **cancels** a running
  verify of the same package ([§19.1](#191-verifying-an-installed-package-on-demand)) once the
  delete job exists (a failed insert leaves the verify running): the verify
  job is finished `cancelled` with no code, like an operator's cancel, and the pushed document
  carries the delete without the verify (a cancel that fails is logged; the agent then starts the
  delete once the verify ends). The portal also offers Delete only while no verify of
  the package runs.
- `POST /api/portal/servers/{id}/installed-packages/{installJobId}/verify` answers `202` with
  the verify job (below), with the delete's refusals plus `409
  storage.installed_verify_unsupported` for an agent that is `supported` but does not declare
  `installed_verify`; a verify already running for the package answers that job. The list
  carries `verify_supported` (whether the agent declares it) and per package `verify_job?`: the
  running verify, or else the newest one whatever its outcome. The list reads the active delete
  and verify jobs plus a bounded window of the newest finished ones (64 plus 4 per listed package
  and kind; `storage_jobs` is never pruned): a package whose newest finished job is older than
  that window shows none, its `verification` still showing.

**The job** is a `storage_jobs` row of kind `delete_installed`, created **running** (it counts
against no transfer cap, needs no network path and is never queued) with no source server, the
AI server as target, no catalog package id and a snapshot of the package's kind, category, name,
version, variant and install job id. It reaches the agent as a `{job_id, install_job_id}` entry of the
document's `target.deletes` ([§8](#8-the-transfer-document-and-reports)), so only an agent that
declared `storage_target` is handed it; its outcome is accepted from the target alone. The
sweeper fails it like any agent job (`job.agent_silent`, `job.server_deleted` for a deleted
target; the empty source is ignored), and a cancel is admitted for whoever passes
`authorizeServer` on the target.

**What the agent removes.** The delete runs outside the copy concurrency cap and reports `queued`
until its outcome. A delete adopted while a verify of the same package still reads it (the
gateway cancelled that verify, in the same document or an earlier one) starts only once the
verify stopped: a cancelled verify leaves the report at once but is kept as stopping until its
worker ended, and its hash checks the cancel before every read of at most 1 MiB, so it stops
within one read rather than after the whole file. The agent never removes files a verify holds
open (on Windows such a removal fails partway), and a shutdown waits for no more than that read.

After the package directory itself the agent also removes the now-empty parents a version or
variant segment made (`<name>/<version>`, `<category>/<name>/<version>`, ...), nearest first,
stopping at the first non-empty directory and never removing the install directory, the
`binaries` or `models` directory of a WSL root, or a model category. The same applies when
an install is rolled back, natively and through the WSL helper. A left-over empty
`<category>/<name>/<version>` would otherwise make a later legacy install of the same name fail
with `install.target_exists`.

1. No ledger at all: `install.ledger_unavailable`. No committed record for the install job id:
   `done` (idempotent, also after a restart with the entry still in the document).
2. Under the install lock the record is **marked deleting** (in memory): from then on the ledger
   answers "not installed" for its files, so a start of the package is refused (and a
   binary-inventory scan in that window lists the binary as not allowed). Only then is the runtime asked which binaries its live
   instances run (`BinariesInUse`, every native instance with a process or in a starting,
   running, draining, backoff or VRAM-pending state). `Permit` and the exec of a start run in one
   turn of the runtime's event loop and the question is answered on that loop, so a start either
   happened before the answer (it is in the list) or comes after the mark (it is refused). A
   match, by the ledger's own path key or by `os.SameFile`, clears the mark and fails the job with
   `install.package_in_use`; nothing is touched. A **shared** package that another committed,
   pending or dormant record depends on (by key and digest; a dormant pending record without a
   verified tree of its own does not count, [§17](#17-the-install-ledger)), that a **live**
   dependant copy needs (admitted, queued or running, not yet recorded: the installer keeps their
   references in a registry under a leaf lock from admission until the job ends or leaves the
   document), or that a new copy of the document being applied needs (registered before that
   document's deletes start, until its admission), is refused the same way before the runtime is
   asked: a dependant's `Begin` happens under the same
   install lock, after its dependencies were checked again, so no dependant can appear between
   this check and the removal.
3. Otherwise the agent recomputes the package path from the record's validated segments and
   requires it to equal the recorded path exactly (a mismatch is `copy.invalid_job`). Through the
   install directory's `os.Root`, every component of the package path must be present under its
   **byte-exact** recorded name as a real directory, never a link. The package directory is then
   opened as its own `os.Root`, and the opened directory must be the very one the checks saw
   (`os.SameFile` against the checked `Lstat` of the last component): `os.Root` resolves the
   path again and follows a link that stays inside the install directory, so a directory swapped
   onto the package path in between is refused with `copy.io_failed`, nothing removed and the
   record kept. Inside it, every intermediate directory and every file must be present under its
   byte-exact recorded name, as a real directory or a regular file, and never a link; anything
   else is "not ours" and skipped. Each
   such file is removed, then **empty** directories are removed bottom-up inside the package and
   finally the package directory if it is empty; nothing above it is touched (a binary's
   `<name>/` stays). A foreign file, a differently cased file that replaced a recorded one, and
   every directory holding them survive. A read, `Lstat` or remove error fails the job
   `copy.io_failed`, clears the mark and **keeps the record**, so the delete can run again.
4. The ledger record is removed **last** (which clears the mark); a failure there is
   `install.record_failed` with the files gone, and a re-run is idempotent. A removed file that
   was a hard link to a store entry ([§17](#17-the-install-ledger)) is only unlinked, never
   truncated or written; when the record had such a file, the install root's store is then
   swept: an entry of link count 1 (no package path links it any more) is removed, every kept
   one made read-only again (a Windows delete can clear the read-only attribute the links
   share). Then `done`.
5. Still under the install lock, every shared package the deleted package depended on that was
   installed **only as a dependency** (`AsDependency`) and now has no dependant left (no
   committed, pending or dormant record and no live dependant copy, as in step 2), is deleted the
   same way (steps 2 to 4, with the same in-use check). A failure there is
   logged with the shared package's install job id and code, leaves it installed and listed (an
   operator deletes it later) and never fails the dependant's delete. A shared package installed
   on its own, or whose `AsDependency` an explicit copy cleared, stays. An auto-installed shared
   package whose dependant never installed (its copy failed) has no dependant to trigger this and
   stays until it is deleted. The same holds after a crash between the dependant's record removal
   and this step: the `AsDependency` package stays installed until it is deleted.

A shared package lies below `.shared/`; its delete prunes the empty parents up to and including
`.shared` itself (never the install directory).

Setting and clearing the mark wake the binary inventory, so after a refused delete it lists the
package's binaries as verified again at once rather than at its next periodic scan.

**Models in use are not detected.** The in-use question covers binaries only. A runtime spec
names its model files only inside free-form `args` (or `env`, or config file content), never in a
structured field, so the agent cannot tell which installed model a live instance loaded, and it
does not guess by parsing arguments. Deleting a model package that a running instance uses is
therefore not refused: on Linux and macOS the files are unlinked, the instance keeps its open
files and fails to load the model at its next start; on Windows a file held open fails its
removal, the job fails `copy.io_failed` with the other files already gone and the record kept, and
the delete can be repeated once the instance is stopped. Stop the instances that use a model
before deleting it.

A copy into the same final path and a delete are serialized by the install lock: the copy
either sees the path and fails `install.target_exists`, or runs after the delete finished.

**A snapshot package is removed by its snapshot.** Its tree is sealed and may hold links and
directories the archive never listed, so step 3 differs: inside the package's own `os.Root`
(opened and checked as above) every real directory first gets owner `rwx` back, parents before
children and links never followed; then the snapshot's entries are removed in reverse path order,
each only when its directories are real directories under the byte-exact recorded names and its
leaf is of the recorded type under its recorded name (a file whatever its content, a link as a
link whatever its target, a directory only when empty); then empty unlisted directories are
pruned and the package directory removed. Anything left is foreign and is kept: the job fails
`install.package_changed` ("the installed package holds entries it did not install; they were
kept"), or `copy.io_failed` when a recorded entry could not be removed, the mark is cleared and
the record kept, so the same delete completes once the foreign entries are gone. What remains
stays unsealed (owner `rwx` on its directories). The in-use question also counts any binary a
live instance runs from below the package path, so an entry point the script built is in use too.
A package in a WSL distro is deleted through the helper ([§20](#20-install-packages-descriptor-scripts-and-snapshots)).

### 19.1 Verifying an installed package on demand

Nothing re-hashes an installed **model** on its own (a start re-verifies the started binary's
package and its shared dependencies, [§18](#18-installed-binaries-the-local-opt-in); models are
never hashed at start), and a start's check trusts the agent's hash cache while a file looks
unchanged. **Verify** is the operator-triggered check that covers both: it re-hashes every file
of one installed package against its ledger record, whatever the cache says. It is never run
automatically.

**The job** is a `storage_jobs` row of kind `installed_verify`, shaped and gated exactly like a
delete: created running (no transfer cap, no network path, never queued), no source server, the
AI server as target, no catalog package id, the same snapshot with the install job id; the rights
are the delete's (`authorizeServer` on the target, which also admits its cancel), and the agent
must declare `runtime_installed_binaries`, `storage_target` and `installed_verify` (agent 0.34.0,
declared unconditionally). It reaches the agent as a `{job_id, install_job_id}` entry of the
document's `target.verifies` ([§8](#8-the-transfer-document-and-reports)); its outcome is
accepted from the target alone, and the sweeper fails it like a delete (`job.agent_silent`,
`job.server_deleted`, `job.snapshot_invalid`). The installed inventory is not touched by its
outcome.

**What the agent checks.** The verify runs in its own goroutine, never on the runtime's event
loop and outside the copy cap. At most **two** verifies read packages at once; a further one
waits for a slot and reports `queued` meanwhile (it stays cancellable: an entry that leaves the
document stops waiting at once). A verify adopted while a delete of the same package runs waits
for that delete to end, then finds the package removed (`install.package_not_installed`) or,
after a refused delete, checks it. A reading verify reports `verifying` with the bytes checked
so far until its outcome, counted per read of at most 1 MiB (a single large model file moves the
progress as it is hashed); a cancel takes effect within one such read:

1. No ledger: `install.ledger_unavailable`. No committed record for the install job id, or one a
   delete has marked or removed by the end of the check: `install.package_not_installed`.
2. A native archive package (binaries and models alike): every listed file in path order; a
   **snapshot** package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)): every entry
   of its snapshot in path order (a file by type, permission bits, size and SHA-256, a link by its
   target, a directory by its mode). Every directory from the install directory down to each
   entry must be a real directory (never a link). Each file is hashed from disk; the cache is
   never consulted. A hard-linked file ([§17](#17-the-install-ledger)) is checked like a plain
   one, by the bytes at its recorded path. A package directory that is not a real directory
   fails without naming a file.
3. A clean content walk is followed by the **start check's tree check**, through the hashes the
   walk just refreshed: an archive package may hold no file its record does not list, no
   symlink and no special file, and every listed file must pass the link rule of
   [§17](#17-the-install-ledger) (a hard link the agent did not make is class `extra link`); a
   snapshot package's tree must be exactly its snapshot, unlisted entries included. A snapshot
   file that changed after the walk read it (a new hard link bumps its change time, say) is
   hashed again there, in the same reads of at most 1 MiB, so a cancel stops that hash as well
   (those bytes do not count toward the progress). A clean
   verify therefore means what a start would accept, plus every model hashed.
4. The first recorded entry that is missing or differs, or the file that fails the link rule,
   fails the job `install.verify_mismatch` with that path, slash-separated and **relative to the
   package root**, as the job's `error_message`; an unlisted entry or a package directory that
   is not real fails it with an empty message (the portal shows "differs from what was
   installed"). The agent's log names the same relative path and the failure class, never an
   absolute path. Every hash the verify computed is stored in the agent's hash caches, so the
   next start check of a binary sees the bytes on disk rather than a stale cached hash; a
   mismatch also drops the package's fresh start results. A snapshot package's result is stored
   exactly like the background re-check's ([§20](#20-install-packages-descriptor-scripts-and-snapshots)):
   `ok` with the record's digest (and fresh start results for its entry points) only after the
   full tree check passed, otherwise `failed` with its class and the digest recomputed from the
   disk, which the inventory reports. A clean content walk can therefore never clear a "State
   changed" the re-check found for a planted file.
5. A package in a WSL distro is checked through its helper's `verify`
   ([§20.4](#204-wsl-install-targets)) with an empty hash cache, so every file is hashed inside
   the distro (the helper call may start a stopped distro, like a start's check). The helper's
   check is the start check of such a package, tree check included (WSL packages are never
   hard-linked, so the link rule does not apply to them at start either). Its verdict carries a
   failure class but no path, so its mismatch has an empty message; a check that gets no verdict
   fails `install.wsl_helper_unavailable` (or `install.wsl_target_unknown`).
6. Otherwise `done`.

## 20. Install packages: descriptor, scripts and snapshots

An **install package** is a binary package whose archive carries `op-package.json`
([§14](#14-archive-compatibility)): a platform, optionally an `sh` install script, and the entry
points a runtime may start. It exists for engines that are Python environments rather than single
executables (vLLM, SGLang): thousands of files with absolute paths baked into their launch
scripts, which must be built where they will run. The target verifies the unpacked files, runs
the script at the final path, seals the result read-only, records a snapshot of it and verifies
that snapshot before it starts an entry point, natively on Linux and macOS and inside a WSL
distro of a Windows agent
([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)).
A binary package without the descriptor (a **legacy** package) and every model behave as before.

**The trust model: a script is as trusted as the account it runs as.** An install script, and the
package it builds, is trusted exactly as far as the account it runs as: the agent's account
natively, `runtime_wsl_user` in WSL. That is the trust level every runtime workload already has
([Agent runtime §3.8](agent-runtime-manager.md#38-execution-modes-wsl2)). A script, or a started
entry point, can therefore write anything that account can write, natively including the install
ledger and its snapshots, other installed packages and the WSL helper, and it can undo the seal;
a process it detaches with `setsid` survives the kill of its process group and keeps running. The
start check does **not** defend against a malicious package. Whether a package is trustworthy is
the operator's decision, made by turning `install_allow_scripts` on and by controlling what is
uploaded to the storage servers. What the seal, the snapshot and the start check do guarantee: an
installed tree changed after its install, by another account, by an accident or by bit rot, does
not start, and the change is visible in the gateway. The WSL helper and the ledger's WSL records
are bookkeeping, not a security boundary. Separate accounts for scripts and runtimes are out of
scope.

### 20.1 What the descriptor limits

| Package | Install | What may start (under `runtime_allow_installed_binaries`) |
|---|---|---|
| Legacy binary (no descriptor) | As in [§16.4](#164-the-target-pulls-verifies-and-installs), natively only | Every file its record marks executable, verified against the archive file list ([§18](#18-installed-binaries-the-local-opt-in)) |
| Descriptor, no script | As in §16.4, natively or into a WSL root; the record keeps the descriptor | Only its declared entry points, verified against the archive file list (in WSL through the helper). One that declares none has nothing startable, natively and in WSL: a descriptor written only to tag the platform must list the entry points too |
| Descriptor with a script | §16.4 up to the extraction, then the scripted steps below | Only its declared entry points, verified against the snapshot |
| Model | As in §16.4, natively or into a WSL root | Nothing (models are never started) |

The descriptor is part of the archive, so it is covered by the archive hashes and the package
digest, and the gateway cannot change it after ingest. The target reads its **own** copy: from the
tree it extracted natively, or for a WSL target from the verified staged archive, whose descriptor
entry must carry the listing's SHA-256. The gateway's stored copy ([§7](#7-the-storage-catalog))
serves display and copy-target matching only. The agent checks the platform only for a scripted
package; a script-less package's platform is matched by the gateway ([§16.1](#161-creating-copies)).
`network` is informational: the portal shows it, nothing enforces it, and a script may use the
network.

`library_dirs` lists up to 16 distinct relative directories (each a safe relative path: 1 to 8
segments of `[A-Za-z0-9._-]`, no leading dot) that hold a package's shared libraries. Without a
script each must be a directory of the archive (an explicit entry or the parent of one); a script
may create it. The agent reads it only from a **shared** package's record: a dependant starts with
the shared package's root and these directories on its library search path
([§18](#18-installed-binaries-the-local-opt-in)), and a listed directory that is missing or not a
real directory at start refuses that start (`runtime.dependency_mismatch`). The gateway's copy of
the shape rules accepts the field too.

### 20.2 The scripted install, natively

`server-agent/internal/install/finalize.go` and `script*.go`. After the pull, the verification and
the extraction of [§16.4](#164-the-target-pulls-verifies-and-installs):

1. **Gates, before anything moves.** `install.scripts_not_allowed` unless the effective opt-in is
   on (`install_allow_scripts`, an install binaries directory configured; never natively on
   Windows, where scripts are always refused); `install.platform_mismatch` unless the descriptor's
   platform equals the host's (a host that is none of the four platforms matches nothing);
   `install.script_root_refused` while the agent runs as uid 0; `install.ledger_unavailable`
   without a ledger.
2. **Pending, then rename.** Under the install lock the ledger record is written pending with
   phase `scripting` (`Begin`), and the tree is renamed onto its final path
   (`<install_binaries_dir>/<name>/<version>`), because a venv bakes that path into its files.
   A pending record never permits and is never listed.
3. **The script** runs as `/bin/sh ./<install_script>` with the final path as its working
   directory, as the agent's account, in its own process group, with network access and exactly
   this environment: `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME`
   (inherited, else the account's home directory from the user database, else `/`), `LANG=C.UTF-8`, `TMPDIR`
   (inherited, else `/tmp`), `OP_INSTALL_DIR` (the final path), `OP_PACKAGE_NAME`,
   `OP_PACKAGE_VERSION`, `OP_PLATFORM`, and the storage mirror's environment
   ([Storage Mirror §6](storage-mirror.md#6-client-configuration)): with a mirror client
   configured, `OP_MIRROR_URL`, `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `PIP_INDEX_URL`,
   `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX` and `UV_INDEX_STRATEGY`, and for a profile
   with such sources `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and
   `HF_HUB_DISABLE_XET=1`, all pointing at the local forwarder; `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE` are always present, empty
   without a mirror (`OP_MIRROR_CA_FILE` is always empty). Its stdout and stderr go to one
   bounded tail (the last 16 KiB of UTF-8), reported with every report while it runs (phase
   `scripting`) and with the outcome. It is bounded by `install_script_timeout` (default `2h`,
   `1m` to `24h`) and by the job's cancel: either sends the process group SIGTERM and SIGKILL
   5 s later, the group is killed again once the shell exited, and the log gets 2 s to drain. A
   non-zero exit or a script that cannot start is `install.script_failed`, a timeout
   `install.script_timeout`, a cancel `cancelled`.
4. **Seal.** Every node of the tree except links, the package directory included, loses its
   write bits (`Seal`: mode `&^ 0222`, every child before its directory). The chmod keeps
   only the permission bits, so **setuid, setgid and sticky bits are cleared** too. Sealing comes
   before the snapshot because it changes every node's change time: a snapshot taken first would
   leave every cached hash stale at the first start.
5. **Snapshot.** The tree is walked without following links (`TakeSnapshot`, at most 200,000
   entries, else `install.snapshot_too_large`): each entry's slash-separated path, type (`file`,
   `dir`, `symlink`), permission bits after sealing, and a file's size and SHA-256 or a link's
   target verbatim. Symlinks are allowed (a venv's `bin/python` points at the system
   interpreter), and a target outside the tree is accepted as operator-trusted; a special file
   (FIFO, socket, device), or a package directory that is no longer the renamed one, is
   `install.script_failed`. Every declared entry point must be an executable regular file of the
   snapshot, else `install.entrypoint_missing`. The **snapshot digest** is the lowercase hex
   SHA-256 over the entries sorted by path, each framed by length (`install.SnapshotDigest`, the
   one implementation the native agent and the WSL helper share): the type, the path, then the
   permission bits as a big-endian uint32 and the size as a big-endian uint64, then the last field
   (a file's SHA-256, a link's target, empty for a directory); each of the three string fields is
   its byte length as a big-endian uint64 followed by its bytes. No byte of a name (Linux allows
   LF and other control characters) can pass for a separator. Equal packages may yield different digests (a script that downloads
   is not reproducible), so the digest is compared only with the same install.
6. **Record and commit.** The snapshot is stored beside the ledger and its digest set on the
   pending record (`SetSnapshot`, [§17](#17-the-install-ledger)), then the record is committed and
   the job reports `done` with `snapshot_digest`.

Any failure from step 3 on unseals and removes the tree at the final path and drops the pending
record (`discardScripted`); the staged archive is removed with the job. An agent that stops
cleanly mid-script does the same and keeps the staging, so the job, still in the document, runs
again after the restart. A crash leaves the pending `scripting` record, whose tree the reconcile
at the next start removes ([§17](#17-the-install-ledger)); the job reports
`install.script_interrupted` and is not run again. A script never runs in place a second time:
a new version is a new package, and reinstalling is a delete plus a copy.

### 20.3 Starting an entry point

Natively the start rule is that of [§18](#18-installed-binaries-the-local-opt-in): only entry
points may start, a snapshot package is checked against its snapshot (the sealed permission bits
included, so a restored write bit is `file changed`), and the check runs off the event loop on a
result at most 30 s old. A **WSL spec** under the same opt-in is permitted without a `wsl://`
allowlist entry when its binary is a declared entry point of a committed WSL package of the
spec's distro and the last off-loop helper verification of that package ended at most 30 s ago
(`permitInstalledWSL`, [Agent runtime §3.8](agent-runtime-manager.md#38-execution-modes-wsl2)). On
the loop nothing calls into the distro and nothing is stat'ed (the file is inside the distro):
only the deleting mark and the result's age are checked. Otherwise the instance waits in the
verifying state while a goroutine runs the WSL verification (pending records of that distro are
reconciled first, then the helper verifies the package with the hash cache the agent keeps for
it), which **may start the distro**. The other WSL rules (user, work directory, execution mode)
apply unchanged, and the verified entry point's directory counts like an allowlisted binary's for
`runtime_allow_binary_dirs`. A legacy WSL record has no startable entry points.

The spec's distro must be spelled **exactly** as in the configured `install_wsl_roots` entry: a
WSL record keeps the configured spelling, and the lookup compares it byte for byte, so a spec that
names the distro in another case is not an installed entry point (it then needs a `wsl://`
allowlist entry like any other binary). Every start whose last result has aged past 30 s verifies
again, so a WSL spec that waits for RAM or VRAM asks for a helper verification about every 30 s
while it waits (natively the same wait costs a warm stat check).

### 20.4 WSL install targets

**Configuration** ([§4](#4-agent-directories)): `install_wsl_roots` names one root per distro,
`wsl://<distro>/<absolute clean path>`, holding `binaries/<name>/<version>/`,
`models/<category>/<name>/` and its own `.staging/`; `install_wsl_helpers` names the helper of
each root's distro. A root requires `runtime_wsl_exe`, a non-root `runtime_wsl_user` and the
native install directory of at least one kind, and at most 8 roots are accepted (native plus 8
WSL targets is the gateway's limit of copy targets per agent; it drops a longer list whole), because
**staging stays native**: a WSL copy of a
kind needs the native install directory of that kind (`copy.kind_not_configured` otherwise), the
pull, its reservation and its resume run there unchanged, and only the verified bytes are
streamed into the distro.

**The helper** is the Linux build of `op-ai-server-agent` placed inside the distro and run as
`wsl.exe -d <distro> -u <runtime_wsl_user> --cd / --exec <helper> install-helper <cmd> [--root
<root>] ...` (`internal/installhelper`). It holds no state and reads no configuration file; the
ledger, the snapshots and the hash cache stay on the Windows side and are passed in. Every
archive, tree, snapshot, seal, removal and verification step it runs is the same Go code as
natively. Its stdout is exactly one JSON object, `{"ok":true,...}` or `{"ok":false,"code",
"message"}` with a fixed English message; larger inputs travel on stdin behind a header framed as
a 4-byte big-endian length (1 byte to 128 MiB) plus strict JSON. It refuses every command but
`version` as uid 0 (`helper.root_refused`), validates the root it is given and refuses any path
outside it (`helper.bad_path`), and computes every path inside the root from validated segments.

| Command | Does |
|---|---|
| `version` | Answers the protocol (exactly `1` is required), the distro's platform (`linux-<arch>`) and the helper's `features` (`mirror_env`, `mirror_config`, `mirror_env_hf`, `mirror_setup_apt_oci`, `mirror_conda_npm_maven`; a helper that lacks one of the first two gives the storage mirror's config state `helper_outdated` and that distro no mirror environment, one that lacks `mirror_env_hf` gets the pypi names only and offers no `mirror-setup --hf`/`--no-pypi`, and one that lacks `mirror_setup_apt_oci` offers no `mirror-setup --apt`/`--oci`/`--docker`; with it the binary's `mirror-setup` takes those flags and writes the version 3 state, and one that lacks `mirror_conda_npm_maven` gets no conda, npm or Maven names or files and offers no `mirror-setup --conda`/`--npm`/`--maven`; with it the binary writes the version 4 state when it records them, [Storage Mirror §8](storage-mirror.md#8-system-setup-mirror-setup)) |
| `statfs` | Total and free bytes of the root |
| `extract`, `model-put`, `assemble` | Extract the streamed archive against the entry listing into `<root>/.staging/<job>/tree`, write a model file while hashing it, assemble the model tree |
| `probe`, `rename` | Tell whether the final path or the staged tree exists; rename the tree onto the final path |
| `run-script` | Run the script exactly as natively, with the environment the helper computes, plus the storage mirror's entries the caller passes (only the mirror names, `OP_MIRROR_URL`, `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `OP_MIRROR_CA_FILE` (empty only), `PIP_INDEX_URL`, `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY`, `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET` (`1` only), `OP_MIRROR_CONDA_URL`, `OP_MIRROR_NPM_URL`, `OP_MIRROR_MAVEN_URL` and `npm_config_registry`, the Hugging Face and files four only by a helper that lists `mirror_env_hf` and the conda, npm and Maven four only by one that lists `mirror_conda_npm_maven`, which is why the Windows agent passes them only to such a helper; the hooks left out are set empty); the caller must pass `OP_PACKAGE_NAME`, `OP_PACKAGE_VERSION` (matching the path) and `OP_PLATFORM` (the helper's own platform, else `install.platform_mismatch`), and `--job`, whose staging `<root>/.staging/<job>` must exist: while the script runs its process group is recorded there (`script.pid`: group id, start time, session, boot id; removed when `run-script` returns). EOF on stdin is cancel (`helper.cancelled`), the helper enforces `--timeout` itself and kills the script's process group; a run whose cancel mark exists never starts the shell |
| `cancel` | Stop the job's script without relying on `run-script`'s stdin: create the cancel mark (`script.cancel`), then send the recorded group SIGTERM and SIGKILL 5 s later, answering once no live process is left in it (a group still alive 5 s after SIGKILL is `copy.io_failed`). A record of another boot, or whose group leader is now another process (its start time differs) or whose group has no live member in the recorded session, is stale and signals nothing, so a reused PID is never signalled; no staging or no record answers `{}` (idempotent), a malformed record is `helper.protocol` |
| `seal-snapshot` | Seal, snapshot, check the entry points; answers the entries, the digest and per-file stat keys |
| `verify` | Verify a package in `snapshot` mode or `archive` mode (a script-less package against its archive file list, no links) with the agent's stat keys as the hash cache; answers verified, the class, what it re-hashed and fresh stat keys |
| `remove` | Remove a job's staging, or a package in `snapshot`, `archive` or `tree` mode (`tree` only for an interrupted script) |
| `staging-list` | List the root's staging entries, so stale ones are swept |
| `mirror-config` | Write the storage mirror's user-level `pip.conf` and `uv.toml` under the running user's `$HOME` (header `{pip_conf, uv_toml}`) and, by a helper that lists `mirror_conda_npm_maven`, `.condarc`, `.npmrc` and `.m2/settings.xml` (header keys `condarc`, `npmrc`, `m2_settings`, each at most 64 KiB; an absent content removes the agent's own file, so an older agent's pip and uv header removes the three newer owned files), or remove the owned ones (`{remove:true}`); takes no root. A file the user owns is never touched. Answers `{files, setup}` (each file's state, and `/etc/op-ai-mirror/state.json` verbatim or `null`); a partial failure is `copy.io_failed` carrying `failed` ([Storage Mirror §7](storage-mirror.md#7-wsl-distros)) |

**Status.** Every minute (`WSLStatusInterval`, on its own goroutine, never on the telemetry loop)
the agent checks each target: `wsl.exe --list --running --quiet`; when the distro is not
running, `--list --quiet` tells a stopped distro from one that does not exist; only for a running
distro it calls `version` and then `statfs`, each call bounded at 10 s. A failing running list
(`wsl.exe` may exit non-zero when nothing runs) counts as "not running": `--list --quiet` then
decides, so a listed distro reports `stopped` and is never addressed (a distro that does run
meanwhile shows `stopped` until the next check; a copy to it still runs). The status reported in the
target's row is `ok`, `missing` (the helper cannot be executed: exit 127 or "No such file or
directory", also a dynamically linked build whose loader is missing), `version_mismatch` (another
protocol), `unavailable` (any other failure, a distro that does not exist, a refused
`runtime_wsl_user`, an older agent binary that does not know `install-helper`, and before the
first check) or `stopped`; `last_status` is the status of the last check that reached the running
distro. A stopped distro keeps its last platform and space; `missing` and `version_mismatch`
clear them, a distro that is gone clears everything. The row's `allow_scripts` is
`install_allow_scripts` on and `runtime_wsl_user` not refused.

**When the agent calls into a distro (the VM-boot rule).** Telemetry, the status check, the
binary inventory and the background re-verification **never start the WSL VM**: they act only on
a distro the running list shows. Only a copy job admitted for that target, a delete of a package
there and the start of a spec in that distro may start it, and only that distro. One residual
remains: a distro that stops between the running list and the following helper call (in the
status check, the inventory or the re-verification) is started again by that call.

**A WSL copy** (`finalize_wsl.go`):

1. **Admission**, under the installer's apply lock and from cached state only (no helper call
   there): the target must be configured (an exact name, else a case-insensitive match; otherwise
   `install.wsl_target_unknown`), its helper `ok`, or `stopped` with `last_status` `ok` (otherwise
   `install.wsl_helper_unavailable`), and a ledger must exist.
2. **Preparation**, in the job's goroutine: a stopped target gets `version` first, which starts the
   distro and must answer the exact protocol (bounded at 1 minute); the distro's pending records
   are reconciled; `statfs` and a space reservation keyed `wsl:<distro>` for the staged plus
   unpacked bytes follow (`install.no_space`, `install.space_unknown`), so a full root fails after
   admission rather than at it.
3. **Pull and verify natively**, as in §16.4; the descriptor is read from the staged archive; a
   scripted package is checked (`install.scripts_not_allowed`, `install.platform_mismatch` against
   the helper's platform, `install.script_root_refused` for a refused user).
4. **Into the distro.** `extract` (or `model-put` per file and `assemble`), then `probe`: an
   existing final path is `install.target_exists` before anything is recorded. `Begin`, `rename`
   (a rename without an answer is decided by `probe`), then for a scripted package `run-script`
   (bounded by `install_script_timeout` plus a 1-minute grace on this side; cancel closes the
   helper's stdin first, then ends `wsl.exe` after a grace, because ending `wsl.exe` alone sends the
   Linux process no signal; a `run-script` that ended without an answer, by a cancel, this side's
   bound or a lost `wsl.exe`, is followed by the helper's `cancel` for the job, bounded at 30 s,
   so the script is stopped whether or not the stdin EOF reached it) and `seal-snapshot`, whose stat keys seed the agent's hash cache for
   the package, then `SetSnapshot` and `Commit`.
5. Any failure after the rename removes the tree through the helper and drops the record; a
   removal that fails keeps the record pending for the reconcile. When the helper's `cancel`
   failed, the script may still run, so nothing is removed and the record stays pending (with its
   staging) for the reconcile.

**The reconcile of a distro** runs at the first call into it that may start it (a copy, a delete,
a start), never at agent start. For each pending record of that distro `probe` decides: the rename
never happened, so the record is dropped; the tree is at the final path, so a `scripting` record
has its script stopped first (`cancel`: it may still run in the distro after an agent restart,
since ending `wsl.exe` does not stop it; a failed `cancel` keeps the record pending) and then its
tree removed (`remove` in `tree` mode, reported `install.script_interrupted`), and any
other record is verified in `archive` mode and committed or dropped with the disk untouched; no
answer keeps it pending. Then staging that belongs to no job is swept (`staging-list`).

**Bounds.** A start's helper verification is bounded at 30 minutes; the binary inventory checks a
running distro's package without the reconcile, bounded at 2 minutes; each removal at 2 minutes.

**Deletion in WSL** takes the distro's lock, reconciles the distro, marks the record deleting,
asks the runtime for live instances that run any `wsl://` path of the same distro (compared
case-insensitively) below the package path (`install.package_in_use`), then has the helper remove
the package in the record's mode (`snapshot` or `archive`, never `tree`), with the same foreign
entry rule as natively (`install.package_changed`), bounded at 2 minutes, and finally removes the
record.

### 20.5 Re-verification and the gateway witness

**On the agent.** The prewarm goroutine runs the re-verification after every prewarm, at start, on
every ledger change and every 10 minutes (`Ledger.Reverify`). Each committed native snapshot
package is checked against its snapshot through the snapshot hash cache (only files changed since
they were hashed are read again); a success seeds the fresh result of its entry points, so a start
in the next 30 s needs no check of its own, a failure drops them and recomputes the digest from the
disk. Then the WSL snapshot packages of every **running** distro are checked through the helper;
a stopped distro is skipped, and a failed WSL check stores no digest. A start's full verification
and a WSL start's or inventory's helper verification store their result too. Records being deleted
are skipped. The result is the package's **verification** `{state: ok|failed, class, at}`, where
`at` is since when that result holds (a later check with the same result keeps it), plus the
recomputed `snapshot_digest`; a change signals the installed inventory, which reports both
([§19](#19-installed-packages-and-their-deletion)). Script-less packages carry no verification
state. The state is kept in memory: after a restart the first result signals once per snapshot
package.

**In the gateway** (migrations 131 and 132): the install job keeps the `snapshot_digest` of its
`done` result, and each installed row keeps the reported `target`, `snapshot_digest` and
verification. The installed-package DTO adds `install_snapshot_digest` (the install job's digest,
looked up only for a row that carries a witness) and `state_changed`, true when the verification
failed or both digests are non-empty and differ; the portal shows it as **State changed**. The
witness is **display and audit only**: it never permits or blocks a start, never feeds a copy
verdict and never gates a delete, which the agent decides from its own ledger alone.

### 20.6 Known limitations

- **The trust model above:** a malicious package or script is not contained, a script can undo the
  seal and write the ledger natively, and a `setsid` process outlives the group kill.
- **Sealing clears setuid, setgid and sticky bits.** A package that needs one of them does not work
  as an install package.
- **A half-removed tree stays unsealed.** After `install.package_changed` the remainder keeps the
  owner `rwx` the delete gave its directories.
- **WSL distro spelling.** A spec must name the distro exactly as the configured root does
  ([§20.3](#203-starting-an-entry-point)).
- **WSL starts cost a helper call while they wait.** A WSL spec waiting for RAM or VRAM re-verifies
  through the helper about every 30 s.
- **A delete during a re-verification** can leave a transient `failed` verification state for the
  package being removed, as natively.
- **The last WSL verdict is memory only.** The binary inventory lists the entry points of a
  stopped distro as allowed (with their last version) unless the last check of the package failed;
  that memory does not survive an agent restart, so a tampered package of a stopped distro is listed
  allowed again until the distro runs and is checked. A start still verifies it.
- **A cold WSL package can be listed unallowed.** The inventory's helper check is bounded at
  2 minutes; a package whose cold verification takes longer is listed unallowed until a start or the
  re-verification warms its cache.
- **The VM-boot residual:** a distro that stops between the running list and a helper call is
  started by that call.
- **A slow first verification can time a request out** (its admission timeout keeps running).
- **The past-pull exemption is memory only** ([§16.3](#163-network-path-and-transport)): after a
  gateway restart a running copy's phase is unknown until its target reports again, so a source
  server deleted in that window fails the copy (`job.server_deleted` is permanent) and the target
  stops its running script.
- **A WSL copy reads its archive once more.** The descriptor is read from the staged archive by
  inspecting the whole archive natively before it is streamed into the distro, a full extra read
  for a multi-GB package.
- **A WSL tree can be left unrecorded** without anything being deleted: a cancelled `rename`
  whose helper still runs can complete after the settling `probe` saw "not done" and the record
  was dropped, and a root on a mount point that is not mounted makes the reconcile's `probe` see
  neither path, so the record is dropped and the tree reappears with the mount. Such a tree
  cannot be deleted from the portal, and a copy of the same package there fails
  `install.target_exists` until an operator removes it.
- **Snapshots are held in memory.** Every committed snapshot is decoded at open and kept with an
  index for verification: of the order of 80 MB for a 200,000-entry package, plus about 40 MB
  of helper stat keys for a WSL package.
- **A downgrade below 0.29.0 moves a v2 ledger aside** (it reads `"version":2` as unknown), and
  its records are then gone for that agent. After an upgrade again the moved-aside ledger stays
  aside, and the snapshot files beside it, which no current record names, are removed at open.
- **An agent before 0.29.0** receives a script-less descriptor package natively (with a platform
  warning in the portal) and installs it as a plain archive: every executable file of it may start
  there, not only its declared entry points. A script package is never offered to it.

## 21. Operator notes

- **The first start of agent 0.34.0 on a storage server reads every package once.** The adopt
  pass of [§7](#7-the-storage-catalog) hashes every catalogued file in the background, unthrottled,
  so on large model collections expect hours of disk reads that slow serving, uploads and imports
  until it has finished; later starts read only files not yet adopted.
- **Hard links made outside the agent refuse the package** (from the agent version that brought
  hardlinked installs, with `install_dedup_hardlinks` on or off). A listed file of an installed
  package that has a hard link the agent did not make, from `cp -al` into the same volume,
  `hardlink`, `jdupes -L`, `rdfind -makehardlinks`, `fsutil hardlink` or a backup tool that
  dedups by links, fails its start check as `extra link`; the extra link can lie anywhere on the
  volume, so nothing unexpected shows inside the package. Remove the extra link or replace it
  with a copy; to have identical installed files stored once, turn the opt-in on instead
  ([§17](#17-the-install-ledger)).
- **Windows: a shared file in use blocks deleting either package** (hardlinked installs). A link of
  an executable or DLL another package's running instance has mapped cannot be removed, so the
  delete of a package sharing that file fails `copy.io_failed` and keeps its record until the
  instance stops; and the in-use check matches files by identity, so a package whose executable
  is the same inode as a running one is reported `install.package_in_use`.
- **Install directories belong to the agent's account.** `install_binaries_dir` and
  `install_models_dir` must be writable only by the account the agent runs as (and
  administrators): verification before every start does not defend against another local writer
  ([§18](#18-installed-binaries-the-local-opt-in)). On Unix the agent warns at start about a
  group- or world-writable install directory; on Windows set the ACL yourself (SYSTEM,
  Administrators, the agent's account), especially for a directory directly under a volume root.
- **Stop instances before deleting a model they use.** A model delete does not check running
  instances ([§19](#19-installed-packages-and-their-deletion)).
- **A binary without `work_dir` runs in its package directory.** Files it writes there are
  unlisted, so the next start of the package fails with `unexpected file` (unlisted files and
  links in a package are refused; unlisted real directories are allowed). Give such a server a
  `work_dir` outside the package.
- **Renamed package files fail closed.** A package file renamed to another case, or a non-ASCII
  name an HFS+ volume stored NFD-normalized, no longer matches the recorded name byte for byte and
  is refused as unexpected. APFS, ext4 and NTFS keep the name as written.
- **Model directories that differ only in case.** A model whose file paths spell one directory
  two ways (`Foo/a` and `foo/b`) is accepted, but on a case-insensitive volume both land in one
  directory. If the agent crashes between that model's rename and its commit, the reconcile sees
  the real name, drops the pending record (fail closed) and the job reports
  `install.target_exists`; the package is then not in the ledger and is removed on the host.
- **A case-only change of the configured install directory** on macOS or Windows (for example
  `D:\Models` to `D:\models`) makes the existing records undeletable: the recomputed package path
  no longer equals the recorded one byte for byte and the delete fails `copy.invalid_job` (fail
  closed). Keep the configured spelling, or restore it to delete.
- **Windows:** an installed binary must end in `.exe` (any case); `.bat` and `.cmd` scripts are
  refused, even with a perfect ledger entry. Every `.exe` of a binary package counts as
  executable there, also from a ZIP made on Windows (no Unix mode bits); a package installed
  before that rule needs a delete and a new copy for its `.exe` files to be listed.
- **Deletion removes only byte-exact ledger names.** A foreign file with a differently cased name
  (for example `LIB.so` that replaced `lib.so` on a case-insensitive volume) survives the delete,
  and so does the directory holding it.
- **A committed record whose tree was removed by hand** stays listed, so a new copy of the same
  package is refused as already present (and one that reached the agent would fail
  `install.record_failed`, the record still holding the path). Delete the installed package in
  the portal: the path is gone, so the delete only drops the record.
- **Replacing a package** means deleting the installed one first: a copy never overwrites
  (`copy.collision`, or `install.target_exists` on an agent without the inventory). The same holds
  for an install package: a script never runs in place again.
- **Turn on `install_allow_scripts` only for packages you trust.** A script and the package it
  builds run with the full rights of the agent's account (natively) or of `runtime_wsl_user` (in
  WSL), and the start check does not contain a malicious package ([§20](#20-install-packages-descriptor-scripts-and-snapshots)). The agent refuses
  scripts while it runs as root; give it an unprivileged account.
- **A sealed tree is read-only for its own account too.** An engine that writes caches into its
  install directory at run time gets a permission error there; have the script prepare what it
  needs (for example precompiled bytecode) or point the cache elsewhere through the runtime
  spec's `env`. A write bit restored by hand on an entry of the tree makes the next start fail
  `file changed`.
- **Name the distro exactly as configured.** A WSL spec starts an installed entry point only when
  its distro is spelled byte for byte like the `install_wsl_roots` entry
  ([§20.3](#203-starting-an-entry-point)).
- **Keep the WSL helper current.** Place the current static Linux build of the agent at the
  `install_wsl_helpers` path and replace it when the agent is upgraded: another protocol reads as
  `version_mismatch` and an older binary as `unavailable`, and neither target is offered.
- **`install.package_changed` after a delete** means something not recorded by the package's
  snapshot is in its directory. The delete removed the package's own entries and kept the rest;
  remove the leftovers on the host and run the delete again.

- **Scheduled GitHub checks and GitHub's rate limit.** Without a token a storage server may make
  60 GitHub API requests per hour, and every scheduled check is one listing. Many `notify` or `auto`
  sources with short intervals on one server can exhaust it; the sources then show `rate_limited`
  and are retried an interval later (or at the reset). Set `storage_github_token_env` on such a
  server or lengthen the intervals ([§11.1](#111-github-releases)).
- **Deleting the newest automatic download fetches it again.** "New" is judged against the
  catalog: after the newest package of a tracked asset is deleted (or failed), the next check of an
  `auto` source finds its release newer than what is left and downloads it again. Switch the source
  to `manual` or `notify` first to keep it gone. An automatic download whose key an uploaded or
  extracted package already holds is refused and the source shows `storage.package_exists`.
- **An automatic download that keeps failing is tried again at every check.** A failed package
  does not count as catalogued, so each check of an `auto` source starts the download of that
  release again, and the source shows `state` `error` with the earlier failure's code (for example
  `github.digest_mismatch`) until a download succeeds. Look at the failed job, fix the cause or
  switch the source to `notify`; deleting the failed package does not stop the retries.
- **Retention waits for every copy target.** An `auto` source deletes nothing while any AI server
  that ever reported an install directory is offline, runs an agent that does not report its
  installed packages, or has not reported them for an hour, and its source shows
  `retention_blocked` ([§11.1](#111-github-releases)). Bring the server back or remove it from the
  gateway. The gateway assumes the agent's default `system_report_interval` of 30 minutes; an agent
  configured with a longer one looks stale between its reports, so retention runs only shortly
  after each. An AI server whose install directories were removed from its configuration keeps
  its last reported install capabilities and blocks retention the same way. After a gateway
  restart retention waits until every copy target has reported its inventory again (an agent
  connected over WebSocket does so when it reconnects).
- **Retention also removes builds you imported by hand.** Every non-shared package of the source's
  repository counts in its tracks, whoever imported it. A shared package of that repository goes
  only when the scheduler imported it or retention removed a package that depended on it; a runtime
  you imported on its own stays until you delete it. Tick "exclude from clean-up" on a package to
  keep it in any case.
- **A failed or missing package and retention.** A `failed` package is never removed by retention
  (delete it yourself); a `missing` one counts as a version and is removed like a `ready` one once
  it is old enough.

## 22. Failure and restart behaviour

| Event | What happens |
|---|---|
| Agent restart during an upload, import or copy | The job stays in the document; the agent resumes from the checkpointed hash state of its staged bytes ([§10](#10-chunked-uploads), [§16.4](#164-the-target-pulls-verifies-and-installs)) |
| Agent crash between a copy's rename and its done report | The pending ledger record is reconciled at start; the job reports `done` ([§17](#17-the-install-ledger)) |
| Agent crash during an upload's or import's install | The intent file in staging is recovered at start ([§10](#10-chunked-uploads)); a file whose staged copy already became its blob is linked from the verified blob ([§7](#7-the-storage-catalog)) |
| Agent crash between a delete and its blob sweep | The sweep at start removes the blobs no package links any more ([§7](#7-the-storage-catalog)) |
| Agent stop or crash during the adopt pass | Every package path still holds its bytes; the next start removes a leftover `<file>.op-adopt` link and continues the pass, hashing only the files not yet adopted ([§7](#7-the-storage-catalog)) |
| Agent crash during an extract | The intent file in the extract staging is recovered at start: rolled forward when every manifest is already new, rolled back otherwise; a re-delivered entry then reports done or runs again ([§7.2](#72-compare-and-extract)) |
| Agent stopped cleanly during an extract | No failure is reported; the extract stays reported installing until the agent exits. Stopped while it prepares: nothing changed and its staging is removed; stopped during its commit: its intent stays and is recovered at start like a crash's. The entry, still in the document, then runs again ([§7.2](#72-compare-and-extract)) |
| A job leaves the document (cancel, failure, package deleted) | The worker stops, staging is removed, a partial install is undone; a served grant cuts its responses |
| Gateway restart | Live progress resumes with the next report; the sweeper measures silence from the process start; documents of servers with an underivable running copy are held instead of omitting it ([§8](#8-the-transfer-document-and-reports), [§16.3](#163-network-path-and-transport)) |
| Gateway restart and GitHub retention | The retention marks and the inventory times are memory only: every `auto` source is retained at the first pass, and nothing is deleted until every copy target has reported its installed packages to this process; meanwhile the source shows `retention_blocked` ([§11.1](#111-github-releases)) |
| Gateway restart with scheduled GitHub checks outstanding | The outstanding list requests are gone; a due source asks again on the scheduler's next pass. `last_checked_at` is persisted, so sources checked recently are not asked again; a source whose last check failed is checked once at once ([§11.1](#111-github-releases)) |
| Agent silent for 10 minutes | The gateway fails the running job (`job.agent_silent`); a done report arriving later for an upload or import starts a removal ([§12](#12-ingest-jobs-progress-and-history)), a late copy is listed among the installed packages (GitHub retention keeps a failed running copy's package until an inventory settles it, [§11.1](#111-github-releases)), a late extract result that matches the job settles the catalog ([§7.2](#72-compare-and-extract)) |
| Corrupt or unreadable install ledger | Empty: nothing permitted or deletable through it, logged once, moved aside, never rebuilt from the disk ([§17](#17-the-install-ledger)) |
| A file of an installed package changes | The next start refuses (`file changed`); the inventory lists the binary as not allowed |
| A start while the package is being deleted | Refused as not installed ([§19](#19-installed-packages-and-their-deletion)) |
| Agent crash while an install script runs | The reconcile removes the tree at the final path; the job fails `install.script_interrupted` ([§17](#17-the-install-ledger)); in WSL at the first call into the distro |
| Agent stopped cleanly while an install script runs | The script's process group is killed, the tree removed and the staging kept; the job runs again after the restart ([§20.2](#202-the-scripted-install-natively)) |
| A file of a snapshot package changes, or a write bit returns | The next start refuses (`file changed`, `unexpected file`, `link changed`); the re-verification reports `failed` and the portal shows "State changed" ([§20.5](#205-re-verification-and-the-gateway-witness)) |
| The source of a copy disappears while its install script runs | The copy is past its pull and keeps running without its source ([§16.3](#163-network-path-and-transport)) |
| A WSL distro is stopped | Telemetry, the inventory and the re-verification leave it stopped and keep its last state; a copy, delete or start for it starts it ([§20.4](#204-wsl-install-targets)) |
| The source endpoint of a copy changes (TLS flip, new address, new port) | A queued or running copy adopts it from the next document and continues at its next attempt with a `Range` request ([§16.3](#163-network-path-and-transport)) |

**Log lines.** Agent log lines on a storage server never carry a file path from a file-system
error; they name the job and the error class. Log lines may leave the host, and a raw
`*os.PathError` or `*os.LinkError` names root-relative package paths such as
`chat/<name>/<file>`, `.staging/<job>/files/0` or `.blobs/sha256/<aa>/<sum>`, so the package's
category and name. Every error the storage role (`internal/storage`), the transfer document
source (`internal/transfer`) and the storage mirror (`internal/mirror`, its forwarder and prefill
included, [Storage Mirror §3.4](storage-mirror.md#34-store-and-retention)) logs goes through one
helper, `fsx.PathFree`. It gives, first match wins:

- the class an error names itself: an upstream answer's status (`upstream answered 503`), an
  upstream transport failure's host and class (`upstream <host>: connection refused`), a fixed
  error code with the class of its cause (`copy.io_failed: permission denied`), a refused
  archive's code;
- the system error's text (`permission denied`, `no space left on device`, `connection
  refused`);
- the own text of an error the code knows to name no path (a package's sentinel errors);
- a transport class: `dns lookup failed`, `tls certificate verification failed`, `tls handshake
  failed`, then the standard-library sentinels (`context canceled`), then `timeout`, `connection
  reset` or the failed operation (`dial failed`);
- `invalid JSON`, and `unclassified error` for anything else.

The text of an unknown error is never logged, and neither is the text a wrapper adds. The same
holds for paths the code itself would put beside an error: the lines name the job id, the package
id (the gateway's opaque id, never its category, name, version or a relative path), counts and,
for a blob, its SHA-256. Upstream and peer hosts and redacted URLs are not file paths and keep
their own fields. Two exceptions are deliberate: a failed on-demand verify names the
package-relative path it already reports
([§19.1](#191-verifying-an-installed-package-on-demand)); and a failed prefill tool's own stdout
and stderr are logged at debug level only, with the run token removed (Storage Mirror §9). That
output is the tool's text, not an error the agent formats, and it may name paths inside the
run's private temporary tree. The copy target (`internal/install`) logs by the same rule. This
changes log lines only: the codes and messages of job reports are as listed in
[§23](#23-error-codes).

## 23. Error codes

Codes that appear on copy, delete and verify jobs, in `copy-targets` and `copies` results, or as HTTP
errors of the routes above. The listener's HTTP status is given where it answers one.

| Code | Where | Meaning |
|---|---|---|
| `storage.copy_invalid` (400) | `copies` | The request fails validation (the message names the field) |
| `storage.package_not_ready` (409) | `copy-targets`, `copies`; also a per-target result | The package is not `ready` or its manifest is unreadable |
| `storage.copy_failed` | `copies` per target, and the route's default code | A store error for this target |
| `server.not_found` | per-target result, sweeper, cancel | The target is not one the caller may copy onto, or a server lost its role |
| `copy.target_not_configured`, `copy.kind_not_configured`, `copy.helper_unavailable`, `copy.platform_mismatch`, `copy.agent_too_old`, `copy.scripts_unsupported`, `copy.scripts_not_allowed`, `copy.already_present`, `copy.collision`, `copy.installed_earlier`, `copy.already_running`, `copy.no_network_path`, `copy.space_unknown`, `copy.space_insufficient` | verdict | [§16.1](#161-creating-copies) |
| `copy.target_not_configured`, `copy.scripts_unsupported`, `copy.agent_too_old` | job error (gateway) | The target agent withdrew `install_wsl_targets` (a WSL copy), `install_scripts` (a script package), `storage_versions` (a versioned, variant or platform package) or `storage_shared_packages` (a shared package or a dependant) while the copy ran ([§16.1](#161-creating-copies)) |
| `copy.dependencies_unsupported` | verdict | A shared package or a dependant onto a WSL target ([§7.1](#71-shared-packages)) |
| `copy.dependency_failed` | job error (gateway) | The copy job of a dependency failed or was cancelled; the dependant's queued job fails with it ([§16.1](#161-creating-copies)) |
| `storage.package_in_use` (409) | `DELETE .../packages/{pkg}` | A shared package that other packages still depend on ([§7.1](#71-shared-packages)) |
| `storage.compare_invalid` (400) | `POST .../compare` | Fewer than two or more than 16 packages, a duplicate, an unknown package, one of another server, mixed kinds, or a package that is not ready ([§7.2](#72-compare-and-extract)) |
| `storage.extract_invalid` (400) | `POST .../extract` | Not exactly one target, too few or too many packages or files, a duplicate, an unknown (or another server's), shared, mixed-kind or not-ready package, a file not common to all packages, a binary's descriptor, a package left without a content of its own or without what its descriptor names, extracted libraries no shared descriptor can list, bad coordinates for a new shared package, or an unknown target, or one that does not hold every file, whose files the newest inventory reports short, or that cannot be a dependency of every package ([§7.2](#72-compare-and-extract)) |
| `storage.invalid_dependency` (400) | `PUT .../packages/{pkg}/dependencies` | A dependency that is not a ready shared package of the same server, kind and (when both state one) platform, a shared package given dependencies, or more than 32 dependencies ([§7.1](#71-shared-packages)) |
| `copy.grant_unknown` (404), `copy.grant_expired` (410), `copy.unauthorized` (401), `copy.source_refused` (403), `copy.file_unknown` (404), `copy.source_changed` (409), `copy.range_invalid` (416), `copy.io_failed` (500) | storage listener | [§16.2](#162-queueing-grants-and-expiry) |
| `copy.grant_expired` | job error | The copy ran past its 24 h grant (gateway) or the listener answered 410 (target) |
| `copy.refused`, `copy.source_changed`, `copy.source_unreachable`, `copy.plaintext_refused`, `copy.tls_verify_failed`, `copy.size_mismatch`, `copy.hash_mismatch`, `copy.bad_response`, `copy.secret_missing`, `copy.invalid_job`, `copy.io_failed`, `copy.kind_not_configured` | job error (target) | [§16.4](#164-the-target-pulls-verifies-and-installs); on a delete, `copy.invalid_job` is a recorded path that no longer matches the configuration and `copy.io_failed` a file system error ([§19](#19-installed-packages-and-their-deletion)) |
| `install.target_nested` | job error (target) | The final path lies inside, or would contain, another recorded package's directory ([§16.4](#164-the-target-pulls-verifies-and-installs)); nothing is written |
| `install.target_exists`, `install.no_space`, `install.space_unknown`, `install.record_failed` | job error (target) | The final path exists; the volume is too full or cannot be read; the install, or a delete, could not be recorded in the ledger |
| `install.package_in_use`, `install.ledger_unavailable` | job error (target, `delete_installed`; `install.ledger_unavailable` also on a scripted, WSL or shared copy and a dependant) | A running instance uses a binary of the package (model files are not checked), or another installed package depends on the shared package ([§19](#19-installed-packages-and-their-deletion)); the agent has no ledger |
| `install.dependency_pending` | `error_code` of a `queued` copy report (target), never a failure | A shared package the copy depends on is not installed yet; the copy starts once it is ([§16.4](#164-the-target-pulls-verifies-and-installs)) |
| `install.dependency_missing` | job error (target, copy) | A shared package the copy depends on is not installed and no copy of the document installs it (checked at admission and while the copy waits, nothing pulled), or it was deleted while the copy ran (checked under the install lock right before the record is begun, nothing installed) ([§16.4](#164-the-target-pulls-verifies-and-installs)) |
| `install.dependencies_unsupported` | job error (target, WSL copy) | A shared package or a dependant into a WSL target, which the gateway already refuses with `copy.dependencies_unsupported` ([§16.4](#164-the-target-pulls-verifies-and-installs)) |
| `runtime.dependency_mismatch` | runtime status `last_error.code` (agent), `not_permitted` | A shared package the started binary's package depends on is not installed, is being deleted, or failed its re-verification at start; the message names the failure class, never a path ([§18](#18-installed-binaries-the-local-opt-in)) |
| `install.verify_mismatch` | job error (target, `installed_verify`) | A recorded file of the installed package is missing or differs from its ledger record, the package holds an unlisted file, or a file has a hard link the agent did not make; the message is the recorded path concerned relative to the package root, empty for an unlisted file, a package directory that is not real and a package in a WSL distro ([§19.1](#191-verifying-an-installed-package-on-demand)) |
| `install.package_not_installed` | job error (target, `installed_verify`) | The ledger records no package for the install job id, or a delete marked or removed it while the verify ran ([§19.1](#191-verifying-an-installed-package-on-demand)) |
| `install.package_changed` | job error (target, `delete_installed`) | A snapshot package holds entries its snapshot does not record; the package's own entries were removed, the foreign ones and the record kept ([§19](#19-installed-packages-and-their-deletion)) |
| `install.scripts_not_allowed`, `install.platform_mismatch`, `install.script_root_refused` | job error (target, copy) | The script opt-in is off (or scripts never run here, natively on Windows); the descriptor's platform is not the target's; the agent runs as uid 0, or `runtime_wsl_user` is refused ([§20.2](#202-the-scripted-install-natively)) |
| `install.script_failed`, `install.script_timeout`, `install.script_interrupted`, `install.entrypoint_missing`, `install.snapshot_too_large` | job error (target, copy) | The script failed to start, exited non-zero or left a special file; it ran past `install_script_timeout`; the agent crashed while it ran; an entry point is not an executable regular file of the result; more than 200,000 entries |
| `install.wsl_target_unknown`, `install.wsl_helper_unavailable` | job error (target, WSL copy; also a WSL `installed_verify`) | No `install_wsl_roots` entry for the distro; the helper is not usable or gave no answer ([§20.4](#204-wsl-install-targets)) |
| `helper.bad_path`, `helper.bad_args`, `helper.root_refused`, `helper.protocol`, `helper.root_missing`, `helper.cancelled` | job error (target, WSL) | The WSL helper refused a path outside its root, malformed arguments, uid 0, a protocol violation or a missing root, or was cancelled |
| `archive.descriptor_invalid` | ingest and job error | `op-package.json` is malformed or does not match the archive ([§14](#14-archive-compatibility)) |
| `archive.platform_conflict` | ingest and job error (gateway) | The descriptor's platform makes the package's key equal to another package's; the package is removed from the storage server ([§7](#7-the-storage-catalog)) |
| `storage.target_nested` | job error (agent) | A model's directory lies inside, or would contain, another catalogued model's directory on the storage server ([§7](#7-the-storage-catalog)); nothing is written |
| `storage.variant_requires_version` (400), `storage.invalid_platform` (400) | `uploads` | A model variant without a version; a platform outside the four known ones |
| `storage.agent_too_old` (409) | `uploads`, `hf/imports`, `extract` | The request has a variant, a model with an explicit version or a binary with a platform, and the storage agent does not declare `storage_versions` (it would store the package at the legacy path); a legacy request is accepted ([ADR-152](../09-architecture-decisions.md#adr-152--packages-carry-version-variant-and-platform-set-fields-add-path-segments-that-never-nest)). On `extract` also a storage agent without `storage_content_store` (the message says so) ([§7.2](#72-compare-and-extract)) |
| `storage.agent_too_old` | job error (gateway, `storage_extract`) | The storage agent withdrew `storage_content_store` while the extract ran ([§7.2](#72-compare-and-extract)) |
| `extract.failed`, `extract.files_missing`, `extract.no_space` | job error (storage agent, `storage_extract`) | The extract failed and was undone, the packages unchanged (or, as the message says, the undo failed and the agent completes or undoes the extract at its next start); a package holds only some of the files, or its manifest or the shared package does not match the entry; not enough free space to repack the archives, or free space that cannot be determined (fail closed) ([§7.2](#72-compare-and-extract)) |
| `extract.result_invalid` | job error (gateway) | An extract's done report does not match the job; a new shared package is failed with it, the packages keep their content ([§7.2](#72-compare-and-extract)) |
| `github.invalid_request`, `github.host_not_allowed`, `github.not_found`, `github.unauthorized`, `github.rate_limited`, `github.unavailable`, `github.bad_response` | listing result and job error (storage agent, GitHub) | An invalid repository or import field; a request or redirect outside the allowed GitHub hosts, never sent; no such repository, release or asset; an invalid token or no access; GitHub's rate limit (a listing carries `rate_limit_reset`; a download waits instead of failing); GitHub unreachable or a 5xx; an unusable answer or more than 5 redirects ([§11.1](#111-github-releases)) |
| `github.asset_no_digest`, `github.digest_mismatch`, `github.size_mismatch`, `github.no_space`, `github.io_failed` | job error (storage agent, GitHub import) | The asset has no SHA-256 digest on GitHub (refused before any request); the bytes do not hash to the digest; the body is longer or shorter than the asset's size; the volume is full; staging could not be written ([§11.1](#111-github-releases)) |
| `storage.github_source_invalid` (400), `storage.github_source_not_found` (404), `storage.github_source_exists` (409) | `github/sources`, `github/listings` | A source or listing request fails validation (the message names the field: a repository that is not `owner/name`, an interval outside 900 to 604800 s, `keep_versions` outside 1 to 50, an unknown mode, a bad tracked entry or one whose guess is not complete, more than 64 sources); an unknown source of the server; a second source for the repository ([§11.1](#111-github-releases)) |
| `storage.github_listing_expired` (410), `storage.github_listing_not_ready` (409), `storage.github_listing_limit` (429) | `github/listings`, `github/imports` | The listing is unknown or expired; it is pending or failed at import time; too many pending or cached listings ([§11.1](#111-github-releases)) |
| `storage.github_import_invalid` (400) | `github/imports` | The import fails validation (the message names the field): a tag that is not a release of the listing, no or too many assets, an asset chosen twice, one that is not importable, bad coordinates, two assets of one package key or a bad dependency on an asset of the request ([§11.1](#111-github-releases)) |
| `storage.agent_too_old` (409) | `github/sources` (create), `github/listings`, `github/imports` | The storage agent does not declare `storage_github` (the message says so); as a job error (gateway, `github_import`) the agent withdrew it before the import was sent ([§11.1](#111-github-releases)) |
| `storage.invalid_dependency` | job error (gateway, `github_import`) | A shared package the import depends on could not be imported, or no longer is a valid dependency when the import starts ([§11.1](#111-github-releases)) |
| `github.*` listing codes; `storage.package_exists`, `storage.package_not_found`, `storage.package_busy`, `storage.github_import_invalid`, `storage.invalid_dependency`, `storage.invalid_platform`, `storage.agent_too_old`, `storage.dir_not_configured`, `storage.space_unknown`, `storage.space_insufficient` | a source's `error` (scheduled check) | The source's last check failed: its listing failed (`state` `rate_limited` for `github.rate_limited`, `error` otherwise) or the automatic download was refused (`state` `error`); no job was created ([§11.1](#111-github-releases)) |
| `storage.retention_blocked` | a source's `error` (state `retention_blocked`) | The source's automatic retention deletes nothing because an AI server that may hold installed packages has an unknown, stale or unsupported installed-package inventory; it clears at the first retention run that finds every inventory fresh, and never replaces a check's `rate_limited` or `error` ([§11.1](#111-github-releases)) |
| `github.result_mismatch` | job error (gateway, `github_import`) | The done report does not match the asset the job asked for ([§11.1](#111-github-releases)) |
| `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`, `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`, `archive.too_large`, `archive.listing_mismatch` | job error (target) | The archive is refused at extraction, or differs from the listing |
| `copy.package_deleted` | job (`cancelled`) | The package was deleted |
| `copy.secret_unavailable`, `copy.no_network_path` | job error (gateway) | A derivation failure outlasted the 5-minute grace |
| `copy.result_invalid` | job error (gateway) | The done report does not match the snapshot |
| `job.agent_silent`, `job.server_deleted`, `job.snapshot_invalid` | job error (gateway) | No report for 10 minutes; a server is gone; the snapshot is unreadable |
| `storage.installed_packages_unsupported` (409), `storage.installed_package_not_found` (404), `storage.installed_failed` (500) | installed-package routes | The agent does not declare `runtime_installed_binaries` and `storage_target`; the inventory does not list the package; a store error |
| `storage.installed_verify_unsupported` (409) | `installed-packages/{installJobId}/verify` | The agent supports installed packages but does not declare `installed_verify` ([§19.1](#191-verifying-an-installed-package-on-demand)) |
| `transfers.agent_features_pending`, `transfers.copy_derivation_pending` (503, `Retry-After: 1`) | `GET /api/agent/v1/transfers` | The document is held ([§8](#8-the-transfer-document-and-reports)) |
| `storage.module_disabled` (409) | every storage portal route, the mirror routes, adding the `storage` role | The storage module is switched off, or its switch cannot be read ([§25](#25-the-module-switch)) |
| `storage.module_in_use` (409) | `PUT /api/system/settings` | Storage cannot be switched off while a storage job is queued or running |

## 24. Storage mirror

A storage server with `mirror_dir` set also serves package indexes, Hugging Face repositories,
plain file downloads, apt archives, OCI registries, npm registries, Maven repositories and conda
channels to the AI servers: a pull-through cache on its storage listener (`/v1/mirror/{source}/{path...}`), reached through a
forwarder of each AI server's agent, filled on demand or by prefill runs, configured from the
portal's Mirror area and the mirror sections of the storage and AI server pages. It rides the
transfer document of [§8](#8-the-transfer-document-and-reports) (sections `storage.mirror` and
`mirror`, a report part `mirror`), uses the listener of [§9](#9-the-storage-listener) and the WSL
helper of [§20.4](#204-wsl-install-targets), and has its own NetBird family
(`op-gw-mirror-<storage server id>`). Everything else, from keys and the forwarder to
`mirror-setup`, the cache browser, the optional sync between the storage servers serving a source
(`/v1/mirror-sync/{source}/...` on the same listener) and the limits, is in [Storage Mirror](storage-mirror.md),
[ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command),
[ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document)
[ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)
[ADR-143](../09-architecture-decisions.md#adr-143--conda-npm-and-maven-join-the-storage-mirror-npm-packuments-are-rewritten-to-a-sentinel-base-and-absolutized-per-request-maven-artifacts-are-verified-against-their-published-sidecars-conda-packages-against-a-bounded-index-of-the-held-repodata-and-prefill-reads-what-the-tools-resolved)
and [ADR-144](../09-architecture-decisions.md#adr-144--storage-servers-sync-a-sources-artifacts-by-pulling-from-their-peers-over-the-storage-listener-with-the-existing-per-server-peer-keys-metadata-is-never-synced-and-sync-never-evicts).

## 25. The module switch

Storage is a module of the system settings, like the vendor accounts: `storage_enabled` is the
master switch and `mirror_enabled` the sub-switch for the [mirror](storage-mirror.md). Both are
ordinary `system_settings` rows, **off** when absent, blank or unparseable, so a new
installation starts without storage. `files_enabled` is a second sub-switch, for the
[file areas](file-areas.md#9-the-module-switch): effective only while storage is on, writable while it is off,
and off by default. The mirror is **effective** only while both are on
(`storage_enabled AND mirror_enabled`); the sub-switch stays writable while storage is off but
has no effect then, and the portal shows its checkbox disabled. The flags are read by
`internal/portal/service_storage_module.go`; the document and policy paths read them through a
5 s cache that every settings write drops.

**What off does.** Off pauses the area through the paths that already exist; nothing is deleted.

- **Portal API.** Every storage portal route answers `409 storage.module_disabled`: the
  `/api/portal/storage-servers` subtree, `/api/portal/storage-jobs/...`,
  `/api/portal/servers/{id}/storage-jobs`, `/api/portal/servers/{id}/installed-packages` and the
  storage provisions of a resource group. Every mirror portal route answers the same code while
  storage is off (the master answers first) and `409 mirror.module_disabled` while storage is on
  and the mirror is off. Adding the `storage` role, or creating a server with it, is refused
  with `storage.module_disabled`; existing roles are kept and removing one stays allowed
  ([§1](#1-server-roles)). The agent-facing routes (transfers, reports, telemetry) are not
  guarded and keep accepting input, so the state is current when the module is switched on again.
  The guards fail closed: an unreadable switch reads as off.
- **Transfer document.** With storage off a document carries no `storage`, no `target` and no
  `mirror` part, exactly what a server without the storage role and without the target and
  mirror-client features gets. With storage on and the mirror off, the `storage` part carries
  no `mirror` serve section and an AI server's document no client `mirror` part. A switch that
  cannot be read **fails the build**: a fetch answers the static `500 transfers.read_failed`, no
  push is sent, and the agent keeps the document it applied, so a transient store error can
  never strip parts ([§8](#8-the-transfer-document-and-reports)).
- **NetBird.** The desired rules of the storage family (module off) or the mirror family (effective
  mirror off) are empty, so the managed policies are removed; a pass that cannot read the
  switches is skipped instead of guessing ([Storage Mirror §13](storage-mirror.md#13-netbird-and-the-trust-model)).
- **Background work.** The storage sweeper keeps running and does nothing without active jobs;
  the mirror prefill reconcile does nothing while the mirror is off.

**Nothing is deleted.** The agent handles a document without those parts as it handles a
removed role: without a storage section no upload, import, list or delete runs, and the catalog
and the packages on disk are untouched; without a target section copy and installed-package
delete jobs are cancelled and their staging removed, and installed packages stay; without a
mirror serve section the storage server serves no source and keeps its cache entries until a
cache delete; without a client mirror section the AI server's forwarder stops and the
agent-owned package-manager files are removed ([Storage Mirror §6](storage-mirror.md#6-client-configuration)).
Switching on again publishes the parts again and restores the policies.

**Switching off is refused while work would be cut.** A `PUT /api/system/settings` that turns
`storage_enabled` off answers `409 storage.module_in_use` while a storage job (upload, Hugging
Face import, package delete, copy, installed-package delete) is queued or running; one that
turns the effective mirror off, by either switch (storage off included), answers
`409 mirror.module_in_use` while a prefill run or a cache delete is queued or running. Such jobs
would leave the agents' documents at once and fail only on their timeouts, the reason behind
`server.role_in_use` ([§1](#1-server-roles)). Nothing is written when a request is refused. The
remedy depends on the work:

- **Storage jobs**: cancel them under the server's jobs, or wait for them to finish.
- **Prefill runs**: there is no cancel route. Wait, or clear the profile's prefill list: a
  change of the list supersedes the active run, and no new run starts while the list is empty
  ([Storage Mirror §9](storage-mirror.md#9-prefill)). A run without progress fails on its own
  after 6 h.
- **Cache deletes**: they cannot be cancelled; each ends at the latest 6 h after its last
  progress ([Storage Mirror §3.5](storage-mirror.md#35-cache-deletes)).

**On a flip** the gateway drops the flag cache, republishes the transfer document of every server
and reconciles both NetBird families. The probe `GET /api/portal/storage/enabled` answers
`{storage_enabled, mirror_enabled}` (`mirror_enabled` the effective value, read fresh; both
`false` when the read fails) to any `gateway:use` caller, also while the module is off; the
portal reads it on login and after a system-settings save. The resource-group storage
provisions, the co-manager right `can_manage_storage_servers` and the server roles are kept
while off; group writes are not refused, the column and section are only hidden.

**Late results after switching off.** The agent-facing routes keep accepting reports while
storage is off. If an agent reports a late `done` for a Hugging Face import the gateway already
failed, the gateway's follow-up package delete cannot be delivered (the document carries no
`storage` part) and fails on silence; the package stays `failed` with its files on the storage
server. Delete it after switching storage back on.

**Upgrade.** Migration 137 keeps an existing installation working. It seeds
`storage_enabled=true` when the storage area is in use: a server holds the `storage` role, a
storage job is queued or running, or a server reports an installed package. It seeds
`mirror_enabled=true` when a mirror source exists (the mirror still takes effect only while
storage is on). A stored value is never overwritten
([Data Model §4](../reference/data-model.md#4-migration-history-177-migrations)). An installation
that was rolled back to an earlier release and then upgraded again may start with storage off,
because the migration runs only once and may have run before storage was in use: switch storage
on in the system settings.

Decision: [ADR-146](../09-architecture-decisions.md#adr-146--storage-is-a-system-settings-module-and-the-mirror-its-sub-switch-off-pauses-through-the-existing-role-and-document-paths-and-is-refused-while-work-is-running).
