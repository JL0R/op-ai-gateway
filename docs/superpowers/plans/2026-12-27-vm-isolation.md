# VM Isolation for Workload Containers (#510) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `isolation: container | vm` to every workload container definition and a server policy `container allowed | vm only`. With `vm`, the ServerAgent runs the definition's unchanged OCI image in its own QEMU/KVM microVM (direct kernel boot, `op-guest` init, vsock channel, passt networking, virtiofs shares). The agent pulls the image itself, so a VM-only host needs no Docker.

**Architecture:** On the gateway, a new column on each of two tables (`workload_containers.isolation`, `ai_servers.workload_isolation`; migration 169) feeds an *effective isolation*. That value drives the effective state, the document (sent when `docker` OR `vm` is enabled) and the spec hash. In the agent, `wlrt` stays the one runtime. Its `dockerAPI` seam becomes a per-container `backend`, implemented by the existing Docker client and by a new `wlrt/vm` package, and the router dials through that backend. `wlrt/vm` builds a read-only ext4 rootfs per image digest inside a one-off preparation VM. It then boots one VM per instance and talks to `op-guest` over a small vsock protocol (`internal/vmproto`). The operator's `agent-builder` step builds the guest bundle from pinned upstream sources (Alpine `linux-virt` kernel, initramfs with `op-guest` + static `mke2fs`, `guest.json`, `SOURCES`). The gateway serves it beside the agent binaries, and the same step compiles its hashes into the Linux agents. The repo ships no GPL binary.

**Tech Stack:** Go 1.26 (gateway, server-agent, `golang.org/x/sys/unix` for vsock/netlink/mount, `klauspost/compress/zstd`, which is already a dependency), SQLite/PostgreSQL/memory stores, React + TypeScript portal (vitest), QEMU ≥ 7.2, virtiofsd, passt, GitHub Actions.

**Spec:** `docs/superpowers/specs/2026-12-27-vm-isolation-design.md` (approved, binding).

## Global Constraints

Values copied from the spec, plus the repo rules. Every task implicitly includes this section.

- Agent version **0.42.0** (MINOR: new feature `workload_vm`). Bump once, in Task 2; nothing else declares a version.
- Agent config defaults:
  - `workload_vm_scratch_mb` **512**
  - `workload_vm_overhead_mb` **96**
  - `workload_vm_rootfs_max_mb` **8192**
  - `workload_vm_guest_dir` **`/usr/lib/op-ai-server-agent/guest`**
  - `workload_require_vm` default false
  - `workload_vm_dir` default: `vm` beside the runtime cache, `filepath.Join(filepath.Dir(cfg.RuntimeCachePath), "vm")`. This default is a plan decision; the spec names the key but gives no default.
    - `internal/config` has no dedicated data or state dir key. The agent's de-facto state dir is the directory of `runtime_cache` (`RuntimeCachePath`, resolved beside the config file, config.go:929-938). `WorkloadCachePath`, `TransferCachePath` and `InstallLedgerPath` already derive from it (config.go:1729-1747).
    - Under the documented unit (`StateDirectory=op-agent`, config `/var/lib/op-agent/server-agent.json`, `"runtime_cache": "server-agent-runtime.cache.json"`, server-agent/README.md:1642-1676) this gives `/var/lib/op-agent/vm`. That path is writable by `op-agent` and well inside the 64-byte cap.
    - An empty `runtime_cache` puts the default beside the binary, the same failure the README already warns about for the runtime cache. Every `workload_vm_dir` check (absolute, ≤ 64 bytes, overlap) runs only with `workload_allow_qemu`, so a derived default never fails startup on a host without VMs.
- Networking: IPv4 only. One passt per instance with `--no-map-gw`, no inbound forwards, no tap, no bridge, no CAP_NET_ADMIN. Guest address `10.0.2.15/24`, gateway `10.0.2.2`, DNS `10.0.2.3` (passt `--dns-forward`). These addresses are plan decisions.
- Machine: `-machine q35` on x86_64 and `-machine virt` on aarch64, with KVM and `-cpu host`. Use `-nodefaults` and no display or USB. QMP goes on a unix socket, and the serial console goes into a 64 KiB ring (diagnostics only, never user logs).
- Stop: SIGTERM by op-guest, then SIGKILL after the **10 s** grace, then QMP `quit`, then SIGKILL of qemu, then the helpers. The final volume and area push happens before the removal; that order is unchanged.
  - One vm `Stop` is bounded by `vm.MaxStopDuration(grace)` = grace + 2 s (guest reply slack) + 5 s (QMP quit) + 2 s (helpers TERM then KILL) = **19 s** at the 10 s grace.
  - `wlrt` closes the remaining VMs under `vmCloseTimeout = vm.MaxStopDuration(stopGrace) + 5*time.Second` = **24 s**. When its ctx expires, `CloseAll` SIGKILLs every qemu and helper still alive before it returns.
  - The unit's `TimeoutStopSec=90` = 45 s `areaShutdownTimeout` (which includes the VM stops of instances with areas) + 24 s `vmCloseTimeout` + 21 s slack.
  - Processes started by the `Launcher` are never bound to a context: `Start(ctx, …)` uses ctx for the spawn only (no `exec.CommandContext`). Otherwise `handleClose`'s `r.cancelCtx()` would kill every qemu before the graceful `CloseAll`.
- Readiness: HTTP 2xx on `health_path`, otherwise a TCP connection held open **250 ms**, probed through the vsock dialer.
- Sizing:
  - vCPUs = `max(1, ceil(cpu_millis / 1000))`, default 1; fractional CPU is not enforced.
  - Admission counts `memory_mb + workload_vm_overhead_mb`.
  - The container-count limit is shared.
  - A running preparation VM counts toward memory.
- Rootfs:
  - Written to `<workload_vm_dir>/rootfs/<digest>.img`, owned by the agent and read-only.
  - Each instance's overlay upper layer is a tmpfs capped at `workload_vm_scratch_mb`.
  - Blobs are kept in `<workload_vm_dir>/blobs/sha256/`.
  - The instance state dir is `<workload_vm_dir>/run/<runtime id>/instance.json`.
- CIDs: allocated from a range and never reused while a state dir exists. Within the process a reserved CID stays held until `Release`, which covers the window before `instance.json` is written and the preparation VMs.
- State dirs: every VM process the agent starts has one, instances and preparation VMs alike (`InstanceState.Kind` `instance` | `prep`). The startup sweep kills both kinds of leftover.
- Fake clocks: `opguest` and `wlrt/vm` use the same `clock` seam as `wlrt` (runtime.go:132-143: `Now()` plus `AfterFunc(d, f) timer`). Every grace, timeout and bound in their tests is asserted on the fake clock, never on wall time.
- Kind reason codes, stable and never paths:
  - `machine_unsupported`
  - `vhost_vsock_missing`, `vhost_vsock_no_access`
  - `virtiofsd_missing`, `passt_missing`
  - `guest_missing`, `guest_mismatch`
- Container reasons: `vm_required`, `vm_not_enabled`, `rootfs_prepare_failed`. The gateway regex `^[a-z_]{1,64}$` already accepts them.
- Two keys: the `vm` kind needs portal enablement AND `workload_allow_qemu` AND detection. On the agent, the stricter of portal policy and `workload_require_vm` wins.
- Only digest-pinned images are pulled. The agent-local allowlist (`workload_docker_allowed_images` + `workload_docker_allow_gateway_images`) applies unchanged, and the keys are **not** renamed (YAGNI).
- New ADRs start at **ADR-192**.
  - Before finalizing, merge `origin/main` and check the highest ADR, the migration number and the agent version. Serial PRs collide on all three.
- Repo rules:
  - golangci-lint **v2.15.0**: `golangci-lint fmt --diff` plus `golangci-lint run` in every touched module (gofumpt, gocritic).
  - Update the server-agent archtest `allowedDeps` (`server-agent/internal/archtest/arch_test.go`) in the same task that adds an import edge.
  - Portal strings get de and en together in `gateway/frontend/src/i18n.ts`.
  - The frontend TS lib predates ES2023: no `findLast`, `toSorted` or `toReversed`. Run `npm run format:check`, `npm run lint`, `npm run build` and `npm test`.
  - Use English for every piece of repo text (code, commits, docs, PRs).
  - No commit or PR names Claude, and there are no co-author trailers. Grep before pushing.
  - Write substantive commit bodies: the squash merge takes the description from the commit body.
  - `docs/superpowers/` and `docs/implementation-status.md` are branch-local. Remove them before the PR. Update `implementation-status.md` after each phase.
  - Store and migration changes run the Postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@127.0.0.1:5432/op_test?sslmode=disable` against `postgres:17-alpine`.
- Test platforms:
  - CI has no KVM. Unit tests use fakes for QMP, vsock, the launcher and the registry.
  - **darwin** runs every portable test.
  - **LINUX** means the container below, run from the worktree root. Check `docker info` first; if Docker Desktop is not running, ask the user before starting it.

    ```bash
    LINUX='docker run --rm -v '"$PWD"':/src -v '"$(go env GOMODCACHE)"':/go/pkg/mod -w /src/server-agent -e GOFLAGS=-mod=mod -e GOPROXY=off golang:1.26'
    $LINUX go test ./internal/...
    ```
  - **KVM** means only the `kvm_e2e` suite (Task 21) on a KVM host.
  - Unix-socket tests on darwin create sockets under `os.MkdirTemp("/tmp", …)`, because the macOS `t.TempDir()` path exceeds `sun_path`.

## Review Focus

These five failure modes are implied by the spec but no natural test would catch them. Most likely first:

1. **The host resolver is the systemd-resolved stub `127.0.0.53`** (the Ubuntu default). The guest must still resolve names. A resolver address passed through as-is is unreachable with `--no-map-gw`. Pinned in Task 12 (`TestPasstArgsForwardDNS`), Task 11 (`TestGuestResolvConfUsesForwardedDNS`) and Task 21 (`TestKVMDNSViaHostStubResolver`).
2. **Unix socket paths overflow `sun_path` (108 bytes).** The default dir plus a 63-character instance id (`ctr_` + 32 hex + `-u-` + 24 hex) plus `/qmp.sock` would exceed it on every default install. Pinned in Task 12 (`TestSocketPathsFitSunPath`) and Task 2 (`TestWorkloadVMDirTooLong`).
3. **Several per-user instances of a new image start at once.** Exactly one preparation VM must run, and all instances must use its result. Pinned in Task 13 (`TestEnsureConcurrentSameDigestPreparesOnce`).
4. **The agent stops or crashes during a preparation VM.** A half-written image must never be accepted as `<digest>.img` later. Pinned in Task 13 (`TestEnsureCancelledDuringPrepRemovesTmp`, `TestStartupSweepRemovesStaleTmp`).
5. **Layers with whiteouts and opaque dirs, including an opaque marker listed after its own layer's children.** Deleted files must not reappear, and same-layer files must not vanish. Pinned in Task 10 (`TestApplyLayerWhiteoutRemovesLower`, `TestApplyLayerOpaqueDirKeepsSameLayerEntries`) and Task 21 (`TestKVMWhiteoutImage`).

---

## Phase 1: Agent detection, config, feature, version

### Task 1: QEMU detection fix and VM runtime checks

**Files:**
- Modify: `server-agent/internal/workload/qemu.go` (whole file), `server-agent/internal/workload/probe.go:22-34` (reasons), `:37-52` (Options), `:139-154` (`probe`)
- Test: `server-agent/internal/workload/qemu_test.go`, `server-agent/internal/workload/probe_test.go`
- Modify: `server-agent/internal/sample/sample.go:209-222` (`WorkloadCaps`)

**Interfaces:**
- Produces:
  - Reason constants in package `workload`:
    - `ReasonMachineUnsupported="machine_unsupported"`
    - `ReasonVhostVsockMissing="vhost_vsock_missing"`, `ReasonVhostVsockNoAccess="vhost_vsock_no_access"`
    - `ReasonVirtiofsdMissing="virtiofsd_missing"`, `ReasonPasstMissing="passt_missing"`
    - `ReasonGuestMissing="guest_missing"`, `ReasonGuestMismatch="guest_mismatch"`
  - New `Options` fields:
    - `Run func(ctx context.Context, bin string, args ...string) (string, error)`: default runs with a 3 s timeout and `WaitDelay` 1 s, like `runVersion`.
    - `GuestCheck func(ctx context.Context) string`: "" means usable; nil means `guest_missing`.
    - `RequireVM bool`.
  - `type VMHost struct{ QEMU, Virtiofsd, Passt, Machine, Arch string }`. `Arch` is the QEMU/kernel vocabulary `x86_64` or `aarch64`; it selects the machine and the console. The guest bundle uses GOARCH (`amd64`/`arm64`, Task 17).
  - `func (p *Prober) VMHost(ctx context.Context) (VMHost, string)`: the cached probe's resolved tools plus the QEMU kind reason. The reason is "" when usable and `not_allowed` without the opt-in.
  - `sample.WorkloadCaps.RequireVM bool` with JSON `require_vm,omitempty`.

- [ ] **Step 1: Write the failing tests.** Keep the `qemuOpts()` helper and extend it so that `Run` answers `-machine help` with a `q35 …`/`virt …` line and `--help` with `--readonly`.

```go
func TestQEMUBinaryOrder(t *testing.T) // LookPath(qemu-system-x86_64) wins; else Stat("/usr/libexec/qemu-kvm"); else LookPath("qemu-kvm"); VMHost().QEMU equals the found path
func TestQEMUFindsLibexecQemuKVM(t *testing.T) // GOARCH amd64, LookPath fails for qemu-system-x86_64 → QEMU == "/usr/libexec/qemu-kvm", Available
func TestQEMUMachineUnsupported(t *testing.T) // -machine help without a line whose first field is "q35" (amd64) / "virt" (arm64) → Reason "machine_unsupported"
func TestQEMUVersionBelow72IsMachineUnsupported(t *testing.T) // "QEMU emulator version 7.1.0" → "machine_unsupported" (-netdev stream needs 7.2)
func TestQEMUVhostVsock(t *testing.T) // Stat("/dev/vhost-vsock") fails → "vhost_vsock_missing"; OpenRW fails → "vhost_vsock_no_access"
func TestQEMUVirtiofsdLocations(t *testing.T) // PATH, then /usr/libexec/virtiofsd, then /usr/lib/qemu/virtiofsd; none → "virtiofsd_missing"; `--help` without "--readonly" → "virtiofsd_missing"
func TestQEMUPasstMissing(t *testing.T) // LookPath("passt") fails → "passt_missing"
func TestQEMUGuestCheck(t *testing.T) // GuestCheck nil → "guest_missing"; returns "guest_mismatch" → that reason; "" → Available
func TestQEMUCheckOrder(t *testing.T) // table in spec §5.10 order: start with every check failing, then fix one check per row and assert the NEXT reason:
                                      // all failing → unsupported_os; Linux → kvm_*; + /dev/kvm → qemu_binary_missing; + binary → machine_unsupported;
                                      // + machine → vhost_vsock_*; + vsock → virtiofsd_missing; + virtiofsd → passt_missing; + passt → guest_*; + guest → Available
func TestCapsReportRequireVM(t *testing.T) // Options{AllowQEMU:true, RequireVM:true} → Caps().RequireVM == true
```

- [ ] **Step 2: Confirm they fail.** Run `cd server-agent && go test ./internal/workload/ -run 'QEMU|RequireVM'` (darwin). Expected: FAIL (undefined fields and constants).
- [ ] **Step 3: Implement.**
  - In `probeQEMU`, run the checks in the order above.
  - Add `qemuMachine(goarch string) string`, returning `"q35"` or `"virt"`.
  - Parse the version with `^QEMU emulator version (\d+)\.(\d+)`.
  - Cache `VMHost` next to `caps` in `Prober`.
  - Set `c.RequireVM = p.o.RequireVM` in `probe`.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/workload/ ./internal/sample/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): detect qemu-kvm, virtiofsd, passt and vhost-vsock for VM isolation`.

