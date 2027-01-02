# Architecture Tests

The dependency directions and layer boundaries described in this
documentation are not convention-only: they are enforced by **architecture
tests** that run as ordinary tests inside the existing suites (`go test
./...` and `npm test`), and therefore in CI, with no extra tooling. A change
that introduces a new dependency edge fails a test until the edge is
consciously added to a checked-in allowlist — turning every architectural
change into an explicit, reviewable decision.

No third-party architecture-testing framework is used. The Go side is built
on `golang.org/x/tools/go/packages` (BSD-licensed); the frontend side uses
the TypeScript compiler API that is already a devDependency.

## Go: dependency rules (`internal/archtest` in both modules)

Two test families per module:

1. **Frozen import graph** (`TestAllowlistFrozen`): every internal package's
   set of module-internal imports (production code only, tests excluded) is
   compared against a checked-in allowlist — 68 edges across 29 packages in
   `op-ai-gateway`, 48 edges across 23 packages in `op-ai-server-agent` (counting the
   module root). Any
   NEW edge fails with a message naming it; adding it to the list is the
   deliberate act. The allowlist is frozen **in both directions**: a listed
   edge that no longer exists fails too, so an over-generous entry cannot sit
   there silently permitting an import the package does not actually have.
2. **Forbidden edges** (`TestForbiddenEdges`): explicit never-rules that
   encode the architecture's load-bearing directions even if the allowlist
   is later loosened.

Gateway backend (`op-ai-gateway`):

