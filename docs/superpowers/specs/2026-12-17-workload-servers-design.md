# Workload Servers — Design

Status: draft for review (2026-12-17). Branch-local working document; the durable
parts move to `docs/architecture/` (and the cross-PR roadmap to a GitHub epic issue)
before the pull request.

This document has two parts:

- **Part A — the overall picture.** What the operator wants across all sub-projects,
  the decisions already taken, and the order. Context for every later sub-project;
  each later sub-project gets its own brainstorming round and design.
- **Part B — sub-project 1 in detail:** the `workload` server role, its kinds and
  rights. This is what the first branch (`feat/workload-servers`) builds.

---

## Part A — The overall picture

### A.1 Intent

Beside **AI servers** (run models) and **storage servers** (keep packages), the gateway
gets **workload servers**: hosts that run **AI agents** and **MCP servers**.

- **Agents use models through the gateway.** An agent is an ordinary gateway client
  (OpenAI-, Anthropic-, Responses-compatible). Routing, RBAC, usage, cost and energy
  analytics therefore apply to agents with no new inference path.
- **The gateway gets an MCP gateway.** MCP servers run on workload servers; the gateway
  offers them to agents (and to external clients such as Claude Code or Codex) behind
  its own endpoint and authorization, and tells each MCP server **which gateway user**
  is calling, so one MCP server can serve different data to different users.
- **Normally the gateway creates or starts the environment itself:** Docker containers
  and virtual machines (QEMU first, other hypervisors later). **Native** (bare metal)
  is the special case for tasks that need particular hardware.

Why: the gateway already owns the models, the identities and the accounting. Running
agents and their tools next to it — under the same identities, rights and analytics —
closes the loop from "a model answers" to "an agent does work on our own hardware".

### A.2 Vocabulary

| Term | Meaning |
|---|---|
| Workload server | A server carrying the role `workload` (beside or instead of `ai` / `storage`). |
| Kind | How a workload server runs workloads: `native`, `docker`, `vm` (with a hypervisor, first `qemu`). A server can offer several kinds. |
| Workload | Something that runs on a workload server. Types: `agent`, `mcp`; the vocabulary is open for more types later. |
| Agent run | One execution of an agent workload (a task that ends, or a long-running agent). |
| Parent token | A stored API token an agent definition names; every run's own token inherits its settings. |
| Volume | A workload's persistent data, kept as encrypted snapshots on a storage server. |

### A.3 Decisions taken (all sub-projects)

**Servers**
1. `workload` is a **third server role** in `ai_servers.roles`, with its own management
   right (`can_manage_workload_servers`, default off) and gates, following the storage
   pattern ([ADR-131](../../architecture/09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)). `native`, `vm`, `docker` are **kinds of that one role**,
   not roles of their own.
2. A kind is usable only when **both keys** turn: the operator enables it in the portal
   **and** the ServerAgent allows it locally (per-kind agent opt-in) and detects it on
   the host. Controlling Docker or QEMU is root-equivalent on the host, so the gateway
   alone must not be able to switch it on ("the gateway specifies, the server permits").
3. The ServerAgent **process itself** on the workload server starts and stops containers
   and VMs, the way it starts model runtimes today. On Linux the operator puts the agent
   user into the `docker` and `kvm` groups; **rootless Docker/Podman** is the supported
   safer option. The root helper stays out of it (it starts no process by design).

**Workloads and lifecycle**
4. Workload types are an open vocabulary; first `agent` and `mcp`.
5. **MCP servers** start **on demand** (cold start on the first call through the MCP
   gateway) and stop after an **idle period**, or are **pinned** and keep running. Reuse
   the runtime manager's existing ideas (`pinned`, `force_running`, idle eviction)
   rather than inventing a second lifecycle model.
6. **Agents** exist in both shapes: runs that do one task and end, and long-running
   agents.
