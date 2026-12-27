# VM isolation for workload containers (#510): design

Status: draft for approval. Issue #510 is part of epic #504. Branch `feat/vm-isolation`.

## 1. Intent

Today agents and MCP servers on workload servers run as Docker containers
([Workload Containers](../../architecture/cross-cutting/workload-containers.md)), which share the host
kernel. The user wants a **stronger isolation boundary for the same workloads**. The definitions, images,
identities, secrets, volumes and router path stay the same. What changes is that a hypervisor sits between
the workload and the host.

An operator must be able to make a host **VM-only**, so that nothing from the gateway runs there as a plain
container. Such a host should not even need Docker.

Later the same VM machinery must also run **other workloads** in VMs: own disk-image templates with
cloud-init, the "path 2" the user explicitly keeps open. A later step must also let a **ServerAgent update
leave running VMs alone**. This design builds neither, but it must block neither.

## 2. Decisions taken with the user

1. **Path A: an isolation switch.** A workload container definition (generic, MCP or agent) gets an
   isolation setting `container | vm`.
   - With `vm`, the workload server starts one small QEMU/KVM VM per instance, and the definition's
     unchanged OCI image runs inside it.
   - Separate VM templates (path B) are not built now.
2. **Construction 1: an own microVM.**
   - The guest boots its kernel directly.
   - A small init in the guest (`op-guest`) runs the workload.
   - The router channel runs over vsock.
   - Not Docker-in-a-VM, and not Kata.
   - Path 2 (qcow2 plus cloud-init) stays possible as a later second **image source** of the same VM
     runtime.
3. **Networking is the same as for containers.**
   - Each instance has its own network, and outbound internet is allowed.
   - Inbound traffic arrives only through the router channel.
   - The VM has no path to the host's own services through a gateway address.
4. **No GPU in this step.** Containers have none either. GPU passthrough (VFIO) gets a separate issue.
5. **Detection is fixed.** It also finds `/usr/libexec/qemu-kvm` and `qemu-kvm`, and it checks what the VM
   runtime needs.
6. **VM-only servers.** A server-level isolation policy is `container allowed | vm only`.
   - It is set in the portal **and** enforced locally by the agent (`workload_require_vm`).
   - On a `vm only` server, every definition runs in a VM. That includes personal agent templates, whatever
     their own setting.
7. **The agent pulls images itself.** It has its own OCI registry client, so VM hosts need no Docker. The
   Docker socket is root-equivalent, so not needing it is part of the isolation gain.
8. **Agent stop stops VMs gracefully.** In this step, VMs do not survive a ServerAgent stop, restart or
   upgrade.
   - On stop, the agent stops every VM with the 10 s grace and the final volume push.
   - The documented unit uses `KillMode=mixed`, so systemd signals only the agent first.
   - Surviving and re-attaching after an agent update (one transient systemd scope per VM) is a planned
     **later step**. §5.12 lists what this design fixes now so that step needs no rework.

## 3. Goals, non-goals and anti-goals

**Goals**
- `isolation: vm` works on any workload container definition, with the same:
  - portal editor and rights, and the same URL;
  - MCP JWT and credentials flow, and ACP relay;
  - per-user and per-session instances;
  - volumes, agent workspaces and state areas;
  - logs, energy and status.
- A server policy `vm only`, with the two keys of ADR-159: the portal setting plus the agent-local key.
- Instances start within a few seconds once the image and its rootfs are cached.
- The two-key rule for the `vm` kind holds: portal enablement **and** `workload_allow_qemu` plus
  detection. Otherwise the container is `not_permitted` with a stable reason.
- The agent-local image allowlist and digest pinning apply unchanged, also to the agent's own puller.
- The VM runtime's image source is an interface, so a later `disk` source can slot in.

**Non-goals (this step)**
- Own VM templates and disk images, cloud-init, Windows guests and desktops.
- GPU passthrough, and VFIO or IOMMU detection.
- VMs that survive a ServerAgent restart (decision 8; prepared in §5.12).
- Live migration and memory snapshots.
- Other hypervisors.
- Fractional CPU limits (§5.8).

**Anti-goals**
- A VM that can reach the workload router, the agent's local listeners or other host loopback services
  through a NAT gateway address.
