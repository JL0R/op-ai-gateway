# Workload Docker Runtime — Design (sub-project 2 of #504)

Issue: #506 · Epic: #504 · Builds on: sub-project 1 (PR #512, `docs/architecture/cross-cutting/workload-servers.md`).

Branch-local design. Durable content moves to `docs/architecture/` before the pull request.

## 1. Intent

An operator **defines a container in the portal and runs it on a workload server**. The
ServerAgent on that server starts and stops it from the gateway's spec: **on demand**
(the first request starts it, an idle period stops it), **pinned** (always running) or
**manually** started and stopped. The portal shows the container's state and its live
logs.

Callers reach a running container **through the gateway under its own URL**, with
gateway authentication and **resource-group** rights. The container itself only listens
locally.

Why: MCP servers are almost always shipped as containers. The MCP gateway (#507) and
agent workloads (#508) need exactly this: a gateway-controlled container whose traffic
runs through the gateway's identity and rights. Delivered on its own, it already lets an
operator run an internal HTTP service on the gateway's hardware and offer it to selected
groups.

## 2. Goals

1. Container definitions in the portal: image by digest, port, health path, environment
   (plain and secret), arguments, resource limits, lifecycle mode, target server.
2. The agent runs them through the Docker Engine API, under the local two-key rule and
   hard refusals (§7), with a lifecycle that follows the runtime manager's ideas:
   desired state, backoff, idle stop, protected (pinned/forced) instances.
3. A gateway URL per container that proxies HTTP, **SSE, WebSocket and other long-lived
   connections** to it, starting it on demand and waiting for readiness.
4. Access to that URL through resource groups. Managers of the server on the workload
   side always have access.
5. State and live logs in the portal.
6. **Energy per container, measured and stored** from the first running container on
   (§8.6, §6.7), so a later statistic can show total cost: workload plus AI.

## 3. Non-goals (this sub-project)

- Persistent volumes. The container file system is ephemeral; a restart discards it (#509).
- GPU or any other device access (later, with its own rule).
- More than one instance per definition, or automatic server selection.
- A "no internet" switch per container (egress is allowed, §7.4).
- Identity propagation to the container (JWT per target, #507).
- MCP-specific behaviour, agent runs and child tokens (#507, #508).
- Usage or cost accounting **per request**, principal limits and payload capture for
  container traffic (§6.3: an access-log line only; #507 decides MCP accounting).
  Energy **per container** is in scope (§6.7).
- The total-cost statistic and its portal view: workload plus AI, per user, group or
  token. It gets its own issue (§15). Per-user split of a shared container's energy is
  part of that issue, using the access log.
- Energy for memory, network or GPU: only CPU energy is attributed (§6.7).
- Windows hosts. Linux is supported; macOS (Docker Desktop) works best-effort.
- Portal-session (browser cookie) access to container URLs (§6.3).

## 4. Anti-goals

- No path where the gateway alone makes a host run a container: the agent's local opt-in
  and image policy (§7) always decide.
- No gateway-authored spec that reaches privileged mode, host namespaces, host mounts,
  devices or added capabilities.
- No gateway token forwarded to a container.
- No container content served under the portal origin with the portal's cookies.
- No change in behaviour for the model runtime manager.

## 5. Approaches considered

| | Approach | Trade-off |
|---|---|---|
| A | Containers as a new spec kind inside the existing model runtime manager | Most reuse, but the runtime manager hangs off the AI server's `server_agent` application (router port), which a workload-only server does not have; it is large and model-specific (VRAM, clusters), so every change risks the model path. |
| **B (chosen)** | **A separate workload runtime in the agent, built on the same pattern**: its own desired-state document and delivery, its own small owner loop, its own router port; shared building blocks extracted where cheap | Works on every workload server and leaves the model path untouched; costs a second, smaller cold-start router. |
| C | Leave the lifecycle to Docker (restart policies, labels as state) | Least code, but idle stop and on-demand start are needed anyway, and backoff/status fit badly. Its one good idea is kept: containers carry labels so the agent finds them after a restart. |

The operator chose B. The programme spec says "reuse the runtime manager's ideas", and a
workload server need not be an AI server.

## 6. Gateway

### 6.1 Container definitions (data model)

A new migration adds:

- `workload_containers`: `id`, `slug` (unique, URL-safe, chosen at create, immutable),
  `name`, `server_id` → `ai_servers(id)` **on delete cascade**, `image` (a reference
  **with a `@sha256:` digest**; a tag-only reference is rejected), `port` (nullable:
  a container without a port is allowed but cannot be `on_demand` and has no URL),
  `health_path` (nullable; empty means a TCP connect check), `args` (JSON array),
  `env` (JSON object of non-secret values), `memory_mb` (required), `cpu_millis`
  (nullable), `mode` (`on_demand` | `pinned` | `manual`), `idle_timeout_seconds`
  (for `on_demand`), `startup_timeout_seconds`, `admin_state` (`""` |
  `force_running` | `force_stopped`, the manual start/stop), `registry_auth`
  (nullable, `enc:`), `created_by`, `created_at`, `updated_at`.
- `workload_container_secrets`: `(container_id, name, value enc:)`, cascading with the
  container. Values are write-only in the API: never returned, only "set" / "not set".
- `resource_group_containers`: `(resource_group_id, container_id, created_at)`, the twin
  of `resource_group_vendor_accounts`: real FKs, both `on delete cascade`, unique pair,
  index on `container_id`.

Removing the `workload` role from a server, or removing the `docker` kind, does not
delete definitions; they stay and report a non-usable state (§9). Deleting the server
deletes them (cascade).

### 6.2 Rights and gates

- The workload module (`workload_enabled`) must be on, as for every workload route.
- Create, edit, delete, start and stop a definition: whoever passes
  `authorizeWorkloadServer` for its server (manager on the workload side, or system).
  Moving a definition to another server needs that right on both servers.
- Link and unlink a resource group: the container right above **and** the right to
  manage that resource group (mirrors how servers join resource groups).
- Saving is allowed while the target's `docker` kind is not usable; the state says why.

### 6.3 The container URL and the access grant

- URL: `https://<gateway>/containers/<slug>/<path…>`. The gateway strips the
  `/containers/<slug>` prefix and sets `X-Forwarded-Prefix`, `X-Forwarded-Proto`,
  `X-Forwarded-Host` and `X-Forwarded-For`.
- Authentication: **API bearer tokens only** in this sub-project. That means user tokens
  carrying `gateway:use` and **service tokens** carrying `llm:invoke`, since services can be
  provisioned into resource groups and MCP clients (#507) will often be services. Portal
  sessions are not accepted, because a container could serve script under the portal
  origin. The portal chat of #508 will need its own ticket mechanism. *(Builder-check
  call.)*
- Grant, fail-closed and pure: the principal is a manager of the container's server on
  the workload side (owners included, as `loadServerAccess` already treats them), or is
  **provisioned into a resource group linked to the container** (users directly or
  through user/admin groups, and services). There is no open pool:
  `resource_provisioning_enforce` is not read (like vendor accounts). There is no
  per-token opt-in in this sub-project.
  - There is **no system-admin bypass**: the `system` scope exists only on a stepped-up
    session, which this route does not accept. A system admin who needs access
    provisions themselves into a linked resource group. *(Builder-check call; it
    replaces the earlier "system admins always".)*
- Accounting: **no `usage_events` row, no principal rate limit, quota or budget, and no
  payload capture** for container traffic in this sub-project. Each HTTP request and each
  WebSocket session writes one structured access-log line: principal id, container id,
  method, status, bytes in/out, duration, never the path's query or any body. MCP
  accounting is decided in #507. *(Builder-check call.)*
- Forwarding: `Authorization`, `Cookie`, `Proxy-Authorization` and every `X-OP-*`
  header are removed before the request leaves the gateway. Responses get
  `Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff` unless the
  container already set a stricter CSP.
- Transport: request and response bodies stream (no buffering). SSE and chunked
  responses flush. WebSocket upgrades are proxied end to end.
- Timers *(builder-check call)*: container traffic has its **own timer model** and is
  not subject to the model path's stream idle watchdog or total deadline:
  - **Response headers** must arrive within the container's `startup_timeout_seconds`
    plus 600 s (cold start plus a slow first answer).
  - **After the headers**, a streaming response (SSE, chunked) or an established
    WebSocket has **no total deadline**, only an idle timeout with no bytes in either
    direction (default 30 min, a gateway setting) and the gateway's shutdown handling.
  - A non-streaming response body has the same idle rule.
- Errors in the gateway's error format: unknown slug, or no grant → 404 (no existence
  leak); module off → 409 `workload.module_disabled`; container not runnable (no port,
  server offline, docker not usable, `force_stopped`) → 503 with a stable code
  (`container.unavailable` plus a reason).

### 6.4 Delivery to the agent

- A new feature flag **`workload_docker`** (agent MINOR bump). The gateway sends the
  document only to agents that declare it.
- The **workload document** follows the runtime document's rules exactly:
  - a full document with an `etag`, never a delta;
  - delivered as a WS frame `workload_config`, with an authoritative
    `GET /api/agent/v1/workload-config` (`If-None-Match`) at start, on reconnect and as
    a 60 s poll;
  - a derivation failure answers 500 or pushes nothing; it never sends a synthesised
    empty document.
- Content: `router_port`, `router_token` (§6.5), and `containers[]` with everything from
  §6.1 that the agent needs. Secret values and registry auth are sent decrypted, like
  `spec.api_token` today.
- It is pushed again on every relevant change: a definition, its secrets, its admin
  state, the server's kinds or its role.

### 6.5 Gateway → agent router

*(Builder-check call: the storage-listener model, not the application/proxy-route
model. A workload-only server has no `Application` row to hang the runtime router's TLS
proxy on.)*

- The agent's workload router listens on `router_port` (a per-server setting on the
  workload server, stored with the server; the default is left to the builder). The bind
  host follows the runtime router's rule, with its own `workload_router_bind` agent
  setting.
- **TLS like the storage listener (Storage Servers §9):** the router serves TLS with the
  agent's installed leaf when it has one. It accepts plaintext only from peers where both
  the local and the remote address are mesh or loopback addresses. The gateway always
  dials `router_port` directly and verifies the leaf when it is present, so the bearer
  `router_token` does not cross the mesh as plaintext whenever a leaf exists.
- **NetBird:** the server's access policy (`op-gw-access-<id>`) adds `router_port` while
  the server carries the role, has `docker` enabled and the agent declares
  `workload_docker`; it drops the port otherwise. Sub-project 1 deferred workload
  policies "until there is traffic"; this is that traffic.
- Unlike the model router, every request must carry
  `Authorization: Bearer <router_token>`. This is a random secret per server that the
  gateway generates, stores `enc:` and rotates on demand; it travels in the document. It
  stops anyone else on the mesh from bypassing the resource-group grant.
- The gateway proxies to `https://<server mesh address>:<router_port>/c/<id>/<path…>`
  (plain `http` only where the agent has no leaf, under the mesh-only rule above).

### 6.6 State in the gateway

The agent's sample carries `workload.containers[]` (§8.5). The gateway keeps it **in
memory only**, like the runtime registry, and merges it into the definition DTOs. A
definition whose server has not reported it reads `unknown`; an offline agent reads
`agent_offline`.

### 6.7 Energy per container

**Inputs.** The existing per-server power telemetry and energy configuration
(Telemetry §8.2.3, §8.4.4: CPU package watts, system watts, `EstimatedWatts`, idle
watts, PUE, `price_per_kwh`), plus the agent's per-container CPU counters (§8.6).

**Attribution.** For every interval between two counter readings on a server:
- each container's share is its CPU-time delta divided by the host's **busy** CPU-time
  delta over all cores (so the shares of every process on the host sum to one);
- **measured** (Tier 1): the share applies to the PUE-scaled **CPU package** watts
  when the server reports them, else to the PUE-scaled system watts, integrated over
  the interval with the existing coverage rule (gaps over 2× cadence break coverage);
- **estimated** (Tier 2): without power coverage, the share applies to the server's
  `EstimatedWatts` × PUE;
- without either, the bucket stores the CPU seconds with 0 Wh and source `unpriced`, so
  it can be priced if configuration appears later (a backfill horizon like the AI
  reconciler's);
- **marginal** energy subtracts the share of the idle baseline (the same idle source as
  the AI side: operator `IdleWatts`, else the rolling minimum).

**Storage.** A new table `workload_container_energy`: `container_id` (no FK, so energy
history survives a deleted definition; the definition's name and server are copied at
first write), `server_id`, `bucket_start` (one-minute buckets, UTC), `cpu_seconds`,
`energy_wh`, `energy_marginal_wh`, `energy_source` (`measured` | `estimated` |
`unpriced`), unique `(container_id, bucket_start)`. Cost is energy × the server's
`price_per_kwh` at read time, the way energy cost is shown today. A small read API
(per container, per day) and a line in the container's detail view (energy and cost,
last 24 h and 30 days) are part of this sub-project.

**No double counting with AI requests.** The AI energy reconciler today splits a
server's power among its concurrent requests. On a server where containers ran in a
request's window, the AI side prices against the server's power **minus the
container energy already attributed for that window**:
- the container buckets are computed first, and an AI event whose window overlaps
  unpriced container intervals waits, like waiting for settled telemetry;
- on servers with no running container the AI computation is unchanged, byte for byte;
- the per-host parts of RPC clusters follow the same rule for each host.

This is the one change to existing behaviour, and it gets an ADR.

## 7. ServerAgent: policy and hard refusals

### 7.1 Opt-ins (the local key)

- `workload_allow_docker` (from sub-project 1) stays the master switch. Off → the agent
  ignores the document and reports every container `not_permitted`.
- **Image policy** (new, file and env only, no flag form):
  - `workload_docker_allowed_images`: a list of repository references (no tag; for
    example `ghcr.io/acme/tool`). A spec image matches when its repository equals an
    entry.
  - `workload_docker_allow_gateway_images`: a bool. When on, any image the gateway names
    **by digest** may run.
  - With an empty list and the bool off, nothing starts (`not_permitted`,
    `image_not_allowed`), mirroring `runtime_allowed_binaries` and
    `runtime_allow_installed_binaries`.
- Digests are mandatory either way. Docker verifies pulled content against the digest,
  so this is the hash validation.

### 7.2 What the agent builds (and what it never builds)

The agent builds the container config itself from the constrained spec; the spec has no
field for any of these:

- never `Privileged`, `CapAdd`, `Devices`, `DeviceRequests` (GPUs), host
  network/PID/IPC/UTS namespaces, `SecurityOpt` relaxations, or bind mounts of host
  paths;
- always `no-new-privileges`, the Docker default capability set, a memory limit
  (`memory_mb`, with swap equal to the limit), a PIDs limit (default left to the
  builder), and `cpu_millis` as NanoCPUs when set;
- the published port bound to `127.0.0.1` on an ephemeral host port only;
- labels `op.workload=1`, `op.workload.container=<id>` and
  `op.workload.spec=<hash>`.

If the host cannot enforce the limits (for example rootless without cgroup v2
delegation), the start is refused with `limits_unsupported`.

### 7.3 Images and registries

- The image is pulled by digest on first need (state `pulling`). The pull uses the
  daemon's own configuration, so a storage-mirror registry mirror set up through
  `mirrorsetup` applies.
- An optional `registry_auth` (user plus token) is sent as `X-Registry-Auth` for that
  pull only.
- Images the agent pulled that no current spec references are removed after their
  container is removed (tracked by the agent; details left to the builder). Images it did
  not pull are never touched.

### 7.4 Network

Each container gets its own bridge network (`op-wl-<id>`), created and removed by the
agent, so containers cannot reach each other. Outbound traffic is allowed. Reaching the
gateway's model API from inside works like any outbound call.

## 8. ServerAgent: the workload runtime

### 8.1 Shape

A new package (name left to the builder) with one **owner goroutine** that holds all
state and makes every decision, as `rt.Manager` does: apply document, admit, start,
health-check, stop, idle scan, backoff. Docker calls run off the owner loop and report
back as events. Building blocks are taken from `internal/runtime` where cheap: the log
ring buffer, secret masking, cache sealing (`sealed:v1:`) and the backoff schedule.
Shared code is extracted into packages only when both users fit without model-specific
branches; otherwise it is copied with a comment naming the origin. The archtest
allowlist records every edge.

### 8.2 Lifecycle

- States: `stopped`, `pulling`, `starting`, `running`, `stopping`, `backoff`,
  `start_failed`, `crashed`, `not_permitted`.
- `protected` = `pinned` or `force_running`. Protected containers start as soon as they
  are admitted and are never idle-stopped. `force_stopped` stops and keeps stopped.
- `on_demand`: started by the router on the first request; stopped after
  `idle_timeout_seconds` with no request in flight and no open WebSocket or stream.
- `manual`: runs only under `force_running`.
- Readiness: HTTP GET on `health_path` returning 2xx, else a TCP connect to the port,
  within `startup_timeout_seconds`.
- Crash: the same escalating backoff as the runtime manager, reset after a stable run.
- A changed spec hash restarts the container; an unchanged one never does.

### 8.3 Admission

This is a pure function on the owner loop. A container is admitted when:
- the running containers stay under a local cap `workload_docker_max_containers` (an
  agent setting; default left to the builder);
- its `memory_mb` fits live available host memory minus a reserve (the runtime
  manager's host-RAM idea, ADR-085).

There is no eviction of other containers in this sub-project. A container that does not
fit waits in `starting` with reason `admission_wait` up to its startup timeout, then
`start_failed`.

### 8.4 Agent restart and adoption

At start the agent lists containers labelled `op.workload=1`:
- it adopts one whose id and spec hash match the cached document;
- it stops and removes every other labelled container and its network.

It never touches unlabelled containers.

### 8.5 Router, status and logs

- **Router:** `/c/<id>/…` with bearer `router_token` (§6.5). It calls `EnsureServing`,
  holds the request until ready, then reverse-proxies to `127.0.0.1:<host port>`.
  WebSocket upgrades are proxied. It counts in-flight requests and open connections for
  the idle scan.
  - **It never commits a response early:** no heartbeats, no synthetic 200. The
    container's own status and headers always reach the caller, which matters for MCP
    POSTs that answer 202/400/401. The cold-start wait is covered by the gateway's
    header timeout (§6.3). If the container does not become ready in time, the answer
    is 503 `container.unavailable` with reason `start_timeout`. *(Builder-check call;
    it replaces "SSE heartbeats as the model router does".)*
- **Status:** the sample gets `workload.containers[]`, one entry per spec, with state,
  `since`, restarts, last exit code, a reason class (never raw daemon text), the running
  image digest, and memory use when cheap.
- **Logs:** the container's stdout and stderr (Docker logs API, follow) go into a
  per-container ring buffer, with secret values masked. On-demand streaming follows the
  runtime log design (§14 of the runtime manager doc): the gateway subscribes per
  container, and the agent streams batches over its WS with a scrollback replay. New
  frame names `workload_log_config` and `workload_log`; the gateway side reuses the
  runtime log plumbing where it fits.

### 8.6 CPU counters for energy

About every 10 s (on the owner loop's schedule, off the hot path), the agent reads:
- each running container's **cumulative** CPU usage (Docker stats API, one-shot) and
  memory usage;
- the host's cumulative busy CPU time.

It reports them in the sample's `workload.containers[]` entries plus one host value.
Cumulative counters make a lost sample harmless: the gateway uses deltas, and a
counter reset (container restart) starts a new series identified by the Docker
container id.

## 9. Effective state in the portal

Precedence for a definition:
1. `server_missing_role` / `docker_not_enabled`
2. `agent_offline`
3. `agent_unsupported` (no `workload_docker`)
4. `docker_not_usable` (the sub-project 1 kind state is not `usable`)
5. `not_permitted` (reported by the agent, with a reason)
6. the runtime state from §8.2

Each state has a short explanation, as in the kinds editor.

## 10. API (gateway)

- `GET/POST /api/portal/workload-containers`, `GET/PUT/DELETE /api/portal/workload-containers/{id}`
- `PUT /api/portal/workload-containers/{id}/secrets` (set or clear by name; never read)
- `POST /api/portal/workload-containers/{id}/start|stop|reset` (`reset` clears the
  admin state back to the mode's default)
- `PUT /api/portal/workload-containers/{id}/resource-groups`
- Log subscription through the existing portal log stream, extended to containers.
- `/containers/<slug>/…` is the proxy (§6.3).
- Agent: `GET /api/agent/v1/workload-config`, WS frames `workload_config`,
  `workload_log_config`, `workload_log`.

Validation errors are 400 with stable codes: `container.image_digest_required`,
`container.slug_invalid`, `container.slug_taken`, `container.port_required_for_on_demand`,
`container.memory_required`, and so on.

## 11. Portal

- A **Containers** view under the workload area, gated by the workload module. It lists
  name, server, state badge with explanation, mode, image (short digest) and URL.
- The editor covers:
  - image reference with digest, port and health path, arguments;
  - environment as key/value, plus a **secret** section (write-only, showing "set" with a
    replace or clear action);
  - memory and CPU, mode with idle timeout, startup timeout;
  - target server, chosen from the workload servers the user manages;
  - optional registry credentials (write-only);
  - linked resource groups.
- Row actions: start, stop, reset, logs (a live log panel like the runtime logs), copy
  URL.
- DE and EN.

## 12. Constraints

- Every repo rule from `AGENTS.md`: feature branch and PR, migrations append-only, docs
  in `docs/architecture`, ADRs after the highest on `main`, DE+EN parity, no plaintext
  secrets at rest (`enc:` in the gateway, `sealed:v1:` in the agent cache).
- No Docker SDK: the agent keeps the `net/http` + unix-dialer client from sub-project 1,
  extended. It has no proxy and no redirects, capped bodies for API answers, and the
  socket path never logged.
- Agent version: one MINOR bump on the branch, flag `workload_docker`.
- sqlite and postgres parity; the postgres leg runs for store changes.

## 13. Left to the builder

- Docker reference normalisation for the image allowlist (for example `docker.io/library/`
  prefixes), readiness of a portless container (running = ready), stop by remove, which
  definitions the document carries once the role or kind is gone (none: they report
  `server_missing_role` / `docker_not_enabled`), the rotation endpoint for
  `router_token`, and the gate for viewing logs (the container right, §6.2).
- Default values: router port, PIDs limit, container cap, memory reserve, idle timeout
  default.
- Package names and how much of `internal/runtime` is extracted versus copied.
- Image GC bookkeeping details.
- Exact error-code list beyond the ones named.
- Whether the portal polls or uses SSE for container state.

## 14. Programme note for #508 (agent workloads)

The operator wants to **watch an agent work and talk to it from the portal chat**, the
way the Codex desktop app attaches to a remote Codex through its app-server protocol
(JSON-RPC over WebSocket). With this sub-project's WebSocket-capable container URL, the
portal can later speak that protocol (or a vendor-neutral one such as the Agent Client
Protocol) to an agent running in a container. #508 owns the feature, including how a
browser session authenticates to a container URL without exposing the portal origin.

## 15. Follow-up issue: total-cost statistic

To be filed with the operator's approval of its text: a statistic of **total cost**,
workload energy plus AI cost (energy and vendor cost), per user, group, token and
server, with a portal view. It splits a shared container's energy over its callers
from the access log, and includes agent runs once #508 exists.