7. Agent software comes from **both** sources: **operator templates** (container images,
   VM templates) and **users' own software**. Bringing one's own software is a separate
   right, **off by default** (foreign code with a model token and network access is a
   different risk than a vetted template).
8. The gateway manages **environment and lifecycle, not content**: the task goes in at
   start (prompt, environment variables, parameters); what the agent does with it
   (open a PR, write a repo) is the agent's business. The portal shows status, run time,
   exit code, logs and the run's model usage. A result store is a later option.
9. Image sources (proposal, settled in the sub-project): Docker images from registries;
   VM templates and native packages from the existing **storage catalog**, using the
   existing storage → target copy path and its hash verification.

**Identity and tokens**
10. Every agent run gets **its own token** that **inherits from a named parent API
    token**:
    - The child stores no settings of its own; on every request the **current**
      settings of the parent apply (live, not copied). The existing run-as token
      (`X-OP-Run-As-Token`) is the precedent for "run under a stored token's settings".
    - Disabling, deleting or expiring the parent locks all children at once.
    - Limits and budgets count **jointly against the parent** (ten parallel agents must
      not get ten budgets).
    - Usage analytics show both levels: per parent token, drillable to the single run.
    - The child token is short-lived and dies with the run.
    - Whoever creates an agent definition may only pick a parent token they own or may
      manage (no borrowing someone else's rights through an agent).

**MCP gateway and user identity**
11. MCP's own mechanism is used (spec version `2026-07-28`, *Authorization*): an MCP
    server is an **OAuth 2.1 resource server**; it validates a bearer token whose
    audience is **its own canonical URI** (RFC 8707) and reads the user from it.
    **Token passthrough is forbidden** by the spec: the gateway must never forward the
    caller's gateway token to an MCP server.
12. The gateway acts as the **authorization server** for its MCP servers: the caller
    authenticates to the MCP gateway with its gateway token (a child token or an
    ordinary API token); the gateway checks rights and mints a **short-lived signed
    JWT** per target MCP server (`aud` = that server, `sub` = the gateway user, plus
    claims such as groups, project, token id, agent run). MCP servers verify it against
    the gateway's published keys (JWKS). An OAuth-capable MCP server works by naming the
    gateway as its issuer.
13. **Both** kinds of MCP server are supported:
    - **identity-aware** servers (own servers that validate the JWT): one instance serves
      all users;
    - **off-the-shelf** servers that know no users (often stdio-only): **one instance per
      user**, with that user's identity and credentials (e.g. a GitHub token) injected as
      environment variables — which is what the spec prescribes for stdio. This needs a
      per-user credential store and per-user instances in the lifecycle.

**Persistent data**
14. Workload data that must persist lives on a **storage server**, so an agent started
    later on a different workload server can continue its work.
15. Approach chosen: **snapshots with synchronisation**. While running, the volume is
    local on the workload server; the ServerAgent sends periodic (every few minutes) and
    final (on stop) **incremental, encrypted, deduplicated snapshots** (restic/kopia
    principle) to the storage server; a start elsewhere restores the latest snapshot.
    Rejected: a network file system (every file access over the network, an agent hangs
    on every network problem, encrypting overlays handle concurrency badly) and block
    devices (awkward for Docker, same network dependency, most operations effort).
    Accepted cost: a hard host crash loses the work since the last snapshot.
16. **Encryption on the workload server, before data leaves it.** The storage server sees
    ciphertext only. One key per volume, kept sealed by the gateway with the existing
    `enc:` at-rest scheme (AES-256-GCM) and handed to the ServerAgent at start.
17. **One writer per volume**: the gateway holds a lease; another workload server may
    take the volume over only after the previous run has finished or is declared dead.

### A.4 Sub-projects and order

Each sub-project is its own branch, design round and pull request.

| # | Sub-project | Delivers | Main open questions (for its own round) |
|---|---|---|---|
| 1 | **Workload servers foundation** | Role `workload`, kinds, right, module switch, agent opt-ins and host detection, portal list. Runs nothing yet. | — (Part B) |
| 2 | **Docker runtime in the ServerAgent** | Start/stop containers by a gateway spec; on demand, pinned, idle stop; logs; resource limits. | Spec shape; registry credentials; network isolation / egress; how much of the runtime manager's admission is reused. |
| 3 | **MCP gateway** | MCP endpoint on the gateway, rights, cold start, JWT per MCP server, JWKS; identity-aware and per-user instances. First real value, also for Claude Code / Codex. | Endpoint layout and transport (Streamable HTTP); how external clients authenticate (static bearer vs OAuth flow against the gateway); stdio wrapping; per-user credential store; resource-group provisions for MCP. |
| 4 | **Agent workloads** | Agent definitions, templates, own software right, runs (task and long-running), child tokens with parent inheritance, logs, usage per run. | Run API and portal UX; joint limit accounting; how a run receives its MCP set. |
| 5 | **Persistent volumes** | Encrypted, deduplicated snapshots on storage servers; restore elsewhere; leases. | Snapshot engine (restic as a tool vs own chunk store on the existing transfer path); checkpoint interval; dead-run detection and lease fencing. |
| 6 | **QEMU VMs** | Second kind: VMs from templates in the storage catalog. | Template format; cloud-init vs agent-in-guest; networking; GPU passthrough. |
| 7 | **Native** | Bare-metal workloads for special hardware. | Isolation on a shared host; how hardware needs are expressed and matched. |

Docker before QEMU: faster to a usable state, and MCP servers are almost always
distributed as containers. MCP before agents: agents need MCP anyway.

### A.5 Anti-goals (whole programme)

- No path where the gateway alone (without a local opt-in) can make a host run
  containers or VMs.
- No gateway token ever forwarded to an MCP server.
- No plaintext workload data on a storage server.
- No second, parallel identity/limit system for agents: they are API-token principals.

---

## Part B — Sub-project 1: Workload servers foundation

### B.1 Goal

An operator can mark a server as a workload server, choose which kinds it should offer,
and see — per kind — whether the host actually can and may do it. Nothing is started yet;
later sub-projects build on this state.

### B.2 Non-goals

- Starting, stopping or listing containers/VMs/processes (sub-project 2 onwards).
- Workload definitions, MCP, agents, tokens, volumes.
- Resource-group provisions for workload access (comes with MCP/agents, when there is
  something to grant access to).
- NetBird policies for workload servers (with the MCP gateway, when traffic exists).
- Windows detection of Docker and QEMU (Linux-first; see B.6).

### B.3 Role, right, gates (gateway)

Follows the storage pattern exactly; the storage section of
`docs/architecture/cross-cutting/storage-servers.md` §1–§2 is the template.

- **Vocabulary.** `routing.ServerRoleWorkload = "workload"`; canonical order
  `ai, storage, workload`. `NormalizeServerRoles` accepts it; the comma-joined column
  `ai_servers.roles` needs no schema change (it is free text).
- **Right.** `user_group_managers.can_manage_workload_servers`, `integer not null
  default 0` — **off by default**, also for the memory directory and the portal's default
  permission set; owners hold it implicitly. Neither `can_manage_servers` nor
  `can_manage_storage_servers` grants it, and it grants neither. The group endpoints
  read and write it like `can_manage_storage_servers`.
- **Gates** (`internal/portal/service_server_access.go`):
  - `serverAccess` gains `Workload`; `loadServerAccess` resolves it only when the server
    carries the role (an `ai`-only server costs what it always did).
  - New `authorizeWorkloadServer` (role + workload side, else 404).
  - `authorizeServerView` and `authorizeServerInfra` include the workload side: infra
    needs the right of **every** role the server carries (404 when none held, 403
    `server.role_right_missing` when some).
  - `manageGroupsForRoles` and the server-admin-group candidates `roles` query accept
    `workload`.
- **Role writers.** `POST /api/portal/servers` (optional `roles`) and
  `PUT /api/portal/servers/{id}/roles`, unchanged in shape. Adding `workload` while the
  module is off is `409 workload.module_disabled` (keeping or removing it stays allowed),
  mirroring storage.
- **Role removal.** In this sub-project nothing uses the role yet, so removing it is not
  refused. *(Later sub-projects add `409 server.role_in_use` for running or pinned
  workloads.)* Removing the role **deletes the server's kind configuration** in the same
  transaction, so re-adding it starts clean. *(Builder's call recorded: deleting rather
  than keeping dormant rows avoids a hidden configuration that silently comes back.)*

### B.4 Module switch

System setting `workload_enabled`, default **off**, like `storage_enabled`. While off:
the workload routes (B.7) answer `409 workload.module_disabled`, the portal hides the
workload view and the workload controls in other views, and the role cannot be added.
Existing role assignments and kind configuration survive switching the module off.

Ordinary managers cannot read system settings, so the portal learns the switch through
a probe readable by every authenticated user, `GET /api/portal/workload/enabled`
(`{"enabled": bool}`), mirroring `GET /api/portal/storage/enabled`
(`frontend/src/api/storageModule.ts`, storage-servers.md §25), refreshed at the same
points (after login and after saving system settings).

### B.5 Kinds (gateway)

- **Storage (proposal, builder may refine):** a table
  `workload_server_kinds(server_id → ai_servers on delete cascade, kind text,
  hypervisor text not null default '', created_at, primary key (server_id, kind,
  hypervisor))`. A table rather than a comma-joined column so later sub-projects can add
  per-kind settings (e.g. Docker network, VM storage location) as columns.
  - `kind ∈ {native, docker, vm}`; `hypervisor` is `''` for `native` and `docker` and
    required for `vm`, first vocabulary `{qemu}`.
- **Append-only migration** through `create table if not exists` (re-run harmless),
  working on memory, SQLite and Postgres; Postgres verified with
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set.
- **Writer.** `PUT /api/portal/servers/{id}/workload-kinds` with
  `{"kinds":[{"kind":"docker"},{"kind":"vm","hypervisor":"qemu"}]}` replaces the set and
  answers the server DTO. Gate: `authorizeWorkloadServer`. Errors (stable codes):
  - `400 workload.kind_unknown`, `400 workload.hypervisor_unknown`,
    `400 workload.hypervisor_required` (`vm` without hypervisor),
    `400 workload.hypervisor_unexpected` (hypervisor on `native`/`docker`);
  - duplicates are collapsed, not an error;
  - an empty list is allowed (workload server with nothing enabled yet).
  - `409 workload.module_disabled` while the module is off.
- **Effective state per kind**, computed when the DTO is built — never stored:

  The DTO lists every kind that is **enabled in the portal or allowed locally** by the
  agent; a kind that is neither is not listed.

  | State | When |
  |---|---|
  | `usable` | enabled in the portal, agent has the feature, allowed locally, available on the host |
  | `not_enabled` | allowed locally but not enabled in the portal (shown so the operator sees what the host could do); carries the agent's `available` and `reason` |
  | `agent_offline` | enabled, but no current sample from the agent |
  | `agent_unsupported` | enabled, agent lacks the `workload_role` feature (older agent) |
  | `not_allowed` | enabled, but the agent's local opt-in for this kind is off |
  | `unavailable` | enabled and allowed, but the host check failed; carries the agent's `reason` |

### B.6 ServerAgent

- **Local opt-ins** (file and environment only, like the storage directories; no flag
  form): `workload_allow_native`, `workload_allow_docker`, `workload_allow_qemu`
  (`OP_AGENT_WORKLOAD_ALLOW_NATIVE` / `_DOCKER` / `_QEMU`), each default **false**.
- **Feature flag** `workload_role` in `agent.Features` (static registry), declared
  **unconditionally** like `storage_role` — not only when an opt-in is set (as the mirror
  features are), otherwise an up-to-date agent with every opt-in off would read as
  `agent_unsupported`. A new flag, hence a **MINOR** version bump (0.34.2 → 0.35.0, the
  branch's single bump; check `main`'s `Version` again before finalising — serial
  branches collide).
- **Sample field** `workload` (omitted when no opt-in is set, so a non-workload agent's
  sample is unchanged), shape:

  ```json
  "workload": {
    "native": {"allowed": true,  "available": true},
    "docker": {"allowed": true,  "available": true,  "version": "27.3.1", "rootless": false},
    "qemu":   {"allowed": false, "available": false, "reason": "not_allowed"}
  }
  ```

  `reason` is a short stable code (`not_allowed`, `unsupported_os`, `docker_socket_missing`,
  `docker_no_access`, `docker_unreachable`, `kvm_missing`, `kvm_no_access`,
  `qemu_binary_missing`), never a path or raw error text (agent logs keep paths out,
  see #503).
- **Who probes — decided by the operator:** the **agent process itself**, because the
  agent itself will control Docker and QEMU in later sub-projects; the detection must
  measure exactly what that process may do. The root helper (`op-agent-helper`) is **not**
  involved: it starts no process and has no network by design, and widening it would undo
  that. On Linux the operator grants access deliberately by adding the agent user
  (`op-agent`) to the `docker` and `kvm` groups — a second explicit step beside the local
  opt-in. **Rootless Docker or Podman is the supported safer option**: the agent then
  talks to a rootless daemon's socket and holds no root-equivalent right.
- **Detection** (only for kinds that are allowed; nothing is probed otherwise):
  - **native:** available whenever allowed (hardware itself is already reported by the
    existing GPU/CPU telemetry).
  - **docker** (Linux and macOS): HTTP `GET /version` (and `GET /info` for the rootless
    marker) on the Engine API over a unix socket, with a short timeout. Plain `net/http`
    over a unix dialer — no Docker SDK dependency. Socket path: the agent setting
    `workload_docker_socket` (`OP_AGENT_WORKLOAD_DOCKER_SOCKET`, absolute path, file and
    environment only); unset → `DOCKER_HOST` when it is a `unix://` URL → else
    `/var/run/docker.sock`. Missing path → `docker_socket_missing`; `EACCES`/`EPERM` on
    connect → `docker_no_access`; anything else (refused, timeout, non-2xx) →
    `docker_unreachable`. The sample reports `rootless: true` when `/info`
    `SecurityOptions` contains `name=rootless` (builder verifies what Podman's compatible
    API answers there; unknown reads `false`). Windows: `unsupported_os` in this
    sub-project.
  - **qemu** (Linux only): `/dev/kvm` exists (else `kvm_missing`) and opens read-write
    (else `kvm_no_access`); a `qemu-system-<host arch>` binary is on `PATH` and answers
    `--version` (else `qemu_binary_missing`). Other OS: `unsupported_os`.
  - **Cadence:** at start and then every 5 minutes, cached between; every sample carries
    the cached result. *(Builder's call recorded: Docker/QEMU availability changes
    rarely; probing on every sample would cost a socket round-trip and a process spawn
    each time.)*
- The agent **starts nothing** in this sub-project.

**Gateway side of the sample — in memory, absence means "nothing allowed".** The
existing `storage`/`install`/`mirror` capability blocks are persisted and an absent
block leaves the stored value untouched (`capabilityDoc` in
`internal/gateway/agent_transfers.go`). Copying that would be wrong here: an operator
who turns every opt-in off would keep seeing `usable`, breaking the two-key guarantee.
So the `workload` block is **not persisted**; the gateway keeps the latest one in memory
per server, next to the in-memory agent feature set (`agentFeatures`,
`service_mirror_document.go`), replaced on every sample:
- feature `workload_role` declared, `workload` block absent → every kind `not_allowed`;
- agent features not known yet (e.g. right after a gateway restart) or no current
  sample → `agent_offline`.
*(Builder's call recorded: persisting buys nothing, an offline agent reads
`agent_offline` anyway.)*

### B.7 API (gateway)

- `GET /api/portal/workload-servers` — the workload-role servers the caller manages on the
  workload side (system: all), as the server list DTO. Mirrors
  `GET /api/portal/storage-servers`.
- `PUT /api/portal/servers/{id}/workload-kinds` — B.5.
- `GET /api/portal/workload/enabled` — the module probe, B.4.
- The **server DTO** gains, for a server carrying the role,
  `workload: {kinds: [{kind, hypervisor?, enabled, state, reason?, version?}]}`, listing
  every kind that is either enabled or reported by the agent. Absent for a server without
  the role. `roles` can now contain `"workload"`.
- Documented in `reference/api-surface.md` and `reference/openapi.yaml`.

### B.8 Portal

- New view **"Workload-Server" / "Workload servers"**: the same `ServerList` component in a
  workload section (like `storageServers` in `views.tsx`), loading
  `GET /api/portal/workload-servers`, gated by `workload_enabled`.
- Server create/edit: the role selection offers `workload` (only while the module is on).
- Workload section of a server: a kind editor (checkboxes Native / Docker / VM with a
  hypervisor choice, only QEMU for now) and, per kind, the effective state as a badge with
  a short explanation (e.g. "Enabled, but not allowed on the host — set
  `workload_allow_docker` in the agent configuration"; for `docker_no_access` /
  `kvm_no_access`: add the agent user to the `docker` / `kvm` group, or point
  `workload_docker_socket` at a rootless Docker/Podman socket). A rootless Docker shows a
  "rootless" marker.
- Groups view: the co-manager flag "Workload-Server verwalten" / "Manage workload servers".
- System settings: the module switch.
- All strings in German and English together (`i18n.ts`).

### B.9 Documentation (same branch)

- New `docs/architecture/cross-cutting/workload-servers.md` (role, right, gates, module
  switch, kinds, effective state, agent opt-ins and detection), linked from the
  architecture README index.
- ADRs (numbers checked against `main` right before finalising; the highest today is
  ADR-157): *workload is one role with kinds*; *a kind needs both keys — portal enablement
  and agent opt-in*.
- `reference/data-model.md` (migration row, table, flag), `reference/api-surface.md`,
  `reference/openapi.yaml`, `reference/config-env.md` (agent opt-ins and
  `workload_docker_socket`), `07-deployment-view.md` (the agent user in the `docker` /
  `kvm` groups, rootless Docker/Podman as the safer option, and that the helper is not
  involved), `server-agent` README example configuration,
  `cross-cutting/security-auth-rbac.md` (the new right), `agent-runtime-manager.md` §7
  (feature negotiation table), glossary entries.
- The cross-PR roadmap (Part A) goes to a GitHub epic issue with one sub-issue per
  sub-project; the PR links it.

### B.10 Verification

- TDD for every behaviour change.
- Store conformance on all three drivers; Postgres leg run with the DSN.
- Agent: detection tested with fakes (socket listener, fake `/dev/kvm`, fake binary on
  `PATH`); Linux-tagged tests run in the local Linux container.
- `make lint` (golangci-lint per module, docs check), `go test` for both modules, portal
  `npm test`, `npm run build`, `npm run lint`, `npm run format:check`; archtest.
- Local Sonar gate plus branch findings.
- Before the PR: fold durable content into `docs/architecture/`, delete
  `docs/superpowers/` and `docs/implementation-status.md`, check
  `git diff --name-only main...HEAD`.

### B.11 Left to the builder

- Exact Go type and file layout; DTO field naming within the shape above.
- Whether the effective-state computation lives in its own file
  (`service_workload_servers.go` is the natural home).
- Portal visual details within the existing server-list design.