- Any path where the gateway alone makes a host run VMs, or run plain containers on a `vm only` host.
- A second image or allowlist system: images stay OCI, digest-pinned and under the agent's allowlist.
- Plaintext volume data on storage servers (volumes keep the file-areas encryption).
- A guest that holds more gateway credentials than the container gets today.
- Unpacking image layers on the host with privileges the agent does not have.

## 4. Approaches considered

| | Approach | Trade-off | Outcome |
|---|---|---|---|
| A1 | **Own microVM**: direct kernel boot, `op-guest` init, vsock channel, rootfs block image built per digest | Fast boot, images reused, the agent keeps control. Costs: our own guest kernel, init and OCI puller to maintain, plus virtiofsd and passt as host dependencies | **Chosen** |
| A2 | Linux VM (qcow2 plus cloud-init) with Docker inside; a guest agent pulls the image | Already the general-template path. Costs: 10–30 s boot, a ~1 GB guest, a pull per VM, and an OS plus Docker to patch in every guest | Kept open as a later image source |
| A3 | Kata Containers as the Docker runtime | Least code. But it hangs off the `docker` kind, bypasses the `vm` two-key rule, needs Docker on VM hosts and builds no base for templates, which contradicts epic #504 | Rejected |
| B | Separate VM templates instead of the isolation switch | General, but every MCP server would need its own VM image | Not now (path 2 later) |

Two sub-choices within A1:

| Choice | Option | Trade-off | Outcome |
|---|---|---|---|
| Images | **Own OCI puller** | No Docker on VM hosts, so `vm only` is real | **Chosen** |
| Images | Use the host's Docker to pull and export | Less code, but every VM host needs Docker, and its opt-in also allows plain containers | Rejected |
| Rootfs | virtiofs share of an unpacked tree | Needs root on the host to keep owners and setuid bits | Rejected |
| Rootfs | **ext4 block image per digest, built inside a one-off preparation VM** (root there) | Correct owners without host privileges, shared read-only by all instances. A first start pays a few seconds of preparation | **Chosen** |

Agent updates: a separate long-running VM daemon (like `dockerd`) would decouple VMs from agent updates,
but it adds a second component whose own updates have the same problem. One transient systemd scope per
VM plus re-attach (decision 8, later) is preferred.

## 5. Architecture

### 5.1 Gateway

- **Definition**:
  - Migration 169 adds the column `workload_containers.isolation`, either `'container'` (the default) or
    `'vm'`. The API field `isolation` appears on create, update and read.
  - Validation: `vm` is accepted on any workload server. The effective state is computed like today's kind
    states:
    - the definition's server has no enabled `vm`/`qemu` kind → state `vm_not_enabled`;
    - an agent without `workload_vm` → state `agent_unsupported`;
    - the kind is enabled, but the agent reports it not allowed or not available → state `vm_not_usable`
      with the agent's reason, mirroring `docker_not_usable`.
  - Disabling a kind is never refused, matching `docker_not_enabled` today (service_workload_containers.go:326).
- **Server isolation policy**:
  - Migration 169 adds the column `ai_servers.workload_isolation`, either `'container'` (the default,
    containers allowed) or `'vm'` (vm only).
  - It is set with `PUT /api/portal/servers/{id}/workload-isolation` `{"isolation":"container|vm"}` by
    whoever holds the workload right on that server.
  - On a `vm` server:
    - the **effective isolation** of every definition there is `vm`, whatever its own field says;
    - the editor shows the definition as VM-isolated, with a note;
    - personal agent templates on that server are VM-isolated too;
    - the `docker` kind is not needed there.
- **Document**:
  - The workload document is sent when `docker` **or** `vm` is enabled (today: only `docker`,
    service_workload_document.go:136-147), and the router port follows the same rule.
  - `AgentWorkloadContainerDTO` gains `isolation`, the effective value; `container` is omitted. `spec_hash`
    covers it.
  - The document gains `isolation_policy`, the server's policy, so the agent can cross-check it.
  - The gateway sends vm entries only to agents that declare the feature `workload_vm`.
  - A `container` entry goes out only while the `docker` kind is enabled and the server policy is
    `container`. Otherwise its state is `docker_not_enabled` or `vm_required`.
- **Unchanged**: rights, the routes `/containers/<slug>/…`, the MCP JWT, per-user env, run tokens,
  volumes, log SSE, energy and status parsing. The status sample gains an optional `isolation` echo and
  new reason codes.
