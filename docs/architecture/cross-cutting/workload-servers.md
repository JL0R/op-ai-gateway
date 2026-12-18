# Workload Servers: Role, Right, Kinds and the Agent Opt-Ins

A server can carry the role `workload` beside (or instead of) `ai` and `storage`. A
workload server is a host that will run **AI agents** and **MCP servers**, as native
processes, Docker containers or virtual machines. This chapter describes the first
sub-project of that programme, the **foundation**, and only that: the role, its own
management right, a module switch, the **kinds** an operator enables on a server, the
ServerAgent's **local opt-ins** and **host detection**, and the **effective state** the
portal shows per kind. **This foundation starts nothing** by itself: the gateway cannot run a
process, a container or a virtual machine through it. Later sub-projects build on the state
recorded here; the second, the Docker runtime, runs containers on servers with the `docker` kind
([Workload Containers](workload-containers.md)).

The programme context, in one paragraph and **planned, not built**: the workload servers
epic ([issue #504](https://github.com/JL0R/op-ai-gateway/issues/504)) splits the work into sub-projects that each get their own design and pull request.
After this foundation come a Docker runtime in the ServerAgent (**built**, described in
[Workload Containers](workload-containers.md)), an MCP gateway (an endpoint on
the gateway that offers MCP servers to agents and to external clients, with the calling
gateway user identified to each MCP server), agent workloads (definitions, runs, per-run
tokens that inherit from a parent API token), persistent volumes (encrypted snapshots kept on
storage servers), QEMU virtual machines, and native workloads for special hardware. Apart from
the Docker runtime none of that exists in the code; this chapter does not describe it further.

The whole area is a **module**: an administrator switches `workload_enabled` on in the
system settings, and it is off on a new installation. Off is a pause, never a deletion: the
portal hides the surfaces, its API refuses them, and every stored role, right and kind
stays ([§3](#3-the-module-switch)).

Decision records:
[ADR-158](../09-architecture-decisions.md#adr-158--workload-is-one-server-role-with-kinds)
(workload is one server role with kinds) and
[ADR-159](../09-architecture-decisions.md#adr-159--a-workload-kind-needs-both-keys-portal-enablement-and-an-agent-opt-in-probed-by-the-agent-process-itself)
(a kind needs both keys: portal enablement and an agent opt-in, probed by the agent process
itself). The role mechanics are those of
[ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule).

## Intent, guarantees and the approaches taken

The gateway already owns the models, the identities and the accounting. Running agents and
their tools on hosts the operator controls, under the same identities and rights, is the
goal of the programme. Controlling Docker or QEMU on a host is **root-equivalent** there, so
the design treats these as failures even for a kind on which nothing runs:

- any path by which the gateway alone, without an agent-local opt-in on the server, can make a
  host offer a kind as usable ([§5](#5-the-agent-opt-ins-and-host-detection),
  [§6](#6-the-in-memory-block-and-the-effective-state));
- a state that stays `usable` after the operator switched every opt-in off;
- the root helper being widened to start containers or virtual machines;
- a path, a socket location or raw error text on the wire, in the portal or in the logs.

**Not in scope:** starting, stopping or listing containers, VMs or processes; workload
definitions, MCP, agents, tokens and volumes; resource-group provisions for workload access
(they come with something to grant access to); NetBird policies for workload servers (they
come with traffic); detecting Docker on Windows and QEMU outside Linux (those report
`unsupported_os`); and refusing the removal of the role while something runs on it (nothing
does yet).

| Question | Chosen | Rejected, and why |
|---|---|---|
| How a workload server exists | A **third role** on the existing `ai_servers` row ([§1](#1-the-role)): enrollment, NetBird peers, certificates, resource groups and telemetry are reused, and one host can carry several roles | A separate `workload_servers` entity: every one of those would have to be rebuilt |
| `native`, `docker`, `vm` | **Kinds of the one role** ([§4](#4-kinds)), a row each in `workload_server_kinds` | One role per kind: three rights, three module states and three role checks for one idea |
| Who may switch a kind on | **Two keys**: the portal enablement and the agent's local opt-in ([ADR-159](../09-architecture-decisions.md#adr-159--a-workload-kind-needs-both-keys-portal-enablement-and-an-agent-opt-in-probed-by-the-agent-process-itself)) | Portal enablement alone: the gateway could then make a host run root-equivalent software |
| Who probes the host | The **agent process itself** ([§5](#5-the-agent-opt-ins-and-host-detection)) | The privileged helper: it starts no process and has no network by design, and the probe must measure what the agent process may really do |
| Where the agent's report is kept | **In memory only**, replaced on every sample ([§6](#6-the-in-memory-block-and-the-effective-state)) | Persisting it like the storage and install blocks: an absent block would leave the last value standing, so an operator who turned every opt-in off would keep seeing `usable` |

The feature ships behind one agent feature flag, `workload_role` (agent 0.35.0,
[Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)). An older agent declares
it not and reads as `agent_unsupported` for every enabled kind.

## 1. The role

`ai_servers.roles` is the comma-joined list in canonical order introduced for storage
([Storage Servers §1](storage-servers.md#1-server-roles)). The vocabulary is now exactly `ai`,
`storage` and `workload`, in the canonical order `ai, storage, workload`
(`routing.ServerRoleWorkload`, `routing.NormalizeServerRoles`). The column is free text, so
the role needs no schema change.

| Writer | Effect |
|---|---|
| `CreateAIServer` (`POST /api/portal/servers`, optional `roles`) | Sets the roles at creation; absent means `ai`. A server created with `workload` while the module is off is `409 workload.module_disabled`. |
| `UpdateServerRoles` (`PUT /api/portal/servers/{id}/roles`) | The only later writer. Adding `workload` while the module is off is `409 workload.module_disabled`; keeping or removing it stays allowed, so an operator can always clean up. |

**Removing the role is never refused**, not even while containers are defined on the server: their
definitions stay and read `server_missing_role`, the workload document empties and the agent stops
them ([Workload Containers §11](workload-containers.md#11-failure-and-restart-behaviour)). Removing it **deletes the server's kinds** in
the same transaction as the role change, so adding the role again starts from no kinds instead
of a hidden configuration that silently comes back. Deleting the server removes its kinds with
the row (`on delete cascade`) and drops its in-memory block ([§6](#6-the-in-memory-block-and-the-effective-state)).

## 2. The right

`user_group_managers.can_manage_workload_servers` (`integer not null default 0`) is the
co-manager right over servers that carry the `workload` role. It is **off by default**: in the
SQL default, in the memory directory and in the portal's default permission set
(`DEFAULT_MANAGER_PERMS`). Owners of a group hold it implicitly, and system scope holds it. It
is independent of the others: `can_manage_servers` and `can_manage_storage_servers` do not
grant it, and it grants neither. The group endpoints read and write it like
`can_manage_storage_servers`, and the group DTO reports it relative to the caller.

The gates are those of `internal/portal/service_server_access.go`:

| Gate | Rule |
|---|---|
| `serverAccess` | Gains `Workload`. `loadServerAccess` resolves it only when the server carries the role, so an `ai`-only server costs what it always did. |
| `authorizeWorkloadServer` | The server must carry the `workload` role **and** the caller must hold the workload side, otherwise `404` (`ErrServerNotFound`, no existence leak). The role is checked first, so system scope does not see a server without the role either. |
| `authorizeServerView` | Admits a holder of the side of **any** role the server carries, read-only surfaces only. |
| `authorizeServerInfra` | Needs the right of **every** role the server carries: `404` when the caller holds the right on **none** of them, `403 server.role_right_missing` when on **only some**. |
| `manageGroupsForRoles` and the server-admin-group candidate query | Accept `workload`. |

## 3. The module switch

The system setting `workload_enabled` (default **off**; absent, blank or unparseable reads
off) is an ordinary row in `system_settings`, edited in the portal's System settings and
returned and written by `GET` and `PUT /api/system/settings` as `workload_enabled`. It is
read through a 5 s cache that every settings write drops at once
(`WorkloadModuleEnabled`); the guard itself (`RequireWorkloadModule`) reads fresh and **fails
closed**: a read error counts as off.

While it is off:

- the workload routes answer `409 workload.module_disabled`: `GET /api/portal/workload-servers`,
  `PUT /api/portal/servers/{id}/workload-kinds`, and the container routes and container URL of
  [Workload Containers](workload-containers.md#8-api). The guard answers right after the scope
  check, before the server is looked up;
- adding the role is refused with the same code ([§1](#1-the-role));
- the portal hides the workload view and the workload controls in other views;
- every stored role, right and kind stays, and the agent keeps reporting; containers keep running,
  because the workload document does not depend on the switch. Switching the module off has no
  guard and no side effect.

Ordinary managers cannot read system settings, so the portal learns the switch through a probe
readable by every authenticated user, `GET /api/portal/workload/enabled` (`{"enabled": bool}`).
It answers while the module is off, and a read error answers `false`. The portal reads it
after login and after saving the system settings
(`frontend/src/api/workloadModule.ts`), like the storage probe.

## 4. Kinds

A **kind** says how a workload server is meant to run workloads. The vocabulary is exactly
`native`, `docker` and `vm`. A `vm` carries a **hypervisor**, whose vocabulary is exactly
`qemu`; the hypervisor is empty for `native` and `docker` and required for `vm`.

`workload_server_kinds` ([migration 145](../reference/data-model.md#4-migration-history-146-migrations))
has one row per enabled kind: `server_id` (cascading with `ai_servers`), `kind`,
`hypervisor` (`''` when none) and `created_at`, primary key `(server_id, kind, hypervisor)`. A
table rather than a comma-joined column, so later sub-projects can add per-kind settings as
columns. The store implements `routing.WorkloadKindsStore` on the memory directory, SQLite and
PostgreSQL; `ReplaceWorkloadKinds` swaps the whole set atomically.

`PUT /api/portal/servers/{id}/workload-kinds` takes
`{"kinds":[{"kind":"docker"},{"kind":"vm","hypervisor":"qemu"}]}`, **replaces** the set and
answers the server DTO. The gate is `authorizeWorkloadServer`. The set is normalised first
(trimmed, lowercased, duplicates collapsed without an error, sorted `native`, `docker`, then
`vm` by hypervisor); an empty list is allowed and means a workload server with nothing enabled
yet. A body without `kinds`, or with `"kinds": null`, is the empty set and **clears all kinds**.

| Error | Status | When |
|---|---|---|
| `workload.module_disabled` | 409 | The module is off |
| `workload.kind_unknown` | 400 | A kind outside the vocabulary |
| `workload.hypervisor_unknown` | 400 | A hypervisor other than `qemu` |
| `workload.hypervisor_required` | 400 | A `vm` without a hypervisor |
| `workload.hypervisor_unexpected` | 400 | A hypervisor on `native` or `docker` |
| `server.workload_router_port_invalid` | 400 | The change enables `docker` while the server's effective workload router port (default 8790) is already opened by its access policy for something else ([Workload Containers §4.4](workload-containers.md#44-the-router-port-and-the-access-policy)) |
| `server.not_found` | 404 | An unknown server, a server without the role, or a caller without the workload right |

Enabling a kind in the portal is **one** of the two keys. It does not make the kind usable
([§6](#6-the-in-memory-block-and-the-effective-state)).

## 5. The agent opt-ins and host detection

### 5.1 The opt-ins

Four agent settings, **configuration file and environment only, no flag form**, so nothing a
gateway sends can change them:

| Setting | Environment | Type, default | Meaning |
|---|---|---|---|
| `workload_allow_native` | `OP_AGENT_WORKLOAD_ALLOW_NATIVE` | bool, `false` | The gateway may run native processes here |
| `workload_allow_docker` | `OP_AGENT_WORKLOAD_ALLOW_DOCKER` | bool, `false` | The gateway may run Docker containers here |
| `workload_allow_qemu` | `OP_AGENT_WORKLOAD_ALLOW_QEMU` | bool, `false` | The gateway may run QEMU virtual machines here |
| `workload_docker_socket` | `OP_AGENT_WORKLOAD_DOCKER_SOCKET` | absolute path, empty | The Docker or Podman API socket; a relative value is a startup error |

The socket path is resolved as: the setting, else `DOCKER_HOST` when it is a `unix://` URL,
else `/var/run/docker.sock`. The path is never logged and never reported; the start-up log says
only whether the setting is set.

### 5.2 Who probes

The **agent process itself** probes Docker and QEMU, because the agent itself controls them (Docker
since the workload runtime, [Workload Containers §3](workload-containers.md#3-the-agent-runtime);
QEMU in a later sub-project), and the detection must measure exactly what that process may do. The
privileged root helper (`op-agent-helper`) is **not involved**: it starts no process and has no
network by design, and widening it would undo that
([ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)).
On Linux the operator grants access deliberately by adding the agent user to the `docker` and
`kvm` groups, a second explicit step beside the opt-in. **Membership of the `docker` group is
root-equivalent on that host.** **Rootless Docker or Podman** is the safer option: the agent
talks to the socket of a rootless daemon, set through `workload_docker_socket`, and the probe
reports it with the `rootless` marker ([§9](#9-operator-notes)).

### 5.3 Detection

Only for a kind that is **allowed**; nothing is probed otherwise. There is no Docker SDK
dependency.

| Kind | Result |
|---|---|
| `native` | Available whenever allowed (hardware is already in the GPU and CPU telemetry). |
| `docker` | Windows: `unsupported_os`. Otherwise the socket path is checked (`docker_socket_missing` when absent, `docker_no_access` on `EACCES` or `EPERM`), then HTTP `GET /version` over the unix socket with a 3 s timeout, plain `net/http` with a unix dialer. A failure is `docker_no_access` on `EACCES` or `EPERM` and `docker_unreachable` for anything else (refused, timeout, a non-2xx status). On success `version` is reported (non-printable runes dropped, cut at 64 runes, the limit the gateway enforces). When the answer carries an `ApiVersion` whose range (with `MinAPIVersion`) the agent's Docker client cannot speak ([Workload Containers §3.1](workload-containers.md#31-wiring), `docker.NegotiateAPIVersion`), the kind is not available with `docker_api_unsupported` (the version still reported); an answer without `ApiVersion` is not judged. Otherwise `GET /info` refines `rootless`: `true` when `SecurityOptions` contains `name=rootless`; an `/info` failure reads `false`. |
| `qemu` (reported for the kind `vm` with hypervisor `qemu`) | Not Linux: `unsupported_os`. Otherwise `/dev/kvm` must exist (`kvm_missing`) and open read-write (`kvm_no_access`), and a `qemu-system-<host arch>` binary must be on `PATH` (`qemu_binary_missing`); its first `--version` line is reported as `version`. **Limitation:** on RHEL, Rocky and Alma QEMU ships as `/usr/libexec/qemu-kvm`, not as `qemu-system-<arch>` on `PATH`, so detection reports `qemu_binary_missing`; the workaround is to provide a `qemu-system-<arch>` on `PATH`, for example a symlink to that binary. |

The reason codes are exactly `not_allowed`, `unsupported_os`, `docker_socket_missing`,
`docker_no_access`, `docker_unreachable`, `docker_api_unsupported`, `kvm_missing`, `kvm_no_access`
and `qemu_binary_missing`: short stable codes, **never a path or raw error text**.

**Cadence.** The first sample probes synchronously, then the result is cached and a refresh
runs in the background once it is older than five minutes; every sample carries the cached
result. Docker and QEMU availability changes rarely, and a probe costs a socket round trip and
a process spawn.

### 5.4 The sample block

With at least one opt-in set, every telemetry sample carries a `workload` block, with all three
entries present:

```json
"workload": {
  "native": {"allowed": true,  "available": true},
  "docker": {"allowed": true,  "available": true, "version": "27.3.1", "rootless": false},
  "qemu":   {"allowed": false, "available": false, "reason": "not_allowed"}
}
```

With no opt-in set the block is **omitted**, so a non-workload agent's sample is unchanged. The
agent **declares `workload_role` unconditionally**, like `storage_role`: whether an opt-in is
set travels in the block, not in the feature, because otherwise an up-to-date agent with every
opt-in off would read as `agent_unsupported`. The gateway validates the block on ingest
(`portal.ParseWorkloadCaps`): a `reason` that is not a short lowercase code, or a `version`
that is overlong or not printable, makes the **whole block** invalid, which is treated as
absent.

## 6. The in-memory block and the effective state

The gateway keeps the latest `workload` block **per server in memory only**
(`portal.Service.NoteWorkloadCaps`), replaced on every sample, next to the in-memory agent
feature set. It is **not persisted**. The storage, install and mirror capability blocks are
persisted and an absent block leaves the stored value untouched; copying that here would let
an operator who turned every opt-in off keep seeing `usable`, which breaks the two-key
guarantee. An **absent** (or invalid) block replaces the value with nothing, and
**nothing means nothing is allowed**. A gateway restart has no block until the next sample;
until then the agent's feature declaration is unknown too and every enabled kind reads
`agent_offline`.

The **effective state** of a kind is computed when the server DTO is built and **never
stored**. The DTO lists every kind that is **enabled in the portal or allowed locally** by the
agent, in canonical order; a kind that is neither is not listed. For an **enabled** kind the
precedence is:

| Order | State | When |
|---|---|---|
| 1 | `agent_offline` | The agent is not online, or its feature declaration is not known yet |
| 2 | `agent_unsupported` | The agent does not declare `workload_role` (an older agent) |
| 3 | `not_allowed` | The agent's block is absent, or its local opt-in for the kind is off |
| 4 | `unavailable` | Allowed, but the host check failed; carries the agent's `reason` |
| 5 | `usable` | Allowed and available; carries `version` and `rootless` |

A kind that the agent reports as **allowed but that the portal has not enabled** is listed as
`not_enabled`, with `enabled: false` and what the agent reported (`available`, `reason`,
`version`, `rootless`), so the operator sees what the host could do. While the agent is
offline (or its features are unknown) those reported fields are left out, because the
in-memory block may be stale; the state stays `not_enabled`. A kind enabled in the
portal that the agent never mentions reads `not_allowed`.

## 7. API

| Route | Method | Gate | Effect |
|---|---|---|---|
| `/api/portal/workload-servers` | GET | `gateway:use` + module on | The workload-role servers the caller manages on the workload side (system scope: every server carrying the role), as the server list DTO. `409 workload.module_disabled` while the module is off. |
| `/api/portal/servers/{id}/workload-kinds` | PUT | `gateway:use` + module on + `authorizeWorkloadServer` | Replaces the kinds ([§4](#4-kinds)); answers the server DTO. |
| `/api/portal/workload/enabled` | GET | `gateway:use` | The module probe `{"enabled": bool}` ([§3](#3-the-module-switch)). |

The **server DTO** gains, for a server carrying the role,
`workload: {kinds: [{kind, hypervisor?, enabled, state, reason?, version?, rootless?, available?}], router_port}`
(`router_port` is the effective workload router port, [Workload Containers §4.4](workload-containers.md#44-the-router-port-and-the-access-policy)),
and its `roles` may contain `"workload"`. The block is absent for a server without the role;
`available` is set on `not_enabled` entries only, and only while the agent is online. The group DTOs and the manager endpoints
carry `can_manage_workload_servers`, and the system-settings DTO `workload_enabled`.
The reference rows are in [API surface](../reference/api-surface.md) and
[openapi.yaml](../reference/openapi.yaml).

## 8. Portal

- A view **Workload servers** is the `ServerList` component in a workload section, loading
  `GET /api/portal/workload-servers`, shown only while the module is on.
- The server create and edit forms offer the role `workload` only while the module is on (a
  server that already carries it keeps the option).
- The `WorkloadKindsEditor` is shown for a workload-role server: checkboxes Native, Docker and
  VM (with a hypervisor choice, only QEMU for now) and, per kind, the effective state as a
  badge with a short explanation, for example that the kind is enabled but not allowed on the
  host and which agent setting turns it on, or, for `docker_no_access` and `kvm_no_access`, that
  the agent user must join the `docker` or `kvm` group or `workload_docker_socket` must point at
  a rootless socket. A rootless Docker shows a "rootless" marker. The editor re-syncs when the
  server's kinds change underneath it.
- For a server with the `docker` kind the editor also shows the workload router port and the token
  rotation ([Workload Containers §9](workload-containers.md#9-portal)).
- The Groups view has the co-manager flag "Manage workload servers".
- System settings has the module switch.
- Every string exists in German and English together.

## 9. Operator notes

1. Switch `workload_enabled` on in the system settings.
2. Add the role `workload` to the server (create it with the role, or edit its roles).
3. On the server, set the opt-ins of the kinds you want in the agent configuration file or
   environment (`workload_allow_docker` and so on) and restart the agent.
4. On Linux for Docker, give the agent user access to the daemon. Either add it to the `docker`
   group, which is **root-equivalent on that host**, or run a **rootless Docker or Podman**
   daemon as that user and point `workload_docker_socket` at its socket. For QEMU add the agent
   user to the `kvm` group and install `qemu-system-<arch>`. The privileged helper plays no part
   ([Deployment view §7.5](../07-deployment-view.md#75-server-agent-deployment)).
5. Enable the kinds in the portal. A kind turns `usable` only when the portal enabled it, the
   agent allows it and the probe found the host able.

| Portal state or reason | Meaning and remedy |
|---|---|
| `agent_offline` | No current sample; check the agent and its token |
| `agent_unsupported` | The agent is older than 0.35.0; update it |
| `not_allowed` | The local opt-in is off, or the agent sends no workload block |
| `docker_socket_missing` | No socket at the resolved path; start Docker or set `workload_docker_socket` |
| `docker_no_access` | The agent user may not open the socket; `docker` group or a rootless socket |
| `docker_unreachable` | The socket exists but the daemon did not answer `GET /version`: a timeout, a refused connection, a non-2xx status, or a socket stat error |
| `docker_api_unsupported` | Docker answers, but its Engine API range does not include 1.41, the version the agent speaks: an engine older than Docker 20.10, or one whose minimum API is above 1.41 |
| `kvm_missing`, `kvm_no_access` | No `/dev/kvm`, or the agent user may not open it read-write |
| `qemu_binary_missing` | No `qemu-system-<arch>` on `PATH`; on RHEL-family hosts QEMU is `/usr/libexec/qemu-kvm`, so symlink it as `qemu-system-<arch>` onto `PATH` |
| `unsupported_os` | Docker on Windows, or QEMU outside Linux |

## 10. Failure and restart behaviour

- **Gateway restart:** the kinds and the module switch are stored and survive. The in-memory
  block and the agent's feature declaration are gone until the next sample, so every enabled
  kind reads `agent_offline` briefly.
- **Agent restart:** the first sample probes synchronously, so the block is current from the
  first sample on.
- **Agent offline:** enabled kinds read `agent_offline`; the kinds themselves are untouched.
- **A settings read error:** the guard fails closed (module off); the probe answers `false`.
- **Module off:** nothing is deleted ([§3](#3-the-module-switch)).