### Task 2: Agent config keys, `workload_vm` feature, version 0.42.0

**Files:**
- Modify: `server-agent/internal/config/config.go`:
  - fields `:304-343`
  - JSON `:673-684`
  - resolve `:861-871`
  - defaults `:1535-1537`, and the derived `WorkloadVMDir` after the path resolution at `:929-938`
  - `validateDirOverlap` `:1783-1810`
  - `Validate` `:1863-1910`
- Modify: `server-agent/internal/agent/features.go` (`since*` constants `~:70-90`, registry `~:700-730`, feature constants `~:915-930`), `server-agent/internal/agent/agent.go:727`
- Modify: `server-agent/main.go:129-139` (prober `RequireVM`)
- Test: `server-agent/internal/config/config_test.go`, `server-agent/internal/agent/features_test.go`

**Interfaces:**
- Produces `config.Config` fields:

  | Field | Key | Env | Default |
  |---|---|---|---|
  | `WorkloadRequireVM bool` | `workload_require_vm` | `OP_AGENT_WORKLOAD_REQUIRE_VM` | false |
  | `WorkloadVMDir string` | `workload_vm_dir` | `OP_AGENT_WORKLOAD_VM_DIR` | `filepath.Join(filepath.Dir(RuntimeCachePath), "vm")` (Global Constraints) |
  | `WorkloadVMGuestDir string` | `workload_vm_guest_dir` | `OP_AGENT_WORKLOAD_VM_GUEST_DIR` | `DefaultWorkloadVMGuestDir = "/usr/lib/op-ai-server-agent/guest"` |
  | `WorkloadVMScratchMB int` | `workload_vm_scratch_mb` | `OP_AGENT_WORKLOAD_VM_SCRATCH_MB` | 512 |
  | `WorkloadVMOverheadMB int` | `workload_vm_overhead_mb` | `OP_AGENT_WORKLOAD_VM_OVERHEAD_MB` | 96 |
  | `WorkloadVMRootfsMaxMB int` | `workload_vm_rootfs_max_mb` | `OP_AGENT_WORKLOAD_VM_ROOTFS_MAX_MB` | 8192 |

- Produces `const DefaultWorkloadVMDirName = "vm"`. The default is applied after `RuntimeCachePath` is resolved, so it is absolute whenever the config path is.
- Produces `agent.FeatureWorkloadVM = "workload_vm"` with `Since: sinceWorkloadVM` (`"0.42.0"`). It is declared unconditionally, like `workload_docker`; whether the host may run VMs travels in the caps.

- [ ] **Step 1: Write the failing tests.**

```go
func TestWorkloadVMDefaults(t *testing.T) // config /tmp/x/server-agent.json with runtime_cache "server-agent-runtime.cache.json", empty env →
                                          // 512, 96, 8192, "/usr/lib/op-ai-server-agent/guest", WorkloadVMDir "/tmp/x/vm", RequireVM false
func TestWorkloadVMDirFollowsRuntimeCache(t *testing.T) // runtime_cache "/var/lib/op-agent/c.json" → WorkloadVMDir "/var/lib/op-agent/vm"; an explicit workload_vm_dir wins
func TestWorkloadVMEnvOverridesFile(t *testing.T) // env wins over file for all six keys
func TestWorkloadVMDirMustBeAbsolute(t *testing.T) // allow_qemu + "vm" → error naming workload_vm_dir
func TestWorkloadVMDirTooLong(t *testing.T) // allow_qemu + 65-byte dir → error "workload_vm_dir must be at most 64 bytes"; 64 bytes OK (Review Focus 2)
func TestWorkloadVMDirChecksOnlyWithQEMU(t *testing.T) // allow_qemu false + derived default of 80 bytes, or nested in workload_areas_dir → no error
func TestWorkloadVMDirOverlap(t *testing.T) // allow_qemu + equal to or nested with workload_areas_dir → overlap error (role "workload_vm")
func TestWorkloadVMSizesPositive(t *testing.T) // scratch < 16, overhead < 0, rootfs_max < 64 → error
func TestDeclaredFeaturesIncludeWorkloadVM(t *testing.T) // every capabilitiesTemplates entry contains "workload_vm"; Version == "0.42.0"
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/config/ ./internal/agent/ -run 'WorkloadVM|Feature'`. Expected: FAIL.
- [ ] **Step 3: Implement** the fields, resolution and validation (the `workload_vm_dir` checks and its `validateDirOverlap` entry only when `WorkloadAllowQEMU`). Then add the registry entry and the doc comment, set `const Version = "0.42.0"`, and wire `RequireVM: cfg.WorkloadRequireVM` into `workload.New` in `main.go`.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/config/ ./internal/agent/ ./internal/workload/`, then `golangci-lint fmt --diff && golangci-lint run`. Expected: PASS, clean.
- [ ] **Step 5: Commit.** Message: `feat(agent): add VM isolation settings and the workload_vm feature (0.42.0)`.

## Phase 2: Gateway

### Task 3: Migration 169, routing types, stores

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go:204` (register), append `migration169Up` after `:7181-7183`
- Create: `gateway/backend/internal/store/migration169_workload_vm_isolation_test.go`
- Modify: `gateway/backend/internal/routing/workload_containers.go:49-70` (field), `:160-163` (Store method); `gateway/backend/internal/routing/store.go:290-300` (`AIServer`)
- Modify: `gateway/backend/internal/store/sqlite_workload_containers.go:17` (`workloadContainerColumns`), the scan, create and update paths, `:362-370` (new writer next to `SetServerUserAgentsAllowed`)
- Modify: `gateway/backend/internal/store/sqlite_routes.go:35,170,187,471,597` (ai_servers select lists and scans)
- Modify: `gateway/backend/internal/routing/memory_store.go:424`, `gateway/backend/internal/routing/memory_store_workload_containers.go:274-285`
- Regenerate: `gateway/backend/internal/tracing/routingstore_gen.go`
- Test: `gateway/backend/internal/store/workload_containers_conformance_test.go`, `workload_servers_conformance_test.go`, `ai_server_column_parity_test.go`

**Interfaces:**
- Produces in package `routing`:
  - `WorkloadIsolationContainer = "container"` and `WorkloadIsolationVM = "vm"`.
  - `func ValidWorkloadIsolation(s string) bool`: accepts exactly these two values.
  - `func NormalizeWorkloadIsolation(s string) string`: "" becomes container.
  - `WorkloadContainer.Isolation string` and `AIServer.WorkloadIsolation string`.
  - `func EffectiveWorkloadIsolation(c WorkloadContainer, srv AIServer) string`: vm if either is vm.
  - `Store.SetServerWorkloadIsolation(ctx context.Context, serverID, isolation string) error`: an unknown server is `storeerr.ErrNotFound`.
- Migration `{version: 169, name: "workload_vm_isolation", up: migration169Up}`:
  - `addColumnIfMissing` on `workload_containers` with `isolation text not null default 'container'`;
  - and on `ai_servers` with `workload_isolation text not null default 'container'`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestMigration169(t *testing.T) // forEachDialectMigratedTo(t, 168, ...): seed a server + container; migrate; rerun(migration169Up) harmless;
                                    // both columns exist; got container.Isolation == "container" and server.WorkloadIsolation == "container"
func TestWorkloadContainerIsolationRoundTrip(t *testing.T) // conformance, every driver: create with "vm" → read "vm"; update to "container" → read "container"
func TestSetServerWorkloadIsolation(t *testing.T) // conformance: set "vm" → AIServerByID / list readers return "vm"; unknown id → ErrNotFound; other columns untouched
```

  - Extend the parity fixture in `ai_server_column_parity_test.go` with `workload_isolation`, using a distinct value per seeded row (`"container"`, `"vm"`, …), so that a reader dropping or swapping the column fails.

- [ ] **Step 2: Confirm they fail.** Run `cd gateway/backend && go test ./internal/store/ -run 'Migration169|Isolation|Parity'`. Expected: FAIL.
- [ ] **Step 3: Implement** the migration, the readers and writers in all three drivers, and the memory store (keep `WorkloadIsolation` on generic updates, like `UserAgentsAllowed`). Then run `go generate ./internal/tracing/...`.
- [ ] **Step 4: Confirm they pass.** Run the same command, then repeat it with `OP_AI_GATEWAY_TEST_POSTGRES_DSN=… go test ./internal/store/ -run 'Migration169|Isolation|Parity|Conformance'`. Postgres runs via `docker run --rm -d -p 5432:5432 -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=op_test postgres:17-alpine`. Expected: PASS on sqlite, postgres and memory, with no SKIP on the postgres leg.
- [ ] **Step 5: Commit.** Message: `feat(gateway): store a definition's isolation and a server's isolation policy (migration 169)`.

### Task 4: Definitions, effective isolation and state, server policy endpoint

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_containers.go`:
  - `:47-56` (states)
  - `:60-82` (request)
  - `:86-130` (DTO)
  - `:155-246` (validation)
  - `:313-354` (`workloadContainerGatewayState`)
  - `:541-700` (create/update)
- Modify: `gateway/backend/internal/portal/service_agent_templates.go:105-145` (input/DTO), `:466-485` (`agentTemplateState`), `:567-580` (`agentContainerRequest`)
- Modify: `gateway/backend/internal/portal/service_workload_servers.go:56-75` (`WorkloadCaps.RequireVM`), `:120-136` (wire it into the DTO), `:186-230` (parse), `:455-485` (`ServerWorkloadDTO`), append `SetServerWorkloadIsolation` after `:560`; `gateway/backend/internal/portal/service.go:~319` (errors); `gateway/backend/internal/portal/api.go:44`
- Regenerate: `gateway/backend/internal/portal/api_tracing_gen.go`
- Modify: `gateway/backend/internal/gateway/portal_server_endpoints.go:161-190` (new handler), `:248-251` (route), and the error mapping in `writePortalServerError`
- Test: `service_workload_containers_test.go`, `service_agent_templates_test.go`, `service_workload_servers_test.go`, `gateway/portal_workload_servers_endpoints_test.go`