- **Portal**:
  - The container editor gets an "Isolation: Container | VM" control.
  - The server's workload section gets the policy control.
  - The kinds editor shows the new detection reasons, in de and en.
  - The containers view shows a VM badge.

### 5.2 ServerAgent: one runtime, two backends

`wlrt` stays the one workload runtime: the document, reconcile, owner goroutine, admission, backoff, idle
scan, router, instances, volumes, areas, status and logs.

The existing `dockerAPI` seam (runtime.go:109-130) becomes a **per-container backend** interface with
two implementations:
- `docker`: today's code;
- `vm`: the new package `wlrt/vm`.

The document entry's `isolation` chooses the backend.

- **The backend interface** covers:
  - prepare (image and rootfs), create, start and the readiness probe;
  - stop and kill, inspect (exit and state), and stats (CPU and memory);
  - log follow, exec (for `pre_snapshot`), and pause and unpause (for volume snapshots);
  - a **dialer** for the router, used for HTTP connections and the stdio Upgrade stream;
  - mounts (volumes, agent workspaces, the state area);
  - a leftovers sweep.
- **The router** no longer dials `127.0.0.1:<port>` itself. It asks the backend's dialer: Docker keeps the
  loopback port, and vm dials vsock (§5.6).
- **When the runtime is built**: it is built when Docker **or** QEMU is allowed (main.go:638), and each
  backend is built only when its own kind is allowed.
  - The Docker client is created only when `workload_allow_docker` is set (today it is created on every
    non-Windows host, workload_wiring.go:72-78).
  - The vm backend never touches Docker.
- **Local enforcement of `vm only`**:
  - With `workload_require_vm=true`, the agent refuses every entry whose `isolation` is not `vm` with
    `not_permitted`/`vm_required`, whatever the gateway sends.
  - It reports the key in its caps, so the portal shows the server as VM-only.
  - When the portal policy and the local key disagree, the portal shows the mismatch. The stricter side
    wins on the agent.
- **The image source** is an interface inside `wlrt/vm`. It is `oci` now (§5.3) and can gain `disk`
  later (path 2).

### 5.3 OCI images in the VM

- **The agent's own puller** (`wlrt/vm/oci`, or a shared `server-agent/internal/oci` package):
  - It speaks the OCI distribution API to registries, with anonymous and bearer-token auth, and uses the
    definition's `registry_auth` for credentials.
  - It reads image indexes (picking the host platform) and manifests (OCI and Docker v2), and it fetches
    and verifies every blob by digest.
  - Layers can be gzip, zstd or uncompressed tar.
  - It takes the image config: Entrypoint, Cmd, Env, WorkingDir, User and ExposedPorts.
  - Only digest-pinned references are pulled. The agent-local allowlist (`workload_docker_allowed_images`
    plus `workload_docker_allow_gateway_images`) applies the same way.
    - The builder may rename these keys to kind-neutral names, keeping the old names as aliases.
  - Blobs are cached in `<workload_vm_dir>/blobs/sha256/`.
- **The rootfs image per digest**:
  - The first start of a digest boots a **preparation VM** from the guest bundle. Its inputs are the layer
    blobs (read-only virtio-blk raw devices, or one virtiofs share of the blob dir; the builder decides)
    and an empty sparse raw disk.
  - `op-guest`, running as root in the guest, formats the disk as ext4 and applies the layers in order
    (whiteouts, opaque dirs, owners, modes, setuid and xattrs). It then writes the image config as
    `/.op/config.json` and powers off.
  - The result is `<workload_vm_dir>/rootfs/<digest>.img`, which the agent owns and keeps read-only.
  - A failed preparation is `start_failed`/`rootfs_prepare_failed`.
  - The size cap is `workload_vm_rootfs_max_mb` (default 8192).
  - Concurrent starts of the same digest wait for one preparation.
- **Instances** attach the rootfs image read-only as virtio-blk. `op-guest` mounts it with an overlayfs
  whose upper layer is a tmpfs capped at `workload_vm_scratch_mb` (default 512). Container-local writes are
  lost on stop, exactly like a container without volumes.
- **Garbage collection**: blobs and rootfs images no longer referenced by any document entry are removed,
  mirroring `maybeRemoveImage` (lifecycle.go:913).

