# Workload Containers: Docker Runtime, Workload Router and Container Energy

The second sub-project of the workload servers programme runs **Docker containers** on workload
servers ([Workload Servers](workload-servers.md) describes the role, the right, the module switch,
the kinds and the agent's opt-ins this chapter builds on). An operator defines a container in the
portal (an image pinned by digest, limits, a mode); the gateway hands every container of a server
to that server's agent in a **workload document**; the agent runs them on the host's Docker daemon
in its own **workload runtime**, under a local image policy and a container config it builds
itself; and a caller reaches a container's HTTP port through the gateway at
**`/containers/<slug>/<path…>`**, which the gateway proxies to the agent's **workload router**.
Each container's CPU time is priced per minute as energy, and the AI requests on the same host no
longer carry that energy. Since agent **0.42.0** a definition can instead run in **its own microVM** on a
server with the `vm` kind, with the same definition, URL and router ([§14](#14-vm-isolation)).

Decision records:
[ADR-160](../09-architecture-decisions.md#adr-160--containers-run-in-a-separate-workload-runtime-built-on-the-runtime-managers-pattern)
(a separate workload runtime on the runtime manager's pattern),
[ADR-161](../09-architecture-decisions.md#adr-161--the-agent-builds-every-container-config-itself-digests-a-local-image-policy-and-hard-refusals)
(the agent builds every container config itself),
[ADR-162](../09-architecture-decisions.md#adr-162--container-urls-bearer-only-resource-group-grant-no-token-passthrough-an-own-timer-model)
(container URLs) and
[ADR-163](../09-architecture-decisions.md#adr-163--container-energy-is-priced-per-minute-by-cpu-share-and-ai-energy-excludes-it)
(container energy); persistent volumes add
[ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)
(the one bind mount a ServerAgent may add, amending ADR-161) and
[ADR-188](../09-architecture-decisions.md#adr-188--an-exclusive-area-has-one-writer-a-lease-with-a-fencing-epoch-and-snapshot-marks)
(leases and fencing, [§13](#13-persistent-volumes)). VM isolation
([§14](#14-vm-isolation)) adds
[ADR-192](../09-architecture-decisions.md#adr-192--a-workload-container-definition-chooses-container-or-vm-isolation-and-vm-runs-it-in-an-own-microvm)
(the isolation switch and the own microVM),
[ADR-193](../09-architecture-decisions.md#adr-193--the-agent-pulls-oci-images-itself-and-builds-each-images-rootfs-in-a-preparation-vm)
(the agent's own image puller and the preparation VM),
[ADR-194](../09-architecture-decisions.md#adr-194--a-server-can-be-vm-only-with-two-keys-the-portal-policy-and-workload_require_vm)
(VM-only servers) and
[ADR-195](../09-architecture-decisions.md#adr-195--agent-stop-stops-the-vms-gracefully-prepared-for-a-later-detach)
(agent stop stops the VMs). The two keys of
[ADR-159](../09-architecture-decisions.md#adr-159--a-workload-kind-needs-both-keys-portal-enablement-and-an-agent-opt-in-probed-by-the-agent-process-itself)
still hold: nothing runs as a Docker container on a host whose agent lacks `workload_allow_docker`, and
nothing runs in a VM on a host whose agent lacks `workload_allow_qemu`.

The feature ships behind the agent feature flag `workload_docker` (agent **0.36.0**,
[Agent runtime §7](agent-runtime-manager.md#7-feature-negotiation)), declared unconditionally. The
gateway stores the definitions in migration 146
([Data Model](../reference/data-model.md#workload-servers)).

## Intent, guarantees and the approaches taken

Controlling Docker is root-equivalent on a host, and a container URL serves third-party content
under the gateway's own origin. The design treats these as failures:

- the gateway alone making a host run an image the host's operator did not permit
  ([§3.2](#32-the-local-image-policy));
- a container config with privileges, host namespaces, devices, host mounts or no limits
  ([§3.3](#33-hard-refusals-the-container-config-the-agent-builds));
- a container URL that a portal session cookie reaches, that forwards the caller's own
  credential to a container, or that lets a container set cookies or other origin-wide state
  on the gateway origin ([§5](#5-the-container-url));
- a secret value in the store, in a log line, in an error string, in the agent's cache in
  plaintext or in the portal API ([§1.3](#13-secrets-and-the-registry-credential));
- the AI requests of a host and its containers both claiming the same energy
  ([§7.3](#73-ai-energy-excludes-container-energy)).

**Not in scope:** volumes and bind mounts, images without a digest, private networks between
containers, GPU devices, a container reachable without a published port, MCP and agent workloads,
QEMU and native workloads, a usage event or a limit for container traffic, and refusing the
removal of the `workload` role while containers are defined. Volumes ([§13](#13-persistent-volumes)),
MCP and agent workloads ([§4.5](#45-mcp-containers-the-moved-jwt-and-per-user-instances),
[§12](#12-workload-type-agent)) and running the same definitions in QEMU/KVM microVMs
([§14](#14-vm-isolation)) came later; GPU devices, native workloads and own VM templates are still
not built.

| Question | Chosen | Rejected, and why |
|---|---|---|
| Where containers run | A **separate workload runtime** (`server-agent/internal/wlrt`) on the runtime manager's pattern: one owner goroutine, a desired-state document with ETag, push plus poll, a sealed disk cache, adoption on start ([§3](#3-the-agent-runtime), [ADR-160](../09-architecture-decisions.md#adr-160--containers-run-in-a-separate-workload-runtime-built-on-the-runtime-managers-pattern)) | Containers as a new spec kind of the model runtime: it hangs off the AI server's `server_agent` application, which a workload-only server lacks, and is model-specific (VRAM, clusters), so every change would risk the model path. Leaving the lifecycle to Docker's restart policies: idle stop and on-demand start are needed anyway (its labels idea is kept) |
| Who builds the Docker config | **The agent**, from a constrained spec; the gateway sends fields, never a Docker config ([§3.3](#33-hard-refusals-the-container-config-the-agent-builds)) | Passing a gateway-built config through: the gateway could then ask for any privilege |
| Which images run | **Digest-pinned only**, and only a repository on the agent's local allowlist unless the operator lets the gateway name any image ([§3.2](#32-the-local-image-policy)) | Tags (an image can change under the same name) and gateway-side policy alone (one key) |
| How a caller authenticates | **API bearer tokens only** (`gateway:use` or `llm:invoke`); the caller's credential is replaced by the router token ([§5.1](#51-authentication-and-the-grant)) | The portal session (a container could run script under the portal origin with the user's cookie) and token passthrough (a container would learn the caller's token) |
| Who may call a container | The **managers** of its server on the workload side, and principals **provisioned into a linked resource group** ([§5.1](#51-authentication-and-the-grant)) | — |
| How the gateway reaches the container | The agent's **workload router** on one port per server, behind a per-server bearer token, TLS with the agent's leaf ([§4](#4-the-workload-router-and-its-transport)) | — (container ports are published on loopback only) |
| Timeouts | An **own timer model**: a header budget after the request body, then only an idle timeout ([§5.4](#54-timers)) | The model path's stream watchdog: a web UI or a WebSocket is quiet for long stretches |
| Container energy | **Per-minute buckets priced by CPU share** of the host's power; the AI reconciler subtracts priced container energy ([§7](#7-energy)) | No container energy (the host's power would be attributed to AI requests that did not use it) |

## 1. Definitions and rights

### 1.1 The container definition

A definition is a row of `workload_containers` (`routing.WorkloadContainer`), created on a server
that carries the `workload` role. The server need not have the `docker` kind enabled yet: the
definition is then stored and reads `docker_not_enabled` ([§1.6](#16-the-effective-state)).

| Field | Rule |
|---|---|
| `id` | `ctr_` + 32 hex, generated |
| `slug` | Set on create only, never changed: 2 to 63 characters of `[a-z0-9-]`, starting with a letter or digit, unique across the gateway (`container.slug_invalid`, `container.slug_taken`). It names the container URL |
| `name` | Free text; an empty name becomes the slug, on create and on update alike |
| `server_id` | The workload server it runs on; the caller needs the workload right on it (`404 server.not_found` otherwise). Moving a definition to another server needs the workload right on both |
| `image` | Must end in `@sha256:<64 lowercase hex>` and contain no whitespace (`container.image_digest_required`). On the reserved host `op-images.invalid` it must be exactly `op-images.invalid/<name>@sha256:<64 lowercase hex>`, the reference of a catalogued image, else `container.image_reference_invalid` ([Workload Images §1](workload-images.md#1-the-reference-form)) |
| `port` | The container port the URL proxies to, 1 to 65535 (`container.port_invalid`), or `null` for a container without a URL. Required for `on_demand` (`container.port_required_for_on_demand`) |
| `health_path` | Optional, must start with `/` (`container.health_path_invalid`); the readiness probe ([§3.4](#34-lifecycle)) |
| `args`, `env` | The command arguments and the plain environment; env names match `[A-Za-z_][A-Za-z0-9_]{0,127}` (`container.env_invalid`). An env value may hold at most 32 KiB and all arguments together 32 KiB (`container.document_too_large`, [§1.7](#17-size-limits)) |
| `memory_mb` | Required, at least 16 (`container.memory_required`); the hard memory limit, swap equal to it |
| `cpu_millis` | Optional, at least 1 (`container.cpu_invalid`); 1000 = one CPU |
| `mode` | `on_demand`, `pinned` or `manual` (`container.mode_invalid`) |
| `idle_timeout_seconds` | How long an `on_demand` container may sit unused before the agent stops it; `0` in a request is stored as the default 600; negative is `container.timeout_invalid` |
| `startup_timeout_seconds` | How long a start may take to become ready; `0` in a request is stored as the default 120; at most 3600 (`container.timeout_invalid`) |
| `admin_state` | `""` (follow the mode), `force_running` or `force_stopped`; written only by the start, stop and reset actions ([§1.4](#14-the-admin-actions)) |
| `registry_auth` | Write-only pull credential ([§1.3](#13-secrets-and-the-registry-credential)) |
| `workload_type` | `generic` (the default; every earlier definition), `mcp` or `agent` (`container.workload_type_invalid`: "workload_type must be generic, mcp or agent"); an update that leaves it out keeps the stored one. An `mcp` definition runs an MCP server and is reached only through `/mcp` ([MCP Gateway §14](mcp-gateway.md#14-container-servers)); it needs no port for `on_demand` (a stdio server has none). It cannot be switched back to `generic` while an MCP server runs in it (`400 mcp.container_in_use`), cannot be switched to `mcp` while it is linked into a resource group (`400 container.mcp_not_linkable`), and a write that would break its MCP server's settings (a pinned `per_user` server, a port that does not fit the transport, an env or secret name that collides with a credential env) is refused with that server's code |
| `volumes` | Persistent volumes ([§13](#13-persistent-volumes)): a JSON array of `{name, mount_path, pause, pre_snapshot, sync_interval_seconds}`, at most 16, none on an `agent` definition (`400 workload.volume_invalid`; `409 workload.volumes_unavailable`). Absent or `null` on an update keeps the stored list, `[]` removes the volumes and keeps their areas |
| `isolation` | `container` (the default) or `vm` ([§14](#14-vm-isolation)): whether each instance runs as a Docker container or in its own QEMU/KVM microVM. Empty is `container` on create and keeps the stored value on update; any other value (case-sensitive) is `400 container.isolation_invalid` ("isolation must be empty, container or vm"). `vm` is accepted on any workload server, whatever its kinds; the effective state then says what is missing. On a server whose isolation policy is `vm` the definition runs in a VM whatever this field says ([Workload Servers §4.1](workload-servers.md#41-the-isolation-policy)) |

Every validation refusal is a `400` with the code named above; an unknown id, and a definition the
caller may not manage, are both `404 container.not_found`; any other failure is
`500 container.request_failed`. Error messages never quote a request value.

### 1.2 Rights

A container is managed by whoever manages its server on the workload side
(`authorizeContainer` → `authorizeWorkloadServer`: the `can_manage_workload_servers` right through
an admin group, the server's owners, and system scope). System scope manages every definition,
including one whose server has since lost the `workload` role. Every refusal of an existing definition is
`404 container.not_found`, never a `403`, so nobody learns that a container exists; a target server the
caller may not manage (on create or move) is `404 server.not_found`.

Every container route also passes the workload module guard first: while `workload_enabled` is off
they answer `409 workload.module_disabled` before any lookup
([Workload Servers §3](workload-servers.md#3-the-module-switch)).

### 1.3 Secrets and the registry credential

Secret env values live in `workload_container_secrets`, one row per name, the value sealed `enc:`
through `capture.SealSecret`. `PUT /api/portal/workload-containers/{id}/secrets` takes
`{"set": {NAME: value}, "clear": [NAME]}`: a set value must be non-empty and its name valid, and a
secret name may not also be a plain env key of the container (and an update may not add a plain env
key that a secret already uses), all `400 container.env_invalid`. A set value holds at most 64 KiB
(`400 container.document_too_large`, [§1.7](#17-size-limits)). The DTO shows only `secret_names`;
values are never read back.

`registry_auth` is the pull credential for a private registry, a JSON object
`{"username": …, "password": …}` with optional `serveraddress`. A non-empty value that is not such
an object with a non-empty username and password is `400 container.registry_auth_invalid` (the agent
would refuse every pull with it); one over 16 KiB is `400 container.document_too_large`. On update
`null` (or absent) keeps the stored credential, `""` clears it. It is sealed like a secret and the DTO shows only `registry_auth_set`.

Secrets and the credential are decrypted only into the workload document
([§2](#2-the-workload-document-and-its-delivery)). A value that cannot be opened makes the whole
document derivation fail with an error naming the container, never the value.

### 1.4 The admin actions

`POST /api/portal/workload-containers/{id}/start`, `/stop` and `/reset` set `admin_state` to
`force_running`, `force_stopped` or `""`. `force_running` keeps a container running whatever its
mode (and lets a `manual` container run at all); `force_stopped` keeps it stopped and the container
URL answers `503` with reason `force_stopped`; `reset` returns it to its mode. Any other action
is `400 container.action_invalid`.

### 1.5 Resource-group links

`resource_group_containers` links a container into resource groups (the twin of
`resource_group_vendor_accounts`; both foreign keys cascade). A link is a grant: a principal
provisioned into a linked group may call the container ([§5.1](#51-authentication-and-the-grant)).
It is edited from both sides, each a full replace:

| Route | Gate |
|---|---|
| `PUT /api/portal/workload-containers/{id}/resource-groups` `{"resource_group_ids": […]}` | The container right, and the manage right on **every group added or removed** (`404 resource_group.not_found` otherwise). A group already linked is not re-checked when sent again |
| `PUT /api/portal/resource-groups/{id}/containers` `{"container_ids": […]}` | The group right for the whole call; **adding** a container also needs the workload right on its server (an unknown id and one the caller may not manage are both `404 container.not_found`); dropping a link needs only the group |
| `GET /api/portal/resource-groups/{id}/container-candidates` | The group right; lists the definitions the caller manages (those whose server still carries the role), sorted by name then id, so the picker never offers one the write would refuse |

A definition of `workload_type = mcp` is **not linkable**: adding it from either side is
`400 container.mcp_not_linkable` (after the rights checks, so the refusal does not tell a stranger the type),
the candidates list leaves it out, and the container URL answers `404 container.not_found` for it
([MCP Gateway §14](mcp-gateway.md#14-container-servers)). Dropping links is always allowed.

Every check runs before the first write, so a refused call changes nothing. The resource-group DTO
carries `container_ids` (empty, and the store not read, while the module is off). The
`resource_provisioning_enforce` switch is not read: a link always grants.

### 1.6 The effective state

The container DTO's `state` is computed when the DTO is built and never stored. It follows the
definition's **effective isolation** (`effective_isolation` in the DTO: `vm` when the definition or its
server's isolation policy says `vm`, else `container`). For an effective `container` the precedence is:

| Order | State | When |
|---|---|---|
| 1 | `server_missing_role` | The server no longer carries the `workload` role |
| 1 | `docker_not_enabled` | The server has the role but not the `docker` kind |
| 2 | `agent_offline` | The agent is not active, or its feature declaration is not known yet |
| 3 | `agent_unsupported` | The agent does not declare `workload_docker` (older than 0.36.0) |
| 4 | `vm_required` | The agent reports `require_vm` (its local `workload_require_vm`): it refuses every container that does not run in a VM, whatever its Docker reports |
| 5 | `docker_not_usable` | The agent's `docker` kind block is absent, not allowed (`reason` `not_allowed`) or not available (`reason` is the probe's code, else `unavailable`) |
| 6 | the agent's state | `stopped`, `pulling`, `starting`, `running`, `stopping`, `backoff`, `start_failed`, `crashed` or `not_permitted`, with the agent's `reason` ([§3.4](#34-lifecycle)) |
| 6a | `ready` | An **instanced** definition (`workload_type` `agent`, or an `mcp` definition whose MCP server has identity `per_user`) whose container the agent reports `stopped` with reason `""` or `idle`: it is not stopped but waiting for requests, and the gateway composes `ready` (reason cleared) in place of the agent's `stopped`, unless its report lists an instance in `start_failed`, `crashed` or `backoff` (the agent keeps such an instance listed until it is removed): the definition then takes that instance's state (most severe first: `start_failed`, `crashed`, `backoff`) with reason `""`. Any other reported state or reason stays as reported (`force_stopped`, `manual`, `docker_not_usable`, `not_permitted`, …) and takes precedence over a failing instance (a deliberately stopped definition stays stopped) |
| 7 | `unknown` | Everything above is clear but the agent has not reported this container |

For an effective `vm` the `docker` kind plays no part: `server_missing_role`, then `vm_not_enabled`
(the server has no enabled `vm` kind with the hypervisor `qemu`), `agent_offline`, `agent_unsupported`
(the agent does not declare `workload_vm`, older than 0.42.0), `vm_not_usable` (the agent's `qemu` kind
block is absent, not allowed or not available, with the agent's `reason` as for `docker_not_usable`),
then the agent's state and `unknown` ([§14.1](#141-the-isolation-setting-and-the-effective-isolation)).
For an effective `vm` the DTO also carries `vcpus`, the VM's vCPU count
([§14.8](#148-resources-admission-stats-and-energy)).

`ready` is a gateway-composed state: the agent never reports it, and it applies after every gateway-side check above is clear. Only while the state comes from the agent (every gateway-side check clear) does an instanced definition's DTO carry `instances_running`, the number of the container's instances in `pulling`, `starting` or `running` (`WorkloadInstancesRunning`, computed from the report's `instances` list; `stopping`, `stopped`, `crashed` and `backoff` do not count). It is `0` when none runs or nothing is reported yet; it is absent under any gateway-side state (`agent_offline`, `agent_unsupported`, `docker_not_usable`, `vm_required`, …) and for a single-instance container. No agent change is involved: the sample already carries `instances` ([§4.5](#45-mcp-containers-the-moved-jwt-and-per-user-instances)). A failing instance thus keeps the definition from reading `ready` while the count still shows the running ones. The portal shows `Ready · N instances`.

Only while the state comes from the agent does the DTO carry the agent's `since`, `restarts`,
`exit_code` and `memory_bytes`, and the volume fields `sync` (`sync.final_push_failed` while a volume's final
push is failing), `lease_holder_kind` and `lease_holder_server_name` (with reason `volume_leased`, who holds the
volume's lease: `server` with the name of a server the caller may see, `restore` for an admin restore, `other` for
a server the caller may not see or a holder the gateway does not know, with an empty name except the raw id of an
unknown holder for a system admin; [§13](#13-persistent-volumes)). The DTO also carries `url_path`
(`/containers/<slug>/`, empty without a port), `server_name`, `secret_names`, `registry_auth_set` and
`resource_group_ids`.

### 1.7 Size limits

The agent reads at most 1 MiB of one WebSocket frame and of one HTTP response
(`gwapi.MaxWSFrameBytes`, `gwapi.MaxResponseBytes`), and one frame over its read limit closes the
agent's whole connection. So every server's workload document ([§2](#2-the-workload-document-and-its-delivery))
is kept well below that, all as `400 container.document_too_large`:

- **Per value:** a secret value at most 64 KiB, an env value at most 32 KiB, all arguments of a
  container together at most 32 KiB, the registry credential at most 16 KiB.
- **Per server:** a create, an update (also a move, checked on the target server) or a secret set
  after which the server's document would exceed **768 KiB** is refused. The size is measured as if
  `docker` were enabled with a full router token, and in the longer VM form (`isolation: "vm"` on every
  entry and `isolation_policy: "vm"`, [§14.1](#141-the-isolation-setting-and-the-effective-isolation)),
  whatever the server's state, so enabling a kind or switching the isolation policy later
  never crosses it; a value that cannot be decrypted counts in its sealed form, so a write that
  repairs it is not refused because of it. A pure secret clear only shrinks the document and is never
  refused for size. Concurrent writes are not serialized against each other; the distance to 1 MiB
  absorbs that.
- **Backstop:** the gateway neither pushes nor serves a marshalled document over 960 KiB (1 MiB less
  room for the frame envelope). The push is skipped with a warning, the fetch answers the static
  `500 workload_config.read_failed`, and the agent keeps the last document it applied.

## 2. The workload document and its delivery

The gateway derives one **workload document** per server (`portal.AgentWorkloadDocument`), served
at `GET /api/agent/v1/workload-config` and pushed as the `workload_config` WebSocket frame, the
whole document each time:

```json
{
  "etag": "<sha256 of the document with etag blank>",
  "router_port": 8790,
  "router_token": "<64 hex>",
  "containers": [{
    "id": "ctr_…", "slug": "…", "name": "…", "image": "repo@sha256:…",
    "port": 8080, "health_path": "/healthz", "args": [], "env": {},
    "secrets": {"API_KEY": "<plaintext>"}, "registry_auth": "",
    "memory_mb": 512, "cpu_millis": 500, "mode": "on_demand", "admin_state": "",
    "idle_timeout_seconds": 600, "startup_timeout_seconds": 120, "spec_hash": "<sha256>"
  }]
}
```

- **Containers** are listed only while the server carries the `workload` role and has the
  `docker` kind or the `vm` kind (hypervisor `qemu`) enabled; otherwise the list is empty, `router_token`
  is `""` and `router_port` is `0`, which tells the agent not to listen at all (and to close a router it
  runs). The same holds for a server the gateway does not know. Each definition is listed by its
  effective isolation ([§14.1](#141-the-isolation-setting-and-the-effective-isolation)): a `container`
  entry only while `docker` is enabled, a `vm` entry only while `vm` is enabled **and** the agent declares
  `workload_vm`, so an older agent never runs a VM definition as a container. A `vm` entry carries
  `"isolation": "vm"`, and the document carries `"isolation_policy": "vm"` while the server's policy is
  VM-only; both keys are omitted otherwise, so the container wire form is unchanged. The containers are
  sorted by id, so the ETag is stable. The workload module switch does not change the document:
  while the module is off the portal and the container URL refuse, but the agent keeps running
  what it was given.
- **`volumes`** ([§13](#13-persistent-volumes)) are listed per container: the settings, and for a single-instance
  container whose volumes can run also the area id, its DEK and secret, the storage targets, the relay URL and the
  lease holder, plus `volume_area_ids` (every container, also once all volumes were removed). An admin-stopped
  container (`force_stopped`, or `manual` without `force_running`) carries the area id only: no DEK, secret,
  targets or lease holder, so the keys are not in the agent's on-disk document cache for it; the start brings them
  back with the new document. The document is `Cache-Control: no-store` like the secrets it carries.
- **`held_images`** and **`image_names`** are sent only to an agent that declares `workload_images`
  ([Workload Images §12](workload-images.md#12-held-images-and-collection)): the storage-delivered
  references the agent must keep although no entry names them (`{image, reason}`, reason `next` or `rollback`),
  and the catalogued image names it reports its allowlist verdict for. Both are omitted otherwise,
  so the document of any other agent is byte for byte unchanged; neither enters a `spec_hash`, both
  enter the ETag. A server without an enabled kind still carries them (and no containers).
- **`apply`** (`"when_idle"`) is set on a generic or MCP entry while an automatic image switch of
  its definition waits for the container to be idle, and only for an agent that declares
  `workload_image_apply_when_idle` ([§3.4](#34-lifecycle),
  [Workload Images §17.3](workload-images.md#173-who-waits-the-idle-rules-per-kind)); it is omitted
  otherwise, so no other document changes. It never enters a `spec_hash`; it enters the ETag.
- **`spec_hash`** covers what the Docker config is built from: id, image, port, args, env, secret
  values, memory and CPU, and the isolation when it is `vm` (so a container entry hashes as before and a
  switch between container and VM recreates the instance). Changing any of them makes the agent recreate
  the container; the mode, the admin state, the timeouts, the health path, the names and the registry
  credential do not.
- **`router_port`** (while docker or vm is enabled) is the server's `workload_router_port`, else
  `routing.DefaultWorkloadRouterPort` (8790) — the single source the document, the proxy and the NetBird policy all read
  (`AIServer.EffectiveWorkloadRouterPort`).
- **`router_token`** is generated on first need (32 random bytes, hex), stored sealed in
  `ai_servers.workload_router_token`, and serialized under a lock so two derivations never store
  different tokens.

The agent's server comes only from its agent token. A conditional GET with a matching
`If-None-Match` answers `304`; every answer is `Cache-Control: no-store`, because the document
carries secrets. A failed derivation is a static `500 workload_config.read_failed`: the gateway never
serves a document it did not derive, because an empty one would make the agent stop every
container. While the agent's feature declaration is unknown in this gateway process (after a
gateway start, until the first readable sample) the document is **held**:
`503 workload_config.agent_features_pending` with `Retry-After: 1`, no ETag, and no push.

**Push.** Every write that changes a server's document (a definition created, updated, moved or
deleted; secrets; an admin action; the kinds; the role; the router port or token) calls the
workload-document-changed hook, which coalesces pushes on one worker per server. A push goes only
to an agent that declares `workload_docker` (every agent since 0.36.0 declares it, whatever its opt-ins).
A telemetry sample that makes the declaration known or flips `workload_docker` pushes the document and
reconciles the access policy (the router port follows that declaration). A sample that flips only
`workload_vm` pushes the document (its vm entries go only to an agent that declares it) and leaves the
access policy alone, since the router port does not depend on it.

**The agent side** (`wlrt.GatewaySource`, created only with `workload_allow_docker` or
`workload_allow_qemu`) fetches the
document on every (re)connect, on every push and at least every **60 s**, with the document's own
`etag` as `If-None-Match`. Every non-200 answer, transport error or unparseable body keeps the last
known-good document, and a `503` arms one retry after its `Retry-After` (capped at 60 s). The last
good document is cached beside the runtime cache (`server-agent-workload.cache.json`, `0600`),
with the router token, every secret and the registry credential sealed `sealed:v1:`
(`internal/cacheseal`, a subkey of the agent key, bound to the container and the field). A cache with
any sealed value that does not open is discarded whole: the agent never starts containers with blank
secrets. A cached document is applied at start even when the gateway cannot be reached, so the
containers keep running across an agent restart without the gateway. The runtime applies a document
only when it changed or none was applied yet.

## 3. The agent runtime

### 3.1 Wiring

With `workload_allow_docker` or `workload_allow_qemu` on, the agent builds the runtime (`wlrt.Runtime`)
and the document source; without both neither exists and nothing runs. The runtime has two backends: the
Docker client (only with `workload_allow_docker`, never on Windows) and the VM backend (`wlrt/vm`, only
with `workload_allow_qemu` on Linux, [§14.2](#142-one-runtime-two-backends)); an entry whose backend is
missing is refused, not started on the other one. The runtime reaches the daemon at the socket
resolved as for the probe ([Workload Servers §5.1](workload-servers.md#51-the-opt-ins)) through its
own Docker client (`wlrt/docker`): **no Docker SDK**, plain `net/http` over a unix dialer, no proxy,
no redirects, JSON bodies capped at 1 MiB, a pull bounded at 10 minutes, and the socket path never
logged. Daemon failures are reduced to stable reason codes (`docker_unreachable`, `docker_no_access`,
`docker_api_unsupported`, `image_pull_failed`, `limits_unsupported`, `docker_error`), never daemon
text.

**API version.** The client (agent 0.42.1 and later) speaks Engine API **1.41 or newer**
(`ClientMinAPIVersion` = 1.41, the floor its calls are written against; 1.40 is excluded because the
stats reading's `one-shot` is honoured only from 1.41; there is no upper bound,
[ADR-197](../09-architecture-decisions.md#adr-197--the-docker-client-speaks-the-lowest-engine-api-version-the-engine-accepts-at-least-141)).
On first use it negotiates, lazily and once per client: the unversioned `GET /version` gives the
engine's `ApiVersion` and `MinAPIVersion` (the only answer that reports the minimum); when it
answers no `ApiVersion`, the `API-Version` header of `GET /_ping` gives the maximum alone. Every
call then goes to `/v<max(engine minimum, 1.41)>/…`, the lowest version the engine accepts that is
not below the floor: an engine that accepts 1.41 is spoken 1.41, one whose minimum is above it
(Docker 29: 1.44) is spoken that minimum, and the `/_ping` fallback, which reports no minimum, speaks
1.41. An engine whose maximum is below 1.41, or whose minimum is above its own maximum, is refused
with `docker_api_unsupported` before any versioned call; no version
from either answer keeps `docker_error`, a `401` or `403` from `/version` is `docker_no_access`, and
a transport failure keeps `docker_unreachable` or `docker_no_access`. Only a success is cached, and
exactly two things drop it so the next negotiation reads the engine afresh: a connection-level
failure of a versioned call (`docker_unreachable` or `docker_no_access`), and a versioned call
answered `400` whose body (its first 4 KiB) contains `client version` (case-insensitive), which is
how dockerd refuses an API version outside its range (`client version 1.41 is too old …`, `… is too
new …`). The second covers a daemon restarted or upgraded behind a kept-alive or quietly redialled
connection: the client re-negotiates at once and sends that same call again at the new version (a
daemon whose minimum rose to 1.44 answers it at `/v1.44`), or fails it with
`docker_api_unsupported` when the engine now ends below 1.41 (should it negotiate the very version
it refused, the call reads `docker_error`); any other `400` (a bad create body) keeps the version and reads `docker_error`. A
refusal is never cached, so every later call negotiates again until the engine fits. While the
adoption sweep fails with `docker_api_unsupported` every container reads `stopped` with that reason
(a waiter still gets `docker_not_usable`); the kind probe reports the same engine as not available
([Workload Servers §5.3](workload-servers.md#53-detection)).

**Platforms.** Linux is supported and macOS best-effort (Docker Desktop; host memory readings may be
missing, so admission then checks only the count). On **Windows** the runtime has no Docker client
and reports every container `not_permitted` with reason `unsupported_os`.

One owner goroutine holds all state and makes every decision; Docker calls, health probes and
timers run elsewhere and post their results back. The runtime does **nothing to Docker before the
first applied document**.

### 3.2 The local image policy

An image may run only when it carries an `@sha256:<64 hex>` digest (else `not_permitted` with reason
`image_digest_required`) **and** either its repository is in the agent's
`workload_docker_allowed_images` or the operator set `workload_docker_allow_gateway_images`
(else `not_permitted`, reason `image_not_allowed`). Repositories compare case-insensitively, with
tag and digest stripped and the Docker Hub prefixes `docker.io/` and `library/` dropped, so `nginx`,
`library/nginx` and `docker.io/library/nginx` are the same entry. An allowlist entry with a tag or
digest is a startup error. Both settings are file and environment only: no gateway document can widen
them. The gateway validates the digest too, but the agent's check is the one that counts.

**The reserved host is never pulled.** An image on `op-images.invalid`, the host of
[Workload Images](workload-images.md#1-the-reference-form), passes the same two checks on the reference as named
(its allowlist entry is the repository `op-images.invalid/<name>`). It is then started only from
the agent's image store: a Docker container is created from the image ID the store imported, and a
VM resolves it from the backend's disk source. Neither Docker nor the OCI pull is ever asked for
that host, in any spelling (the host compared without case and without a port). A reference on
that host that is not exactly `op-images.invalid/<name>@sha256:<64 hex>` is `not_permitted` with
reason `image_ref_invalid`; an image the store does not hold is `backoff` with reason
`image_not_delivered` until a rollout delivers it
([Workload Images §11](workload-images.md#11-starting-a-delivered-image)).

### 3.3 Hard refusals: the container config the agent builds

The agent builds the Engine create body itself (`BuildCreateConfig`) from the spec's fields. It only
ever fills: `Image`, `Cmd` (the args), `Env` (env and secrets, secrets winning), the labels
`op.workload=1`, `op.workload.container=<id>` and `op.workload.spec=<spec_hash>`, and a
`HostConfig` with:

- `Memory` = `memory_mb` MiB and `MemorySwap` equal to it (no swap beyond the limit);
- `PidsLimit` 512;
- `SecurityOpt: ["no-new-privileges"]`;
- `NanoCpus` = `cpu_millis` × 10⁶ when `cpu_millis` is set;
- `NetworkMode` = the container's own bridge network `op-wl-<id>`, created by the agent for it;
- when a port is set, that port exposed and published **only on `127.0.0.1` with an ephemeral host
  port**.

For a `stdio` MCP container ([§4.6](#46-stdio-mcp-containers-the-relay)) it also sets `OpenStdin`,
`AttachStdin` and `AttachStdout`, with `StdinOnce` and `Tty` false (stdin stays open across attaches,
and without a TTY every stream stays multiplexed), sets the log driver to **`none`**
(`HostConfig.LogConfig {Type: "none"}`: dockerd writes nothing of the process's output to the host's
disk), and it publishes **no port**, even when the spec carries one.

It **never** sets `Privileged`, `CapAdd`, `Devices`, `DeviceRequests`, host network, PID, IPC or UTS
namespaces, a `SecurityOpt` relaxation or any bind mount; the struct has no field for them. The client
refuses a create without a memory and a PIDs limit (`limits_unsupported`) and any network mode that is
not an `op-wl-<id>` network (so never `host`, `none`, `bridge` or `container:<x>`). When the daemon
answers a create with a warning that it cannot enforce a limit (for example a host without cgroup
memory or PIDs control), the container is removed again and the start fails with
`limits_unsupported`.

### 3.4 Lifecycle

**Modes.** `on_demand` starts on the first request through the router and is stopped after
`idle_timeout_seconds` without use (an idle scan every 15 s; an in-flight request, an open
WebSocket or a waiting request pins it). `pinned` is kept running. `manual` runs only under
`force_running`. `force_running` keeps any mode running; `force_stopped` keeps any mode stopped.

**States and reasons** (reported per container in the telemetry sample):

| State | Reason codes it may carry |
|---|---|
| `stopped` | `""`, `idle`, `manual`, `force_stopped`, `docker_not_usable`, `docker_api_unsupported`; for a VM entry also the kind's probe reason (`kvm_missing`, `guest_mismatch`, … — [Workload Servers §5.3](workload-servers.md#53-detection)) and `vm_not_usable` ([§14.6](#146-stop-crash-agent-stop-and-the-startup-sweep)) |
| `pulling` | — (the image is missing locally and is being pulled; for a VM entry also while its rootfs is prepared; never for a storage-delivered image, which is not pulled) |
| `starting` | `""`, `admission_wait` ([§3.5](#35-admission)) |
| `running` | — |
| `stopping` | the reason of the stop (`idle`, `force_stopped`, …); also the block reason of a `not_permitted` container whose volume's final push is still pending ([§13](#13-persistent-volumes)) |
| `backoff` | the failure: `start_timeout`, `exited`, `oom_killed`, `no_port`, `image_pull_failed`, `limits_unsupported`, `docker_error`, `start_failed`, `rootfs_prepare_failed`, `image_not_delivered` (a storage-delivered image the agent does not hold, [§3.2](#32-the-local-image-policy)), the VM backend's reasons ([§14.11](#1411-reason-codes)), … |
| `start_failed` | a start that never became ready (also `admission_wait` when the admission wait ran out) |
| `crashed` | a running container that exited (`exited`, `oom_killed`) |
| `not_permitted` | `image_digest_required`, `image_not_allowed`, `image_ref_invalid`, `unsupported_os`, `volumes_unsupported`, `vm_required`, `vm_not_enabled`, `not_permitted` (an isolation the agent does not know) |

**Start pipeline.** Sweep every leftover labelled with the id and its network; create the network
`op-wl-<id>`; create the container (on "image not found" pull it — state `pulling` — with the
registry credential sent base64url-encoded as `X-Registry-Auth` for that pull only, then create
again; a storage-delivered image is created from its imported image ID and never pulled,
[§3.2](#32-the-local-image-policy)); start; inspect. A container that exited at once is a failed start with its exit code. With a
port the agent then probes readiness every 500 ms (2 s per probe) until `startup_timeout_seconds`
runs out: an HTTP `GET` of `health_path` answering 2xx, or without a health path a TCP connection to
the published port that the peer keeps open for 250 ms (Docker's port proxy accepts and then closes
while nothing listens behind it, which is not ready). A container without a port is running once
Docker says so.

**Failures.** A failed start, a readiness timeout or an exit stops and removes the container
(10 s grace), sweeps its network, and enters `backoff` with the runtime manager's schedule: 1 s
doubling per failure up to 60 s; 60 s of stable running resets the count. After the backoff a
`pinned` or `force_running` container (or one a request waits for) starts again; any other ends in
`start_failed` or `crashed`. Running containers are inspected every 5 s for an exit, since the client
has no event stream. An image this runtime pulled is removed once no current spec and no held
container uses it ([§10](#10-operator-notes)); images it did not pull are never touched. The
storage-delivered images the agent imported are collected by its image store instead, once no
current spec, no held container and no held image names them
([Workload Images §12](workload-images.md#12-held-images-and-collection)).

**A request waiting for a start** (`Ensure`) gets its own deadline: `startup_timeout_seconds` from
its arrival, extended by the time the container then spends pulling, at most by 540 s. The gateway's
header budget is `startup_timeout_seconds` + 600 s ([§5.4](#54-timers)), so the agent always answers
first. A changed spec restarts a running container under the new one and starts a fresh failure
streak, unless the entry says `apply: "when_idle"` (below).

**`apply: "when_idle"`** (feature `workload_image_apply_when_idle`, since 0.43.0; the gateway sets
it for an automatic image switch of a generic or MCP definition,
[Workload Images §17.3](workload-images.md#173-who-waits-the-idle-rules-per-kind)). A new spec hash
under it does not restart a container that is **up or coming up** (`running`, `pulling`, or
`starting` with its container under way; a start still waiting for admission has none yet) and
**not quiet**: a pin (a request in flight, an open WebSocket or stream) or a waiter uses it, or a
start or stop pipeline is in flight. Meanwhile:

- the container keeps the spec it was built from: the hashed fields, the secrets and the registry
  credential (its log masking), and the health path its image answers. The new document's
  settings that never recreate a container act **at once**: the mode, the admin state (a
  `force_stopped` stops it now), the idle and startup timeouts, the slug and name,
  `volume_area_ids` and `apply`;
- the new spec waits as the container's **pending** spec, and a newer document replaces it; a
  document back at the running spec hash drops it, and so does the container leaving the document;
- the container's status reports `switch_pending: true` ([§3.7](#37-status-in-the-telemetry-sample));
- the pending spec's image is **kept from collection**: by the image store
  ([Workload Images §12](workload-images.md#12-held-images-and-collection)), by the removal of
  pulled images and by the VM image collector.

The pending spec applies **once** (a restart under it, with a fresh failure streak) in the
container's first quiet moment: when its last pin is released, its last waiter leaves, a pipeline
ends, it comes up with nobody to serve, or at the next idle scan (every 15 s) as a backstop; a
quiet container switches rather than idle-stopping. A container that is **down** (stopped,
stopping, `crashed`, `backoff`, `start_failed`) holds nothing: it takes a new spec at once, when the
document arrives or the moment it goes down, and its waiters are served by the new spec. For a
**per-user** definition the new spec is the definition's at once, so a new instance starts on it;
an instance still on the old spec hash keeps serving its user while it holds the old spec (up and
not quiet), and is removed in its first quiet moment or once it is down, its waiters retrying on
a new instance of the new spec (`instance_stopping`). Without `apply` every changed spec acts as
before.

### 3.5 Admission

A container may start when the containers already holding or acquiring a Docker container stay
under `workload_docker_max_containers` (default 8) **and** its `memory_mb` fits the host's live
available memory minus `workload_docker_memory_reserve_mb` (default 1024) minus the limits of the
containers being pulled or created (their memory is not in the live reading yet). Without a memory
reading only the count applies. There is no eviction: a container that does not fit waits in
`starting` with reason `admission_wait`, re-checked every second, at most its startup timeout, then
ends in `start_failed`/`admission_wait` (a `pinned` or `force_running` one retries after the
backoff delay). Containers and VMs share the one count; a VM also needs `workload_vm_overhead_mb`
beyond its limit, its own and one for every VM held or pending, and the rootfs preparations in flight
count like a pending start ([§14.8](#148-resources-admission-stats-and-energy)).

### 3.6 Adoption

The first applied document starts an adoption sweep over the containers labelled `op.workload=1`
(and only those: unlabelled containers are never listed, so never touched). One whose id and spec
hash match the document and that is running is **adopted** as it is — an agent restart or upgrade
does not restart the containers. Every other labelled container is force-removed with its network.
A container with **volumes** is never adopted, whatever its hash: the restarted agent holds no
lease for it, so the sweep unpauses it (a snapshot may have paused it), stops it and removes it, and the next
start acquires the lease and opens the working copy again ([§13](#13-persistent-volumes)).
Nothing starts before the sweep finished; a failed sweep marks every container
`stopped`/`docker_not_usable` and retries every 5 s. On shutdown the agent stops its router and its
owner goroutine but **leaves the containers running** for the next agent to adopt.

A labelled container of a definition that now runs as a VM is not adopted either: the sweep removes it.
VMs are **never** adopted: the VM backend's own startup sweep stops every VM an earlier agent left
([§14.6](#146-stop-crash-agent-stop-and-the-startup-sweep)). The two sweeps run independently, each
gating only the starts on its own backend, so a VM entry without volumes never waits for Docker. An
entry **with volumes** waits until both are settled — a sweep that succeeded, or a backend that is absent
from the start — because a stale run of the same definition on the other backend (an isolation switched
across an agent restart) may still write its volume. A failed Docker adoption against a present daemon,
`docker_unreachable` included, is not settled: Docker's live-restore can keep such a container running.
Until it succeeds, VM entries with volumes read `stopped`/`docker_not_usable`; while the VM sweep fails
they read `stopped`/`vm_not_usable`. A stale container with volumes that can be neither stopped nor killed
fails no adoption: it holds only the VM entries with volumes back until a retry every 5 s stops it (a
container entry's own start sweeps its id); the agent logs it once at warning level, and on a host without
the VM backend nothing waits for it and nothing retries. A host that runs only VMs and has Docker installed
should therefore set `workload_allow_docker=false`. A Docker adoption attempt that takes longer than 2 minutes
holds the VM entries with volumes as `stopped`/`docker_not_usable` until it ends; it fails nothing else:
container entries wait for the adoption however long it takes (each stale container with volumes is
stopped with its grace, one after the other), as they did before VM isolation.

### 3.7 Status in the telemetry sample

The sample's `workload` block ([Workload Servers §5.4](workload-servers.md#54-the-sample-block))
gains `containers`, one entry per container of the applied document — `{id, state, reason, since,
restarts, exit_code, image_digest, docker_id, memory_bytes, cpu_nanos, sync?, lease_holder_server?,
isolation?, instances?, running_image?, switch_pending?}` (`isolation` is `"vm"` for an entry that runs in a VM and absent otherwise; for a
VM `docker_id` carries the VM instance id `vm-<random>`; `running_image` is the reference the running
instance was started from; `switch_pending` is `true` while a new spec waits under
`apply: "when_idle"`, or a per-user instance still runs the definition's old spec, and absent
otherwise, [§3.4](#34-lifecycle)) — and
`host_cpu_busy_nanos`, the host's cumulative busy CPU time (total minus idle and iowait). The CPU and
memory of running containers and the host's busy time are read every 10 s. A state change rings an
immediate sample. The gateway validates every entry on ingest and drops an invalid one alone (at most
256 entries; an id or reference over its length limit, an unknown state, a reason that is not a short
code, or non-printable text), logging the count once per server while it persists. The gateway does not
read `isolation` (it derives the effective isolation itself), so no value of it costs an entry. A malformed `sync` (not
`sync.<code>`) or `lease_holder_server` (not a short id token, or sent with a reason other than `volume_leased`)
loses only that field, and a `switch_pending` that is not a boolean reads as false.

## 4. The workload router and its transport

### 4.1 The agent's router

The agent serves one HTTP listener, the **workload router**, on the document's `router_port`
(rebinding when it changes, closing it when the port is `0`; it starts with the first applied
document). It routes
`/c/<container id>/<path…>` to the container's loopback address, or for a VM to the workload's port in
the guest over vsock (the backend's address `<vm id>.vsock:<port>`, dialled through the VM backend;
[§14.7](#147-networking)):

- Every request needs `Authorization: Bearer <router_token>`, compared in constant time; while the
  document carries no token every request is refused (`401`, code `router.unauthorized`).
- It calls `Ensure`, which starts the container when needed and blocks until it is ready, the
  container's own deadline passes, or the container is refused. It **never commits a response
  early**: no heartbeat, no synthetic `200`, no deadline of its own.
- The remainder of the path is forwarded byte-exact (escaping and query kept); the `Authorization`
  header is removed (for a container of `workload_type` `mcp` the gateway's per-server JWT, sent in
  `X-OP-MCP-Authorization`, takes its place; [§4.5](#45-mcp-containers-the-moved-jwt-and-per-user-instances))
  and the gateway's `X-Forwarded-*` headers are passed on untouched. Responses
  stream unbuffered and WebSocket and other `Upgrade` requests pass through; an upgraded connection
  pins the container for its whole life and is closed when the router stops or the token rotates.
- Its own answers carry the marker header **`X-OP-Router-Error: 1`** and a JSON body `{code,
  reason?}`: `404 container.not_found`, `503 container.unavailable` with `start_timeout`,
  `force_stopped`, `not_permitted`, `no_port`, `docker_not_usable`, `vm_not_usable`, `agent_offline` or
  `upstream_unreachable` (a VM entry refused for its isolation or a VM kind that is not usable answers
  `not_permitted`), `400 router.bad_path`, and for per-user instances `409 instance_env_required`,
  `503 container.unavailable` with `instance_limit` or `instance_stopping`, `400 router.bad_instance_env`,
  and for a `stdio` MCP container `400 router.upgrade_required`, `400 router.stdio_only` and
  `505 router.http1_required` ([§4.6](#46-stdio-mcp-containers-the-relay)). It drops **every `X-OP-*` header** of a container
  response, so a container cannot forge the marker.
- `ReadHeaderTimeout` 10 s, `IdleTimeout` 60 s between kept-alive requests, 64 KiB of headers, no
  read or write timeout.

### 4.2 The listener and its transport security

The bind host is `workload_router_bind` when set, else the mesh identity of the agent's leaf
certificate (its first IP SAN, else first DNS SAN), read at process start; without either it binds
all interfaces and logs a warning. The gateway never supplies the host. Once a leaf is loaded the
router serves **TLS** (1.2 or later, HTTP/1.1) to any peer; until then it serves plaintext **only**
when the local and remote addresses are both loopback or both inside the NetBird mesh prefix
`100.64.0.0/10`, and closes every other connection at once (the storage listener's rule). The leaf is
re-read at most once a minute, so a first leaf or a renewal is picked up within a minute without a
restart.

**The bind heals itself.** A failed bind — typically the mesh address is not up yet because the
agent started before NetBird, or the port is busy — is retried by the runtime on its own while the
applied document still wants the router: after 2 s, doubling to at most every 30 s, without waiting
for a new document (the agent applies a document only when it changed). A listener whose `Serve`
dies is dropped and retried the same way. The first failure of a streak is logged at Warn with the
retry interval, later ones at most every 10 minutes (Debug in between); the retry stops when the
document sets port `0`, a successful bind resets the backoff, and the next document with the same
host and port keeps the running listener. Until the bind succeeds every container of the server
answers `503 container.unavailable` with reason `agent_offline`. The listening state is not part of
the telemetry sample.

### 4.3 The gateway's side

`portal.ContainerRoute` dials the router like the storage listener: the server's NetBird IP when
NetBird is enabled for it, else its effective LAN address (or its domain). Whenever the gateway holds
a certificate row for the server (the leaf it issued) the target is **TLS**, verified for the
certificate's domain against the system roots plus the gateway's CA bundle. Without one the gateway
uses plaintext **only** to a mesh or loopback address; anything else is `503 container.unavailable`
with reason `agent_offline`, so the router token never crosses a LAN in clear. The transport reads no
proxy from the environment, speaks HTTP/1.1 only and has no response-header or overall timeout of its
own ([§5.4](#54-timers)).

**The first-leaf window.** When the gateway has issued a leaf the agent has not loaded yet (the first
minute after enrollment), the gateway dials TLS while the router still speaks plaintext: the handshake
fails and the request answers `503 container.unavailable`, reason `agent_offline` — it fails closed,
never falls back to plaintext.

### 4.4 The router port and the access policy

`PUT /api/portal/servers/{id}/workload-router` `{"port": N}` sets the port (`0` = the default 8790,
otherwise 1024 to 65535); the effective port — the default included — must not be a port the
server's access policy already opens for an application, its HTTPS proxy or the storage listener,
else `400 server.workload_router_port_invalid`. Enabling the `docker` kind
(`PUT …/workload-kinds`) checks the effective port the same way, with the same `400`; re-saving the
kinds while docker stays enabled does not (adding the role needs no check: dropping the role clears
the kinds).

The reverse direction holds too. While the router port is in use (the server has the `workload` role
and the `docker` kind enabled), an application create or update whose `port` or explicit non-zero
`proxy_listen_port` equals the effective router port is refused with
`409 application.port_workload_router`; an update checks only a port it changes, so an application
stored on the port before docker was enabled stays editable. An automatically assigned HTTPS proxy port
([Certificates & TLS §6](certificates-tls.md#6-the-agent-side-tls-terminating-reverse-proxy-cert_modeproxy)) skips the
in-use router port; one already assigned is kept. The storage listener's port is configured on the
agent (`storage_listen_port`), so the gateway cannot refuse it: when a document's router port equals
the port of a configured storage listener, the agent leaves the port to the storage listener, does
not bind the router (as with port `0`, no bind retries) and logs a warning naming both ports, at
most every 10 minutes, telling the operator to change the router port in the portal; the server's
containers then answer `503 container.unavailable`, reason `agent_offline`.

Setting the router port keeps the token, pushes the document and reconciles the policy.
`POST …/workload-router/rotate` replaces the token (`204`); the agent closes the upgraded sessions the old
token opened when it applies the new document, and until it has, its router refuses the gateway's
new token — the caller sees `503`/`agent_offline` and the gateway logs a warning. Both routes need
the workload right and the module. The server DTO's `workload` block carries the effective
`router_port`.

The NetBird access policy of the server opens the router port **only while** the server carries the
`workload` role, has the `docker` kind enabled **and** its agent declares `workload_docker`. While the
declaration is unknown in this process (after a gateway start, or after an unreadable sample) the port
is closed; the first sample that declares the feature reopens it
([Networking & Mesh](networking-mesh.md)). One exception avoids churn after a gateway restart: the
NetBird reconcile loop runs at once at start, before any agent has sent its first sample, so for
**10 minutes after the gateway process started** an unknown declaration **keeps** a router port the
server's existing policy already opens (role and docker still required). It never opens one; past
the grace an agent that never declared loses it on the next reconcile, and an agent known to lack
`workload_docker` loses it at once. Without NetBird the operator's firewall must let the gateway
reach the port.

### 4.5 MCP containers: the moved JWT and per-user instances

A container definition carries `workload_type` (`generic`, the default, or `mcp`), and for `mcp` also
`transport`, `per_user` and `max_instances`; all four are part of `spec_hash`
([MCP Gateway §16](mcp-gateway.md)). For a `per_user` definition the hash also covers its server's
credential declarations (each field's `name` and `env`, not its label or `required` flag), which are
not sent: a field added, removed or moved to another env name changes every instance's environment,
so the running instances are dropped. The router treats an `mcp` container differently in three ways:

- **The moved JWT.** Request header **`X-OP-MCP-Authorization`** is moved into `Authorization` for the
  container (the router token itself is still removed). For every other container the header is deleted
  and no `Authorization` is forwarded. The router asks the runtime for the container's `workload_type`
  on every request, so the answer follows the applied document.
  The JWT's keys reach a `jwt` container as `OP_GATEWAY_ISSUER`, `OP_GATEWAY_AUDIENCE`,
  `OP_GATEWAY_JWKS_URL` and `OP_GATEWAY_JWKS` in the entry's `env`, so a key rotation changes `spec_hash`
  ([MCP Gateway §14.4](mcp-gateway.md#144-the-per-server-jwt)).
- **Per-user instances.** A `per_user` definition runs no container of its own; each user gets an
  instance addressed `/c/<id>/u/<key>/<path…>`, with `<key>` 24 lower-case hex digits (any other key is
  `404 container.not_found`; the `/u/` form is recognised only for a **`per_user` `mcp`** container, so a
  generic container and a shared (`jwt` or `none`) MCP container keep every path, a `/u/…` one included). The instance is an ordinary runtime entry named `<id>-u-<key>`: its
  Docker container and network are `op-wl-<id>-u-<key>`, it is `on_demand` (never pinned, never
  `force_running`), it uses the definition's image, limits and timeouts per instance, and admission
  counts it like any container ([§3.5](#35-admission)). A request to the bare definition id of a
  `per_user` container is `404`.
- **The instance environment.** An instance is created only by a request that carries
  **`X-OP-Instance-Env`**, base64 of a JSON object `{name: value}` (names `[A-Za-z_][A-Za-z0-9_]*`, at
  most 128 characters; a value may hold no NUL or other control character except tab, newline and
  carriage return; the decoded document is at most 128 KiB; otherwise `400 router.bad_instance_env`).
  That holds the largest environment bounded credentials produce (ten values of 4096 bytes, about
  82 KiB even if every byte is escaped) beside the identity variables, and the router's 256 KiB budget
  for **all** headers together fits its base64 with room to spare: a header set over that budget is
  answered `431` by the HTTP server itself, without the router's marker.
  A request for an instance that does not exist and carries no header is answered `409
  instance_env_required`; the gateway then retries once with the header. An existing instance ignores
  the header entirely: a malformed one is refused only when the instance has to be created. The values
  become the instance's secrets: masked in its logs, never printed, **never forwarded to the container
  as a header, never logged, never written to the agent's disk cache** (they live in the runtime's
  memory only, and the instance table forgets them when the instance stops). A name the definition
  already sets in `env` or `secrets` keeps the definition's value: the header cannot override it.
  Concurrent first requests for one key create one instance.
- **Limit and lifecycle.** At `max_instances` (default 20) the least recently used **idle** instance
  (running, no in-flight request, no open connection, nobody waiting) is stopped to make room; with
  none idle the request is `503 container.unavailable` / `instance_limit`. An evicted instance counts
  toward `max_instances` until its container is removed, so the request that evicted it is answered
  `503` / `instance_stopping` too (retry), as is any request for an instance that is being stopped
  (an idle stop, an exit or crash, a failed start: answered at once, never queued behind the stop) and
  any request waiting on an instance whose definition's `spec_hash` changed. A
  definition under `force_stopped` (or `manual` without `force_running`) stops its running instances
  and refuses new ones with that reason; a document container whose id is shaped like an instance
  name (`<x>-u-<24 hex>`) is ignored. An instance that idles out, crashes or fails to
  start disappears; the next request meets "no instance" and brings the environment again. A change
  of the definition's `spec_hash`, or its removal, removes its instances. After an agent restart the
  adoption sweep removes leftover instance containers (they are not in the document).
- **Status.** The sample's container entry gains `instances`, `[{key, state, last_used}]` in key
  order, for a `per_user` container; a last-used time alone does not ring an immediate sample. The gateway counts the active ones (`pulling`, `starting`, `running`) into the DTO's `instances_running` ([§1.6](#16-the-effective-state)); the same list serves the per-session instances of an agent definition ([Agent Workloads](agent-workloads.md)).

### 4.6 Stdio MCP containers: the relay

An `mcp` container with `transport` **`stdio`** speaks MCP over its process's stdin and stdout and
serves no port ([MCP Gateway §16](mcp-gateway.md),
[ADR-170](../09-architecture-decisions.md#adr-170--the-agent-bridges-stdio-mcp-servers-as-a-raw-message-relay-one-relay-per-instance)).
The agent bridges it as a **raw message relay, not an MCP server**: it uses no MCP library and
parses nothing.

- **Opening.** The gateway sends `GET /c/<id>/stdio` (or `/c/<id>/u/<key>/stdio` for a per-user
  instance, created as in [§4.5](#45-mcp-containers-the-moved-jwt-and-per-user-instances)) with
  `Connection: Upgrade` and `Upgrade: op-mcp-stdio`. The router ensures the container (it starts
  without a port and is `running` as soon as Docker runs it: there is nothing to probe), attaches to
  it and answers **`101 Switching Protocols`**; from then on the connection carries bytes both ways,
  newline-delimited JSON-RPC by the endpoints' convention: what the gateway writes goes to stdin,
  what stdout produces comes back. A failed attach is still an ordinary answer (`503
  container.unavailable` / `upstream_unreachable`).
- **Refusals.** The relay path without that upgrade (another method, another or a missing
  `Upgrade` token, no `upgrade` in `Connection`) is `400 router.upgrade_required`; any other path of
  a stdio container is `400 router.stdio_only`. A relay request on a connection the router cannot
  take over (not HTTP/1.1) is `505 router.http1_required`. All three are answered before the
  container is started or restarted. For every other container `/stdio` is an ordinary path.
- **Docker.** The agent attaches with a hijacked `POST /containers/{id}/attach?stream=1&stdin=1&stdout=1&stderr=0`
  and demultiplexes the stdout frames. Closing an attach leaves the process's stdin open
  (`StdinOnce` false), so a later attach reaches the same process.
- **One relay per instance.** A new relay to the same container or instance closes the previous
  relay's connection and, when the process has been attached before (by an earlier relay, or
  because it was adopted after an agent restart), **restarts the container** (`POST
  /containers/{id}/restart`, 2 s grace) before it attaches, so a fresh `initialize` always meets a
  fresh process. The first relay to a freshly started container attaches without a restart. Most
  stdio images run node or python as PID 1 without a `SIGTERM` handler, so a reopen usually waits the
  full 2 s before the kill. A relay restart is not a crash: it does not count as a restart in the
  status, the exit monitor ignores the process's brief stop (including a reading dockerd took during
  the stop that arrives after the restart), and the container's log marks it with a `stopped` and a
  `started` event, so two processes' stderr can be told apart.
- **Lifetime.** A relay pins its container against the idle stop for its whole life, like any
  upgraded connection, and is closed when the router stops, the router token rotates or the
  container is stopped (force stop, spec change, removal). When the process's stdout ends on its
  own, the agent inspects the container at once: a process that **exited ends its instance** (a
  per-user instance disappears, and the next request brings the environment again and gets a new
  process; a shared stdio container takes the crash path, so the next request starts it after the
  backoff).
- **Logs: never stdout, neither in the log hub nor on disk.** Stdout is the JSON-RPC stream, with
  tool results and output derived from a per-user instance's credentials. The container runs with
  the log driver **`none`**, because any other driver (`json-file`, `journald`, …) would copy that
  stream to the host's disk for the container's life, whatever the agent asks for, and `json-file`
  does not even rotate by default. With no driver there is no `GET /logs` either, so the agent reads
  **stderr from its own attach** (`attach?stream=1&stdin=0&stdout=0&stderr=1`), separate from the
  relay's stdin/stdout attach (Docker allows several at once; the stderr attach neither writes stdin
  nor reads stdout). The first stderr attach is made between create and start, so nothing the process
  writes is missed. The attach ends when the process stops; the follower re-attaches at once, and an
  attach to a stopped container waits for its next start, so a relay restart's new process is
  followed from its start. A crashed or idled container gets a new container and a new pre-start
  attach. After an agent restart the adopted container is attached anew: what it wrote while no
  agent was attached is gone (there is no log to replay). Any stdout frame that still arrives is
  dropped. Stderr is logged and masked as for any container ([§6](#6-logs)); `docker logs` shows
  nothing for a stdio container.

## 5. The container URL

### 5.1 Authentication and the grant

`/containers/<slug>/<path…>` is served on the public listener, dispatched before the mux would clean
`//`, `.` or `..` out of the path (the remainder is forwarded verbatim; the slug is validated, so
nothing escapes `/containers/<slug>`). In order:

1. A slug that is not 2 to 63 characters of `[a-z0-9-]` is `404 container.not_found`.
2. **Bearer only**: an API token with `gateway:use` (users) or `llm:invoke` (services), read from
   `Authorization`. No portal session cookie, no internal loopback pair: a container must never run
   script under the portal origin with the user's session. `401 auth.invalid_token`,
   `403 auth.insufficient_scope`.
3. The module guard (`409 workload.module_disabled`).
4. **The grant** (`portal.ContainerAccess`): the principal manages the container's server on the
   workload side (`authorizeWorkloadServer`, owners included), **or** is provisioned into a resource
   group the container is linked into (`provisionedRGsForPrincipal`: a user directly or through a
   group it is a member of, a service only directly). **System scope gets no bypass**: the scope is
   stripped before the check. An unknown slug and a refused grant are the same
   `404 container.not_found`; a store error is a `500` and never grants.
5. The runnable checks (`portal.ContainerRoute`, [§5.2](#52-unavailable-answers)).

A long response or a WebSocket session **re-checks every 60 s**: the caller's credential must still
resolve, without side effects (`RecheckBearer`, which writes no last-used time), to the same token with
a container scope, the module must be on and the grant must still hold for the same container. Any
failure ends the session, a store error included (logged as `grant_check_failed`); the client simply
reconnects.

### 5.2 Unavailable answers

| Status, code | Reason | Cause |
|---|---|---|
| `503 container.unavailable` | `no_port` | The definition has no port |
| | `docker_not_usable` | The server lost the role or the `docker` kind, the agent does not declare `workload_docker`, or it reports Docker as not usable; for a definition whose effective isolation is `vm`, also the lost role and an agent that does not declare `workload_vm` |
| | `vm_not_enabled` | The effective isolation is `vm` and the server has no enabled `vm` kind ([§14.1](#141-the-isolation-setting-and-the-effective-isolation)) |
| | `vm_not_usable` | The effective isolation is `vm` and the agent reports QEMU as not usable |
| | `vm_required` | A `container` definition on an agent that refuses containers (`workload_require_vm`) |
| | `agent_offline` | The agent is not active or its declaration not known; no router token yet; no secure path to the router ([§4.3](#43-the-gateways-side)); the router is unreachable; or the router refused the gateway's token |
| | `not_permitted` | The agent refused the container (its image policy) |
| | `force_stopped` | An administrator stopped it (or the agent answers it for a `manual` container without `force_running`) |
| | `start_timeout` | The start did not become ready in time, or the gateway's header budget ran out |
| | `upstream_unreachable` and other agent reasons | Passed through from the router when the reason is a plain identifier |
| `404 container.not_found` | — | Also when the router does not know the container (the agent has not applied the document yet) |
| `400 container.bad_path` | — | The router could not unescape the path |
| `408 container.request_body_stalled` | — | The request body stopped arriving for the idle timeout before the container answered |
| `502 container.router_error` | — | The router answered with anything else marked as its own |

The body is the gateway's error envelope with an extra `error.reason`. Every other agent state
(`stopped`, `crashed`, `backoff`, …) is left to the router, which starts an `on_demand` container or
answers itself. A router answer is recognised only by its marker and re-wrapped; only known codes are
kept, and the marker never reaches the caller.

### 5.3 Headers

**Towards the container** the gateway removes `Authorization`, `Cookie`, `Proxy-Authorization` and every
`X-OP-*` header, sets `Authorization: Bearer <router_token>` for the router (which removes it again),
and sets:

- `X-Forwarded-Prefix: /containers/<slug>`, `X-Forwarded-Host` (the request's host) and
  `X-Forwarded-Proto` (from the edge's forwarded scheme, else the connection);
- `X-Forwarded-For`: the incoming `X-Forwarded-For` values joined, with the gateway's peer address
  appended. Behind the bundled nginx the edge appends the real client address
  (`$proxy_add_x_forwarded_for`), so the **leftmost entries are whatever the client sent and are
  client-controlled**; only the entries appended by the edge and the gateway are trustworthy. A
  container that keys anything on the client address must read it from the right. The `container
  access` line records no client address ([§5.5](#55-accounting-and-the-access-log)); the generic debug-level `http request` line that the gateway writes for every request (and that feeds the portal Logs view while the level is debug) records the decoded path, including the container path remainder (never the query string), and `remote_addr`, the peer address of the connection (the edge behind nginx).

**Towards the caller** the gateway drops the origin-scoped headers `Set-Cookie`, `Clear-Site-Data`,
`Strict-Transport-Security` and `Service-Worker-Allowed` (they act on the whole gateway origin, where
the portal session lives) and every `X-OP-*` header, adds `X-Content-Type-Options: nosniff`, and adds
`Content-Security-Policy: sandbox` **unless the container sent a CSP of its own**. Any
container-supplied `Content-Security-Policy` header replaces the gateway's sandbox policy for that
response entirely: the gateway does not merge or check it, so a container that sends a permissive CSP
serves unsandboxed content under the gateway origin. Interim `1xx` responses (`103 Early Hints`) are
relayed by the reverse proxies without this filtering at either hop.

When an answer goes out before the request body was read to its end, the response carries
`Connection: close`, so the unread rest is never parsed as the next request.

### 5.4 Timers

The main listener's 30 s read and write deadlines are lifted for this path; the container path has
its own model, and the model path's stream idle watchdog never applies:

- While a **request body** uploads, the idle timeout applies to it (a stalled upload is
  `408 container.request_body_stalled`).
- Once the body is complete (at once without one) the **response headers** must arrive within
  `startup_timeout_seconds` + 600 s (else `503`, reason `start_timeout`). A slow upload therefore never
  counts as a slow start.
- After the headers there is **no total deadline**, only the **idle timeout**: no byte in either
  direction for `workload_container_idle_timeout_seconds` (system setting, default 1800, 60 to 86400,
  [config](../reference/config-env.md#workload-module-system-setting-no-env-var-form)), and the 60 s
  re-check ([§5.1](#51-authentication-and-the-grant)).

The agent's container idle timeout (`idle_timeout_seconds`, [§3.4](#34-lifecycle)) is a different
thing: when the agent stops an unused container, not when the gateway closes a quiet connection.

### 5.5 Accounting and the access log

Container traffic writes **no `usage_events` row**, takes **no principal limit** (rate, quota,
budget) and is **never captured**. Each HTTP request, and each WebSocket session as a whole, writes
one structured `container access` log line: `principal_id`, `principal_kind` (`user` or `service`),
`token_id`, `container_id`, `method`, `status` (`101` for an upgraded session), `bytes_in`,
`bytes_out` and `duration_ms` — never the path remainder, the query string, a header value or a body,
and no client address. Separately, the generic debug-level `http request` line that the gateway writes for every request (and that feeds the portal Logs view while the level is debug) records the decoded path, including the container path remainder (never the query string), and `remote_addr`, the peer address of the connection (the edge behind nginx).

### 5.6 The edge

The bundled nginx (`gateway/deploy/nginx/locations.conf` and the Kubernetes config map) has a
`location ^~ /containers/` that is a WebSocket location and an upload location at once: upgrade
headers, `proxy_buffering off` and `proxy_request_buffering off` (server-sent events and uploads
stream both ways), no body size cap, and 86400 s body, read and send timeouts, so the gateway's own
idle timeout and re-check are the limits. It blanks the internal `X-OP-*` request headers like the
other locations.

## 6. Logs

`GET /api/portal/workload-containers/{id}/logs` streams a container's output over server-sent events
for whoever may manage the container (`404` otherwise, before any stream byte): a `status` event
(`streaming`, `unsupported` — the agent does not declare `workload_docker` — or `offline`), then a `log`
event per agent flush, the retained scrollback first, then live output, and a comment ping every
25 s. It is the runtime-log relay keyed (server, container): subscribing is what makes the agent
stream (`workload_log_config` `{"container_ids": […], "epochs": {id: n}}`, always the full watch set),
the last viewer leaving stops it, and at most 64 containers of one server can be watched at once
(`503 container.logs_too_many`).

The agent follows each running container's log (for a `stdio` MCP container stderr only, from an attach,
because it runs with the log driver `none` so that its stdout, the relayed JSON-RPC stream, never reaches
the hub or the disk, [§4.6](#46-stdio-mcp-containers-the-relay)) and keeps a byte-bounded ring of 256 KiB per container
(whether or not anyone watches) and a 64 KiB live queue per watched container, and sends
`workload_log` frames `{container_id, scrollback, more, entries: [{at, stream, text, event?,
exit_code?}]}`. `stream` is `stdout`, `stderr` or `event`; events are the closed set `started`,
`exited` (with `exit_code` when the agent could read one; without it the portal shows "exited"
with no code, never code 0), `stopped` and `dropped` (a typed byte count, never free text). Every
write is **masked first**: each secret value of at least 8 bytes becomes `${secret:NAME}`, the registry
credential `${registry_auth}` and its password `${registry_password}`, including a value split across
two writes (encoded forms are not detected: the guard is against a container echoing its environment,
not data-loss prevention). The gateway clamps each text to 64 KiB, relays only, and never stores or logs
container output.

## 7. Energy

### 7.1 Per-minute CPU buckets

`workload_container_energy` holds one bucket per container and **UTC minute**: `cpu_seconds` (the
container's CPU time), `host_busy_seconds` (the host's busy CPU time over the same intervals), the
priced `energy_wh` and `energy_marginal_wh`, and `energy_source` (`''` = not priced yet,
`measured`, `estimated`, `unpriced`). The container and server names are copied at the first write
and the table has **no foreign key**, so the history survives a deleted definition or server.

The gateway's accumulator (`workloadCPUAccumulator`, in memory) turns each sample's cumulative
`cpu_nanos` and `host_cpu_busy_nanos` into deltas, on the sample's own clock like the power telemetry
it is priced from. A delta needs the same Docker id, a counter that did not go backwards and a gap of
at most 5 minutes; a container delta counts only where the host's busy time is known over the same
span, and a delta spanning minutes is split by time. An idle running container still records the
host's busy time with zero CPU time, so its share is 0 and no energy is charged to it. Deltas are **summed in memory per (container, minute)** and written once the
minute has passed (from the next sample, or from the reconciler tick for a server that stopped
reporting): one write per container and minute. A failed write is kept for retry (at most 24 h of
minutes per server) with a warning at most once a minute. An add to an already priced bucket reopens it
for pricing.

### 7.2 Pricing

The energy reconciler ([Telemetry §8.4.4](telemetry-usage-observability.md#844-energy-attribution))
prices container buckets **before** the AI events of the same pass, with the same settle delay and the
168 h backfill window. `share = cpu_seconds / host_busy_seconds`, clamped to [0, 1]. Then:

- **measured**: share × ∫ PUE × the host's CPU package watts over the minute, or, when not every
  covering sample has those, the system watts (one basis per bucket, never mixed), when the samples
  cover the minute by the Tier 1 rule;
- **estimated**: share × `EstimatedWatts` × PUE × 1 minute;
- otherwise **unpriced** at 0 Wh.

The marginal figure is on the AI engine's basis: share × ∫ max(0, PUE-scaled whole-server power −
idle draw) for measured, share × max(0, `EstimatedWatts` × PUE − idle draw) for estimated, clamped to
the total. The walk over the unpriced buckets is in (minute, container id) order on a partial index
that holds only unpriced rows, at most two pages of 500 per pass, resuming where the last pass stopped.
A bucket no tier can price keeps its empty source inside the window, so it is priced if telemetry or an
`EstimatedWatts` arrives later, and is stamped `unpriced` once the window has passed; a bucket of a
deleted server is stamped `unpriced` at once.

### 7.3 AI energy excludes container energy

On a host with containers the AI reconciler keeps the AI share and the containers' energy disjoint;
on every other host it is **unchanged**:

- **Waiting.** While the accumulator holds activity for the host, an AI event waits until its window's
  end, rounded up to the minute, plus the settle delay plus one minute has passed, so the overlapping
  buckets are written and priced first. It then reads the host's buckets from start − 2 s to end + 2 s
  (every minute a sample of the window falls into). While one of them is not priced yet **but could be**
  (the server has an `EstimatedWatts`, or telemetry covers that bucket's minute) the event waits for it;
  one nothing can price is not waited for and subtracts nothing. These checks run on every host, so
  buckets written before a gateway restart still count.
- **Subtracting** only priced buckets (`measured`, `estimated`): each sample's `SystemPowerW` and
  `CPUPowerW` are lowered by the containers' average raw watts in that sample's minute
  (`energy_wh × 60 / PUE`, floored at 0; GPU readings are kept, unless the whole-server reading drops
  to 0, in which case the copy's CPU and GPU readings are zeroed too so the sample stays at 0 W on the
  whole-server basis); Tier 2's `EstimatedWatts` is lowered by
  the containers' time-weighted share of it; and the idle draw is lowered by the idle part the buckets
  already carry (`(energy_wh − energy_marginal_wh) × 60`, time-weighted), so AI marginal plus container
  marginal is the host's marginal. Tier 3 (per token) is untouched. The tier is still judged on the raw
  inputs, so a host the containers used up entirely is priced by its tier at 0 Wh, never by a lower one.
  RPC cluster member parts get the same treatment per member host.
- **Known limits.** The buckets are turned back into raw watts with the server's current PUE, so a PUE
  changed between pricing a bucket and pricing the AI event skews the subtraction slightly.

### 7.4 The read API

`GET /api/portal/workload-containers/{id}/energy?days=N` (N 1 to 90, default 30; anything else is
`400 container.days_invalid`) answers `{days: [{date, energy_wh, energy_marginal_wh, cost_eur,
source}], last_24h_wh, last_30d_wh, last_24h_cost_eur, last_30d_cost_eur}`. `days` lists only the UTC
days with buckets in the last N days, oldest first; `source` is the weakest of the day (a bucket not
priced yet counts as `unpriced`). The 24 h and 30 d sums are rolling windows whatever N is. Costs are
computed **at request time** from each day's server (the server its buckets name): Wh / 1000 × that
server's `price_per_kwh`, else the system default, else 0; a day on which the container moved between
servers is costed at one of the two. The container right gates it like every other container read.

## 8. API

| Route | Method | Gate | Effect |
|---|---|---|---|
| `/api/portal/workload-containers` | GET | `gateway:use` + module | The definitions on servers the caller manages on the workload side (system: all), as DTOs ([§1.6](#16-the-effective-state)) |
| `/api/portal/workload-containers` | POST | `gateway:use` + module + workload right on `server_id` | Creates a definition ([§1.1](#11-the-container-definition)); `201` with the DTO |
| `/api/portal/workload-containers/{id}` | GET, PUT, DELETE | `gateway:use` + module + container right | Reads, replaces (the slug, admin state and secrets are kept; `registry_auth` `null` keeps it) or deletes (`204`, secrets and links go with it; energy history stays) |
| `/api/portal/workload-containers/{id}/secrets` | PUT | as above | `{set, clear}` ([§1.3](#13-secrets-and-the-registry-credential)); answers the DTO |
| `/api/portal/workload-containers/{id}/resource-groups` | PUT | as above + group right per change | `{resource_group_ids}` ([§1.5](#15-resource-group-links)) |
| `/api/portal/workload-containers/{id}/start`, `/stop`, `/reset` | POST | as above | Sets the admin state ([§1.4](#14-the-admin-actions)) |
| `/api/portal/workload-containers/{id}/logs` | GET (SSE) | as above | The log stream ([§6](#6-logs)) |
| `/api/portal/workload-containers/{id}/energy` | GET | as above | `?days=N` ([§7.4](#74-the-read-api)) |
| `/api/portal/resource-groups/{id}/containers` | PUT | `gateway:use` + module + group right (+ workload right to add) | `{container_ids}` ([§1.5](#15-resource-group-links)); answers the group DTO |
| `/api/portal/resource-groups/{id}/container-candidates` | GET | `gateway:use` + module + group right | `{data: [DTO]}` |
| `/api/portal/servers/{id}/workload-router` | PUT | `gateway:use` + module + workload right | `{port}` ([§4.4](#44-the-router-port-and-the-access-policy)); answers the server DTO |
| `/api/portal/servers/{id}/workload-router/rotate` | POST | as above | Rotates the router token; `204` |
| `/api/portal/servers/{id}/workload-isolation` | PUT | as above | `{isolation: "container" \| "vm"}`, the server's isolation policy ([Workload Servers §4.1](workload-servers.md#41-the-isolation-policy)); anything else `400 workload.isolation_invalid`; answers the server DTO |
| `/api/system/settings` | GET, PUT | `system` | `workload_container_idle_timeout_seconds` (60 to 86400, else `400 system.workload_container_idle_timeout_invalid`) |
| `/api/agent/v1/workload-config` | GET | agent token | The workload document ([§2](#2-the-workload-document-and-its-delivery)) |
| `/containers/<slug>/<path…>` | any | bearer `gateway:use` or `llm:invoke` + module + grant | The container proxy ([§5](#5-the-container-url)) |

WebSocket frames on `/api/agent/v1/stream`: `workload_config` and `workload_log_config` (gateway →
agent), `workload_log` (agent → gateway). The reference rows are in
[API surface](../reference/api-surface.md) and [openapi.yaml](../reference/openapi.yaml).

## 9. Portal

- A view **Workload containers** (shown while the module is on) lists the definitions with state,
  image (short digest), server and URL (the public gateway URL, else the page's origin, plus
  `/containers/<slug>/`, with a copy button), and the row actions start, stop, reset, logs, edit and
  delete.
- The editor (and the agent template editor) offers the managed workload servers with the Docker or the
  VM kind enabled, so a Docker-free VM host can carry definitions.
- The editor has the definition's fields, write-only secret rows (a stored row shows only its name;
  typing a value replaces it, a toggle clears it; duplicate names are blocked), a registry username and
  password that must be given together, the container's resource groups, and its energy (last 24 h and
  30 days and per-day rows with their source).
- The **Workload kinds** editor of a server with Docker or VM enabled shows the router port (its own save
  button) and the token rotation behind a confirmation, and the **isolation policy** (`container` or
  `vm only`) with a warning when the policy and the agent's `workload_require_vm` disagree. A policy change
  asks first and states its effect (the workloads whose effective isolation changes are recreated, the
  sessions of the affected agent templates end); for `vm only` it also warns while the server's VM kind
  is off or not `usable` (the agent lacks `workload_vm`, is offline, does not allow QEMU, or the host check
  failed), because every workload would stop.
- The editor has an **isolation** select (container or VM); on a server whose policy is `vm only` it is
  locked to VM with a hint. A definition that runs in a VM shows its vCPU count (from `cpu_millis`,
  [§14.8](#148-resources-admission-stats-and-energy)), and the list marks it with a **VM** badge.
- A resource group's view has a **Containers** panel that edits the links from the group side; it is
  hidden while the module is off.
- The editor has a **volumes** list (name, mount path, pause, pre-snapshot command, interval) that mirrors the
  backend rules (name, absolute clean path, no nesting, no duplicates, interval 10 to 86400, a non-empty first
  pre-snapshot argument, at most 16) and is hidden for an agent definition; volumes are omitted from the request
  when there were none and none are set, and an empty list removes them.
- System settings has the container idle timeout. The file-areas table there has, for a workload volume area only,
  the actions **snapshots**, **restore** (in place, or into a new volume, with a confirmation that says which) and
  **break lease**, and shows the mark states, `restored` included.
- The container log is the runtime log dialog fed by the SSE stream; secrets arrive already masked.
- Every string exists in German and English together.

## 10. Operator notes

1. Do the steps of [Workload Servers §9](workload-servers.md#9-operator-notes): the module, the role,
   `workload_allow_docker` on the host and the `docker` kind in the portal.
2. List the image repositories the gateway may run in `workload_docker_allowed_images` (or set
   `workload_docker_allow_gateway_images` to let the gateway choose), restart the agent, and define the
   containers with digest-pinned images.
3. Let the gateway reach the router port (8790 by default): NetBird opens it by itself; otherwise open it
   in the host firewall. Give callers access by managing the server or by linking the container into a
   resource group they are provisioned into.

- **The `docker` group is root-equivalent.** Anyone who can talk to the daemon socket can start a
  privileged container and own the host. The agent's own hard refusals bind only the agent; they do not
  make membership safe. Prefer a **rootless Docker or Podman** daemon run as the agent user and point
  `workload_docker_socket` at its socket.
- **Rootless and cgroup v2.** The memory and PIDs limits are mandatory; a CPU limit is set only when
  `cpu_millis` is, and then a daemon warning about it fails the start too. A rootless daemon can enforce
  them only on cgroup v2 with the controllers delegated to the user (systemd's `Delegate=` for
  `memory pids cpu`); without that the daemon warns and the start fails with `limits_unsupported`.
- **Secrets are visible to the docker group.** Secret values reach the container as environment
  variables, so `docker inspect` shows them to anyone with daemon access, and the container sees them.
  They are sealed in the gateway's store and the agent's cache and masked in logs, but not hidden on the
  host itself.
- **Image garbage collection.** The agent removes an image it pulled once no current spec and no held
  container uses it; images it did not pull (and their layers) are never touched, and nothing prunes
  build caches or dangling layers. Watch the disk of the Docker root.
- The containers run on per-container bridge networks with outbound network access as the daemon
  allows; nothing restricts egress.

| Portal state or reason | Meaning and remedy |
|---|---|
| `docker_not_enabled` | Enable the `docker` kind of the server |
| `agent_unsupported` | The agent is older than 0.36.0; update it |
| `docker_not_usable` | The host's Docker kind is not allowed or not available ([Workload Servers §9](workload-servers.md#9-operator-notes)), or the adoption sweep failed |
| `docker_not_usable` / `docker_api_unsupported` | The Docker Engine's API ends below 1.41 (an engine older than Docker 20.10), or reports a minimum above its own maximum. An agent older than 0.42.1 also refuses an engine whose minimum API is above 1.41 (Docker 29 and later); update the agent. Once the kind probe agrees (within its 5-minute cadence) the portal shows `docker_not_usable` with this reason, as for every unavailable kind; in the window before, the agent's own state shows: `stopped` / `docker_api_unsupported` |
| URL answers `503` / `agent_offline`, agent log warns that the router port is the storage listener's port | Change the server's workload router port in the portal |
| `not_permitted` / `image_not_allowed` | The repository is not in `workload_docker_allowed_images` |
| `not_permitted` / `image_digest_required` | The image carries no digest |
| `not_permitted` / `unsupported_os` | Windows hosts run no containers |
| `not_permitted` / `image_ref_invalid` | The image names the reserved host `op-images.invalid` but is not exactly `op-images.invalid/<name>@sha256:<64 hex>` (another spelling of the host, a tag, a malformed digest); pin the catalog's `reference` ([Workload Images §1](workload-images.md#1-the-reference-form)) |
| `backoff` / `image_not_delivered` | A storage-delivered image the server's agent does not hold (never rolled out there, still importing, or removed from Docker by hand); roll the version out to the server from the Workload images view ([Workload Images §8](workload-images.md#8-rollout-to-workload-servers)) |
| `vm_not_enabled` | The definition runs as a VM but the server has no enabled `vm` kind; enable it, or set the definition's isolation to container on a server that allows containers |
| `vm_not_usable` | The host's VM kind is not allowed or not available: the reason names the missing prerequisite ([Workload Servers §9](workload-servers.md#9-operator-notes)); as the agent's state, the VM startup sweep failed and the entry has volumes |
| `vm_required` | A container definition on a host whose agent sets `workload_require_vm`; set the definition's isolation to VM, or the server's policy to `vm only` (the portal warns while the policy and the agent's key disagree) |
| `agent_unsupported` (VM definition) | The agent is older than 0.42.0, or does not declare `workload_vm`; update it |
| `backoff` / `rootfs_prepare_failed`, `image_pull_failed`, `image_digest_required`, `guest_mismatch` and the other VM reasons | See [§14.11](#1411-reason-codes) |
| `starting` / `admission_wait` | Over `workload_docker_max_containers`, or not enough free memory after the reserve |
| `backoff` / `limits_unsupported` | The daemon cannot enforce the limits (cgroup v2 delegation) |
| `backoff` / `image_pull_failed` | The pull failed: the digest, the registry, or the registry credential |
| `crashed` / `oom_killed` | The container exceeded `memory_mb` |
| `stopping` with "final push of a volume is failing" | A volume's final push keeps failing (storage quota, a file too large or unreadable, local I/O); the agent log names the code. It is retried until the area grace (1 h) |
| `backoff` / `volume_leased`, "volume held by <server>, final push pending" | That server (usually the old server of a moved container) still holds the volume's lease for its pending final push; wait, or break the lease in the area table, which gives up that push |
| `backoff` / `volume_leased`, "volume held by an admin restore" | An admin restore of the volume holds the lease ([File Areas §19](file-areas.md#19-restore-lease-break-and-moving-a-container)); wait until it ends. Do not break this lease: that fences the restore |
| `backoff` / `volume_leased`, "volume held by another server" or "volume held by <id>" | A server the caller may not see, or a holder the gateway does not know (only a system admin sees its id); a system admin checks the volume's lease in the area table before breaking it |
| URL answers `503` / `agent_offline` right after enrollment | The first-leaf window ([§4.3](#43-the-gateways-side)); it closes within a minute |

## 11. Failure and restart behaviour

- **Gateway restart:** definitions, links, the router port and token and the energy history are stored.
  Until each agent's first readable sample its document is held (`503`), its router port is closed in
  the access policy and its containers read `agent_offline`; the agent keeps running what it has. The
  accumulator's unwritten minutes are lost: the open minute of each running container, plus any
  minutes still pending retry (kept up to 24 h) if writes were failing; and the
  first reading of every counter starts a new series.
- **Agent restart or upgrade:** the cached document is applied at once and the adoption sweep keeps the
  matching running containers; nothing restarts but the containers with volumes, which are stopped and started
  again under a new lease. **VMs do restart:** the agent stops them on its own stop, and the startup
  sweep stops whatever an earlier agent left ([§14.6](#146-stop-crash-agent-stop-and-the-startup-sweep)).
- **Agent offline:** the containers keep running on the host; the container URL answers `503`
  `agent_offline`; the energy of the time it did not report is not attributed.
- **Docker daemon down:** starts fail with `docker_unreachable` and the containers back off; a failed
  adoption sweep retries every 5 s.
- **A document that cannot be derived** (a store error, a secret that does not open): the gateway serves
  `500` and pushes nothing, and the agent keeps the last document it applied.
- **Token rotation:** until the agent applied the new document its router refuses the gateway, which
  answers `503` `agent_offline`; the old token's upgraded sessions are closed when it is applied.
- **Module off:** the portal hides the views, the container API and the container URL answer `409`,
  open sessions end at the next re-check, and the containers keep running; nothing is deleted.
- **Role or `docker` kind removed:** the document empties, the agent stops and removes the containers
  and the router refuses every request; the definitions stay (`server_missing_role` or
  `docker_not_enabled`) and come back with the role or kind. Removing the `vm` kind drops the VM entries
  the same way (`vm_not_enabled`); the container entries stay while `docker` is enabled.
- **Isolation switched** (a definition's setting or the server's policy): the entry's spec hash changes,
  so the agent stops the old run and starts the new one on the other backend.
- **Definition or server deleted:** the agent stops and removes the container; its secrets and links are
  deleted with it and the energy history stays.

## 12. Workload type `agent`

A definition of `workload_type` **`agent`** runs an AI agent for [agent workloads](agent-workloads.md)
([ADR-178](../09-architecture-decisions.md#adr-178--every-session-gets-its-own-instance-instance-stop-is-a-router-operation-and-energy-is-kept-per-instance)).
It is created through an agent template (`POST /api/portal/agents`), which carries the definition's fields and
the template settings, and is otherwise managed like any definition on its server.

- **Shape.** Always `on_demand`, no port (`container.agent_mode_invalid`, 400, for any other mode or a port),
  stdio only, log driver `none`, and always per-instance: the agent's normalisation sets stdio, per-user
  and no port, whatever the document says. The definition's idle timeout follows the template's.
- **Instances.** One instance per session at `/c/<id>/u/<key>/stdio`, where the key is the per-user key hash
  with `session:<session id>` in the credentials-version position
  ([§4.5](#45-mcp-containers-the-moved-jwt-and-per-user-instances)). The instance is created on demand from
  `X-OP-Instance-Env` (`409 instance_env_required` first) and carries the gateway-owned environment
  (`OP_GATEWAY_URL`, `OP_RUN_TOKEN`, `OP_GIT_URL`, `OP_GIT_REF`, `OP_SESSION_ID`, `INITIAL_AGENT_MODE`,
  `CODEX_CONFIG`) plus released vault entries. `OP_*` names are reserved on an agent definition.
- **Instance stop.** `DELETE /c/<id>/u/<key>` on the router stops and removes one instance and answers `204`
  once it is gone (`404` with reason `instance_not_found` for an unknown one, `405` for other methods). A new
  relay to a live instance restarts its process in place.
- **Boot id.** The router sets `X-OP-Agent-Boot-Id` on **every** response it writes (errors, the `101` of the
  stdio upgrade, `last-stderr` and `mask` included; a proxied MCP response carries it too). The id is 32 lowercase
  hex characters, drawn per ServerAgent process and kept in memory only, so a restart changes it. Feature
  `router_boot_id` (0.39.0).
- **Retained stderr tail.** When an instance is removed the runtime keeps its last 4 KiB of masked stderr for 60 s
  (at most 256 tails, the oldest dropped first), cut on a rune boundary. It is taken after the instance's log
  follower drained, so the last lines are in; a removal whose drain is pending makes a reader wait for it, at
  most 1 s, and then answer from the ring as it is. A re-created instance key gets a fresh ring: the old
  generation's tail is retained at once and its pending drain is superseded.
- **`GET /c/<id>/u/<key>/last-stderr`** (agent containers only; an MCP container's path is proxied as before)
  answers `200 {"text", "truncated", "live"}`: `live: true` when the text comes from the running instance's
  ring, `false` for a retained tail (or the ring of an instance still draining). `404 container.not_found` with
  reason `instance_not_found` when there is neither, `405` with `Allow: GET` for another method. It never creates
  an instance. Feature `instance_last_stderr` (0.39.0).
- **`POST /c/<id>/u/<key>/mask`** (agent containers only) takes `{"values":[{"name","value"}]}` (at most 64 KiB and
  32 values; a name must match `^[a-z][a-z0-9_-]{0,63}$`, since it becomes the placeholder
  `${secret:vault:<name>}`) and answers `200 {"masked": n}`, the number of the pushed values that are masked now
  (distinct and at least 8 bytes). `400 invalid_mask_request` for a malformed body, too many values or a bad
  name, `400 mask_limit` when the masker would hold more than 256 pairs (start-time secrets included, counted
  after dedupe; nothing changes), `404 instance_not_found` for an instance with no live log (unknown, removed,
  or removed with its ring kept only for a pending drain), `405` with `Allow: POST`. A new masker is built from
  the old pairs plus the new ones and set on the instance's log and on every follower still running on it, each
  merged from its own pairs, so output written after the swap is masked. A value split across the swap may be
  emitted unmasked, and a value under 8 bytes is accepted but cannot be masked, as at start. Feature
  `instance_mask` (0.39.0).
- **Provisioning.** An agent definition is provisioned only through its template: adding it to a resource group
  directly is `400 container.agent_not_linkable`, and an update that turns a linked definition into type
  `agent` is refused the same way. It has no container URL.
- **Support.** The server's agent must declare `workload_agent` (0.38.0); otherwise the template's effective
  state is `agent_unsupported` with the reason `agents.agent_unsupported`.
- **Isolation.** The template carries the definition's `isolation` (empty is `container` on create, kept on
  update) and reports `effective_isolation`; on a server whose policy is `vm only` the sessions run in VMs
  whatever the template says ([§14.1](#141-the-isolation-setting-and-the-effective-isolation)). A change of
  a template's isolation or of its server's policy that changes the effective isolation changes the spec
  hash, so the agent definition's running sessions are dropped like on any other spec change.
- **Energy.** The sample's instance entries carry cumulative `cpu_nanos` and `memory_bytes`. The accumulator
  keeps a series per instance (a restart shows as a counter that went backwards and starts a new series), the
  buckets of [§7.1](#71-per-minute-cpu-buckets) gain an `instance_key` (empty for the container itself) and the
  container's energy totals include its instances. An agent or per-user parent runs no container of its own, so
  its instances are the series and are counted exactly once.

## 13. Persistent volumes

A definition can declare **volumes**: directories of the container that survive a stop, a restart, a recreate
and a move to another workload server (#509). Each volume is an **exclusive file area** on a storage server
([File Areas §18](file-areas.md#18-workload-volumes) has the model, the lease and the snapshot cycle; this
section is the definition, its validation and the document). The ServerAgent keeps a plaintext working copy on its
own disk, bind-mounts it into the container and snapshots it; it follows the mount policy of
[ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)
and the lease of [ADR-188](../09-architecture-decisions.md#adr-188--an-exclusive-area-has-one-writer-a-lease-with-a-fencing-epoch-and-snapshot-marks).

**The definition.** `workload_containers.volumes` ([migration 168](../reference/data-model.md#4-migration-history-177-migrations),
`text not null default '[]'`) holds a JSON array; the create and update bodies carry `volumes`
(`routing.WorkloadVolume`):

| Field | Rule |
|---|---|
| `name` | `^[a-z0-9][a-z0-9_-]{0,62}$`, unique in the container; it is the area's scope reference |
| `mount_path` | absolute, clean (no `.`, `..`, trailing `/`), not `/`, not `/proc`, `/sys` or `/dev` or below them, at most 1024 bytes; no volume nests inside another |
| `pause` | default **true**: the container is `docker pause`d around each snapshot; `false` takes `torn` marks |
| `pre_snapshot` | an argv array run in the container before each snapshot (flush a database); at most 64 arguments and 16 KiB together, no control characters but tab and newline; none by default |
| `sync_interval_seconds` | default **60**, 10 to 86400 |

At most 16 volumes per definition, and none on an `agent` definition. An update body **without** `volumes` (or with
`null`) keeps the stored list; `[]` removes the volumes **but keeps their areas** (re-adding a name finds the data
again). The DTO always carries `volumes` (never `null`). Refusals: `400 workload.volume_invalid` for any rule
above, and `409 workload.volumes_unavailable` when the files or storage module is off, the area key is unusable (no
capture key or a volatile store), the server's agent does not declare `workload_volumes` or the default storage
server's agent does not declare `area_exclusive` (a store before ServerAgent 0.41.0 would not fence a second
writer); the agent checks are made only when the volume list changes, on create and on a server move, so an
existing definition is not refused by an unrelated edit.

**The document.** A container entry of the [workload document](#2-the-workload-document-and-its-delivery)
gains `volumes: [{name, mount_path, pause, pre_snapshot, sync_interval_seconds, area_id, dek, secret, targets,
relay_url, lease_holder}]`. The area fields are present **only for a single-instance container whose volumes can
run** (the module on, a key, an eligible server); a `per_user` container carries the settings only, and each
instance receives its area entries in `X-OP-Instance-Areas` (`kind: "volume"`, `volume_name`, `pause`,
`pre_snapshot`, `mount_path`, `lease_holder`, mode `interval`, writer `volume <name>`) when the router asks
(`instance_env_required`), built by `WorkloadInstanceVolumes` for the user of the call. The same entry carries
`volume_area_ids` (the sorted live volume area ids of the container, owners `<container id>` and
`<container id>/<user id>`; sent for every container once file areas are usable, `[]` for none; omitted past 256
or when file areas are unusable or unreadable). The **spec hash** covers the volume settings and each `area_id`,
**not** the keys, targets or lease holder, so rotating a secret or moving a storage server does not recreate the
container. The gateway pushes the document when it creates a user's volume area and when the sweep soft-deletes a
workload volume area, and the document budget reserves 256 ids for a per-user definition and one per declared
volume for a single-instance one (or its live volume areas, when more are still live), and counts a per-user
definition's volumes as settings only. A **DEK of a declared but stopped single-instance volume** is part of the
sealed document and the agent's cache ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**Areas and holders.** `owner_kind` `workload`, owner id `<container id>` (single instance) or
`<container id>/<user id>` (per user), scope `volume`, scope reference the volume name, secret principal
`workload:<owner id>`, lease holder `<workload server id>/<owner id>` (single) or
`<workload server id>/<container id>/<user id>/<instance key>` (per user).

**What the ServerAgent does** ([File Areas §18](file-areas.md#18-workload-volumes)): acquire the lease before the
container is created, restore into `<workload_areas_dir>/<container or instance id>/<area id>/vol`, mount it at
`mount_path`, chown the entries without a kept owner to the image's numeric `User`, snapshot every interval
(pre-snapshot, pause, stage with a `FICLONE` reflink where the file system has one, unpause, push, mark), and on
stop push, mark `clean` and release. A start is refused with the reasons `volume_leased`, `volume_unavailable` or
`volumes_unsupported` (the last one is the container's `not_permitted` case); the stop reasons `volume_lease_lost`
and `volume_unpause_failed` read as a crash and the backoff restarts the container. A container that crashed (or
became `not_permitted`) while its copies' final push is still pending reads `stopping` until the copies are closed,
so the gateway does not break the lease of that push; while that push is failing (made and failed: not while a
container that can be neither stopped nor removed holds it back) the report carries
`sync: "sync.final_push_failed"` (also the old server's entry of a container that left its document, a moved one;
the gateway has no row for that container, so no portal screen shows it), and the portal row of a container whose
own server reports it shows "final push of a volume is failing" under the reason. A start refused `volume_leased`
reports `lease_holder_server`, the part of the lease holder before its first slash (the holding server's id, never
the container, user or instance key behind it). The gateway maps it to the server's name only for a caller who may
see that server (system, or a role right on it), and the row shows "volume held by <server>, final push pending";
any other caller sees "volume held by another server". The holder `gateway-restore` (an admin restore holds the
lease as `gateway-restore/<job>`) shows "volume held by an admin restore", with no pending push. An id the gateway
does not know shows no pending push either: the neutral text, or "volume held by <id>" for a system admin. A failed
lookup of the holder is logged and shows the neutral text; it never fails the container list. For a server holder
of a moved container that is the old server: its failed final push ends as a deletion of the unpushed copy there at
the area grace, and an admin's **break lease** gives the same outcome at once
([File Areas §18](file-areas.md#18-workload-volumes)). The copy of a volume carries the marker `.opvol-retained`
from its open until a clean final close (refreshed at every interval, so a crash keeps every change), and a copy
whose push could not be made keeps it and is pushed at the next start, unless an admin restore made a newer
`restored` mark, which the start reads after it acquired the lease and then drops the kept copy
([File Areas §18](file-areas.md#18-workload-volumes)). A server whose agent lacks `workload_areas_dir` cannot run
volumes, and one without root or `CAP_CHOWN`, `CAP_DAC_READ_SEARCH`, `CAP_DAC_OVERRIDE` and `CAP_FOWNER` does not
declare `workload_volumes`.

**Operating a volume.** The areas outlive the definition's changes; they are removed with the container (or the
user of a per-user volume). An admin sees them in the system settings' area table (with the volume name and the
container name), lists their snapshot marks, restores one in place or into a new volume, and breaks a stuck lease
([File Areas §19](file-areas.md#19-restore-lease-break-and-moving-a-container)). Moving a definition to another server
hands the lease over through the old server's release (or its TTL); the old server's late writes are refused.
**Not yet run on hardware:** the `FICLONE` staging copy and the real Docker pause, unpause and exec calls
([File Areas §20](file-areas.md#20-operator-notes-and-known-limits)).

**Modes and owners.** A volume keeps the mode (setuid, setgid and sticky included) and, where the agent may chown,
the numeric owner of every file and directory below its mount point across a restore, a move and a new working
copy
([File Areas §18](file-areas.md#18-workload-volumes),
[ADR-191](../09-architecture-decisions.md#adr-191--area-entries-carry-an-optional-file-mode-and-owner-for-volumes)).

**Known limits.** The volume's root directory (the mount point itself) keeps no mode or owner: it comes back
`0755`, owned by the image's numeric `User`; an image that needs another mode or owner there still sets it in its
entrypoint, as the postgres image does for its data directory. A storage-agent
outage longer than the lease TTL (30 s) stops every volume container of that storage server with
`volume_lease_lost` (a lapsed lease ends the run; the backoff restarts it once the storage server answers).

## 14. VM isolation

A definition can run in its **own microVM** instead of a Docker container (#510): one QEMU process with KVM, a
kernel and an init of our own, the image's filesystem as a read-only disk, and nothing of the host shared but
the directories the definition's volumes and areas need. The definition, its URL, its modes, admin actions,
logs, energy and volumes stay the same; only where it runs changes. The decisions are
[ADR-192](../09-architecture-decisions.md#adr-192--a-workload-container-definition-chooses-container-or-vm-isolation-and-vm-runs-it-in-an-own-microvm)
(the isolation setting and the microVM),
[ADR-193](../09-architecture-decisions.md#adr-193--the-agent-pulls-oci-images-itself-and-builds-each-images-rootfs-in-a-preparation-vm)
(images and the rootfs),
[ADR-194](../09-architecture-decisions.md#adr-194--a-server-can-be-vm-only-with-two-keys-the-portal-policy-and-workload_require_vm)
(VM-only servers) and
[ADR-195](../09-architecture-decisions.md#adr-195--agent-stop-stops-the-vms-gracefully-prepared-for-a-later-detach)
(agent stop). The host's prerequisites (KVM, QEMU, virtiofsd, passt, the vsock device and the guest bundle)
are the opt-in `workload_allow_qemu` and the probe of [Workload Servers §5](workload-servers.md#5-the-agent-opt-ins-and-host-detection);
the install steps are in the ServerAgent README's section "VM isolation prerequisites".

### 14.1 The isolation setting and the effective isolation

- **The definition's setting.** `workload_containers.isolation` is `container` (the default, also for every
  definition stored before) or `vm` ([migration 169](../reference/data-model.md#4-migration-history-177-migrations)).
  The create body takes `isolation` (empty is `container`), the update body keeps the stored value when it is
  empty; anything else is `400 container.isolation_invalid`. An agent template carries it too
  ([§12](#12-workload-type-agent)).
- **The server's policy.** `ai_servers.workload_isolation` is `container` (containers and VMs may run) or `vm`
  (**vm only**), set with `PUT /api/portal/servers/{id}/workload-isolation`
  ([Workload Servers §4.1](workload-servers.md#41-the-isolation-policy)).
- **The effective isolation** is `vm` when the definition **or** the server's policy says `vm`, else
  `container`. The DTO carries both `isolation` and `effective_isolation`, and for an effective `vm` also
  `vcpus` ([§14.8](#148-resources-admission-stats-and-energy)). Every check and the document use the
  effective isolation, so a `vm only` policy turns every definition on the server into a VM without editing
  it, and switching the policy back restores each definition's own setting.
- **What has to be enabled.** A VM entry needs the server's `vm` kind (hypervisor `qemu`) and an agent that
  declares the feature **`workload_vm`** (ServerAgent 0.42.0; declared whatever the opt-ins, the probe says
  whether it can run); the `docker` kind plays no part for it. The gateway's states are in
  [§1.6](#16-the-effective-state).
- **The agent's own key.** `workload_require_vm` (file and environment only) makes the agent refuse every
  container entry with `not_permitted`/`vm_required`, whatever the document says; the document's
  `isolation_policy: "vm"` does the same from the gateway's side. The stricter of the two wins
  ([ADR-194](../09-architecture-decisions.md#adr-194--a-server-can-be-vm-only-with-two-keys-the-portal-policy-and-workload_require_vm)).
  An `isolation` value the agent does not know is refused (`not_permitted`), never run with a weaker one; an
  `isolation_policy` it does not know counts as `vm` (fail closed: only `container` and an absent policy leave
  each entry's own isolation).
- **The image policy is the same.** A VM entry is checked against `workload_docker_allowed_images` and
  `workload_docker_allow_gateway_images` and needs a digest exactly as a container does
  ([§3.2](#32-the-local-image-policy)).

### 14.2 One runtime, two backends

The runtime (`wlrt.Runtime`) keeps one owner goroutine, one state machine, one router and one status list for
both isolations; the start pipeline, the backoff, the idle stop, the admission, the volumes and the per-user
instances are the same code. What differs sits behind a small backend interface with two implementations:
the Docker client (`wlrt/docker`) and the VM backend (`wlrt/vm`, adapted by `wlrt/backend_vm.go`). Each entry
runs on the backend of its isolation; the runtime never falls back to the other one.

- The VM backend exists only with `workload_allow_qemu` on Linux (the configuration checks `workload_vm_dir`
  at startup). Should it still fail to build, the agent logs a warning and VM entries read
  `not_permitted`/`vm_not_enabled`.
- Before every use it asks the backend whether it is usable; the answer is the kind probe's reason
  ([Workload Servers §5.3](workload-servers.md#53-detection)), and a VM entry on an unusable host reads
  `stopped` with that reason (`kvm_missing`, `guest_mismatch`, …).
- The backend's failures are reduced to stable reason codes ([§14.11](#1411-reason-codes)); no path, registry
  URL or guest text reaches the gateway.
- `Create` answers `not_found` for an image whose rootfs is not prepared, and the runtime then pulls and
  prepares it (state `pulling`) and creates again: the same flow as a missing Docker image.

### 14.3 Images and the rootfs

**Pull.** The agent pulls the image itself (`internal/ocipull`), without Docker and without a daemon: the
digest-pinned reference is resolved over the OCI distribution API (anonymous, or with the definition's
registry credential: as `Basic` to the token realm of a Bearer challenge, or directly for a Basic one), an index or manifest list is narrowed to the host's
platform, and the manifest, the config and every layer are checked against their digests and stored in
`<workload_vm_dir>/blobs/sha256/<hex>`. Docker Hub names (`docker.io/…`, `index.docker.io/…`) go to
`registry-1.docker.io`. A registry is reached over **https**; plain **http** only on loopback (`localhost`,
`127.0.0.0/8`, `::1`), so the storage mirror's local OCI forwarder works with the rewritten image reference
`127.0.0.1:<port>/<image>@sha256:…` ([Storage Mirror §6](storage-mirror.md#6-client-configuration)). A
redirect to http is refused unless it goes from loopback to loopback, a token realm over plain http is used
only when the registry is loopback too, and a redirect to another host drops the `Authorization` header.
Blobs are requested without content encoding (`Accept-Encoding: identity`), so a CDN that labels a layer
`Content-Encoding: gzip` cannot make it fail its digest. A layer whose manifest size exceeds
`workload_vm_rootfs_max_mb` is refused before anything is downloaded (`image_pull_failed`; the agent log
names `too_large`). The pull honours the
agent's proxy environment. Every failure is
`image_pull_failed` (an unpinned reference `image_digest_required`); the pull's own code (`not_found`,
`auth_failed`, `digest_mismatch`, …) is logged on the agent and never forwarded.

**No `registry-mirrors` equivalent yet.** Docker pulls of Docker Hub images can go through the mirror by the
daemon's `registry-mirrors`; the VM pull has no such redirect. A VM image must name the forwarder in its
reference to use the mirror, and the allowlist must then list that repository
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**Only the system CA store.** The VM pull trusts the host's system certificate store and nothing else: it
does not read Docker's per-registry `/etc/docker/certs.d/<host>/ca.crt`. A private registry whose CA was
installed only for Docker fails under `vm` (`image_pull_failed`, `registry_unreachable` in the agent log)
until the CA is in the system store. Both gaps are tracked together in [#571](https://github.com/JL0R/op-ai-gateway/issues/571).

**The rootfs.** The layers become a read-only **ext4 image** per image digest, built inside a **preparation
VM** so that no untrusted tar is unpacked by the host
([ADR-193](../09-architecture-decisions.md#adr-193--the-agent-pulls-oci-images-itself-and-builds-each-images-rootfs-in-a-preparation-vm)):
the agent creates a sparse `<workload_vm_dir>/rootfs/<hex>.img.tmp` of `workload_vm_rootfs_max_mb` (default
8192 MiB), boots the guest in prepare mode (512 MiB, 1 vCPU, no network, and shared read-only over virtiofs only
this image's layer blobs: hard links, or copies across filesystems, in the preparation's run directory, so
the VM that parses untrusted layers never sees another image's blobs), and the guest runs `mke2fs`, applies the layers in order (whiteouts and opaque directories
included) and writes the image's run configuration to `/.op/config.json`. At most **6 minutes** per
preparation. The committed image `<hex>.img` and its metadata `<hex>.json` are read-only (`0444`). One
preparation per digest runs at a time; a second start of the same image waits for it (and retries itself
when the first one's caller gave up). A failure is `rootfs_prepare_failed`; a guest of another protocol
version is `guest_mismatch`. An image larger than the rootfs cap fails its preparation.

**Removal.** An image this agent process pulled and prepared is removed (its rootfs and the blobs no other
image needs) once no current spec on the VM backend and no held VM uses it, as for Docker
([§3.4](#34-lifecycle)); an image a created VM uses is never removed (`image_in_use`), and a start of an
image whose removal is in flight waits for it. The startup sweep removes temporary files and half-written
entries of the rootfs cache. Because the cache belongs to the agent alone (unlike Docker's image store), the
agent also **collects** it: once the startup sweep has succeeded, and again whenever a VM definition leaves
the document, every image that no current VM entry, no held VM and no **held image** of the document
(`held_images`, [Workload Images §12](workload-images.md#12-held-images-and-collection): a version
delivered or prepared ahead for a later switch) names is removed with the blobs only it needs, also the
images an earlier agent process prepared. Before the first gateway document the collector keeps the
`held_images` of the cached document, so the startup sweep never removes an image prepared ahead. A
created VM's image and a preparation in flight are never collected, and a VM start waits for a
collection in flight.

**Storage-delivered images** (`op-images.invalid/…`, [Workload Images §11](workload-images.md#11-starting-a-delivered-image))
are not pulled. The backend's **disk source** asks the agent's image store for the verified layout,
hard-links each layer into `<workload_vm_dir>/blobs/sha256/` (a copy across filesystems), so the blob
store and the image root share the layer inodes, and prepares the rootfs from there as after a pull. The
image store prepares it **ahead**, right after the copy, so the first start needs no preparation. No
`pulling` state is shown. An image the store does not hold is `image_not_delivered`. The pull's per-layer
size check does not run: a delivered layer too large for `workload_vm_rootfs_max_mb` fails the
preparation as `rootfs_prepare_failed`, not `too_large`.

### 14.4 The guest bundle

The VM boots a **guest bundle** installed on the host in `workload_vm_guest_dir` (default
`/usr/lib/op-ai-server-agent/guest`): `vmlinuz` (Alpine's `linux-virt` kernel, pinned), `initramfs` (the
guest init `op-guest` as `/init`, a static `mke2fs` from e2fsprogs, and the kernel modules the guest
needs with their dependencies: virtio PCI, block and net, the vsock transport, virtiofs, overlay, ext4 and
`crc32c` (`crc32c_cryptoapi` on newer kernels)),
`guest.json` (`{"version", "proto", "arch"}`) and `SOURCES` (the upstream sources of the GPL parts).

- **Verified against the agent.** A release agent is built with the SHA-256 of the bundle's `vmlinuz`,
  `initramfs` and `guest.json` compiled in; the probe hashes the files (cached by size and modification time)
  and checks `guest.json`'s version (the agent's), protocol (1) and architecture (the agent's). A missing file
  is `guest_missing`, any difference `guest_mismatch`. A development build has no compiled hashes and so
  reports `guest_mismatch`: it cannot run VMs. The bundle must therefore come from the same build as the
  agent binary.
- **Built operator-side.** The agent-builder image fetches the pinned inputs when it is built (the kernel
  package, the kernel.org source tarball and Alpine's aports commit, e2fsprogs, each pinned in
  `server-agent/guest/kernel.lock` or `e2fsprogs.lock`), and `build-agents.sh` builds a bundle per architecture (`amd64`,
  `arm64`) before the agents, compiling its hashes into the Linux agents. The gateway serves the bundles
  next to the agent binaries ([§14.13](#1413-limits) and [Deployment §7.1](../07-deployment-view.md#71-images));
  `make guest-bundle ARCH=…` builds one locally, and the CI job `guest-bundle` checks that it builds. The
  repository ships no kernel binary ([Licensing](licensing.md)).
- **What runs in the guest.** `op-guest` is PID 1. It loads the modules, and in run mode mounts the rootfs
  read-only under a `tmpfs` upper layer of `workload_vm_scratch_mb` (default 512 MiB, taken from the VM's
  memory) as an overlay root, mounts `/proc`, `/sys` (read-only), `/dev`, `/dev/pts` and `/dev/shm`, mounts
  each virtiofs share at its target resolved inside the root, writes `resolv.conf`, configures `eth0`, and
  runs the workload chrooted in its own process group as the image's user, with the image's entrypoint,
  command (or the definition's args), working directory and environment plus the definition's.
- **Docker parity of the run environment.** As under Docker, `HOME` is set from the run user's
  `/etc/passwd` entry (`/` without one) when neither the image nor the definition sets it, and a missing
  working directory is created (root-owned, `0755`). The guest's hostname is the fixed `op-workload` (the
  start config carries no instance id; Docker uses the container id), and an image without its own
  `/etc/hosts` gets one with `localhost` and that hostname on `127.0.0.1`, written into the writable layer.
  The hostname maps to loopback, not to `10.0.2.15`, because the agent reaches the workload through the
  guest's loopback ([§14.5](#145-starting-an-instance)). The guest's control and data ports accept only the
  host (vsock CID 2).

### 14.5 Starting an instance

An instance has the id `vm-<random>` and a run directory `<workload_vm_dir>/run/<vm id>` holding
`instance.json` and QEMU's stderr (`qemu.stderr`, truncated per boot and, while QEMU runs, cut to its last
64 KiB whenever it passes 1 MiB); its sockets live under
`<workload_vm_dir>/sock/<cid>/` (`qmp.sock`, `net.sock`, `fs<i>.sock`, `passt.pid`). `workload_vm_dir` must
be an absolute path of at most 64 bytes (a unix socket path is limited); by default it is `vm` next to the
runtime cache.

1. **Helpers.** `passt` (the network, [§14.7](#147-networking)) and one `virtiofsd` per mount
   (`--sandbox=none`, `--readonly` for a read-only share), each waited for until its socket exists.
2. **QEMU.** `qemu-system-<arch>` (or the RHEL `qemu-kvm`) without default devices, user configuration,
   graphics or reboot (`-nodefaults`, `-nographic` and two siblings), machine `q35` (amd64) or `virt` (arm64) with `accel=kvm`, `-cpu host`, the memory as a shared
   `memfd` backend (virtiofs needs it), the kernel and initramfs, the rootfs as a `virtio-blk-pci` drive with
   `readonly=on`, a `vhost-user-fs-pci` device per share, `vhost-vsock-pci` with the instance's guest CID, a
   `virtio-net-pci` NIC on passt's socket, QMP on a unix socket, and the serial console into an in-memory
   ring (`-chardev ringbuf,size=65536`), so a guest cannot fill the host's disk with console output.
3. **Handshake.** The agent dials the guest's control port (vsock 1024) until it listens, says `hello` with
   protocol version 1 and the runtime id, and sends the start config (argv, environment, working directory,
   user, port, stdio, mounts, scratch size, network). The guest answers `started` once the workload runs.
   A guest of another protocol version is `guest_mismatch`; the whole boot is bounded at **30 s**
   (`start_timeout`); a QEMU that exits early is `exited`.
4. **Readiness** is then the runtime's usual probe ([§3.4](#34-lifecycle)), through a vsock data connection
   (port 1025) that the guest splices to `127.0.0.1:<port>` inside the VM: the workload must listen on the
   guest's loopback or on all addresses.

**CIDs.** Guest CIDs are taken from 100000 to 165535 and never reused while a run directory records them. A
QEMU that reports its CID in use (another program on the host holds it) marks that CID taboo for the process
and boots again on a new one, at most 8 times.

**State.** `instance.json` (format 1, written atomically with a directory fsync) records the kind
(`instance` or `prep`), the runtime id, the spec hash, the CID, the pids of QEMU, virtiofsd and passt, the QMP
socket, the guest protocol, the shares, the start time and the agent version. It is what the startup sweep
reads ([§14.6](#146-stop-crash-agent-stop-and-the-startup-sweep)).

### 14.6 Stop, crash, agent stop and the startup sweep

- **Stop.** The agent sends `stop` with the grace (10 s by default); the guest sends `SIGTERM` to the
  workload's process group and `SIGKILL` after the grace. Then QMP `quit` (at most 5 s), `SIGKILL` for a QEMU
  still alive, and `SIGTERM` (2 s) then `SIGKILL` for the helpers. A paused VM is resumed first. One stop
  takes at most grace + 9 s. **Restart** restarts the workload inside the running VM.
- **Exit and crash.** The guest reports the workload's exit code; the runtime treats it as for a container
  (`crashed`/`exited`, backoff, restart). The VM is torn down and booted afresh on the next start. A
  workload that runs out of memory is killed by the guest kernel and reads `exited`; there is no
  `oom_killed` for a VM.
- **Agent stop.** The agent stops its router, its owner goroutine and the area copies (up to 45 s, which
  stops the VMs that hold areas), then stops every remaining VM gracefully and in parallel, bounded at 24 s
  (the longest single stop at the agent's 10 s grace, 19 s, plus 5 s of margin); what is still alive then is
  killed. Docker containers are left as
  before ([§3.6](#36-adoption)). The unit therefore needs `KillMode=mixed` and `TimeoutStopSec=90`
  ([Deployment §7.5](../07-deployment-view.md#75-server-agent-deployment)): systemd must signal only the
  agent and give it the time
  ([ADR-195](../09-architecture-decisions.md#adr-195--agent-stop-stops-the-vms-gracefully-prepared-for-a-later-detach)).
- **Startup sweep.** VMs are never adopted. At startup the VM backend reads every run directory an earlier
  agent left: a preparation VM is killed; an instance of an entry with volumes is reconnected (2 s) and
  stopped like a stop, so what it wrote is complete; any other is killed. A pid is signalled only while
  `/proc/<pid>/cmdline` names the VM's socket directory (the identity proof against a reused pid). Then the
  directories are removed, the CIDs released and the rootfs cache swept. A sweep that fails is retried every
  5 s; VM entries without volumes start anyway, entries with volumes wait (`stopped`/`vm_not_usable`), and
  the Docker side's settle rule applies across both backends ([§3.6](#36-adoption)).

### 14.7 Networking

Each VM has one NIC served by its own **passt** process (`--one-off`, IPv4 only): the guest is `10.0.2.15/24`
with gateway `10.0.2.2` and DNS `10.0.2.3`, which passt forwards to the host's resolver. Outbound connections
leave as connections of the agent's user on the host; **no inbound port** is forwarded (`-t none -u none`), and
`--no-map-gw` keeps the gateway address from reaching the host's own loopback services. The only way in is
vsock from the agent: the router's data connections, stdio and exec. There is **no IPv6** in the guest.
Egress is as open as a container's ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

### 14.8 Resources, admission, stats and energy

- **Memory.** `memory_mb` is the VM's memory (`-m`); the guest kernel, `op-guest` and the scratch `tmpfs`
  live inside it. On top, QEMU, virtiofsd and passt take host memory of their own, which admission counts as
  `workload_vm_overhead_mb` (default 96) per VM.
- **CPU.** The vCPU count is `max(1, ceil(cpu_millis / 1000))`; without `cpu_millis` one vCPU. A fractional
  limit is **not enforced**: 500 millicores is one full vCPU. The portal shows the count (`vcpus`).
- **Admission** ([§3.5](#35-admission)): containers and VMs share `workload_docker_max_containers` and the
  memory check; a VM needs its memory plus the overhead, every held or pending VM adds its overhead, and every
  preparation VM in flight its 512 MiB.
- **Stats and energy.** CPU time and resident memory are the sums over QEMU, virtiofsd and passt of the
  instance, read from `/proc`; they feed `cpu_nanos` and `memory_bytes` and the energy attribution of [§7](#7-energy)
  unchanged.

### 14.9 Logs, stdio and exec

- **Logs.** The guest sends the workload's stderr and stdout lines (stderr only for a `stdio` workload,
  whose stdout is the data stream) over the control connection; the agent stamps them with its own clock and
  keeps the latest 1 MiB per instance across boots for replay. A reader more than 2 MiB behind is cut and
  re-attaches. The log pipeline of [§6](#6-logs) (masking, streaming) is unchanged. While the control
  connection is down the guest queues up to 256 KiB and drops the oldest lines with a notice.
- **stdio** ([§4.6](#46-stdio-mcp-containers-the-relay)): one data connection at a time is the workload's
  stdin and stdout (`attach_busy` for a second), back-pressured, never logged.
- **Exec** (the volumes' `pre_snapshot`) runs in the guest through the control connection; **pause** and
  **unpause** around a snapshot are QMP `stop` and `cont` of the whole VM.

### 14.10 Volumes, workspaces and areas

The runtime prepares a volume's or area's working copy on the host as for a container
([§13](#13-persistent-volumes)) and hands it to the VM as a virtiofs share instead of a bind mount; any other
kind of mount is refused (`start_failed`). The guest mounts it at its target inside the root. The lease, the
snapshots, the final push and the startup settle rule are unchanged. A switch of a definition with volumes
between container and VM waits until both backends are settled ([§3.6](#36-adoption)), so the old run cannot
write the volume while the new one starts.

### 14.11 Reason codes

The guest's own codes stay on the agent: the agent logs them at warning level with the instance (a code it
does not know reads `unrecognised`), and the gateway sees only `rootfs_prepare_failed` or `start_failed`, as it
sees only `image_pull_failed` for a failed pull. No guest text reaches the agent log or the gateway.

| Code | Where | Meaning |
|---|---|---|
| `unsupported_os`, `kvm_missing`, `kvm_no_access`, `qemu_binary_missing`, `machine_unsupported`, `vhost_vsock_missing`, `vhost_vsock_no_access`, `virtiofsd_missing`, `passt_missing`, `guest_missing`, `guest_mismatch` | kind probe; a VM entry's `stopped` | The host cannot run VMs ([Workload Servers §5.3](workload-servers.md#53-detection)) |
| `vm_required` | `not_permitted` | A container entry where only VMs may run |
| `vm_not_enabled` | `not_permitted` | A VM entry on an agent without a VM backend (`workload_allow_qemu` off, not Linux, or the backend could not be built) |
| `vm_not_usable` | `stopped` | The VM startup sweep failed and the entry has volumes |
| `image_pull_failed`, `image_digest_required` | `backoff` | The OCI pull failed (the agent log has the pull's own code) |
| `image_not_delivered` | `backoff` | A storage-delivered image (`op-images.invalid/…`) the agent's image store does not give, or one of its layers is missing; it is never pulled ([Workload Images §11](workload-images.md#11-starting-a-delivered-image)) |
| `rootfs_prepare_failed` | `backoff` | The preparation VM failed or ran out of its 6 minutes (an image larger than `workload_vm_rootfs_max_mb`, a broken layer); the agent log names the guest's own code |
| `start_timeout` | `backoff` | The guest did not report `started` within 30 s, or readiness ran out |
| `exited` | `backoff`, `crashed` | QEMU exited during the boot, or the workload exited |
| `start_failed` | `backoff` | Any other failure of a VM operation (the guest refused the start config, a helper did not start, an invalid spec); for a guest refusal the agent log names the guest's own code |
| `rootfs_no_space`, `layer_invalid` | agent log only | The guest's code for a failed preparation: the rootfs image is full (raise `workload_vm_rootfs_max_mb`), or a layer is malformed or names a path outside the root |
| `user_unknown`, `workdir_missing`, `exec_not_found`, `bad_image_config`, `setup_failed` | agent log only | The guest's code for a refused start: the user or group is not in the image, the working directory cannot be created, the executable is not in the image or its `PATH`, the image config is unreadable, or the guest's mounts, network or hostname failed |
| `not_found`, `not_running`, `dial_failed`, `attach_busy`, `exec_failed`, `qmp_failed`, `stats_unavailable`, `image_in_use`, `image_remove_failed` | internal | Answers of single operations; they surface as a failed request or a skipped reading, not as a state |

### 14.12 Prepared for surviving agent updates

Today an agent stop stops every VM (unlike the Docker containers, which are adopted). The pieces a later
"detach" needs are in place: `instance.json` records everything a new agent needs to reconnect (pids, QMP
socket, CID, protocol, runtime id, spec hash), QEMU's stderr goes to a file and not a pipe, the helpers write
to `/dev/null`, the guest accepts a new `hello` that replaces the old control connection without losing
events and queues its log lines meanwhile, and one function (`agentStopAction`) decides per instance what
the agent's stop does. Detaching is a value added there plus an adoption path in the sweep.

### 14.13 Limits

- **Not yet run on real hardware** ([#570](https://github.com/JL0R/op-ai-gateway/issues/570)). The VM path is covered by unit tests with fakes and by the KVM
  end-to-end suite (`make test-vm-e2e`, [Development §3](development-and-quality.md#3-make-targets-repo-root)),
  which needs a KVM host; no KVM host has run it yet ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- Linux on `amd64` and `arm64` only; QEMU 7.2 or later (`-netdev stream` needs it, and the `arm64` kernel is
  an EFI zboot image). A QEMU whose version line cannot be read is refused
  (`machine_unsupported`).
- One VM per instance and no VM templates of its own; no GPU, no IPv6, no inbound ports, no fractional CPU.
- VMs restart on every agent stop and update ([§14.6](#146-stop-crash-agent-stop-and-the-startup-sweep)).
- No `registry-mirrors` redirect and no `/etc/docker/certs.d` for VM pulls: only the system CA store is
  trusted ([§14.3](#143-images-and-the-rootfs)).
- The guest kernel is pinned in the build; its security updates need a lock bump and a new agent build.
- Guest bundles are downloaded from the portal's agent download list
  (`/api/portal/agent-binaries/guest/<filename>`) and installed by hand; the agent does not fetch them itself.