**Interfaces:**
- Consumes (Task 3): `routing.EffectiveWorkloadIsolation`, `ValidWorkloadIsolation`, `Store.SetServerWorkloadIsolation`.
- Produces:
  - Request and DTO fields:
    - `WorkloadContainerRequest.Isolation string` with JSON `isolation`: "" keeps the stored value on update and means container on create.
    - `WorkloadContainerDTO.Isolation`, plus `EffectiveIsolation string` (JSON `effective_isolation`) and `VCPUs int` (JSON `vcpus,omitempty`, set only when the effective isolation is vm).
    - The same `Isolation` on `AgentTemplateInput`, and `Isolation` + `EffectiveIsolation` on `AgentTemplateContainerDTO`.
  - Errors:
    - `ErrContainerIsolationInvalid = errors.New("container.isolation_invalid")`, mapped to 400;
    - `ErrWorkloadIsolationInvalid = errors.New("workload.isolation_invalid")`, mapped to 400.
  - Gateway states: `containerStateVMNotEnabled = "vm_not_enabled"`, `containerStateVMRequired = "vm_required"`, `containerStateVMNotUsable = "vm_not_usable"`. The last one mirrors `docker_not_usable` (the `vm`/`qemu` kind is enabled, but the agent's caps say not allowed or not available; the reason is the caps reason). It is a plan addition, recorded in spec §5.1.
  - `const AgentFeatureWorkloadVM = "workload_vm"`.
  - `WorkloadCaps.RequireVM bool` (JSON `require_vm`), parsed from the caps block. A wrong type leaves it false and the rest of the block parsed. Task 5 consumes it.
  - `func vmVCPUs(cpuMillis *int) int`.
  - `ServerWorkloadDTO` fields:
    - `IsolationPolicy string` (JSON `isolation_policy`);
    - `RequireVM bool` (JSON `require_vm`, the agent's report);
    - `IsolationMismatch bool` (JSON `isolation_mismatch`), true when the caps are known AND `RequireVM != (policy == "vm")`.
  - `func (s *Service) SetServerWorkloadIsolation(ctx context.Context, principal auth.Token, id, isolation string) (ServerDTO, error)`.
  - The endpoint `PUT /api/portal/servers/{id}/workload-isolation` with the body `{"isolation":"container|vm"}`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestWorkloadContainerIsolationValidation(t *testing.T) // "" → container; "vm" accepted on any workload server; "kata" → ErrContainerIsolationInvalid
func TestWorkloadContainerIsolationKeptOnUpdate(t *testing.T) // update with "" keeps "vm"
func TestEffectiveIsolationOnVMOnlyServer(t *testing.T) // server policy vm: container def → EffectiveIsolation "vm"; personal agent template → "vm" too; own field unchanged
func TestWorkloadContainerGatewayStateVM(t *testing.T) // table on effective vm: no vm/qemu kind → vm_not_enabled; agent offline → agent_offline;
                                                       // no workload_vm → agent_unsupported; caps.QEMU !Allowed → vm_not_usable/not_allowed;
                                                       // !Available reason guest_missing → vm_not_usable/guest_missing; docker kind absent is irrelevant
func TestWorkloadContainerGatewayStateVMRequired(t *testing.T) // effective container, docker usable, caps.RequireVM true → vm_required
func TestDisablingVMKindIsNeverRefused(t *testing.T) // SetWorkloadKinds without vm while vm defs exist → OK, defs become vm_not_enabled
func TestVMVCPUs(t *testing.T) // nil→1, 500→1, 1000→1, 1001→2, 4000→4
func TestSetServerWorkloadIsolation(t *testing.T) // manager: OK, hook fired; non-manager → ErrServerNotFound; "x" → ErrWorkloadIsolationInvalid; module off → module error
func TestServerWorkloadIsolationMismatch(t *testing.T) // policy container + require_vm → mismatch true; policy vm + require_vm → false; caps unknown → false
func TestParseWorkloadCapsRequireVM(t *testing.T) // {"require_vm":true} → RequireVM; wrong type → whole block parses, RequireVM false
func TestPortalServerWorkloadIsolationEndpoint(t *testing.T) // PUT 200 with server DTO; GET 405; bad JSON 400; invalid value 400 code workload.isolation_invalid
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/portal/ ./internal/gateway/ -run 'Isolation|GatewayStateVM|VCPUs|VMKind|RequireVM'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `workloadContainerGatewayState` gains the parameter `isolation string` (the effective value). For vm it checks `{vm,qemu}`, `AgentFeatureWorkloadVM` and `caps.QEMU`; for container it keeps the current branch plus the `RequireVM` check.
  - Every caller passes `routing.EffectiveWorkloadIsolation(c, server)`.
  - The policy service mirrors `SetServerUserAgentsAllowed` and then calls `workloadDocumentChanged`.
  - Regenerate with `go generate ./internal/tracing/...`.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(gateway): isolation setting, effective VM state and the server isolation policy`.

### Task 5: Workload document, spec hash, router port rule, caps parsing

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_document.go`:
  - `:38-82` (DTO)
  - `:87-97` (document DTO)
  - `:136-200` (enabled and router-port rules), `:288` (`checkEnabledWorkloadRouterPort`)
  - `:367-388` (`workloadSpecHash`)
  - `:412-435` (`agentWorkloadContainerWith` gains `srvIsolation string`)
  - `:683-725` (`AgentWorkloadDocument`)
- Modify: `gateway/backend/internal/portal/service_agent_instances.go:34-43` (pass the policy), and every other caller of `agentWorkloadContainer[With]` (find them with `grep -n 'agentWorkloadContainer' internal/portal/*.go`)
- Modify: `gateway/backend/internal/portal/service_workload_servers.go:186-230` (parse the status echo `WorkloadContainerStatus.Isolation`)
- Modify: `gateway/backend/internal/gateway/agent_ingest.go:2502,2563` (re-push on a `workload_vm` change)
- Test: `service_workload_document_test.go`, `service_workload_servers_test.go`, `gateway/agent_ingest_workload_test.go`, `service_applications_workload_router_test.go`

**Interfaces:**
- Consumes (Task 4): `AgentFeatureWorkloadVM`, `WorkloadCaps.RequireVM`, `routing.EffectiveWorkloadIsolation`.
- Produces:
  - `AgentWorkloadContainerDTO.Isolation string` with JSON `isolation,omitempty`: only `"vm"` is ever set.
  - `AgentWorkloadDocumentDTO.IsolationPolicy string` with JSON `isolation_policy,omitempty`: only `"vm"`.
  - `workloadSpecHash` adds `Isolation string` with JSON `isolation,omitempty`, set only for vm, so existing container hashes do not move.
  - `func (s *Service) workloadRuntimeKinds(ctx context.Context, srv routing.AIServer) (docker, vm bool, err error)`.
  - `func documentIncludes(effective string, docker, vm, vmDeclared bool) bool`.
  - `WorkloadContainerStatus.Isolation string` (JSON `isolation`). An echo other than "", container or vm drops that field only.

- [ ] **Step 1: Pin the golden value.** On the current code, compute `workloadSpecHash` for a fixture container (generic, port 8080, one env value, one secret). Paste the hex into the new test before you change any code.
- [ ] **Step 2: Write the failing tests.**

```go
func TestWorkloadSpecHashUnchangedForContainer(t *testing.T) // fixture hash == pinned golden hex
func TestWorkloadSpecHashMovesWithIsolation(t *testing.T) // same fixture with Isolation "vm" → different hash
func TestWorkloadDocumentSentWhenOnlyVMEnabled(t *testing.T) // kinds {vm,qemu} only, agent declares workload_vm: router_port set, token set, vm entries with isolation "vm"; container entries absent
func TestWorkloadDocumentOmitsVMEntriesWithoutFeature(t *testing.T) // agent lacks workload_vm → vm entries absent, container entries present
func TestWorkloadDocumentVMPolicyForcesVM(t *testing.T) // policy vm: container def → entry isolation "vm"; doc isolation_policy "vm"; spec_hash differs from the container hash
func TestWorkloadDocumentContainerNeedsDockerKind(t *testing.T) // kinds {vm} + container def → entry absent
func TestWorkloadRouterPolicyPortVMOnly(t *testing.T) // kinds {vm,qemu} + feature declared → policy opens the router port
func TestParseWorkloadContainerIsolationEcho(t *testing.T) // "vm" kept; "x" → field dropped, entry kept
func TestAgentIngestRepushesOnWorkloadVMDeclaration(t *testing.T) // a sample that adds workload_vm triggers PushWorkloadDocument
```

- [ ] **Step 3: Confirm they fail.** Run `go test ./internal/portal/ ./internal/gateway/ -run 'SpecHash|WorkloadDocument|RouterPolicyPortVM|IsolationEcho|WorkloadVMDeclaration'`. Expected: FAIL (except the golden test).
- [ ] **Step 4: Implement.**
  - `AgentWorkloadDocument` sends a document when `docker || vm`, sets the router port and token, and filters entries with `documentIncludes`.
  - `workloadRouterPortInUse` and `workloadRouterPolicyPort` use `docker || vm`.
- [ ] **Step 5: Confirm they pass.** Run `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS. Then run `golangci-lint fmt --diff && golangci-lint run` in `gateway/backend`.
- [ ] **Step 6: Commit.** Message: `feat(gateway): deliver vm entries and the isolation policy in the workload document`.

## Phase 3: The wlrt backend seam

### Task 6: Per-container backend interface and router dialer (Docker unchanged)

**Files:**
- Create: `server-agent/internal/wlrt/backend.go`, `server-agent/internal/wlrt/backend_test.go`
- Modify:
  - `server-agent/internal/wlrt/runtime.go:108-130,147-170` (Options), `:530-547` (`handleClose` → `setContainer(c.be, c.dockerID)`)
  - `lifecycle.go:18-130` (`ctr.be`), `:332-545`, `:665-742`, `:826-930`, `:960-1016`
  - `adopt.go:41-171`, `areas.go:585-597,1487-1580`, `cpu.go:44-90`, `logs.go:700-810`, `stdio_relay.go:176-232`, `volumes.go:594-760`, `router.go:95-110,374-414`
- Test: the existing `server-agent/internal/wlrt/*_test.go` stay as they are, apart from the fake ensurer gaining `Transport()`. `runtime_test.go:1605-1641` keep calling the three-argument `defaultHealthCheck(ctx, addr, path)`, which stays as the tcp wrapper.

**Interfaces:**
- Produces in `wlrt`:

```go
const (IsolationContainer = "container"; IsolationVM = "vm")
// backend is one isolation's instance surface. Docker value types (docker.ContainerInfo, Mount, Stats,
// AttachedStream, CreateConfig, ContainerSummary, *docker.Error reasons) are the runtime's carrier types.
type backend interface {
    dockerAPI
    Kind() string                                   // IsolationContainer | IsolationVM
    Addr(id string, port int) string                // docker: "127.0.0.1:<port>"; vm: "<id>.vsock:<port>"
    Dial(ctx context.Context, addr string) (net.Conn, error)
    Adopts() bool                                   // docker true; vm false (swept, never adopted)
    Usable() string                                 // "" or a kind reason (docker: always "")
}
type dockerBackend struct{ dockerAPI }              // Kind container, Dial = net.Dialer tcp, Adopts true
func (r *Runtime) backendFor(spec ContainerSpec) backend   // Task 7 adds vm; here: docker or nil
func (r *Runtime) vmBackend() backend               // nil here; Task 7 returns r.o.VM
func (r *Runtime) dial(ctx context.Context, network, addr string) (net.Conn, error) // host suffix ".vsock" → r.vmBackend().Dial, errNoVMBackend when nil; else tcp
var errNoVMBackend = errors.New("wlrt: no vm backend")
func (r *Runtime) Transport() http.RoundTripper   // http.DefaultTransport.(*http.Transport).Clone(), Proxy nil, DialContext r.dial
type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)
func tcpReady(ctx context.Context, dial dialFunc, addr string) bool
func healthCheckVia(ctx context.Context, dial dialFunc, addr, path string) bool // one-shot client over dial; HTTP 2xx on path, else tcpReady
func defaultHealthCheck(ctx context.Context, addr, path string) bool            // unchanged signature: healthCheckVia with a tcp net.Dialer
```

  - `ctr` gains `be backend`. It is set in `beginStart` and at adoption, and `c.addr()` returns `c.be.Addr(c.dockerID, c.hostPort)`.
  - `instanceAreas.setContainer(be backend, id string)` (also the call in `handleClose`, runtime.go:542); `stopOrKill(ctx, be backend, id)` and `removeForPush` use the area set's backend.
  - The `ensurer` interface (router.go) gains `Transport() http.RoundTripper`.
  - The runtime's default health check (when `Options.healthCheck` is nil) is `func(ctx, addr, path) bool { return healthCheckVia(ctx, r.dial, addr, path) }`; the `healthCheck` test seam keeps its three-argument type.

- [ ] **Step 1: Write the failing tests.**

```go
func TestRuntimeDialTCPAndNoVMBackend(t *testing.T) // "127.0.0.1:<listener>" connects over tcp; "vm-1.vsock:80" with no vm backend → errors.Is(err, errNoVMBackend), no tcp dial attempted
func TestProxyUsesRuntimeTransport(t *testing.T) // router with a fake ensurer whose Transport records the request → request reached it with path/rest intact
func TestHealthCheckUsesDialer(t *testing.T) // healthCheckVia with a dialer to an in-memory pipe server answering 204 → true; TCP mode holds 250 ms
func TestStopOrKillUsesAreaBackend(t *testing.T) // closeAllAreas calls Stop on the set's backend, not r.o.Docker
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/ -run 'RuntimeDial|Transport|HealthCheckUsesDialer|AreaBackend'`. Expected: FAIL.
- [ ] **Step 3: Implement the mechanical seam.** Every `r.o.Docker` use goes through `c.be`, `ia.be` or `r.dockerBE` (`dockerBackend{o.Docker}` when non-nil). `block()` keeps `r.o.Docker == nil` → `docker_not_usable` for container entries.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/wlrt/... ./...` (darwin), then `$LINUX go test ./internal/wlrt/...`, then `go test ./internal/archtest/`. Expected: every existing test passes unchanged, which proves Docker behaviour is unchanged.
- [ ] **Step 5: Commit.** Message: `refactor(agent): route workload containers through a per-container backend`.

### Task 7: Isolation routing, local `vm only` enforcement, runtime wiring

**Files:**
- Modify: `server-agent/internal/wlrt/policy.go:27-61` (`ContainerSpec.Isolation`), `document.go:11-16` (`Document.IsolationPolicy`), `runtime.go:35-48` (reasons), `:147-170` (Options), `lifecycle.go:191-223` (`block`), `status.go` (echo), `adopt.go:41-62` (per-backend sweep)
- Modify: `server-agent/internal/sample/sample.go:224-268` (`WorkloadContainerStatus.Isolation`)
- Modify: `server-agent/main.go:636-642`, `server-agent/workload_wiring.go:47-80`
- Test: `server-agent/internal/wlrt/runtime_test.go` (new cases in `isolation_test.go`), `server-agent/workload_wiring_test.go`

**Interfaces:**
- Consumes (Task 6): `backend`, `backendFor`, `vmBackend`, `r.dial`, `errNoVMBackend`.
- Produces:
  - Spec and document fields: `ContainerSpec.Isolation string` (JSON `isolation`) and `Document.IsolationPolicy string` (JSON `isolation_policy`).
  - Status echo: `sample.WorkloadContainerStatus.Isolation string` with JSON `isolation,omitempty` (only `"vm"` is set), matching the gateway parse of Task 5.
  - Options: `Options.VM backend` (nil means no vm backend), `Options.RequireVM bool`, `Options.VMOverheadMB int`. `vmBackend()` now returns `r.o.VM`.
  - Reasons: `ReasonVMRequired = "vm_required"`, `ReasonVMNotEnabled = "vm_not_enabled"`, `ReasonRootfsPrepareFailed = "rootfs_prepare_failed"`.
  - `func (s ContainerSpec) isolation() string`: "" becomes container.
  - `block()` order, inserted after the image check:
    1. not vm AND (`RequireVM` OR policy vm) → `{not_permitted, vm_required}`;
    2. vm AND `VM == nil` → `{not_permitted, vm_not_enabled}`;
    3. vm AND `VM.Usable() != ""` → `{stopped, <that reason>}`, with the unavailable code `not_permitted`;
    4. container AND `Docker == nil` → today's `docker_not_usable`.
  - Wiring, split so `package main` tests can read the options (`wlrt.Runtime` exposes none):
    - `func workloadRuntimeOptions(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, prober *workload.Prober) wlrt.Options`: everything `newWorkloadRuntime` sets today (including the available-memory tee on `deps.HostInfo`). It sets `o.Docker` only when `cfg.WorkloadAllowDocker && goos != "windows"`, and `o.RequireVM = cfg.WorkloadRequireVM`, `o.VMOverheadMB = cfg.WorkloadVMOverheadMB`.
    - `func newWorkloadRuntime(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, prober *workload.Prober) *wlrt.Runtime`: `wlrt.New(workloadRuntimeOptions(...))`.
    - `main.go` builds the runtime (and the workload document source) when `cfg.WorkloadAllowDocker || cfg.WorkloadAllowQEMU`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestRuntimeDialRoutesVsockAddrs(t *testing.T) // fake vm backend in Options.VM: dial "vm-1.vsock:80" reaches its Dial with that addr; "127.0.0.1:<listener>" still connects over tcp
func TestBlockVMRequiredByLocalKey(t *testing.T) // RequireVM, container entry → state not_permitted reason vm_required, Docker never called
func TestBlockVMRequiredByDocumentPolicy(t *testing.T) // isolation_policy "vm" + container entry → vm_required (stricter side wins)
func TestRequireVMAllowsVMEntry(t *testing.T) // RequireVM + vm entry + fake VM backend → starts on the VM backend
func TestBlockVMNotEnabledWithoutBackend(t *testing.T) // vm entry, VM nil → not_permitted/vm_not_enabled
func TestBlockVMUnusableReason(t *testing.T) // fake VM Usable() "guest_mismatch" → stopped/guest_mismatch
func TestVMEntryUsesVMBackend(t *testing.T) // fake VM backend records Create; fake Docker records nothing
func TestStatusEchoesIsolation(t *testing.T) // vm entry → status Isolation "vm" (JSON "isolation":"vm"); container → "" and no "isolation" key in the JSON
func TestNewWorkloadRuntimeNoDockerClientWithoutOptIn(t *testing.T) // workloadRuntimeOptions(allow_qemu only, "linux") → Docker nil; allow_docker + "linux" → Docker non-nil; RequireVM and VMOverheadMB copied
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/ . -run 'RuntimeDialRoutes|Block|RequireVM|VMEntry|EchoesIsolation|NoDockerClient'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `backendFor` returns `r.o.VM` for vm. The adoption sweep runs `adoptPipeline` on the docker backend only. The vm backend gets `Sweep` in Task 16.
- [ ] **Step 4: Confirm they pass.** Run `go test ./... && go test ./internal/archtest/`, then `$LINUX go test ./internal/wlrt/...`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): choose the backend by isolation and enforce workload_require_vm`.

## Phase 4: OCI puller

### Task 8: `internal/ocipull`, the agent's own registry client

**Files:**
- Create: `server-agent/internal/ocipull/{ref.go,auth.go,pull.go,cache.go}`, `server-agent/internal/ocipull/{ref_test.go,pull_test.go,registry_test.go}` (in-process `httptest` registry helper)
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/ocipull": {}`)

**Interfaces:**
- Produces:

```go
type Ref struct{ Registry, Repository, Digest string }       // registry-1.docker.io + library/ normalisation
func ParseRef(s string) (Ref, error)                          // must end in @sha256:<64 hex>; tag ignored when a digest is present
type Options struct{ Dir string; Client *http.Client; OS, Arch, Variant string; Now func() time.Time } // Dir = workload_vm_dir; Client nil → http.DefaultClient
                                                                                                      // OS "" → "linux"; Arch "" → runtime.GOARCH; Variant "" → any of "v8"/"" on arm64; Now nil → time.Now
type Layer struct{ Digest, MediaType string; Size int64 }
type Config struct{ Entrypoint, Cmd, Env []string; WorkingDir, User string; ExposedPorts []string }
type Image struct{ Digest string; Layers []Layer; Config Config; RawConfig json.RawMessage }
func New(o Options) *Puller
func (p *Puller) Pull(ctx context.Context, ref, registryAuth string) (Image, error) // errors are *PullError{Reason: "image_pull_failed", Code string}
func (p *Puller) BlobPath(digest string) string                // <Dir>/blobs/sha256/<hex>
func (p *Puller) Remove(keep map[string]bool) error             // GC: delete blobs whose digest is not in keep
var ErrPlatformMissing, ErrDigestMismatch, ErrUnpinned, ErrMediaType error
```

  - Accepted media types:
    - Indexes: OCI index and Docker manifest list v2.
    - Manifests: OCI v1 and Docker v2 schema2.
    - Layers: `application/vnd.oci.image.layer.v1.tar[+gzip|+zstd]` and `application/vnd.docker.image.rootfs.diff.tar.gzip`.
    - Foreign or non-distributable layers are refused.
  - Platform: `os=linux`, `architecture=GOARCH`, and on arm64 variant `v8` or empty.
  - Size limits: manifests and the config ≤ 4 MiB.
  - Blob writes: streamed to `.tmp-<rand>` with sha256 and size checked, then renamed. Concurrent pulls of the same blob are single-flighted.
  - Credentials: `registry_auth` (`{"username","password","serveraddress"}`, either plain JSON or base64) goes only to the ref's registry host and its Bearer token realm, never to a redirect host.

- [ ] **Step 1: Write the failing tests** against `newTestRegistry(t, opts)`, which serves manifests and blobs and can require a Bearer or Basic challenge.

```go
func TestParseRef(t *testing.T) // "nginx@sha256:…" → registry-1.docker.io/library/nginx; "ghcr.io/a/b:1@sha256:…"; "nginx:1" → ErrUnpinned
func TestPullAnonymous(t *testing.T) // image with 2 layers: Image.Layers digests/media types, blobs on disk with matching sha256
func TestPullBearerTokenWithCredentials(t *testing.T) // token endpoint saw Basic user:pass; registry saw Bearer only; no creds sent elsewhere
func TestPullBasicAuth(t *testing.T)
func TestPullIndexPicksHostPlatform(t *testing.T) // amd64 and arm64/v8 cases → the matching manifest's layers
func TestOptionsDefaultPlatform(t *testing.T) // New(Options{Dir}) with OS/Arch/Variant empty → selects linux/runtime.GOARCH from an index that also lists linux/s390x
func TestPullIndexWithoutHostPlatform(t *testing.T) // index lists only linux/s390x → errors.Is(err, ErrPlatformMissing), reason image_pull_failed, no blob fetched
func TestPullRejectsDigestMismatch(t *testing.T) // tampered manifest and tampered blob → ErrDigestMismatch, no file and no .tmp left
func TestPullDockerV2Schema2(t *testing.T)
func TestPullRejectsForeignLayer(t *testing.T) // application/vnd.docker.image.rootfs.foreign.diff.tar.gzip → ErrMediaType
func TestPullBlobRedirectDropsAuth(t *testing.T) // blob 307 to a second host: that host sees no Authorization
func TestPullConcurrentSameBlobOnce(t *testing.T) // two Pulls of the same ref concurrently → each blob GET served once
func TestConfigExtraction(t *testing.T) // Entrypoint, Cmd, Env, WorkingDir, User, ExposedPorts from the config blob
func TestRemoveKeepsReferenced(t *testing.T)
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/ocipull/` (darwin). Expected: FAIL (the package does not exist).
- [ ] **Step 3: Implement** with stdlib `net/http`, `crypto/sha256` and `encoding/json`. Decompression is the guest's job.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/ocipull/ ./internal/archtest/` and `golangci-lint run ./internal/ocipull/...`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): pull digest-pinned OCI images without Docker`.

## Phase 5: vsock protocol and `op-guest`

### Task 9: `internal/vmproto`

**Files:**
- Create: `server-agent/internal/vmproto/{proto.go,proto_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/vmproto": {}`, plus a stdlib-only leaf assertion next to `gwapi`)

**Interfaces:**
- Produces:

```go
const Version = 1
const ControlPort, DataPort uint32 = 1024, 1025
const MaxFrame = 1 << 20
type Msg struct {                 // length-prefixed (4-byte big-endian) JSON
    Type string `json:"type"`     // hello hello_ok start started exited stop signal restart exec exec_status exec_result log prepare prepared error
    Hello *Hello; Start *StartConfig; Exited *Exited; Stop *Stop; Signal *Signal; Exec *Exec; ExecResult *ExecResult
    Log *Log; Prepare *PrepareConfig; Prepared *Prepared; Error *Error   // json tags = snake_case of the field
}
type Hello struct{ Proto int; InstanceID string }
type StartConfig struct{ Argv, Env []string; WorkingDir, User string; Port int; Stdio bool; Mounts []GuestMount; ScratchMB int; Net NetConfig }
type GuestMount struct{ Tag, Target string; ReadOnly bool }
type NetConfig struct{ Address string; Prefix int; Gateway, DNS string }   // 10.0.2.15, 24, 10.0.2.2, 10.0.2.3
type Exited struct{ Code int; Signal string }
type Stop struct{ GraceMS int }
type Signal struct{ Name string }
type Exec struct{ ID string; Argv []string }                           // also the payload of exec_status: Msg{Type:"exec_status", Exec:&Exec{ID}}, Argv empty
type ExecResult struct{ ID string; Running bool; Code int }           // the reply to exec and to exec_status
type Log struct{ Stream string; Line []byte; At time.Time }              // stream "stdout"|"stderr"
type PrepareConfig struct{ Layers []PrepLayer; Config json.RawMessage }
type PrepLayer struct{ Digest, MediaType string }
type Prepared struct{ Bytes int64 }
type Error struct{ Code string }
func WriteMsg(w io.Writer, m Msg) error
func ReadMsg(r io.Reader) (Msg, error)       // > MaxFrame or truncated → error
func CheckHello(h Hello) error               // h.Proto != Version → ErrVersion
type Target struct{ Kind string; Port int }  // "tcp" | "stdio"
func WriteTarget(w io.Writer, t Target) error            // "tcp 8080\n" | "stdio\n"
func ReadTarget(r *bufio.Reader) (Target, error)         // ≤ 32 bytes, port 1–65535
func WriteTargetReply(w io.Writer, code string) error    // "ok\n" | "err <code>\n"
func ReadTargetReply(r *bufio.Reader) error
```

- [ ] **Step 1: Write the failing tests:**
  - `TestFrameRoundTrip`, covering every `Type` with its payload (`exec_status` with `Exec{ID}` only);
  - `TestReadMsgRejectsOversize`, with a length of `MaxFrame+1` → error, before reading the body;
  - `TestReadMsgRejectsTruncated`;
  - `TestCheckHelloVersion`;
  - `TestTargetHeaderRoundTrip`;
  - `TestReadTargetRejectsGarbage` (`"tcp 0"`, `"tcp 70000"`, `"udp 1"`, 40 bytes without a newline);
  - `TestTargetReply`.
- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/vmproto/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/vmproto/ ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): add the vsock protocol shared by agent and guest`.

### Task 10: `op-guest` layer application and rootfs preparation logic (portable)

**Files:**
- Create: `server-agent/internal/opguest/{layer.go,scoped.go,prepare.go,fsops_unix.go}` and `server-agent/internal/opguest/{layer_test.go,prepare_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/opguest": {"internal/vmproto"}`)

**Interfaces:**
- Consumes (Task 9): `vmproto.PrepLayer`.
- Produces:

```go
type FSOps interface {
    Lchown(path string, uid, gid int) error
    Lsetxattr(path, name string, value []byte) error
    Mknod(path string, mode uint32, dev int) error
}
func OSFS() FSOps                                                         // unix syscalls
func ApplyLayer(root string, r io.Reader, mediaType string, ops FSOps) error  // gzip | zstd | plain tar
func ScopedJoin(root, name string) (string, error)                        // resolves symlinks as if root were /
func Prepare(root, blobDir string, layers []vmproto.PrepLayer, cfg json.RawMessage, ops FSOps) (int64, error) // applies in order, writes /.op/config.json, returns bytes used
```

  - The rules, all applied through `ScopedJoin`:
    - `.wh.<name>` removes `<name>` from lower layers;
    - `.wh..wh..opq` removes every child of that dir that was **not** written by the current layer (track the set of paths written in this layer);
    - hard links resolve inside root;
    - modes keep setuid, setgid and sticky;
    - numeric uid/gid go through `Lchown`;
    - PAX `SCHILY.xattr.*` goes through `Lsetxattr`;
    - char, block and fifo nodes go through `Mknod`;
    - dir modes and mtimes are applied in a post-pass;
    - `..` or an absolute name that would escape is refused.

- [ ] **Step 1: Write the failing tests** on darwin with a temp dir and a recording fake `FSOps`.

```go
func TestApplyLayerRegularFilesAndDirs(t *testing.T)
func TestApplyLayerWhiteoutRemovesLower(t *testing.T) // layer1 has /etc/a, /var/b; layer2 has .wh.a in /etc → /etc/a gone, /var/b kept (Review Focus 5)
func TestApplyLayerOpaqueDirKeepsSameLayerEntries(t *testing.T) // layer1 /d/old; layer2 lists /d/new BEFORE /d/.wh..wh..opq and /d/new2 after → old gone, new and new2 kept (Review Focus 5)
func TestApplyLayerHardlink(t *testing.T)
func TestApplyLayerSymlinkScopedToRoot(t *testing.T) // /lib → /usr/lib (absolute), then lib/x.so → lands at <root>/usr/lib/x.so
func TestApplyLayerRejectsEscape(t *testing.T) // "../x" and a symlink chain to "/../../x" → error, nothing written outside root
func TestApplyLayerOwnersModesXattrs(t *testing.T) // fake records Lchown(…,1000,1000); a 04755 file keeps its setuid bit; xattr security.capability recorded
func TestApplyLayerCompressions(t *testing.T) // the same tar as gzip, zstd and plain → identical trees
func TestApplyLayerDevicesViaMknod(t *testing.T)
func TestPrepareWritesConfig(t *testing.T) // /.op/config.json equals cfg bytes, mode 0644
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/opguest/`. Expected: FAIL.
- [ ] **Step 3: Implement** with `archive/tar`, `compress/gzip` and `github.com/klauspost/compress/zstd`.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/opguest/`, then `$LINUX go test ./internal/opguest/` (the LINUX run is root, so add a real-`OSFS` variant of the owners test there, guarded by `os.Geteuid()==0`). Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): apply OCI layers for the guest rootfs (whiteouts, opaque dirs, owners)`.

### Task 11: `op-guest` runtime and `cmd/op-guest`

**Files:**
- Create in `server-agent/internal/opguest/`:
  - portable: `control.go`, `supervisor.go`, `data.go`, `user.go`, `env.go`, `clock.go`;
  - Linux-only: `main_linux.go` (`Main`: PID 1 setup and the mode switch), `init_linux.go` (mounts, modules), `net_linux.go` (netlink, resolv.conf), `root_linux.go` (overlay, shares), `vsock_linux.go` (AF_VSOCK listen), `prepare_linux.go` (mke2fs, mounts, power-off);
  - other OSes: `main_other.go` (`Main` prints "op-guest runs only on Linux" and returns 2);
  - tests: `control_test.go`, `supervisor_test.go`, `data_test.go`, `user_test.go`, `net_test.go`, `fakeclock_test.go`.
- Create: `server-agent/cmd/op-guest/main.go`, one file without build tags: `func main() { os.Exit(opguest.Main()) }`. The import graph is the same on every GOOS, so the archtest (which loads with the host GOOS, loader_test.go:43-50) holds on darwin and on Linux.
- Modify: `server-agent/internal/archtest/arch_test.go` (`"cmd/op-guest": {"internal/opguest"}`; `internal/opguest` → `internal/vmproto` already holds from Task 10, and the portable `control.go` keeps it on every GOOS)

**Interfaces:**
- Consumes (Tasks 9 and 10): `vmproto.*`, `Prepare`, `OSFS`.
- Produces:

```go
type Starter interface{ Start(argv, env []string, dir string, cred Cred, stdio bool) (Proc, error) }
type Proc interface{ Pid() int; Wait() (code int, signal string); Signal(os.Signal) error; Stdin() io.WriteCloser; Stdout() io.Reader }
type Cred struct{ UID, GID uint32; Groups []uint32 }
type timer interface{ Stop() bool }                            // the wlrt clock seam (runtime.go:132-143)
type clock interface{ Now() time.Time; AfterFunc(d time.Duration, f func()) timer }
type realClock struct{}                                        // time.Now, time.AfterFunc
type Guest struct{ ... }                                       // one per VM
type GuestOptions struct{ Starter Starter; LogRingBytes int; clock clock } // clock: tests only; nil → realClock{}
func NewGuest(o GuestOptions) *Guest
func (g *Guest) ServeControl(ctx context.Context, l net.Listener) error   // one active conn; a new hello replaces it
func (g *Guest) ServeData(ctx context.Context, l net.Listener) error      // "tcp <p>" → dial 127.0.0.1:<p>; "stdio" → one at a time, else "err busy"
func ResolveUser(root, user string) (Cred, error)              // "", "name", "uid", "uid:gid", "name:group" via <root>/etc/passwd|group
func MergeEnv(image, start []string) []string                  // start wins; PATH default added when absent
func ResolvConf(dns string) []byte                             // "nameserver <dns>\n"
func Main() int                                                // linux: PID 1 init, never returns on success; other OSes: 2
const guestLogRingBytes = 256 << 10
```

  - The test fake clock (`fakeclock_test.go`): `Advance(d)` fires every `AfterFunc` whose deadline is reached, in deadline order.
  - The reconnect rule (spec §5.6): when the control connection drops, the workload keeps running. Log frames are buffered in a ring of `guestLogRingBytes` that drops the oldest and emits one `log` frame with stream `stderr` noting the dropped count. stdio stdout is not read (back-pressure) until a data connection arrives. Exec results are kept by id until queried with `exec_status` (payload `Exec{ID}`, reply `exec_result`).
  - `cmd/op-guest` behaviour (`opguest.Main` on Linux):
    - It runs as PID 1. It mounts `/proc`, `/sys`, `/dev` (devtmpfs) and `/run`, then loads every module listed in `/lib/modules/modules.order`, in file order, with `unix.FinitModule`, ignoring `EEXIST`. There is no modprobe: the bundle tool (Task 18) writes `modules.order` deps-first and leaves out built-ins, so file order is a valid load order.
    - It reaps zombies, reads `op.mode=run|prepare` from `/proc/cmdline`, and listens on `ControlPort` and `DataPort`.
    - **Run mode:**
      - mount `/dev/vda` read-only with `noload` at `/mnt/lower`;
      - mount a tmpfs of `size=<ScratchMB>m` at `/mnt/scratch`;
      - mount an overlay at `/newroot` and the virtiofs shares by tag at their targets;
      - inside `/newroot`, mount `/proc`, `/sys`, `/dev`, `/dev/pts` and `/dev/shm`, and write `/etc/resolv.conf`;
      - configure `lo` and `eth0` statically over netlink;
      - start the workload with `chroot(/newroot)` and `Cred`.
    - **Prepare mode:**
      - run `/sbin/mke2fs -t ext4 -F -q -E root_owner=0:0 /dev/vda` (the only disk in prepare mode);
      - mount it at `/mnt/out` and mount the virtiofs tag `blobs` read-only at `/mnt/blobs`;
      - run `Prepare`, `sync` and unmount;
      - send `prepared`, then `reboot(LINUX_REBOOT_CMD_POWER_OFF)`.

- [ ] **Step 1: Write the failing tests** (portable, with a fake `Starter` and `net.Pipe`/loopback listeners).

```go
func TestHelloWrongVersionRejected(t *testing.T) // Hello{Proto:2} → Msg error{code:"guest_mismatch"}, conn closed
func TestStartRunsWorkloadAndReportsExit(t *testing.T) // start → started; fake proc exits 3 → exited{code:3}
func TestSupervisorStopGraceThenKill(t *testing.T) // stop{grace 10000}: SIGTERM at once; fake clock Advance(9999 ms) → no SIGKILL; Advance(1 ms) → SIGKILL if still alive; a proc that exits at 5 s gets no SIGKILL
func TestControlReconnectKeepsWorkload(t *testing.T) // drop conn; logs written meanwhile; new hello → workload still running, buffered logs in order
func TestLogRingBoundedWhileDisconnected(t *testing.T) // > 256 KiB written → oldest dropped, one dropped-count frame first
func TestExecSurvivesControlDrop(t *testing.T) // exec started, conn dropped before result; reconnect + exec_status{id} → result code
func TestDataStdioOneAtATime(t *testing.T) // second stdio conn → "err busy"
func TestStdoutHeldUntilDataConn(t *testing.T) // workload writes 1 MiB before any conn → all bytes arrive in order on the first stdio conn
func TestDataTCPDialsGuestLoopback(t *testing.T)
func TestResolveUser(t *testing.T) // names, numeric, uid:gid, missing name → error
func TestMergeEnv(t *testing.T)
func TestGuestResolvConfUsesForwardedDNS(t *testing.T) // ResolvConf("10.0.2.3") == "nameserver 10.0.2.3\n" (Review Focus 1)
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/opguest/`. Expected: FAIL.
- [ ] **Step 3: Implement** the portable code and the Linux files.
- [ ] **Step 4: Confirm they pass.** Run:
  - `go test ./internal/opguest/ ./internal/archtest/`, then `$LINUX go test ./internal/archtest/` (the allowlist must hold on both OSes)
  - `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/op-guest`, and the same with `GOARCH=arm64`; `go build -o /dev/null ./cmd/op-guest` (darwin)
  - `$LINUX go vet ./cmd/op-guest ./internal/opguest`

  Expected: PASS. The mount, netlink and module paths are covered only by KVM (Task 21).
- [ ] **Step 5: Commit.** Message: `feat(agent): op-guest init, supervisor and vsock server`.

## Phase 6: The vm backend

### Task 12: Launcher, argv builders, QMP, CID allocation, state dir

**Files:**
- Create: `server-agent/internal/wlrt/vm/{launch.go,args.go,qmp.go,cid.go,state.go,errors.go,clock.go,vsock_linux.go,vsock_other.go}` plus `{args_test.go,qmp_test.go,cid_test.go,state_test.go,launch_test.go,fakeclock_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/wlrt/vm": {}`: Task 12's files import no module package. Task 13 adds `internal/ocipull` and `internal/vmproto` with the files that import them. `wlrt/vm` never imports `internal/vmguest`: kernel and initramfs paths arrive in `Tools`)

**Interfaces:**
- Produces:

```go
type Tools struct{ QEMU, Virtiofsd, Passt, Machine, Arch, Kernel, Initramfs string } // Arch: x86_64 | aarch64 (VMHost vocabulary)
type LaunchCmd struct{ Path string; Args []string; Stdout, Stderr io.Writer } // Stdout = the serial ring; Stderr = qemu's diagnostics (tail kept for errCIDInUse)
type Process interface{ Pid() int; Wait() error; ExitCode() int; Signal(os.Signal) error }
type Launcher interface{ Start(ctx context.Context, c LaunchCmd) (Process, error) }
    // real: exec.Command (never exec.CommandContext), SysProcAttr{Setpgid: true}, no Pdeathsig.
    // ctx bounds the spawn only; the process outlives ctx (runtime Close cancels its ctx before the graceful CloseAll).
type tailBuffer struct{ ... }                   // io.Writer keeping the last tailBytes bytes
const tailBytes = 4 << 10
func (t *tailBuffer) String() string
func isCIDInUse(stderrTail string) bool         // contains "unable to set guest cid" (case-insensitive)
type Disk struct{ Path string; ReadOnly bool }
type Share struct{ Tag, Socket string }
type MachineSpec struct{ MemoryMB, VCPUs int; Mode string; Disks []Disk; Shares []Share; CID uint32; NetSocket, QMPSocket string }
func qemuArgs(t Tools, m MachineSpec) []string
func virtiofsdArgs(socket, dir string, readOnly bool) []string // --socket-path=S --shared-dir=D --sandbox=none [--readonly]
func passtArgs(socket, pidfile string) []string               // --foreground --one-off --ipv4-only --no-map-gw -t none -u none -a 10.0.2.15 -n 24 -g 10.0.2.2 --dns-forward 10.0.2.3 --socket S --pid P --quiet
type VsockDialer func(ctx context.Context, cid, port uint32) (net.Conn, error) // linux: AF_VSOCK via x/sys/unix + net.FileConn
type QMP struct{ ... }
func DialQMP(ctx context.Context, path string) (*QMP, error)  // greeting + qmp_capabilities
func (q *QMP) Execute(ctx context.Context, cmd string, args any) (json.RawMessage, error)
const cidBase, cidSpan uint32 = 100000, 65536
type cidAlloc struct{ ... }                                                // mutex + held map[uint32]bool + taboo map[uint32]bool
func (a *cidAlloc) Reserve(inUse func() map[uint32]bool) (uint32, error) // skips state-dir CIDs, held and taboo; marks the result held
func (a *cidAlloc) Release(cid uint32)                                     // unmarks held; called after the run and sock dirs are gone (instances and prep VMs)
func (a *cidAlloc) Taboo(cid uint32)                                       // qemu reported the CID in use; also releases it
var errCIDInUse error                                                      // an early qemu exit whose stderr tail isCIDInUse
type Error struct{ Reason string }                                         // errors.go; func (e *Error) Error() string
const (ReasonNotFound = "not_found"; ReasonExited = "exited"; ReasonStartTimeout = "start_timeout"; ReasonGuestMismatch = "guest_mismatch"
    ReasonRootfsPrepareFailed = "rootfs_prepare_failed"; ReasonImagePullFailed = "image_pull_failed"; ReasonImageDigestRequired = "image_digest_required")
func reasonOf(err error) string                                            // *Error reason via errors.As, "" otherwise
type timer interface{ Stop() bool }                                        // clock.go: the wlrt clock seam
type clock interface{ Now() time.Time; AfterFunc(d time.Duration, f func()) timer }
type realClock struct{}
const (KindInstance = "instance"; KindPrep = "prep")
type PIDs struct{ QEMU int; Virtiofsd []int; Passt int }
type InstanceState struct{ Format int; Kind, RuntimeID, SpecHash string; CID uint32; PIDs PIDs; QMPSocket string; Proto int;
    Shares []string; Areas []string; StartedAt time.Time; AgentVersion string } // Format 1; Kind "" reads as instance; a prep VM's RuntimeID is "prep-<16 hex>"
func runDir(dir, runtimeID string) string     // <dir>/run/<runtime id>  (prep VMs: <dir>/run/prep-<16 hex>)
func sockDir(dir string, cid uint32) string    // <dir>/sock/<cid>  (sockets live here: sun_path)
func writeState(dir string, s InstanceState) error  // tmp + fsync + rename
func readState(dir string) (InstanceState, error)    // Format != 1 → errStateFormat, PIDs still returned
```

  - The pinned `qemuArgs` order (a golden test):
    ```
    -nodefaults -no-user-config -nographic -no-reboot
    -machine <q35|virt>,accel=kvm -cpu host -m <MB> -smp <n>
    -object memory-backend-memfd,id=mem,size=<MB>M,share=on -numa node,memdev=mem
    -kernel K -initrd I
    -append "console=<ttyS0|ttyAMA0> panic=-1 quiet op.mode=<Mode>"
    per disk: -drive file=P,format=raw,if=none,id=d<i>[,readonly=on] -device virtio-blk-pci,drive=d<i>
    per share: -chardev socket,id=fs<i>,path=S -device vhost-user-fs-pci,chardev=fs<i>,tag=T
    -device vhost-vsock-pci,guest-cid=<cid>
    -netdev stream,id=n0,server=off,addr.type=unix,addr.path=<net> -device virtio-net-pci,netdev=n0
    -qmp unix:<qmp>,server=on,wait=off
    -chardev stdio,id=ser0,signal=off -serial chardev:ser0
    ```

- [ ] **Step 1: Write the failing tests.**

```go
func TestQEMUArgsX86(t *testing.T)     // golden argv for x86_64/q35/ttyS0
func TestQEMUArgsAarch64(t *testing.T) // golden argv for aarch64/virt/ttyAMA0
func TestPasstArgsForwardDNS(t *testing.T) // contains "--no-map-gw", "--ipv4-only", "--dns-forward","10.0.2.3", "-t","none","-u","none"; no "-T"/"-U" forwards (Review Focus 1)
func TestVirtiofsdArgsReadonly(t *testing.T)
func TestSocketPathsFitSunPath(t *testing.T) // 64-byte dir, cid cidBase+cidSpan-1, share index 31 → every socket path < 108 bytes (Review Focus 2)
func TestCIDAllocSkipsStateDirs(t *testing.T) // state dirs hold 100000,100001 → Reserve returns 100002
func TestCIDAllocRetriesOnInUse(t *testing.T) // Taboo(100002) after errCIDInUse → next Reserve 100003; exhausted range → error
func TestCIDAllocHeldUntilRelease(t *testing.T) // Reserve → 100000 with an empty inUse; a second Reserve (still no state dir) → 100001; Release(100000) → next Reserve 100000
func TestCIDAllocConcurrentReserveDistinct(t *testing.T) // 64 goroutines Reserve with an empty inUse → 64 distinct CIDs (run with -race)
func TestLauncherNotBoundToCtx(t *testing.T) // real launcher starts `sleep 5` with a ctx, cancel ctx → process still alive after 200 ms; then Signal(SIGKILL) (darwin and LINUX)
func TestTailBufferKeepsLast4KiB(t *testing.T) // 10 KiB written → String() is the last 4096 bytes
func TestIsCIDInUse(t *testing.T) // "qemu-system-x86_64: -device vhost-vsock-pci,guest-cid=100002: vhost-vsock: unable to set guest cid: Address already in use" → true; other text → false
func TestInstanceStateRoundTrip(t *testing.T) // every §5.12 field and Kind survive; Format 2 → errStateFormat but PIDs read; Kind "" reads as instance
func TestQMPHandshakeAndExecute(t *testing.T) // fake unix server: greeting, capabilities, "stop" → {"return":{}}
func TestQMPErrorReply(t *testing.T)
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/vm/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Confirm they pass.** Run `go test -race ./internal/wlrt/vm/ ./internal/archtest/` and `$LINUX go test ./internal/wlrt/vm/`. The LINUX run adds `TestVsockDialerCompiles`, which dials CID 1 and expects an error rather than a panic. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): VM launcher, QMP client, CID allocation and instance state`.

### Task 13: Rootfs cache and preparation VM

**Files:**
- Create: `server-agent/internal/wlrt/vm/{rootfs.go,source.go,fakeguest_test.go,rootfs_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/wlrt/vm": {"internal/ocipull", "internal/vmproto"}`: `source.go` imports `ocipull`, `rootfs.go` speaks `vmproto` to the preparation guest)

**Interfaces:**
- Consumes (Tasks 8, 9 and 12): `ocipull.Puller`, `ocipull.Image`, `ocipull.Config`, `vmproto`, `Launcher`, `LaunchCmd`, `VsockDialer`, `cidAlloc` (`Reserve`, `Release`), `qemuArgs`, `virtiofsdArgs`, `writeState`, `runDir`, `KindPrep`, `clock`, and `*Error` with `ReasonRootfsPrepareFailed`/`ReasonImagePullFailed`/`ReasonImageDigestRequired`.
- Produces:

```go
type ImageConfig = ocipull.Config
type Rootfs struct{ Path, Digest string; Config ImageConfig }
type ImageSource interface{ Resolve(ctx context.Context, ref, auth string) (Rootfs, error); Lookup(ref string) (Rootfs, bool) } // the seam a later `disk` source implements
type rootfsCache struct{ ... }
func newRootfsCache(dir string, maxMB int, puller *ocipull.Puller, l Launcher, dial VsockDialer, cids *cidAlloc, tools func(ctx context.Context) (Tools, string), clk clock) *rootfsCache
func (c *rootfsCache) Ensure(ctx context.Context, img ocipull.Image) (Rootfs, error) // single-flight per digest
func (c *rootfsCache) PreparingMB() int
func (c *rootfsCache) Sweep() error                       // removes rootfs/*.img.tmp left by a dead process, and <hex>.img without <hex>.json
func (c *rootfsCache) GC(keep map[string]bool, inUse map[string]bool) error
type ociSource struct{ puller *ocipull.Puller; cache *rootfsCache } // Resolve = Puller.Pull (ErrUnpinned → image_digest_required, else image_pull_failed) + cache.Ensure
func newOCISource(p *ocipull.Puller, c *rootfsCache) *ociSource
const prepMemoryMB, prepVCPUs = 512, 1
const PrepTimeout = 6 * time.Minute // exported for wlrt's check against maxPullExtension (Task 16)
```

  - The `Ensure` flow:
    1. If `<dir>/rootfs/<hex>.img` exists, return it.
    2. Otherwise create a sparse `<hex>.img.tmp` of `RootfsMaxMB` MiB.
    3. Reserve a CID and write `run/prep-<16 hex>/instance.json` (`Kind: "prep"`, CID, then the pids as each process starts), so a leftover after an agent crash is found by the startup sweep (Task 14).
    4. Start a virtiofsd on the blob dir (read-only, tag `blobs`), then qemu in `op.mode=prepare` with the tmp file as its only disk (read-write, `/dev/vda` in the guest).
    5. Send `prepare` over the control port and wait for `prepared` and the qemu exit.
    6. Write `<hex>.json` (config + layers), fsync, chmod 0444, and rename the tmp to `<hex>.img`.
    7. Remove the prep run and sock dirs, then `Release` the CID.
  - Any failure kills qemu and the helpers, removes the tmp, the prep run dir and sock dir, releases the CID and returns `&Error{Reason: ReasonRootfsPrepareFailed}`. ENOSPC from the guest maps to the same reason.
  - Timing: one preparation runs under `PrepTimeout` on the caller's ctx. wlrt calls it from the backend `Pull` on the runtime ctx (not a waiter's), so the time counts as pull time and extends the waiter's deadline up to `maxPullExtension` (540 s). `PrepTimeout` (360 s) leaves at least 180 s of that extension for the registry pull. Past it the waiter gets `start_timeout`, the preparation finishes, and its cached result serves the next start.

- [ ] **Step 1: Write the failing tests** with a fake launcher and a fake guest (`fakeguest_test.go`: an in-process `vmproto` peer reachable through the fake `VsockDialer`, scriptable per test).

```go
func TestEnsureConcurrentSameDigestPreparesOnce(t *testing.T) // 5 goroutines Ensure(same image) → fake launcher saw exactly 1 prepare qemu; all get the same Path (Review Focus 3)
func TestEnsureFailureLeavesNoImage(t *testing.T) // guest answers error{code:"enospc"} → reason rootfs_prepare_failed; no .img, no .tmp, no run/prep-* dir; the CID is released
func TestEnsureCancelledDuringPrepRemovesTmp(t *testing.T) // cancel ctx while the fake guest delays `prepared` → qemu and virtiofsd got SIGKILL; no .img/.tmp; a fresh Ensure prepares again (Review Focus 4)
func TestEnsureTimeoutOnFakeClock(t *testing.T) // fake guest never answers; Advance(PrepTimeout) → rootfs_prepare_failed, processes killed
func TestEnsureWritesPrepState(t *testing.T) // while the prep runs: run/prep-<hex>/instance.json has Kind "prep", the CID and the qemu and virtiofsd pids; gone after success
func TestEnsurePrepCIDHeld(t *testing.T) // during a prep, cidAlloc.Reserve with an empty inUse never returns the prep's CID
func TestStartupSweepRemovesStaleTmp(t *testing.T) // a leftover <hex>.img.tmp is removed by Sweep; an existing <hex>.img without <hex>.json is removed too (Review Focus 4)
func TestEnsureImageReadOnly(t *testing.T) // mode 0444 and the prepare qemu argv has the tmp disk without readonly=on
func TestPreparingMBCountsWhileRunning(t *testing.T) // 512 during prep, 0 after
func TestGCRemovesUnreferenced(t *testing.T) // keep/inUse respected; blobs of removed images go via Puller.Remove
func TestOCISourceUnpinnedRef(t *testing.T) // Resolve("nginx:1") → *Error{image_digest_required}, no prep started
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/vm/ -run 'Ensure|Sweep|Preparing|GC|OCISource'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `ociSource` implements `ImageSource` as Puller + rootfsCache.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/wlrt/vm/ ./internal/archtest/` and `$LINUX go test ./internal/wlrt/vm/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): build one read-only rootfs per image digest in a preparation VM`.

### Task 14: VM instance lifecycle (create, start, stop, crash, sweep)

**Files:**
- Create: `server-agent/internal/wlrt/vm/{backend.go,instance.go,sweep.go,procstat_linux.go,procstat_other.go}` plus `{backend_test.go,sweep_test.go}`

**Interfaces:**
- Consumes (Tasks 12 and 13): `Tools`, `Launcher`, `LaunchCmd{Stdout, Stderr}`, `tailBuffer`, `isCIDInUse`, `errCIDInUse`, `cidAlloc` (`Reserve`, `Release`, `Taboo`), `InstanceState`, `KindInstance`/`KindPrep`, `clock`, `Error` and its reasons, `ImageSource`, `newRootfsCache`, `newOCISource`, `rootfsCache.Sweep`.
- Produces:

```go
type Options struct{ Dir string; Host func(ctx context.Context) (Tools, string)
    Puller *ocipull.Puller   // required unless Source is set; New builds the rootfsCache and Source = newOCISource(Puller, cache)
    Source ImageSource       // tests and a later `disk` source; nil → the OCI source above
    ScratchMB, RootfsMaxMB int; AgentVersion string
    launcher Launcher; dial VsockDialer; clock clock; procStat func(pid int) (cpuNanos, rssBytes uint64, err error) } // unexported: tests only; nil → real
    // no OverheadMB: admission (and its overhead) lives in wlrt
type Mount struct{ Source, Target string; ReadOnly bool }
type InstanceSpec struct{ RuntimeID, Image, SpecHash string; Args, Env []string; MemoryMB, VCPUs, Port int; Stdio bool; Mounts []Mount; Labels map[string]string }
type Info struct{ ID, State string; Running bool; ExitCode int; StartedAt, FinishedAt time.Time; Port int; ImageDigest, User string; Labels map[string]string }
func New(o Options) (*Backend, error)                                            // Puller and Source both nil → error
func (b *Backend) Usable() string
func (b *Backend) Prepare(ctx context.Context, image, auth string) error
func (b *Backend) Create(ctx context.Context, s InstanceSpec) (string, error)   // rootfs missing → Error{not_found}; id "vm-<16 hex>"; Reserve CID (held), writes instance.json (Kind instance)
func (b *Backend) Start(ctx context.Context, id string) error                   // passt, virtiofsd×n, qemu (Stderr → tailBuffer); hello ≤ 30 s; start → started
func (b *Backend) Stop(ctx context.Context, id string, grace time.Duration) error // stop{grace} → wait ≤ grace+stopReplySlack → QMP quit → quitTimeout → SIGKILL; helpers TERM, helperStopTimeout, KILL
func (b *Backend) Kill(ctx context.Context, id string) error
func (b *Backend) Remove(ctx context.Context, id string) error                   // kill if alive, remove run and sock dirs, then cidAlloc.Release
func (b *Backend) Inspect(ctx context.Context, id string) (Info, error)
func (b *Backend) List(ctx context.Context) ([]Info, error)                      // from run/*/instance.json, Kind instance only
func (b *Backend) Sweep(ctx context.Context, graceful func(runtimeID string) bool) error
    // startup: every run/*/instance.json. Kind prep → SIGKILL qemu and virtiofsd, never graceful. Kind instance: graceful → reconnect hello + Stop; else SIGKILL.
    // pids verified by /proc/<pid>/cmdline containing the sock dir; dirs removed, CIDs released; then rootfsCache.Sweep()
func (b *Backend) CloseAll(ctx context.Context)
    // agent stop: agentStopAction per instance, in parallel. When ctx expires, every qemu and helper still alive is SIGKILLed before CloseAll returns.
const stopReplySlack, quitTimeout, helperStopTimeout = 2 * time.Second, 5 * time.Second, 2 * time.Second
func MaxStopDuration(grace time.Duration) time.Duration                          // grace + stopReplySlack + quitTimeout + helperStopTimeout (19 s at 10 s)
type stopAction int; const actionStop stopAction = iota                          // the one decision point; a later "detach" step adds a value
func agentStopAction(*instance) stopAction
func VCPUs(nanoCPUs int64) int                                                    // max(1, ceil(n / 1e9))
func argv(cfg ImageConfig, args []string) []string                                // Entrypoint + (args if non-empty else Cmd)
```

  - The start config the guest receives:
    - `Argv` from `argv`, and `Env` as given (op-guest merges it with the image env).
    - `WorkingDir` and `User` from the image config, plus `Port`/`Stdio` and `ScratchMB`.
    - `Net` = `{10.0.2.15, 24, 10.0.2.2, 10.0.2.3}`.
    - One `GuestMount{Tag: "m<i>", Target, ReadOnly}` per `Mount`.
  - Error mapping: an early qemu exit is `exited` with qemu's code, unless `isCIDInUse(stderr tail)`, which is `errCIDInUse`: `Taboo` that CID and retry with a new one, at most 8 tries. A hello timeout is `start_timeout`; a hello error is `guest_mismatch`.
  - Every wait (hello, grace, quit, helper stop) runs on `b.clock`.

- [ ] **Step 1: Write the failing tests** (fake launcher, fake guest, fake QMP server, fake `procStat`, fake clock).

```go
func TestCreateWithoutRootfsIsNotFound(t *testing.T)
func TestNewNeedsPullerOrSource(t *testing.T) // Options without Puller and Source → error; with Puller → Backend whose source is the OCI source
func TestStartRunsHelpersThenQEMU(t *testing.T) // launch order passt, virtiofsd×len(mounts), qemu; paths from Tools; readonly mounts get --readonly
func TestStartSendsStartConfig(t *testing.T) // image Entrypoint ["/e"], Cmd ["c"], args nil → Argv ["/e","c"]; args ["x"] → ["/e","x"]; Net and mounts as above
func TestStartRetriesCIDInUse(t *testing.T) // first fake qemu writes "…unable to set guest cid: Address already in use" to LaunchCmd.Stderr and exits 1 → second attempt uses another CID; instance.json has the second; the first is taboo
func TestStartHelloVersionMismatch(t *testing.T) // → Error{guest_mismatch}, all processes killed
func TestStartQEMUExitsEarly(t *testing.T) // stderr without the CID text → Error{exited}, no retry
func TestStopOrderTermGraceQuitKill(t *testing.T) // fake guest ignores stop → Advance(10 s + 2 s) → QMP quit; qemu ignores → Advance(5 s) → SIGKILL; helpers TERM, Advance(2 s) → KILL, last
func TestMaxStopDuration(t *testing.T) // MaxStopDuration(10 s) == 19 s
func TestCrashReportedByInspect(t *testing.T) // guest sends exited{code:3} → Inspect Running false, ExitCode 3
func TestQEMUDeathIsCrash(t *testing.T) // fake qemu process ends → Inspect Running false
func TestRemoveFreesCIDAndDirs(t *testing.T) // after Remove: run and sock dirs gone, Reserve with an empty inUse can return that CID again
func TestInstanceStateWrittenForReattach(t *testing.T) // after Start: kind instance, runtime id, spec hash, cid, all pids, qmp socket, proto, shares, started_at, agent version
func TestSweepKillsLeftoversVerifiesCmdline(t *testing.T)
func TestSweepSkipsReusedPid(t *testing.T) // pid alive but cmdline lacks the sock dir → not signalled; dirs removed
func TestSweepGracefulForVolumes(t *testing.T) // graceful("ctr_a") → hello + stop sent before kill
func TestSweepKillsLeftoverPrepVM(t *testing.T) // run/prep-<hex>/instance.json (Kind prep) with live fake pids → SIGKILL, never graceful (graceful not called); dir removed
func TestSweepRemovesStaleRootfsTmp(t *testing.T) // rootfs/<hex>.img.tmp present → gone after Sweep (rootfsCache.Sweep was called)
func TestCloseAllStopsInParallelWithinBound(t *testing.T) // 3 instances whose fake guests exit 2 s (fake clock) after `stop`: all 3 `stop` frames arrive before the clock moves; one Advance(2 s) lets CloseAll return
func TestCloseAllKillsLeftoversOnCtxExpiry(t *testing.T) // a guest and qemu that ignore stop and quit; ctx cancelled → qemu and helpers SIGKILLed, CloseAll returns
func TestVCPUsAndArgv(t *testing.T) // VCPUs(0)=1, 5e8→1, 1e9→1, 1.5e9→2
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/vm/ -run 'Create|NewNeeds|Start|Stop|Crash|QEMUDeath|Remove|Reattach|Sweep|CloseAll|VCPUs'`. Expected: FAIL.
- [ ] **Step 3: Implement.** The real `procStat` reads `/proc/<pid>/stat` (utime + stime in ticks, converted to ns with CLK_TCK 100) and `/proc/<pid>/statm` (RSS × page size).
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/wlrt/vm/` and `$LINUX go test ./internal/wlrt/vm/`. The LINUX run adds `TestProcStatSelf`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): start, stop and sweep workload VMs`.

### Task 15: Exec, logs, stdio, pause, stats, dial

**Files:**
- Create: `server-agent/internal/wlrt/vm/{io.go,io_test.go}`

**Interfaces:**
- Consumes (Task 14): `Backend`, `instance`.
- Produces:

```go
func (b *Backend) Dial(ctx context.Context, addr string) (net.Conn, error)   // "<id>.vsock:<port>" → data conn, WriteTarget tcp, ReadTargetReply
func (b *Backend) Attach(ctx context.Context, id string) (stdin io.WriteCloser, stdout io.Reader, closeFn func() error, err error) // data "stdio"
func (b *Backend) Restart(ctx context.Context, id string, grace time.Duration) error // control restart → started
func (b *Backend) Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error)
     // the dockerAPI.Logs semantics: stderr always, stdout too when stdout is set
     // the runtime's log framing: Docker stdcopy, 8-byte header [1|2,0,0,0,len BE32] + payload