### 5.4 The guest bundle

- The **guest bundle** is one archive per Linux arch (`op-guest-linux-amd64.tar.gz`,
  `op-guest-linux-arm64.tar.gz`). It holds:
  - `vmlinuz`: a pinned upstream "virt" kernel, for example Alpine `linux-virt`, verified against the hash
    pinned in the repo's lock file, with virtio (pci and mmio), vsock, virtiofs, overlayfs, ext4 and tmpfs;
  - `initramfs`, containing `op-guest` and a static `mke2fs` if `op-guest` cannot format ext4 itself
    (the builder decides);
  - `guest.json`, with the bundle version (equal to the agent version) and the vsock protocol version;
  - `SOURCES`, naming the upstream source packages of the GPL parts.
- **It is built on the operator's side**, in the operator's own `agent-builder` step, the same step that
  builds the agent binaries:
  - The repo holds only `op-guest`, the bundle tool, lock files with the pinned upstream URLs and hashes,
    and the build instructions. **The repo ships no GPL binary.**
  - The `agent-builder` image fetches the pinned upstream sources when it is built. The deploy step
    assembles the bundle before it compiles the agents, and compiles the bundle hashes into the Linux
    agents, so an agent and the bundle built with it always match.
  - The gateway serves the bundle beside the agent binaries, in the agent download list.
  - CI only builds the bundle to check the build. It publishes nothing.
- `op-guest` is a static Go binary in the server-agent module (`cmd/op-guest`). It shares the vsock
  protocol package with the agent.
- The operator downloads the bundle from the gateway and installs it **locally**, next to the agent, under
  `workload_vm_guest_dir` (default `/usr/lib/op-ai-server-agent/guest`). This is the agent-local key for what runs inside the VM: no
  gateway setting chooses it.
- The agent checks at probe time that the bundle exists, that its version matches its own, and that its
  hash matches the list compiled into the agent. If not, the `vm` kind is unavailable with the reason
  `guest_missing` or `guest_mismatch`.

### 5.5 Starting a VM instance

Per instance, in the state dir `<workload_vm_dir>/run/<runtime id>/` (§5.12 fixes its content):

1. **virtiofsd**: one per read-write or read-only host tree:
   - every volume `vol/`;
   - every agent workspace root (`/workspace<root>`, read-only or read-write as for containers today,
     areas.go:38-67);
   - the state area of ADR-190.

   They are started with the agent's ambient capabilities. Mounts that need `CHOWN`/`DAC_*`/`FOWNER` stay
   `volumes_unsupported` without them, as today.
2. **`passt`** for networking (§5.7).
3. **The QEMU binary** that detection found, started with:
   - **machine and CPU**: `-machine q35` on x86_64 and `-machine virt` on aarch64, with KVM and
     `-cpu host`;
   - **sizing**: `-m <memory_mb>` and `-smp <vcpus>`;
   - **boot**: `-kernel`/`-initrd` from the bundle;
   - **disks and devices**: the rootfs image as read-only virtio-blk, the vhost-user-fs devices, vhost-vsock
     with a per-instance guest CID, and the passt netdev;
   - **nothing else**: no display, no USB and no default devices (`-nodefaults`);
   - **QMP** on a unix socket in the state dir;
   - **serial console** into a 64 KiB ring, kept for crash diagnostics and not for user logs.

   x86 `microvm` is an optional later optimisation, because RHEL-family builds do not ship it.
4. **Handover to the guest.** The agent connects to `op-guest` on the vsock control port and sends the
   start config:
   - argv and env as the container gets them today (the policy.go merge, secrets and instance env);
   - the working dir and the user from the image config;
   - the mount points of the shares;
   - the port, or stdio.

   `op-guest` mounts the shares, sets up the overlay and the network, starts the workload under its
   supervision, and reports `started` and `exited(code)`.
5. **Readiness** follows today's rule: HTTP 2xx on `health_path`, otherwise a TCP connection held open
   for 250 ms. It is probed through the vsock dialer.

**Stop** runs in this order:
1. `op-guest` sends SIGTERM to the workload.
2. After the 10 s grace, it sends SIGKILL.
3. The agent sends QMP `quit`, with SIGKILL of qemu as the fallback.
4. The helpers are stopped and the state dir is removed.