| Rule | Why |
|---|---|
| no `internal/*` → `cmd/gateway` | the composition root is the top of the graph |
| `routing` ↛ `store`, `portal`, `gateway`, `compat` | routing is domain-core; `store` depends on `routing`, never the reverse |
| `store` ↛ `portal`, `gateway` | persistence sits below the service layer |
| `portal` ↛ `gateway`, `compat` | the service layer never reaches up into HTTP or flavor translation |
| `compat` imports only `inference` among internals | API-flavor knowledge stays contained in the translation layer |
| `geminiwire` imports only `inference` among internals | the Gemini wire types and neutral/Gemini converters stay a leaf that the provider client (and the later inbound endpoint) can share; today only `provider` imports it, and a later importer is a deliberate allowlist edit ([ADR-054](../09-architecture-decisions.md#adr-054--native-google-gemini-dialect-its-own-vendor-id-and-provider-kind-selected-by-the-preset-dialect-field-over-a-leaf-translation-package)) |
| `tracing` ↛ `portal`, `account`, `provider` | those packages' tracing decorators live inside them via the OTel global, precisely to avoid this cycle |
| `inference`, `usage`, `apierror`, `storeerr`, `theme`, `auth`, `benchaudio` import no internal package | leaf vocabulary/utility packages |
| `benchaudio` imports the standard library alone | `internal/benchaudio` is data — the audio benchmark's bundled ASR clip and transcript (`go:embed`) and the reading of its WAV header; a third-party import would put a dependency into every gateway binary for a header parse. Its one importer is `internal/gateway` (the allowlisted edge `gateway → benchaudio`) |
| `github.com/modelcontextprotocol/go-sdk` is imported only by `internal/mcpgw` (so not by `internal/mcpgw/websearch`) | one package owns the MCP SDK, so a major bump or a swap touches one place and no other package grows a hidden dependency on its types |
| `mcpgw` imports only `auth`, `mcpconf` and `routing` among internals; `mcpgw`, `mcpgw/websearch`, `mcpgw/images` ↛ `gateway`, `portal`; `mcpgw/websearch` imports only `mcpgw`, `mcpconf` and `routing` | the MCP core receives narrow interfaces (`Directory`, `CallStore`, `Builtin`, and for container servers `RouterAccess`, `TokenMinter`, `InstanceEnv`) from the gateway, which `*portal.Service` satisfies without `mcpgw` naming it; an edge back would tie the SDK package to the serving path ([MCP Gateway](mcp-gateway.md)) |
| `imagewire` imports only `apierror`; `mcpgw/images` imports only `auth`, `mcpgw`, `mcpconf`, `routing`, `storeerr`, `safefetch` and `imagewire` | the image helpers shared by `gateway` and the MCP image tools stay a leaf, and the image server reaches the gateway only through its `Relay`, `Models`, `Store` and `Sealer` interfaces ([ADR-167](../09-architecture-decisions.md#adr-167--built-in-image-tools-run-as-the-callers-image-request)) |
| `safefetch` imports no internal package; `safefetchtest` has no production importer | `internal/safefetch` is the public-address HTTP client ([ADR-164](../09-architecture-decisions.md#adr-164--web-fetch-and-image-url-inputs-reach-only-public-addresses-pinned-against-rebinding)) and a leaf; `safefetchtest` relaxes its address rule to loopback for tests, so no shipped binary may link it |

Server-agent (`op-ai-server-agent`):

| Rule | Why |
|---|---|
| `gwapi`, `certfiles`, `wslentry` are stdlib-only | leaf contracts (gateway transport, cert-dir file layout, `wsl://` allowlist-entry grammar) shared by the feature packages |
| `collector` ↛ `proxy`, `trust`, `client`, `agent` | telemetry collection is independent of transport and TLS machinery |
| `hostpower` ↛ `agent`, `client`, `config`, `proxy`, `runtime`, `trust` | the Proxmox host service is not an enrolled agent: no gateway contact and no gateway token (it has an optional HTTP listener and a per-VM token store of its own), so it may use only the `collector` RAPL reader and endpoint type ([ADR-115](../09-architecture-decisions.md#adr-115--vm-cpu-power-via-a-host-attributed-synthetic-rapl-tree-over-virtiofs), [ADR-116](../09-architecture-decisions.md#adr-116--hostpower-transports-a-colon-free-windows-virtiofs-tree-and-an-http-endpoint-that-identifies-the-vm-by-bridge-port-or-per-vm-token)) |
| `helper` imports only `collector` and `sample`; ↛ `agent`, `client`, `config`, `proxy`, `runtime`, `trust`, `hostpower` | the root agent helper must stay minimal: it shares the RAPL reader, the SMBIOS parser and the wire types with the agent, and carries its own HTTP server rather than reusing `hostpower`'s, so nothing of the agent's orchestration, transport, config or runtime layers runs as root ([ADR-117](../09-architecture-decisions.md#adr-117--a-root-only-agent-helper-serves-rapl-counters-and-dimms-over-a-peer-checked-unix-socket-so-the-linux-agent-runs-unprivileged)) |
| `sample` imports no internal package | the wire-format vocabulary is a leaf |
| `trust`, `proxy`, `certinstall` do not import each other | their only integration is the shared `certfiles`/`gwapi` leaves and the filesystem contract |

`internal/runtime` (the [agent-managed model runtime](agent-runtime-manager.md))
is a deliberately narrow addition: its only allowed module-internal imports are
`internal/gwapi` and the stdlib-only leaf `internal/wslentry` (the `wsl://`
allowlist-entry grammar, shared by the config warnings, the policy and the
inventory; `internal/config` must not import the runtime to read it). The two
edges toward the runtime are `internal/agent → runtime` and
`main → runtime`. That shape is what keeps the admission policy a pure function
over snapshots — anything the policy would need from the agent's own packages is
a signal it belongs in the manager instead. The reverse edge is impossible
anyway: `internal/agent` declares the feature registry that `internal/runtime`
intersects against, so `runtime → agent` would be an import cycle, which is why
the intersection lives on the `runtime` side.

The storage-server role added five packages to the server-agent allowlist:
`internal/storage` imports only `diskspace`, `pkgfmt`, `resumable`, `sample` and
`transfer`; `internal/transfer` imports only `gwapi`; `pkgfmt`, `resumable` and
`diskspace` are leaves with empty entries. The new edges toward them are
`main → storage`, `main → transfer`, `agent → transfer` (the agent drives the document's
poll and report but never imports `storage`: it reaches it through an interface),
`collector → diskspace` and `config → sample`. `storage` never imports `agent`,
`client`, `config`, `proxy`, `runtime` or `trust`, so the role stays a consumer of the
document and a file store, not a second orchestrator.

The copy-target role added `internal/install`, which imports only `diskspace`, `pkgfmt`,
`resumable`, `sample` and `transfer`; `main → install` is its only importer. It never imports
`trust`: `main` hands it the trust store's `ClientTLSConfig` as a function, so the installer
cannot depend on the CA machinery, and, like `storage`, it never imports `agent`, `client`,
`config`, `proxy` or `runtime`. `storage` and `install` do not import each other; when both
run on one host `main` gives them one shared `diskspace.Reservations`.

`internal/cacheseal` is a further leaf with an empty entry: the AES-256-GCM
seal of one cache value, shared by the runtime-config cache (`runtime → cacheseal`)
and the transfer-document cache (`transfer → cacheseal`); each caller keeps its own
document walk, and `transfer` still never imports `runtime`.

`internal/fsx` is a leaf with an empty entry too: the hardlink counts,
link-support detection and in-use check that `storage` and `install` share,
`TransportKind` (the transport class of `storage` and the mirror forwarder) and
`PathFree`, the path-free text of an error for a log line
([Storage Servers §22](storage-servers.md#22-failure-and-restart-behaviour)).
Besides `storage` and `install`, `transfer`, `mirror` and `mirror/forward`
import it for that (`transfer → fsx`, `mirror → fsx`, `mirror/forward → fsx`);
the mirror's adapters, `serve` and `prefill` reach it through `mirror.PathFree`,
so they gained no edge.

`internal/wlrt/docker` (the workload runtime's Engine API client) is a leaf with an
empty entry. Besides `internal/wlrt`, the host probe `internal/workload` imports it
(`workload → wlrt/docker`) for one pure function, `NegotiateAPIVersion`, so the `docker`
kind probe and the runtime judge an engine's API range by the same rule
([Workload Containers §3.1](workload-containers.md#31-wiring)); the probe keeps its own
HTTP client and never builds a `docker.Client`.

VM isolation ([Workload Containers §14](workload-containers.md#14-vm-isolation)) adds five packages and
two commands with narrow entries. `internal/wlrt/vm` (the VM backend) imports only `internal/ocipull` and
`internal/vmproto`, and `internal/wlrt` gains the edge `wlrt → wlrt/vm`. `internal/ocipull` (the OCI pull)
is a leaf with an empty entry, and `internal/vmproto` (the agent-guest protocol) is a stdlib-only leaf, checked
with `gwapi` and the other stdlib-only leaves. The guest side imports nothing of the agent but the protocol:
`internal/opguest → vmproto` and `internal/vmguest → vmproto`, with the commands `cmd/op-guest → opguest`
and `cmd/op-guest-bundle → vmguest`. The agent's `main` wires them (`main → ocipull`, `main → vmguest`,
`main → wlrt/vm`), so the guest init and the agent never share runtime code.

Workload images ([Workload Images](workload-images.md)) add two packages with narrow entries.
`internal/ociimage` (the OCI image types, the archive reader, the canonical layout and the
platform helpers) imports only `internal/ocipull` and `internal/pkgfmt`; `storage`, `install`,
`wlrt` and `wlrt/vm` import it (`storage → ociimage`, `install → ociimage`, `wlrt → ociimage`,
`wlrt/vm → ociimage`, the last for the disk source's reserved-host check). `internal/wlrt/images`
(the image store) imports only `internal/ociimage`, `internal/ocipull`, `internal/sample`,
`internal/transfer` and `internal/wlrt/docker`; `wlrt` reaches it only through its own
`ImageStore` interface and gains no edge. The agent's `main` wires the store into the installer
and the VM backend (`main → ociimage`, `main → pkgfmt`, `main → wlrt/images`).

`internal/rpcrelay` (the byte relay in front of a llama.cpp RPC cluster member,
[Agent-Managed Model Runtime §3.6](agent-runtime-manager.md#the-relay)) is a
leaf: its allowlist entry is empty, and its one importer is `internal/agent`
(the edge `agent → rpcrelay`). It is network-facing code that admits or refuses
peers, so it stays a self-contained package that knows nothing of the runtime:
the agent tells it the allowlist and the target, and it reports holds, breaches
and stalls back through callbacks.

Two structural consequences of these rules that read like DRY violations and are
not:

- The runtime **domain types** (`RuntimeSpec`, `RuntimeSpecGPU`,
  `CoResidencyRule`, `ServerGPUBudget`, `ServerRuntimeReport`) and the
  `RuntimeStore` interface live in `internal/routing`, while their SQL
  implementation lives in `internal/store` — because `routing ↛ store`.
- `internal/portal` carries its **own small copy** of the agent-capabilities
  parse struct rather than reusing the gateway's, because `portal ↛ gateway`.
  The two derived feature lists that result are separate state with separate
  consumers, by design.

## Frontend: layer boundaries (`src/arch.test.ts`)

A Vitest test walks `src/**/*.{ts,tsx}` (tests excluded), extracts static
imports via the TypeScript compiler API, and asserts:

| Rule | Why |
|---|---|
| `src/api/**` imports nothing from `components/**`, `App.tsx`, `i18n.ts`, `theme/**` | the HTTP client layer is a leaf over `fetch` |
| `i18n.ts` and `currency.ts` import nothing from `components/**`, `src/api/**` or the `api.ts` barrel; `i18n.ts` additionally imports nothing of ours but `./audioFigures` (the next rule) | vocabulary below the views and the client: `currency.ts` has no relative imports today, but the test only keeps it out of components and api, so a sibling helper at the `src` root would pass; `i18n.ts` is held to its one import, and stays a leaf only while that import is a leaf too |
| `audioFigures.ts` imports nothing of ours | the one place an audio figure's wording comes from — the rate formatter (`formatRateX`, cut, never rounded up, so a rate below the real-time threshold never reads as one that passes it) and the closed set of ramp limits — shared by the cells (`components/shared/audioMetrics.ts`) and the sentences (`i18n.ts`); a dependency-free leaf at the `src` root, which is what keeps `i18n.ts` one |
| `theme/**` may use the `api` barrel and `components/shared/**`, but no views | theming is a peer of the shared layer |
| `components/shared/**` imports no non-shared component | shared is a lower layer than the views |
| only `src/api.ts` may deep-import `src/api/<module>` | the barrel is the single client surface; `PortalApi` stays one type |
| nothing imports `main.tsx`; only `main.tsx` imports `App.tsx` | entry chain |
| outside `components/chat/**`, only `ChatStore.tsx` and `ChatSidebar.tsx` are importable | the chat run/persistence internals (`chatDoc`, `useChatRuns`, `useChatPersistence`) are encapsulated |

A sanity check on the walker (minimum file and edge counts) prevents a
silently broken scanner from making every rule pass vacuously.

## Working with the tests

- **A test failed after adding an import:** decide consciously. Either the
  import violates a layer rule (fix the code), or it is a legitimate new
  dependency (add the edge to the allowlist / rule table in the same commit,
  where the reviewer sees it).
- **Adding a new package/module:** it participates automatically; its first
  internal imports must be added to the allowlist.
- **Forbidden rules are not to be weakened casually** — each encodes a
  documented decision (see [Risks & Technical Debt](../11-risks-and-technical-debt.md)
  and the package doc comments the rules cite).

Related guards with the same philosophy: the memory-vs-SQL store conformance
harnesses (`internal/store/routing_store_conformance_test.go`,
`internal/portal/store_conformance_test.go`), the settings-domain
classification guard (`internal/portal/service_system_settings_touches_test.go`),
the i18n key-parity compile check (`PortalMessages = typeof de`), and the
agent's **feature-registry guard**.

That last one is worth knowing precisely, because it is easy to over-trust. The
agent keeps an append-only registry (`server-agent/internal/agent/features.go`)
where every entry carries a `Since` version, and a test asserts each `Since` is
valid SemVer, no greater than `agent.Version`, unique, and snake_case — so
"added a feature flag without bumping the version" is a failing test. Its honest
limit: it cannot catch a forgotten **PATCH** bump after a plain bugfix, because
it compares only `Since <= Version` and has no external signal for what changed.
That half is the process rule in [`AGENTS.md`](../../../AGENTS.md), not an
automated check.