func (b *Backend) AttachStderr(ctx context.Context, id string) (io.ReadCloser, error)
     // the dockerAPI.AttachStderr semantics: stderr frames only (stdcopy-framed, stream 2), callable before Start
     // (frames from the start on are delivered, none missed); the stream ends when the workload exits
func (b *Backend) Pause(ctx context.Context, id string) error    // QMP stop
func (b *Backend) Unpause(ctx context.Context, id string) error  // QMP cont; not paused → nil
func (b *Backend) Exec(ctx context.Context, id string, cmd []string) (execID string, code int, err error) // ctx deadline → execID + DeadlineExceeded
func (b *Backend) ExecRunning(ctx context.Context, execID string) (bool, error)
type Stats struct{ CPUNanos, MemoryBytes uint64 }
func (b *Backend) Stats(ctx context.Context, id string) (Stats, error) // qemu + virtiofsd + passt summed
func (b *Backend) PreparingMB() int
func (b *Backend) RemoveImage(ctx context.Context, ref string) error   // GC of an image no document entry references
```

- [ ] **Step 1: Write the failing tests:**
  - `TestDialTCPHeader` (the fake guest saw `"tcp 8080\n"` and the bytes echo);
  - `TestDialUnknownInstance`;
  - `TestAttachStdioSingle`;
  - `TestLogsStdcopyFraming` (`stdout` true: a stdout line and a stderr line → headers 1 and 2 with lengths; `since` filters out older frames);
  - `TestLogsStdoutFalseIsStderrOnly` (`stdout` false → only stream-2 frames);
  - `TestAttachStderrBeforeStart` (AttachStderr, then Start; the guest's first stderr line arrives as a stream-2 frame; stdout lines never appear; EOF after `exited`);
  - `TestPauseUnpauseQMP`;
  - `TestExecResultAndRunning` (deadline → `ExecRunning` true until the guest reports the result; the query is `exec_status{Exec{ID}}`);
  - `TestStatsSumsHelpers`;
  - `TestRestartWaitsForStarted`.
- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/vm/ -run 'Dial|Attach|Logs|Pause|Exec|Stats|Restart'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/wlrt/vm/` and `$LINUX go test ./internal/wlrt/vm/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): exec, logs, stdio, pause and stats for workload VMs`.