For volumes and areas, the final push runs first (the order is unchanged).

**Crash.** The qemu process exiting, or `op-guest` reporting that the workload exited, makes the instance
`crashed` with the exit code. The same backoff applies.

**Agent stop (decision 8).**
- The runtime's `Close` stops every VM instance gracefully and in parallel, within a bounded total time.
  This mirrors `closeAllAreas` (areas.go:1528-1555).
- The documented unit sets `KillMode=mixed` and a `TimeoutStopSec` that covers the grace plus the final
  pushes.
- Leftovers after a crash of the agent itself are found through the state dirs and pidfiles at the next
  start. They are killed and swept (no adoption in this step). Agent sessions recover through `state_dir`
  as today (ADR-190).

### 5.6 The vsock protocol

Each guest has its own CID, and channels run over AF_VSOCK. The agent allocates CIDs from a range and
never reuses one while a state dir exists.

- **Control port.** Length-prefixed JSON messages:
  - hello, carrying the protocol version and the instance id;
  - start, stop and signal;
  - exec, for `pre_snapshot`, returning stdout, stderr and the exit code;
  - status and exit events;
  - log frames: stdout and stderr lines with their stream tag.
- **Data port.** There is one vsock connection per router connection. A short header names the target,
  then the stream is raw bytes:
  - `tcp <port>`: op-guest dials `127.0.0.1:<port>` inside the guest;
  - `stdio`: the workload's stdin and stdout, one connection at a time, as with the Docker attach.
- The router's dialer for vm containers opens these connections. HTTP reverse proxying and the stdio
  Upgrade relay run on top of them unchanged.
- Logs go unchanged into the existing masked 256 KiB ring and the SSE path (logs.go).
- **Reconnect rule (§5.12).** When the control connection drops, `op-guest` keeps the workload running and
  accepts a new hello.
  - While nobody is connected, log frames are buffered in a bounded ring.
  - On a stdio workload, stdout is held, back-pressured, until a new data connection arrives.
- A guest that speaks another protocol version fails the hello (`guest_mismatch`).

### 5.7 Networking

- **One `passt` per instance** gives the guest NAT'd outbound **IPv4** (IPv6 off, for parity with Docker
  bridge networks and for `bind_run_token_address`, agent-workloads.md §6.3).
  - It runs with `--no-map-gw`, so the gateway address does **not** reach the host.
  - It opens no inbound port forwards.
  - The guest gets a fixed private address, a gateway and DNS from passt.
