# Draft GitHub issues — Workload servers

Branch-local draft; nothing is filed until approved. Text in English (repo-facing).

---

## Epic: Workload servers — run agents and MCP servers on gateway-managed hosts

**Labels:** `enhancement` (the repo has no `epic` label; GitHub sub-issues link the parts)

### Why

The gateway already owns the models, the identities and the accounting. Beside AI servers
(run models) and storage servers (keep packages) it should manage **workload servers**:
hosts that run **AI agents** and **MCP servers**, under the same identities, rights and
analytics.

- Agents use models **through the gateway** (ordinary OpenAI/Anthropic/Responses clients),
  so routing, RBAC, usage, cost and energy analytics apply unchanged.
- The gateway gets an **MCP gateway**: MCP servers run on workload servers and are offered
  to agents (and to external clients such as Claude Code or Codex) behind the gateway's
  endpoint and authorization; each MCP server learns **which gateway user** calls it.
- The gateway normally **creates or starts** the environment itself: Docker containers
  and VMs (QEMU first, other hypervisors later). **Native** (bare metal) is the special
  case for tasks that need particular hardware.

### Decisions

**Servers**
- `workload` is a third server role (beside `ai`, `storage`) with its own management right
  (`can_manage_workload_servers`, default off). `native`, `docker` and `vm` (with a
  hypervisor) are **kinds** of that role, not roles of their own.
- A kind is usable only when both keys turn: the operator enables it in the portal **and**
  the ServerAgent allows it locally and detects it on the host. Controlling Docker or QEMU
  is root-equivalent; the gateway alone can never switch it on.
- The ServerAgent process itself controls Docker and QEMU. On Linux the operator adds the
  agent user to the `docker` and `kvm` groups; rootless Docker/Podman is the supported
  safer option. The root helper stays out of it.

**Workloads**
- Workload types are an open vocabulary; first `agent` and `mcp`.
- MCP servers start on demand and stop after an idle period, or are pinned (reusing the
  runtime manager's pinned / force_running / idle-eviction ideas).
- Agents: both task runs that end and long-running agents.
- Agent software: operator templates **and** users' own software (separate right, off by
  default).
- The gateway manages environment and lifecycle, not content: the task goes in at start;
  the portal shows status, run time, exit code, logs and model usage per run.

**Identity**
- Every agent run gets its own short-lived token that **inherits live from a named parent
  API token** (settings read from the parent on every request; parent disabled → children
  locked; limits and budgets count jointly against the parent; usage drillable from parent
  to run; only a parent token the creator owns or manages).
- MCP: the gateway acts as the OAuth **authorization server** for its MCP servers and
  mints a short-lived signed JWT per target server (`aud` = that server, `sub` = gateway
  user, plus groups/project/token/run claims), verifiable via JWKS — following the MCP
  authorization spec (resource server, RFC 8707 audience, **no token passthrough**).
- Both identity-aware MCP servers (one instance for all users) and off-the-shelf servers
  that know no users (one instance per user, identity and credentials injected as
  environment).

**Persistent data**
- Persistent workload data lives on a storage server as **incremental, encrypted,
  deduplicated snapshots** (periodic + on stop), restored when a workload resumes on
  another workload server. Encryption happens on the workload server; the storage server
  only sees ciphertext; one key per volume sealed by the gateway (`enc:` scheme). One writer
  per volume (lease).

### Sub-projects (in order)

- [ ] #… Workload servers foundation: role, kinds, right, agent opt-ins and host detection
- [ ] #… Docker runtime in the ServerAgent
- [ ] #… MCP gateway
- [ ] #… Agent workloads with inherited run tokens
- [ ] #… Persistent workload volumes on storage servers
- [ ] #… QEMU virtual machines
- [ ] #… Native (bare-metal) workloads

Docker before QEMU: faster to a usable state, and MCP servers are almost always shipped as
containers. MCP before agents: agents need MCP anyway.

### Anti-goals

- No path where the gateway alone (without a local opt-in) makes a host run containers
  or VMs.
- No gateway token ever forwarded to an MCP server.
- No plaintext workload data on a storage server.
- No second identity/limit system for agents: they are API-token principals.

---

## Sub-issue 1: Workload servers foundation — role, kinds, right, agent opt-ins and host detection

**Labels:** `enhancement` · Part of #epic

An operator can mark a server as a workload server, choose which kinds it offers, and see
per kind whether the host can and may do it. Nothing is started yet.

- Role `workload` in `ai_servers.roles` (canonical order `ai, storage, workload`), right
  `can_manage_workload_servers` (default off), gates following the storage pattern.
- Module switch `workload_enabled` (default off), `409 workload.module_disabled`.
- Kinds `native`, `docker`, `vm` (+ hypervisor `qemu`), stored per server;
  `PUT /api/portal/servers/{id}/workload-kinds`; `GET /api/portal/workload-servers`.
- ServerAgent: local opt-ins `workload_allow_native|docker|qemu` (default false), feature
  flag `workload_role` (MINOR bump), sample field `workload` with per-kind
  `allowed`/`available`/`reason`; Docker detected over the Engine API socket
  (`workload_docker_socket`, rootless marker), QEMU via `/dev/kvm` +
  `qemu-system-<arch>` (Linux); probed by the agent process itself.
- Effective state per kind in the server DTO: `usable`, `not_enabled`, `agent_offline`,
  `agent_unsupported`, `not_allowed`, `unavailable`.
- Portal: workload-servers view, role choice, kind editor with state badges, group flag,
  module switch (DE/EN).

**Out of scope:** starting anything, workloads, MCP, agents, tokens, volumes, resource-group
provisions, NetBird policies, Windows detection.

## Sub-issue 2: Docker runtime in the ServerAgent

**Labels:** `enhancement` · Part of #epic

Start and stop containers on workload servers from a gateway spec: on demand, pinned, idle
stop; logs; resource limits. Open for its design round: spec shape, registry credentials,
network isolation / egress, how much of the runtime manager's admission is reused.

## Sub-issue 3: MCP gateway

**Labels:** `enhancement` · Part of #epic

MCP endpoint on the gateway with rights and cold start; a short-lived JWT per MCP server
(gateway as authorization server, JWKS); identity-aware servers and per-user instances for
off-the-shelf servers. Open: endpoint layout and transport, how external clients
authenticate, stdio wrapping, per-user credential store, resource-group provisions.

## Sub-issue 4: Agent workloads with inherited run tokens

**Labels:** `enhancement` · Part of #epic

Agent definitions, operator templates, own-software right (off by default), task and
long-running runs, a child token per run inheriting live from a parent API token (joint
limits, usage drill-down), logs. Open: run API and portal UX, joint limit accounting, how a
run receives its MCP set.

## Sub-issue 5: Persistent workload volumes on storage servers

**Labels:** `enhancement` · Part of #epic

Incremental, encrypted, deduplicated snapshots of workload volumes on storage servers;
restore on another workload server; one-writer lease. Open: snapshot engine, checkpoint
interval, dead-run detection and lease fencing.

## Sub-issue 6: QEMU virtual machines

**Labels:** `enhancement` · Part of #epic

Second kind: VMs from templates in the storage catalog. Open: template format, cloud-init
vs agent-in-guest, networking, GPU passthrough.

## Sub-issue 7: Native (bare-metal) workloads

**Labels:** `enhancement` · Part of #epic

Workloads directly on the host for special hardware. Open: isolation on a shared host, how
hardware needs are expressed and matched.