### Task 16: wlrt VM adapter, admission overhead, graceful Close, wiring

**Files:**
- Create: `server-agent/internal/wlrt/backend_vm.go`, `server-agent/internal/wlrt/backend_vm_test.go`
- Modify: `server-agent/internal/wlrt/admit.go:11-40`, `runtime.go:520-547` (`Close`), `adopt.go:41-62`, `lifecycle.go:340-360,913-930` (`r.pulled` keyed per backend; `maybeRemoveImage` on the entry's backend)
- Modify: `server-agent/workload_wiring.go:47-80`, `server-agent/main.go:129-139,636-642`
- Modify: `server-agent/internal/archtest/arch_test.go` (`internal/wlrt` → `internal/wlrt/vm`; main → `internal/ocipull`, `internal/wlrt/vm`)
- Test: `server-agent/workload_wiring_test.go`

**Interfaces:**
- Consumes (Tasks 6, 7, 14 and 15): `backend`, `dockerAPI`, `Options.VM`, `workloadRuntimeOptions`; `vm.Backend` with `Create/Start/Stop/Kill/Remove/Inspect/List/Logs/Attach/AttachStderr/Restart/Stats/RemoveImage/Pause/Unpause/Exec/ExecRunning/Prepare/Dial/Usable/PreparingMB/Sweep/CloseAll`, `vm.Info`, `vm.Stats`, `vm.Error`, `vm.VCPUs`, `vm.MaxStopDuration`, `vm.PrepTimeout`, `vm.Options{Dir, Host, Puller, ScratchMB, RootfsMaxMB, AgentVersion}`.
- Produces:
  - `func NewVMBackend(b *vm.Backend) backend` (exported for the wiring), an adapter `vmBackend struct{ b *vm.Backend }`. Every `dockerAPI` method maps explicitly:

    | `dockerAPI` method | vm mapping |
    |---|---|
    | `Pull(ctx, image, auth)` | `b.Prepare` (registry pull + preparation; counts as pull time) |
    | `CreateNetwork`, `RemoveNetwork` | no-ops (`CreateNetwork` returns the name as id) |
    | `Create(ctx, name, cfg)` | `InstanceSpec{RuntimeID: strings.TrimPrefix(name, docker.NetworkPrefix), Image: cfg.Image, Args: cfg.Cmd, Env: cfg.Env, MemoryMB: cfg.HostConfig.Memory >> 20, VCPUs: vm.VCPUs(cfg.HostConfig.NanoCPUs), Port: <the ExposedPorts key>, Stdio: cfg.OpenStdin, Mounts: <bind mounts only>, Labels, SpecHash: Labels["op.workload.spec"]}` |
    | `Start`, `Stop`, `Kill`, `Remove`, `Restart`, `Pause`, `Unpause`, `Exec`, `ExecRunning`, `RemoveImage` | the same-named vm method |
    | `Inspect` | `docker.ContainerInfo{ID, State, Running, ExitCode, StartedAt, FinishedAt, HostPort: Info.Port, ImageDigest, Labels, User}`; `HostPort` must be the guest port, else `c.hostPort == 0` gives `no_port` (lifecycle.go:607) and `c.addr()` dials port 0 |
    | `ListLabelled(ctx, label)` | `b.List` filtered by the expression `k=v` (`Labels[k] == v`), mapped to `docker.ContainerSummary{ID, Names: []string{"/" + ID}, Image, State, Labels}`; callers pass `op.workload=1` (adopt.go:65) and `op.workload.container=<id>` (lifecycle.go:528) |
    | `Logs(ctx, id, since, stdout)` | `b.Logs` with the same `stdout` flag |
    | `Attach` | `b.Attach` → `*docker.AttachedStream{Stdin, Stdout, Close}` |
    | `AttachStderr` | `b.AttachStderr` (before `Start` for stdio containers, lifecycle.go:506; log follower, logs.go:725) |
    | `Stats` | `vm.Stats` → `docker.Stats{CPUTotalNanos: CPUNanos, MemoryBytes}` |

    Plus `Kind` = vm, `Addr(id, port)` = `id + ".vsock:" + strconv.Itoa(port)`, `Dial` = `b.Dial`, `Adopts` false, `Usable` = `b.Usable`. A `vm.Error` reason becomes `&docker.Error{Reason}` (`not_found` equals `docker.ReasonNotFound`, used by lifecycle.go:478).
  - Optional backend interfaces, asserted by the runtime (the Docker backend implements none):

```go
type preparing interface{ PreparingMB() int }
type closer interface{ CloseAll(ctx context.Context) }
type sweeper interface{ Sweep(ctx context.Context, graceful func(runtimeID string) bool) error }
type pulledKey struct{ kind, image string }   // r.pulled becomes map[pulledKey]bool
```

  - `admit` adds `VMOverheadMB` for every held or pending vm entry, and `pendingMB += p.PreparingMB()` when `r.o.VM` implements `preparing`.
  - Images: `r.pulled[pulledKey{be.Kind(), spec.Image}]` is set on a successful pull. `maybeRemoveImage(be backend, image string)` removes the image on `be` once no current spec on that backend's kind references it, so an image used by both backends is removed per backend.
  - `Close`: after `closeAllAreas` (whose 45 s `areaShutdownTimeout` already covers the VM stops of instances with areas), the vm `closer` runs under `vmCloseTimeout = vm.MaxStopDuration(stopGrace) + 5*time.Second` (24 s).
  - Adoption: `beginAdoption` calls the vm `sweeper` with `func(rid string) bool { return graceful[definitionOf(rid)] }`, the same `graceful` map as the Docker sweep.
  - Wiring in `workloadRuntimeOptions`, with `cfg.WorkloadAllowQEMU && goos == "linux"`:
    - build `p := ocipull.New(ocipull.Options{Dir: cfg.WorkloadVMDir, Client: <clone of http.DefaultTransport, Proxy: http.ProxyFromEnvironment>})` (OS/Arch default to linux/`runtime.GOARCH`);
    - build `vm.New(vm.Options{Dir: cfg.WorkloadVMDir, Host: hostFromProber(prober), Puller: p, ScratchMB: cfg.WorkloadVMScratchMB, RootfsMaxMB: cfg.WorkloadVMRootfsMaxMB, AgentVersion: agent.Version})`;
    - set `o.VM = wlrt.NewVMBackend(b)`. A `vm.New` error is logged and leaves `o.VM` nil, so vm entries are `vm_not_enabled`.
  - `func hostFromProber(p *workload.Prober) func(ctx context.Context) (vm.Tools, string)`: `prober.VMHost` mapped to `vm.Tools`. Kernel and Initramfs stay empty until Task 17, which the probe already reports as `guest_missing`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestVMBackendCreateMapsConfig(t *testing.T) // BuildCreateConfig(spec{memory 256, cpu 1500, port 8080, args, env, mounts}) → InstanceSpec{256, 2, 8080, …}, RuntimeID without "op-wl-"
func TestVMBackendInspectFillsHostPort(t *testing.T) // vm Info{Port 8080} → ContainerInfo.HostPort 8080; c.addr() == "<id>.vsock:8080"
func TestVMBackendListLabelledFilters(t *testing.T) // List with labels {op.workload=1, op.workload.container=a} and {…=b} → "op.workload.container=a" returns only a; "op.workload=1" both
func TestVMBackendLogsFlagPassThrough(t *testing.T) // Logs(stdout false) reaches vm Logs with stdout false
func TestVMBackendAttachStderrBeforeStart(t *testing.T) // stdio vm entry: AttachStderr called before Start; stderr reaches the log hub
func TestVMBackendErrorsKeepReason(t *testing.T) // vm rootfs_prepare_failed → status start_failed/rootfs_prepare_failed; vm not_found → docker.ReasonOf == not_found
func TestVMBackendLogsDemux(t *testing.T) // Logs stream passes through docker.Demux into the log hub, secrets masked
func TestMaybeRemoveImagePerBackend(t *testing.T) // same image on a container entry and a vm entry; forget the vm entry → RemoveImage on the vm backend only; then the container entry → on Docker
func TestAdmitCountsVMOverhead(t *testing.T) // avail 1000, reserve 0: vm 900 refused (900+96 > 1000 − held); container 900 admitted
func TestAdmitCountsPreparingVM(t *testing.T) // PreparingMB 512 lowers what is admitted
func TestCloseStopsVMsGracefully(t *testing.T) // Close → instances with areas stopped via the vm backend before their push; CloseAll called once with a ctx deadline of vmCloseTimeout (24 s); Docker containers untouched
func TestAdoptionSweepsVMNeverAdopts(t *testing.T) // vm leftovers listed → Sweep called with graceful true for a definition with volumes, none adopted
func TestPrepTimeoutBelowPullExtension(t *testing.T) // vm.PrepTimeout + 3*time.Minute <= maxPullExtension
func TestNewWorkloadRuntimeBuildsVMBackendOnLinux(t *testing.T) // workloadRuntimeOptions(allow_qemu, "linux", temp WorkloadVMDir) → Options.VM non-nil, Kind vm; "darwin" → nil
```

- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/wlrt/ . -run 'VMBackend|MaybeRemoveImagePerBackend|AdmitCounts|CloseStopsVMs|AdoptionSweeps|PrepTimeout|BuildsVMBackend'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Confirm they pass.** Run `go test ./... && go test ./internal/archtest/` and `$LINUX go test ./... ./internal/archtest/`, then `golangci-lint fmt --diff && golangci-lint run`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): run vm workload entries in VMs`.

## Phase 7: The guest bundle

### Task 17: Bundle check and probe integration

**Files:**
- Create: `server-agent/internal/vmguest/{check.go,check_test.go}`
- Modify: `server-agent/main.go:129-139` (`GuestCheck`, the vm `Host` composition), `server-agent/workload_wiring.go` (Task 16's `hostFromProber(p *workload.Prober)` becomes `hostFromProber(p *workload.Prober, c *vmguest.Checker) func(ctx context.Context) (vm.Tools, string)`, and `workloadRuntimeOptions` gains the parameter `checker *vmguest.Checker`; until now Kernel and Initramfs were empty, which the probe reports as `guest_missing`)
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/vmguest": {"internal/vmproto"}`; main → `internal/vmguest`)

**Interfaces:**
- Consumes (Tasks 1, 9 and 16): `workload.Options.GuestCheck`, `(*workload.Prober).VMHost`, `vmproto.Version`, `hostFromProber`, `workloadRuntimeOptions`.
- Produces:

```go
var expectedHashes string   // set by -ldflags "-X op-ai-server-agent/internal/vmguest.expectedHashes=<vmlinuz>:<initramfs>:<guest.json>" (sha256 hex); empty in dev builds
type Manifest struct{ Version string `json:"version"`; Proto int `json:"proto"`; Arch string `json:"arch"` }   // guest.json; Arch is GOARCH: "amd64" | "arm64"
type Bundle struct{ Dir, Kernel, Initramfs string; Manifest Manifest }
type Checker struct{ ... }  // caches file hashes by (size, mtime)
func NewChecker(dir, agentVersion, goarch string) *Checker   // main passes cfg.WorkloadVMGuestDir, agent.Version, runtime.GOARCH
func (c *Checker) Check() (Bundle, string)  // "" | "guest_missing" (any file absent) | "guest_mismatch" (version, proto, arch or hash differs, or no compiled hashes)
```

  - Arch vocabulary: `guest.json`, `NewChecker`, the bundle file names (`op-guest-linux-<goarch>.tar.gz`), `hashes-<goarch>.txt` and `/guest-inputs/<goarch>/` all use GOARCH (`amd64`/`arm64`). Only the lock files and `fetch.sh`'s upstream URLs use `x86_64`/`aarch64` (Task 18), and `VMHost.Arch`/`vm.Tools.Arch` keep the QEMU vocabulary.
  - `main` wiring: `GuestCheck = func(context.Context) string { _, r := checker.Check(); return r }`. The vm `Host` combines `prober.VMHost` with `Bundle.Kernel` and `Bundle.Initramfs`.

- [ ] **Step 1: Write the failing tests:**
  - `TestCheckMissingFiles` (each of `vmlinuz`, `initramfs` and `guest.json` absent → `guest_missing`);
  - `TestCheckVersionMismatch`, `TestCheckProtoMismatch`;
  - `TestCheckArchMismatch` (checker `amd64`: `guest.json` arch `arm64` → `guest_mismatch`; arch `x86_64` → `guest_mismatch`; `amd64` → no arch mismatch);
  - `TestCheckHashMismatch`;
  - `TestCheckEmptyExpectedIsMismatch`;
  - `TestCheckOK` (through a test-only `setExpectedHashes`);
  - `TestCheckCachesByStat` (the hash function is called once across two checks, and again after the mtime changes);
  - `TestHostFromProberAddsBundlePaths` (package main: an OK checker → `vm.Tools.Kernel`/`Initramfs` are the bundle paths; a missing bundle → reason `guest_missing`).
- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/vmguest/`. Expected: FAIL.
- [ ] **Step 3: Implement**, then wire it into `main`.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/vmguest/ ./internal/workload/ . ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit.** Message: `feat(agent): verify the guest bundle against hashes compiled into the agent`.

### Task 18: Bundle the guest in the operator's agent-builder step, serve it, check it in CI

The project distributes no GPL binaries: the repo holds only `op-guest` (AGPL), the bundle tool, lock files with pinned upstream URLs and hashes, and build instructions. The operator's own `agent-builder` image fetches the pinned Alpine `linux-virt` kernel and e2fsprogs at **image build time** and builds the static `mke2fs`. `build-agents.sh` assembles the bundle at **deploy time**, before it cross-compiles the agents. It then compiles the bundle hashes into the Linux agents (`-ldflags -X`), so an agent and the bundle served next to it always match. The gateway serves the bundle beside the agent binaries. CI only builds it to check the build, and uploads nothing.

**Files:**
- Create:
  - `server-agent/internal/vmguest/{cpio.go,apk.go,modules.go,bundle.go}` and `{cpio_test.go,apk_test.go,modules_test.go,bundle_test.go}`
  - `server-agent/cmd/op-guest-bundle/main.go` (flags `-arch <goarch> -version -inputs -out -opguest`; imports only `internal/vmguest`)
  - `server-agent/guest/kernel.lock`, `server-agent/guest/e2fsprogs.lock`, `server-agent/guest/fetch.sh` (downloads and verifies the lock entries, builds static `mke2fs`; used by the Dockerfile stage and CI)
- Modify:
  - `gateway/deploy/Dockerfile.agent-builder`:
    - a new stage `guest` (pinned Alpine image by digest) that runs `fetch.sh amd64` and `fetch.sh arm64` into `/guest-inputs/<goarch>/` (`linux-virt.apk`, `mke2fs`, `SOURCES`). `fetch.sh` takes the GOARCH and maps it to the lock-file arch (`amd64` → `x86_64`, `arm64` → `aarch64`);
    - the final stage copies `/guest-inputs/`;
    - `ENV GUEST_INPUTS_DIR=/guest-inputs`;
    - the image stays offline at container start, exactly like the module cache.
  - `gateway/deploy/build-agents.sh`, with a new `build_guest` step that runs **before** `build_set agent`. For each Linux arch in `$TARGETS` it:
    1. builds `op-guest` (`CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build -trimpath -ldflags="-s -w" ./cmd/op-guest`);
    2. runs `go run ./cmd/op-guest-bundle -arch <arch> -version <agent Version> -inputs $GUEST_INPUTS_DIR/<arch> -out $OUT/guest`;
    3. records `hashes-<arch>.txt`;
    4. writes `$OUT/guest/manifest.json` atomically and world-readable (the same pattern as `publish_vsix`), shaped `{"schema":1,"version":…,"built_at":…,"bundles":[{"arch","filename","size","sha256"}]}`.

    `build_set` passes `-X op-ai-server-agent/internal/vmguest.expectedHashes=$(cat hashes-<arch>.txt)` for `linux/<arch>` targets only. A missing `$GUEST_INPUTS_DIR` logs a skip and builds the agents without hashes (they report `guest_mismatch`). That is not an error.
  - `server-agent/internal/archtest/arch_test.go`: `"cmd/op-guest-bundle": {"internal/vmguest"}`.
  - `gateway/backend/internal/gateway/agent_binaries.go:247-261` and a new `guest_bundles.go` beside it:
    - `loadGuestManifest(agentBinaryDir string) (guestManifest, error)`;
    - `func (s *Server) serveGuestBundle(w http.ResponseWriter, r *http.Request, filename string)`.

    `GET /api/portal/agent-binaries/guest/<filename>` falls under the existing prefix route `/api/portal/agent-binaries/` (server.go:2235). `handlePortalAgentBinaryDownload` checks the trimmed target for the prefix `guest/` **before** `loadAgentManifest` and `serveAgentBinary`, and dispatches it to `serveGuestBundle`, so a guest file is never looked up as an agent target. It keeps the same method check, web scope (`scopeGatewayUse`), headers and checksum behaviour as the agent binaries. The agent-binaries list response gains a `guest` block.
  - `gateway/frontend`: the agent download list shows the guest bundles (de/en: "VM guest bundle (Linux, <arch>)"), with a link to the operator notes.
  - `Makefile`: the target `guest-bundle ARCH=…` runs `fetch.sh` into `.guest-inputs/`, then the same bundle step locally (dev and e2e).
  - `.github/workflows/ci.yml`: a new job `guest-bundle` (matrix `amd64`/`arm64`) that runs `fetch.sh` plus the bundle step. It asserts that the tarball holds `vmlinuz`, `initramfs`, `guest.json` (with the agent version) and `SOURCES`, and that `hashes-<arch>.txt` has three hex fields. **It uploads no artifact.**
- Docs: none. Task 18 writes only code, build files and CI. Task 20 owns every doc edit about the bundle (deployment view §7.1/§7.5, `licensing.md`, the operator notes).

**Interfaces:**
- Consumes (Tasks 9, 11 and 17): `cmd/op-guest`, `opguest`'s module loading from `/lib/modules/modules.order`, `vmproto.Version`, `vmguest.Manifest` (`Arch` = GOARCH), `vmguest.expectedHashes`.
- Produces:
  - Lock files:
    - `kernel.lock`: one line per arch, `<arch> <apk url> <sha256> <kernel version> <source apk url> <source sha256>`, using Alpine `linux-virt` for `x86_64` and `aarch64`.
    - `e2fsprogs.lock`: `<tarball url> <sha256>` plus `<alpine image>@sha256:<digest>` for the static build.
    - The implementer fills both with the current upstream releases and their verified hashes.
  - Go functions:

```go
// Each entry is a set of alternative module names; the first one found in modules.dep or modules.builtin satisfies it.
var GuestModules = [][]string{{"virtio_pci"}, {"virtio_blk"}, {"virtio_net"}, {"vmw_vsock_virtio_transport"}, {"virtiofs"}, {"overlay"}, {"ext4"},
    {"crc32c_generic", "crc32c"}} // the crypto-API crc32c that ext4/jbd2 request for metadata_csum (mke2fs default); modules.dep does not list it
func WriteNewc(w io.Writer, entries []CPIOEntry) error         // sorted, mtime 0, uid/gid 0, deterministic
func ExtractAPK(r io.Reader, want func(name string) bool) (map[string][]byte, error) // concatenated gzip tar segments
func ResolveModules(dep, builtin []byte, want [][]string) ([]string, error)
    // modules.dep → load order, deps first, each module once; a wanted name listed in modules.builtin is satisfied and emitted nowhere;
    // a group with no name in modules.dep or modules.builtin → error naming the group; .ko.gz/.ko.zst decompressed to .ko
func BuildBundle(o BundleOptions) (Hashes, error)               // writes vmlinuz, initramfs (newc+gzip: /init = op-guest, /sbin/mke2fs, /lib/modules/*, modules.order = ResolveModules' order), guest.json, SOURCES, op-guest-linux-<goarch>.tar.gz
type BundleOptions struct{ Arch, Version, InputsDir, OutDir, OpGuest string } // Arch is GOARCH (amd64 | arm64); guest.json "arch" = Arch
type Hashes struct{ Kernel, Initramfs, Manifest string }
func (h Hashes) LDFlag() string                                 // "<k>:<i>:<m>"
```

  - Modules: the kernel's own `lib/modules/<ver>/modules.dep` and `modules.builtin` come from the apk. In the pinned `linux-virt` kernel some `GuestModules` may be built in (`=y`); they are satisfied, and op-guest has nothing to load for them. The filesystem keeps mke2fs's default `metadata_csum`, so the crc32c group is always resolved, with its deps. op-guest loads `modules.order` in file order with `finit_module` and has no modprobe (Task 11). Whether the set is complete for the pinned kernel is checked only by the KVM suite (Task 21); a missing module shows there as a failed boot or mount.

- [ ] **Step 1: Write the failing tests:**
  - `TestWriteNewcDeterministic` (two runs produce equal bytes; header fields `070701`, mode, name size, the `TRAILER!!!` entry);
  - `TestExtractAPK` (a synthetic multi-segment apk);
  - `TestResolveModulesOrder` (a fake `modules.dep` with `virtiofs: fuse.ko` → `fuse` before `virtiofs`; a shared dep appears once);
  - `TestResolveModulesBuiltinSatisfied` (`virtio_pci` only in `modules.builtin`, absent from `modules.dep` → no error, not in the order);
  - `TestResolveModulesAlternatives` (`crc32c_generic` absent, `crc32c` in `modules.dep` → `crc32c` and its deps loaded; `crc32c` built in → nothing emitted);
  - `TestResolveModulesMissingIsError` (a group with no name in either file → error naming it);
  - `TestGuestModulesIncludeCRC32C` (`GuestModules` has a group containing `crc32c_generic` and `crc32c`);
  - `TestBuildBundleHashesMatchFiles`;
  - `TestBundleManifestVersion` (`guest.json` has the given version, `vmproto.Version` and arch `amd64` for `Arch: "amd64"`);
  - `TestBundleWritesSources` (`SOURCES` lists the kernel source apk and the e2fsprogs tarball with their hashes);
  - gateway: `TestGuestManifestServed` (list block plus a download with a checksum); `TestGuestManifestAbsentIsEmpty` (no `guest/` dir → no block, no error); `TestGuestBundleRouteNotAnAgentTarget` (`GET /api/portal/agent-binaries/guest/op-guest-linux-amd64.tar.gz` is served from `guest/` even without an agent manifest; `guest/../x` → 404; `serveAgentBinary` is never reached).
- [ ] **Step 2: Confirm they fail.** Run `go test ./internal/vmguest/` in server-agent and the gateway test. Expected: FAIL.
- [ ] **Step 3: Implement:**
  - the tool, `fetch.sh` and the lock files;
  - the Dockerfile stage;
  - `build_guest` with the `-X` wiring in `build-agents.sh`;
  - the gateway manifest and route, and the portal list entry;
  - the Makefile target and the CI job.
- [ ] **Step 4: Confirm they pass.** Run `go test ./internal/vmguest/ ./internal/archtest/` and the gateway package (including `TestGuestBundleRouteNotAnAgentTarget`). If Docker is available, `docker build -f gateway/deploy/Dockerfile.agent-builder .` succeeds. Then run the image with `BUILD_AGENTS=1 AGENT_TARGETS="linux/amd64"` into a temp dir. It must write `guest/manifest.json` and `guest/op-guest-linux-amd64.tar.gz`, and the built agent must report the same hashes (`go version -m` or a `-print-guest-hashes` flag test). Expected: PASS.
- [ ] **Step 5: Commit.** Message: `build: bundle the VM guest in the operator's agent-builder step and serve it`.

## Phase 8: Portal

### Task 19: Isolation controls, policy control, VM badge, reason labels

**Files:**
- Modify: `gateway/frontend/src/api/workloadContainers.ts:25-120` (types, states, `setServerWorkloadIsolation`), `gateway/frontend/src/api/servers.ts:40-69` (reasons, workload block), `gateway/frontend/src/api/agents.ts` (template container `isolation`)
- Modify: `gateway/frontend/src/components/WorkloadContainerEditor.tsx`, `AgentTemplateEditor.tsx`, `WorkloadKindsEditor.tsx:35-125,245-320`, `WorkloadContainersView.tsx`, `components/shared/workloadContainerLabels.ts`
- Modify: `gateway/frontend/src/i18n.ts` (de `~:947`, en `~:7900`, plus the container state and reason keys)
- Test: `WorkloadKindsEditor.test.tsx`, `WorkloadContainersView.test.tsx`, `AgentTemplateEditor.test.tsx`, `api/workloadContainers.test.ts`, `i18n.test.ts`

**Interfaces:**
- Consumes (Tasks 4 and 5): the DTO fields `isolation`, `effective_isolation`, `vcpus`, `isolation_policy`, `require_vm` and `isolation_mismatch`; the states `vm_not_enabled`, `vm_required` and `vm_not_usable`; the endpoint `PUT …/workload-isolation`.
- Produces:
  - `type WorkloadIsolation = 'container' | 'vm'`.
  - `setServerWorkloadIsolation(id: string, isolation: WorkloadIsolation): Promise<PortalServer>`.
  - `WorkloadReason` gains the seven kind codes.
  - The container reason map gains `vm_required`, `vm_not_enabled` and `rootfs_prepare_failed`, plus `guest_mismatch`, `start_timeout` and `exited`, which are already present or new as needed.
  - Behaviour:
    - The editor shows an "Isolation: Container | VM" select. It is disabled and set to VM with a hint when the server policy is `vm`, and it shows the effective vCPU count when VM is selected.
    - The kinds editor shows a "Container allowed | VM only" control, and a mismatch notice when `isolation_mismatch` is set.
    - The containers view shows a "VM" badge when `effective_isolation === 'vm'`.

- [ ] **Step 1: Write the failing tests:**
  - `it('labels every new VM detection reason in de and en')`;
  - `it('PUTs the isolation policy to /workload-isolation')`;
  - `it('shows the policy mismatch notice')`;
  - `it('disables the isolation select on a vm-only server')`;
  - `it('shows a VM badge for an effectively VM-isolated container')`;
  - `it('shows the vCPU count for a VM definition with cpu_millis 1500 as 2')`;
  - `it('sends isolation with the agent template')`;
  - the i18n parity test, which is extended automatically.
- [ ] **Step 2: Confirm they fail.** Run `cd gateway/frontend && npm test -- src/components/WorkloadKindsEditor.test.tsx src/components/WorkloadContainersView.test.tsx src/components/AgentTemplateEditor.test.tsx src/api/workloadContainers.test.ts`. Expected: FAIL.
- [ ] **Step 3: Implement.** Use no ES2023 array methods.
- [ ] **Step 4: Confirm they pass.** Run `npm test && npm run build && npm run lint && npm run format:check`. Expected: all green.
- [ ] **Step 5: Commit.** Message: `feat(portal): isolation and VM-only controls with VM reason labels`.

## Phase 9: Documentation

### Task 20: Architecture docs, ADRs, operator notes

**Files:**
- Modify:
  - `docs/architecture/cross-cutting/workload-containers.md`: a new section "14. VM isolation" (backend, rootfs, guest, vsock, networking, resources, volumes, stop and Close, the surviving-update preparation), plus touch-ups in §1.1, §1.6, §2, §3.1, §3.4, §3.5, §3.6, §4.1, §8 and §9.
  - `docs/architecture/cross-cutting/workload-servers.md`:
    - §4 (policy);
    - §5.1 (the new keys);
    - §5.3 (the detection table with the RHEL fix, replacing the symlink workaround at `:211` and `:335`);
    - §5.4 (`require_vm`);
    - §9 (operator notes per reason code, with packages for Debian/Ubuntu (`qemu-system-x86` or `qemu-system-arm`, `virtiofsd`, `passt`) and RHEL (`qemu-kvm`, `virtiofsd`, `passt`);
    - the `kvm` group, the udev rule `KERNEL=="vhost-vsock", GROUP="kvm", MODE="0660"`, `modprobe vhost_vsock`, QEMU ≥ 7.2, and a virtiofsd that accepts `--readonly`).
  - `docs/architecture/cross-cutting/agent-workloads.md`: personal templates on `vm only` servers, and the IPv4-only parity with §6.3.
  - `docs/architecture/09-architecture-decisions.md`, appending:
    - ADR-192, the isolation switch and the own microVM;
    - ADR-193, agent-pulled OCI images with the rootfs built in a preparation VM;
    - ADR-194, the VM-only server policy with two keys;
    - ADR-195, agent stop stops VMs gracefully (`KillMode=mixed`, prepared for a later detach).
  - `docs/architecture/07-deployment-view.md`:
    - §7.1 (Images): the `guest` stage of `agent-builder` (pinned upstream kernel and e2fsprogs fetched at image build time, the image stays offline at container start);
    - §7.5 (Server-Agent deployment): an excerpt of the agent unit with `KillMode=mixed` and `TimeoutStopSec=90` (45 s `areaShutdownTimeout`, which includes the VM stops of instances with areas, + 24 s `vmCloseTimeout` + 21 s slack), the guest bundle download from the gateway and its install location `workload_vm_guest_dir`, and the `kvm` group. The workload-role paragraph at `:133-140` gets one sentence pointing at it.
  - `server-agent/README.md`:
    - the config table (`:84-92`, beside `workload_allow_qemu`): the six keys with env vars and defaults, including the derived `workload_vm_dir` default and the note that it needs a relative `runtime_cache` (as the existing runtime-cache note at `:1642-1656` says);
    - the agent unit (`:1660-1676`): `KillMode=mixed`, `TimeoutStopSec=90`, `SupplementaryGroups=kvm`, with one sentence on why (systemd signals only the agent first; the agent stops the VMs);
    - a "VM isolation prerequisites" subsection: the packages per distribution, the udev rule and `modprobe vhost_vsock`, and the guest bundle install (download from the gateway, unpack into `workload_vm_guest_dir`).
  - Operator notes for the bundle (moved from Task 18): download it from the gateway's agent download list, install it into `workload_vm_guest_dir`; it must come from the same `agent-builder` run as the agent, otherwise the agent reports `guest_mismatch`.
  - `docs/architecture/05-building-block-view.md`: `wlrt/vm`, `ocipull`, `vmproto`, `vmguest`, `opguest`/`cmd/op-guest`.
  - `docs/architecture/reference/config-env.md:356`: the six keys and their env vars.
  - `docs/architecture/reference/data-model.md:219`: the migration 169 columns and the history row.
  - `docs/architecture/reference/api-surface.md` and `docs/architecture/reference/openapi.yaml`: the new endpoint and the new DTO and document fields.
  - `docs/architecture/12-glossary.md`: VM isolation, isolation policy, guest bundle, op-guest, preparation VM.
  - `docs/architecture/11-risks-and-technical-debt.md`: no hardware run yet (an issue like #562), host LAN reachability parity and egress (#528) also for VMs, the guest kernel patch cadence (pinned, so it must be bumped), and fractional CPU not enforced.
  - `docs/architecture/cross-cutting/licensing.md`: the guest bundle is built on the operator's side from pinned upstream sources (Task 18); the repo ships no GPL binary; `SOURCES` names the upstream source packages; the GPL source duty falls on whoever passes the bundle outside their organisation.
  - `docs/implementation-status.md`.

- Task 20 owns every doc edit of this plan; Tasks 1–19 and 21 change no file under `docs/architecture/` or `server-agent/README.md`.

- [ ] **Step 1: Write the docs.** Each statement must match the code merged in Tasks 1–19 (names, values, reason codes).
- [ ] **Step 2: Verify.** Run `bash scripts/check-docs.sh` (CI "Docs consistency"). Expected: PASS, with the openapi and the index consistent.
- [ ] **Step 3: Commit.** Message: `docs: describe VM isolation (ADR-192 to ADR-195)`.

## Phase 10: End-to-end on KVM

### Task 21: `kvm_e2e` suite, CI compile coverage, final verification

**Files:**
- Create, both with `//go:build kvm_e2e && linux` and in the external test package `vm_test` (so they may import `internal/agent` and `internal/vmguest` without an import cycle):
  - `server-agent/internal/wlrt/vm/e2e_kvm_test.go`;
  - `server-agent/internal/wlrt/vm/e2eimage_test.go` (an in-test image builder: it compiles a tiny static Go HTTP and stdio server into a layer tar and serves it from an in-process registry). It carries the same tag because only the e2e file uses it; untagged, `unused` flags it in the default lint run.
- Modify: `Makefile` (`test-vm-e2e`: needs `OP_VM_E2E_BUNDLE=<dir>` and builds the test binary with the `expectedHashes` ldflag), `.github/workflows/ci.yml` (server-agent step: `go vet -tags kvm_e2e ./...` and `golangci-lint run --build-tags kvm_e2e`)

**Interfaces:**
- Consumes everything above. The tests skip unless `/dev/kvm` and `OP_VM_E2E_BUNDLE` are present.
- Host tools come from `workload.New(workload.Options{AllowQEMU: true, GOOS: "linux", GOARCH: runtime.GOARCH, GuestCheck: …}).VMHost(ctx)`. Kernel and initramfs come from `vmguest.NewChecker(os.Getenv("OP_VM_E2E_BUNDLE"), agent.Version, runtime.GOARCH).Check()`, and the test fails (not skips) on a non-empty reason. So the test binary links `vmguest`, and the `expectedHashes` ldflag of `make test-vm-e2e` is what makes the check pass.

- [ ] **Step 1: Write the tests.**

```go
func TestKVMHTTPWorkloadEndToEnd(t *testing.T) // pull → prepare → start → readiness via Dial → GET returns 200 → Stats CPUNanos > 0 → Stop graceful within 12 s
func TestKVMStdioWorkload(t *testing.T) // Attach, echo round trip, Restart
func TestKVMGuestCannotReachHostLoopback(t *testing.T) // in-guest dial 10.0.2.2:<host listener> and the host's 127.0.0.1 listener → both fail; an outbound public IP is reachable when the network allows
func TestKVMDNSViaHostStubResolver(t *testing.T) // on a host whose resolv.conf names 127.0.0.53, the guest resolves a name (Review Focus 1; skips elsewhere)
func TestKVMWhiteoutImage(t *testing.T) // two-layer image deleting /etc/x → absent in the guest (Review Focus 5)
func TestKVMVolumeSnapshotPause(t *testing.T) // virtiofs share written in the guest, Pause, host reads complete file, Unpause
func TestKVMCloseStopsVMs(t *testing.T) // CloseAll → no qemu/virtiofsd/passt left, state dirs gone
func TestKVMLeftoverSweepAfterKill(t *testing.T) // SIGKILL the test's backend owner, new Backend.Sweep → processes gone
```

- [ ] **Step 2: Confirm they compile.** On darwin, run `go vet -tags kvm_e2e ./internal/wlrt/vm/` (cross-compile with `GOOS=linux`). Run `$LINUX go vet -tags kvm_e2e ./...`. Expected: clean. In CI the suite is compiled only.
- [ ] **Step 3: Run on a KVM host.** Run `make guest-bundle ARCH=amd64 && make test-vm-e2e` (the e2e build passes the local `hashes-amd64.txt` through `-ldflags -X`). Expected: PASS. If no KVM host is available, record that in `docs/implementation-status.md`, and after the PR file the hardware-check issue: this test list, both arches, a Debian/Ubuntu host and a RHEL host.
- [ ] **Step 4: Run the full verification.**
  1. Run `golangci-lint fmt --diff && golangci-lint run && go test ./...` in `server-agent` and in `gateway/backend` (the latter with the Postgres DSN), plus `$LINUX go test ./...` for `server-agent`.
  2. Run `npm test && npm run build && npm run lint && npm run format:check` in `gateway/frontend`.
  3. Run `make sonar-gate`, then `make sonar-findings && make sonar-branch-findings` (judge by the branch-attributed findings).
  4. Merge `origin/main`, then re-check the migration number, the highest ADR and the agent version.
  5. Run `git log origin/main.. | grep -i claude` and expect empty output.
- [ ] **Step 5: Commit.** Message: `test(agent): KVM end-to-end suite for VM isolation`. Before the PR, remove `docs/superpowers/` and `docs/implementation-status.md` in a final `chore` commit.