- **Effect.**
  - The outbound internet works as it does for containers.
  - The host's loopback services (the router and the agent listeners) cannot be reached from the guest.
  - The host's LAN address stays reachable like any other LAN host, the same as for a Docker container,
    and the router still requires its bearer token.
  - This parity is documented, and the egress risk row (#528) applies to VMs too.
- No tap, no bridge, and no CAP_NET_ADMIN.

### 5.8 Resources, admission, stats and energy

- **Memory.** `-m memory_mb`, which vm definitions must set. Admission counts `memory_mb` plus a fixed
  per-VM overhead (`workload_vm_overhead_mb`, default 96) under the same available-RAM rule.
  - The container-count limit is shared.
  - A preparation VM counts while it runs.
- **CPU.** vCPUs = `max(1, ceil(cpu_millis / 1000))`, default 1. Fractional limits (for example 500m) are
  **not** enforced in this step, because the agent does not manage cgroups. The docs say so, and the
  portal shows the effective vCPU count.
- PID limits and `no-new-privileges` do not apply: the guest is the boundary.
- **Stats** every 10 s from `/proc/<pid>` of qemu (CPU ns, RSS) plus its virtiofsd and passt helpers.
  Energy is attributed by the existing per-container CPU share, keyed by `(container_id, instance_key)`.

### 5.9 Volumes, workspaces and state areas

- Each host tree is shared by its virtiofsd at the same in-guest path a container gets today. The
  areasync mechanics on the host are unchanged.
- **A volume snapshot**:
  1. the `pre_snapshot` exec, through op-guest;
  2. **pause**, which is QMP `stop`;
  3. the mirror vol→work;
  4. **QMP `cont`**;
  5. the push.
- A failed `cont` stops the instance (`volume_unpause_failed`, as today).
- File owners and modes (ADR-191) depend on virtiofsd's privileges (§5.5 step 1).

### 5.10 Detection and reason codes

`probeQEMU` checks, in order:
1. Linux only.
2. `/dev/kvm` exists and opens read-write.
3. The QEMU binary: the first of `qemu-system-<arch>` on PATH, `/usr/libexec/qemu-kvm`, or `qemu-kvm` on
   PATH. This fixes the RHEL gap.
4. `--version`, plus `-machine help` containing the needed machine type.
5. What the VM runtime needs:
   - `/dev/vhost-vsock` opens read-write;
   - `virtiofsd` is found: on PATH, at `/usr/libexec/virtiofsd`, or at `/usr/lib/qemu/virtiofsd`;
   - `passt` is on PATH;
   - the guest bundle checks out (§5.4).

New kind reason codes (stable, never paths):
- `machine_unsupported`;
- `vhost_vsock_missing` and `vhost_vsock_no_access`;
- `virtiofsd_missing` and `passt_missing`;
- `guest_missing` and `guest_mismatch`.

New container reasons: `vm_required`, `vm_not_enabled` and `rootfs_prepare_failed`.

All of them get de/en labels. The operator notes (workload-servers.md §9) explain each one, with the
packages to install on Debian/Ubuntu and RHEL.

### 5.11 Feature flag and version

The new agent feature is `workload_vm`, so the agent version becomes **0.42.0** (a MINOR bump). The
gateway sends vm entries only when the agent declares the feature. The caps sample reports
`workload_require_vm`.

### 5.12 Prepared for surviving agent updates (later)

The later step "VMs survive an agent update" must need no format or protocol change. So this step fixes the
following:
- **The state dir holds everything needed to re-attach**, in `instance.json`:
  - the runtime id, spec hash, CID, and the pids of qemu, virtiofsd and passt;
  - the QMP socket path, the protocol version, the volume and area set, and the started-at time.
- **op-guest's reconnect rule** (§5.6).
- **One code path decides on agent stop:** "stop gracefully" (now) or "detach" (later). Starting qemu is
  isolated behind one launcher, so the later step only has to wrap it in `systemd-run --scope` and add a
  re-attach to the leftovers sweep.
- **The cross-version rule:** a later re-attaching agent must handle `instance.json` and protocol version N
  from agent N−1. So the versions are written now and checked on read.

## 6. Constraints

1. Linux only, on x86_64 and aarch64.
2. QEMU, KVM, virtiofsd and passt come from the distribution. The agent user is in the `kvm` group and can
   open `/dev/vhost-vsock`. Docker is not needed for VM isolation.
3. Fractional CPU is not enforced (§5.8).
4. CI has no KVM, so hardware verification is impossible there.
   - Unit tests use fakes for the backend, QMP, vsock and the registry. The OCI puller is tested against
     an in-process registry.
   - An end-to-end test behind a build tag runs on KVM-capable hosts only.
   - The real-hardware run is tracked as an issue, like #562.
5. The repo rules apply:
   - the architecture docs, in arc42 form:
     - workload-containers (a new section "VM isolation");
     - workload-servers §4/§5/§9;
     - agent-workloads (personal templates on `vm only` servers);
     - a new ADR (the next free one is 192; more if separate decisions warrant);
     - risks, glossary, data-model, api-surface/openapi, config-env;
     - deployment view (the unit's `KillMode`);
   - de/en i18n;
   - archtest allowlists;
   - golangci-lint;
   - Sonar.

## 7. Left to the builder

- The exact backend interface split and the package names.
- The vsock message encoding details, the CID range and the state-dir layout beyond §5.12.
- The QEMU command-line details per arch, the kernel version pin, and the bundle build tooling in the
  operator's `agent-builder` step (§5.4), including the CI job that only checks the build.
- How layer blobs reach the preparation VM, and whether `op-guest` formats ext4 itself.
- Whether the allowlist keys get kind-neutral names, with aliases.
- The test split and the end-to-end harness.

## 8. Path 2 later (not built)

A `disk` image source:
- a qcow2 template package in the catalog, plus a per-instance overlay (`qemu-img create -b`);
- a cloud-init NoCloud seed that the agent generates;
- optionally, `op-guest` installed in the image for the same vsock channel.

It reuses §5.5 to §5.12 unchanged. Definitions would then pick `image` (OCI) or `template` (disk).
