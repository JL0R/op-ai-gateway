# Storage Mirror: Pull-Through Package and File Cache, Forwarder, Prefill and System Setup

A storage server with a mirror directory also serves **package indexes, Hugging Face
repositories, plain file downloads, apt archives, OCI registries, conda channels, npm registries
and Maven repositories** to the AI servers: a pull-through cache inside the
storage agent that fetches from the upstream on a miss (while it may go online), verifies every
file against the hash the upstream publishes, keeps it, and serves it from then on also when the
internet is gone. AI servers reach it through a **forwarder** of their own agent on `127.0.0.1`,
so `pip`, `uv`, `huggingface_hub`, `apt-get`, `docker`, `conda`/`micromamba`, `npm`, `mvn`,
install scripts and runtime children use the mirror without knowing where the storage servers
are (each OCI source on a forwarder port of its own); the agent writes the user-level pip, uv,
conda, npm and Maven configuration for it, and a one-time `sudo` command (`mirror-setup`) points
the system-wide tools, apt and the Docker daemon at it. An
administrator defines **sources** (an upstream of a source type) and **profiles** (the sources an
AI server uses, their order and a prefill list); a **prefill run** resolves the list once and
fills every storage server serving the profile's sources, so an AI server can install offline
what was prefetched for it. A storage server's viewers can **browse its cache**, and its managers
delete single entries or everything below a prefix. For a source with its **sync** flag on, the
storage servers serving it pull the immutable artifacts they lack from each other, also with the
internet off ([§3.14](#314-sync-between-storage-servers)).

Eight source types ship: `pypi` (a PEP 503/691 simple index, [§3.2](#32-source-types-and-the-pypi-adapter)),
`huggingface` (the Hugging Face Hub as `huggingface_hub` uses it, [§3.6](#36-the-huggingface-adapter)),
`files` (plain files below a base URL, such as GitHub release assets, [§3.7](#37-the-files-adapter)),
`apt` (a Debian or Ubuntu archive as `apt-get` uses it, [§3.9](#39-the-apt-adapter)), `oci`
(an OCI registry for image pulls, [§3.10](#310-the-oci-adapter)), `npm` (an npm registry,
[§3.11](#311-the-npm-adapter)), `maven` (a Maven 2 release repository such as Maven Central,
[§3.12](#312-the-maven-adapter)) and `conda` (one conda channel, such as conda-forge,
[§3.13](#313-the-conda-adapter)).
What the mirror does not do is listed in [§14](#14-limits). The storage server, its listener,
roles, rights and the transfer document are described in [Storage Servers](storage-servers.md);
this chapter builds on them.

Decision records: [ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command)
(the storage mirror is a pull-through cache inside the storage agent, reached through a local
forwarder with per-AI-server read keys; source types are agent adapters; system setup is a
one-time manual `sudo` command) and
[ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document)
(Hugging Face and plain files: the mirror answers Hugging Face `resolve` itself, files may be
stored unverified only through a descriptor-gated core path, and the cache browser is a
request/result pair of the transfer document) and
[ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)
(apt and OCI: apt index files are verified against the stored release and kept under their
by-hash key, pool files against a bounded index of the held `Packages` files; each OCI source gets
its own forwarder port from a gateway-assigned offset, and the mirror fetches registry pull tokens
itself) and
[ADR-143](../09-architecture-decisions.md#adr-143--conda-npm-and-maven-join-the-storage-mirror-npm-packuments-are-rewritten-to-a-sentinel-base-and-absolutized-per-request-maven-artifacts-are-verified-against-their-published-sidecars-conda-packages-against-a-bounded-index-of-the-held-repodata-and-prefill-reads-what-the-tools-resolved)
(conda, npm and Maven: npm packuments are rewritten to a sentinel base and absolutized per
request, Maven artifacts are verified against their published sidecars, conda packages against a
bounded index of the held repodata, and prefill reads what the tools resolved) and
[ADR-144](../09-architecture-decisions.md#adr-144--storage-servers-sync-a-sources-artifacts-by-pulling-from-their-peers-over-the-storage-listener-with-the-existing-per-server-peer-keys-metadata-is-never-synced-and-sync-never-evicts)
(storage servers sync a source's artifacts by pulling from their peers over the storage listener
with the existing per-server peer keys; metadata is never synced and sync never evicts). They build on
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands)
(desired-state documents, results reported upward) and
[ADR-136](../09-architecture-decisions.md#adr-136--storage-copy-reachability-is-a-gateway-managed-netbird-family-with-a-24-h-linger)
(a gateway-managed NetBird family per storage server); the gateway-side module switch is
[ADR-146](../09-architecture-decisions.md#adr-146--storage-is-a-system-settings-module-and-the-mirror-its-sub-switch-off-pauses-through-the-existing-role-and-document-paths-and-is-refused-while-work-is-running).

## Intent, guarantees and the approaches taken

AI servers in an isolated network cannot reach pypi.org or huggingface.co, and an engine install
(a vLLM or SGLang virtual environment, [Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots))
downloads hundreds of wheels, a model download tens of gigabytes. The mirror moves those
downloads to the storage servers, which may go online (or may have been filled while online), and
makes them complete and verifiable.

The design treats these as failures even if everything else works:

- a file reaching a client whose published hash was not checked, or whose upstream publishes
  none; the one stated exception is a `files` source, whose upstream publishes no hash: its file
  is stored **marked unverified** unless a prefill entry names its SHA-256 ([§3.7](#37-the-files-adapter));
- signed metadata changed on its way to a client, or a rewritten unsigned page that lost a hash;
- a client sent away from the mirror: a Hugging Face client redirected to a CDN or handed a Xet
  content address it would download from directly ([§3.6](#36-the-huggingface-adapter)), or a
  registry client redirected to a blob CDN or handed a token challenge ([§3.10](#310-the-oci-adapter));
- the storage server acting as an **open proxy**: fetching from a host that is neither the
  source's base host nor one of its listed redirect hosts, or for anyone without a key;
- the gateway alone making a storage server go online, or making an AI server run a forwarder
  or write configuration (both need a local opt-in, [§2](#2-local-hard-switches));
- a mirror read key reaching a program on the AI server;
- the gateway writing system files on an AI server.

| Question | Chosen | Rejected, and why |
|---|---|---|
| Where the cache lives | **Inside the storage agent**, on its existing listener and in a directory of its own ([§3](#3-the-storage-side)) | A separate proxy product per type (devpi, apt-cacher, a registry): one deployment, one auth model and one telemetry per type; a cache in the gateway: the gateway is not on the data path |
| How AI servers reach it | **A local forwarder** of the AI server's agent on `127.0.0.1` ([§5](#5-the-forwarder)): one fixed URL for every program, failover across storage servers, and the key stays in the agent | Programs talking to the storage servers directly: every config would carry a key and a host list, and failover would be each tool's own |
| Who may read | **A per-AI-server read key** scoped to its profile's sources ([§4](#4-keys-and-scopes)) | No auth on the mesh: anyone on the network would use the storage server as a download proxy |
| How source types are added | **Agent adapters** that describe themselves (fields, presets, target fields, the `primary` and `unverified` flags) in the capability report ([§3.2](#32-source-types-and-the-pypi-adapter)); the gateway validates against the reported descriptor | Types hard-coded in the gateway: every new type would need a gateway release in step with the agents |
| How a Hugging Face download stays on the mirror | **The mirror answers `resolve` itself** with the file and the headers `huggingface_hub` reads, following the hub's redirects to its CDN on its own ([§3.6](#36-the-huggingface-adapter)) | Passing the CDN redirect to the client: the client would leave the mirror and fail offline |
| How files without a published hash are handled | **Stored marked unverified**, only for a type whose descriptor sets `unverified`, through a separate cache entry point; a prefill entry's SHA-256 verifies them ([§3.7](#37-the-files-adapter)) | Refusing every unhashed file: GitHub releases and similar downloads could not be mirrored at all |
| How the cache is browsed | **A list request in the transfer document and its result in the report**, held in gateway memory and polled by the portal ([§3.8](#38-cache-listings), [§12](#12-rights-and-the-portal)) | A new WebSocket frame pair: a second channel; the gateway reading the storage listener: it is not on the data path and has no key for it |
| How apt index files are checked and kept | **Against the stored release, under their by-hash key**; a pool file against a bounded in-memory index of the held `Packages` files ([§3.9](#39-the-apt-adapter)) | Keying index files by path: the path changes content with every release; a rebuilt global pool map: unbounded memory and a rebuild after every restart |
| How a registry client reaches an OCI source | **A forwarder port of its own per OCI source** (the agent's base port plus a gateway-assigned offset, [§5](#5-the-forwarder)), and the mirror fetches the registry's pull tokens itself ([§3.10](#310-the-oci-adapter)) | One port with a path prefix: a registry client addresses a host and port, and Docker's `registry-mirrors` takes only a root URL; passing tokens or CDN redirects to clients: they would leave the mirror and fail offline |
| How npm's absolute tarball URLs stay on the mirror | **A stored sentinel base, made absolute per request** from the client-visible base ([§3.11](#311-the-npm-adapter)) | Page-relative links as for pypi: npm cannot resolve a relative tarball URL; storing one base: the forwarder's, a container's and the prefill endpoint's bases differ |
| How Maven and conda files are checked | **Maven against the published `.sha1` (else `.sha256`) sidecar, conda against the `sha256` of the held repodata** through a bounded in-memory index ([§3.12](#312-the-maven-adapter), [§3.13](#313-the-conda-adapter)) | Probing every sidecar: Central publishes `.sha1` for every artifact and rarely more; scanning a repodata of hundreds of megabytes per request |
| How system tools are pointed at it | **A one-time manual `sudo` command** that the portal prints ([§8](#8-system-setup-mirror-setup)) | The agent writing `/etc`: the agent must not run as root ([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)); a privileged helper doing it on the gateway's word: the gateway would then write system files |
| How work reaches agents | **Sections of the existing transfer document** and parts of its report ([§11](#11-documents-reports-and-budgets)) | A second document and frame: a second delivery and acknowledgement path for the same agents |
| How storage servers share a source's artifacts | **Each server pulls** the artifacts it lacks from every peer serving the source, paging the peer's artifact index over the storage listener with its existing peer key; local entries win, metadata is never synced and sync never evicts ([§3.14](#314-sync-between-storage-servers)) | A key per ordered pair: grows quadratically and adds nothing a scoped per-server key does not; push: the sender cannot know the receiver's room; comparing whole-index digests: still needs a key walk to find the difference; syncing metadata: a peer's page could replace a fresher local one |

The whole feature ships behind feature flags ([§11](#11-documents-reports-and-budgets)): an
agent that does not declare them is delivered nothing, and the portal hides what it cannot do.

## 1. Components

- **Gateway** (`portal/service_mirror*.go`): sources, profiles, per-storage-server settings,
  per-AI-server assignment and keys, prefill runs, fills, cache deletes and cache listings, the
  documents, the NetBird family `op-gw-mirror-<storage server id>`, the port offsets of the
  profiles' OCI sources, the sync peers of each storage server (`service_mirror_document.go`) and
  its reported sync passes (`service_mirror_sync.go`). Persisted by migrations 133 to 135
  ([data model](../reference/data-model.md#storage-mirror)); cache listings and sync results live
  in memory only.
- **Storage agent** (`server-agent/internal/mirror/...`): the store, the upstream fetcher, the
  `pypi`, `huggingface`, `files`, `apt`, `oci`, `npm`, `maven` and `conda` adapters, the
  `/v1/mirror/` routes on the storage listener, the prefill runner (with `uv`, `apt-get`, `npm`,
  `micromamba` and `mvn`), fills, cache deletes and cache listings, and for sources with sync on
  the `/v1/mirror-sync/` routes and the **sync worker** (`serve/syncserve.go`,
  `serve/syncworker.go`, `serve/syncpass.go`, [§3.14](#314-sync-between-storage-servers)). Active
  while `mirror_dir` is set; it then declares `mirror_serve`, `mirror_cache_list` and
  `mirror_sync`.
- **AI server agent** (`server-agent/internal/mirror/forward`, `.../clientcfg`): the forwarder
  and its per-source OCI listeners, the user-level pip, uv, conda, npm and Maven files, the
  environment for install scripts and runtime children, the WSL distros' files through the
  install helper. Active while `mirror_client` is on; it then declares `mirror_client` and
  `mirror_oci_ports`.
- **`mirror-setup`**, a subcommand of the agent binary that an operator runs once with `sudo`
  on a Linux AI server: the system-wide pip, uv, Hugging Face, conda, npm and Maven settings,
  apt's sources and the Docker daemon's `daemon.json` ([§8](#8-system-setup-mirror-setup)).
- **Portal**: the Mirror area (sources with their sync flag, profiles with structured prefill
  editors, prefill runs), the mirror settings, the cache browser and the sync passes of a storage
  server, and the mirror status of an AI server ([§12](#12-rights-and-the-portal)).

## 2. Local hard switches

The gateway has a switch of its own above these: the system settings `storage_enabled` and
`mirror_enabled` ([Storage Servers §25](storage-servers.md#25-the-module-switch), [ADR-146](../09-architecture-decisions.md#adr-146--storage-is-a-system-settings-module-and-the-mirror-its-sub-switch-off-pauses-through-the-existing-role-and-document-paths-and-is-refused-while-work-is-running)).
The mirror is **effective** only while both are on. Off, the gateway sends no mirror part
(`storage.mirror` on the storage server, `mirror` on the AI server) and removes the mirror
NetBird policies. The two kinds of switch are independent and both must allow a mirror:
`mirror_enabled` is the administrator's choice at the gateway and nothing on an agent changes
it, while the agent's `mirror_client` and `mirror_allow_internet` below are local opt-ins that
nothing the gateway sends can turn on. Switching `mirror_enabled` on does not make an AI server
a mirror client; its agent still needs `mirror_client`. What an agent does when the mirror part
leaves its document is described after the two agent switches.

Two agent settings are local opt-ins that nothing the gateway sends can turn on
([config-env](../reference/config-env.md#agent-op_agent_)):

- **`mirror_allow_internet`** (default `false`) on the storage server. The mirror's
  **effective internet** is the gateway's `internet` setting for the server **and** this
  switch. Off, the mirror serves only what its store holds and answers a miss with a `404` plus
  `X-OP-Mirror: miss-offline`; it never contacts an upstream. The portal shows both values and
  the effective one.
- **`mirror_client`** (default `false`) on the AI server. Off, there is no forwarder, no file
  is written, no environment is set, and the agent does not declare `mirror_client`, so the
  gateway sends it no mirror section. An agent started with it off **removes what an earlier
  client wrote**, by the marker rule of [§6](#6-client-configuration) (a user's file stays): the
  native user-level files (`pip.conf`, `uv.toml`, `.condarc`, `.npmrc`, `.m2/settings.xml`) at
  once, and in each WSL distro whose helper lists
  `mirror_config` one `mirror-config {"remove":true}`, at the first minute's pass the distro
  runs (a stopped distro is never started); the pass ends when every distro was handled.

**When the gateway switch is off.** The storage agent serves no source; the AI server agent
stops its forwarder and removes its own package-manager files, as with `mirror_client`
off above ([§6](#6-client-configuration)). Nothing stored is deleted: the gateway keeps the
sources, profiles and fills, and the storage agent keeps its store and its cache entries.
Switching the mirror on again sends the parts again.

`mirror_dir` (the store; it needs a storage directory and must not overlap a storage or install
directory) is what makes a storage server a mirror server at all. The other settings are
`mirror_max_bytes` (a local size cap; the smaller of it and the portal's cap applies, `0` means
none), `mirror_tool_uv` (the absolute `uv` path pypi prefill uses), `mirror_tool_apt_get` (the
absolute `apt-get` path apt prefill uses; it counts only on a Debian-family storage server, whose
`/etc/os-release` names `debian` in `ID` or `ID_LIKE`), `mirror_tool_npm`, `mirror_tool_mvn` and
`mirror_tool_micromamba` (the absolute `npm`, `mvn` and `micromamba` paths npm, maven and conda
prefill use; `mvn` needs a Java runtime: the agent's `JAVA_HOME` when it is an absolute path,
else `java` on the system `PATH`; the
`huggingface`, `files` and `oci` types need no tool), `mirror_client_port` (the forwarder's port,
default `7480`, `1024`..`65535`) and `mirror_client_oci_base_port` (the first port of the
per-source OCI listeners, default `7481`, `1024`..`65535`, [§5](#5-the-forwarder)).

## 3. The storage side

### 3.1 Routes and authorization

The storage listener ([Storage Servers §9](storage-servers.md#9-the-storage-listener)) serves
`GET` and `HEAD /v1/mirror/{source}/{path...}`; any other method is `405`. Each request carries
`Authorization: Bearer <key>`. The checks run in this order:

1. no key, or a key whose SHA-256 matches no grant (compared in constant time against every
   grant): `401 mirror.unauthorized` with `WWW-Authenticate: Bearer`;
2. a source the server does not serve: `404 mirror.source_unknown`;
3. a key whose scope does not include the source: `403 mirror.source_forbidden`.

The source's adapter then answers (an `oci` source's registry API lies below
`/v1/mirror/<source>/v2/`). A `storage` key that sends `X-OP-Mirror-Origin: prefill`
records what it fetches as prefill ([§3.4](#34-store-and-retention)); any other read is
on-demand. Two more request headers are read by the adapters: `X-OP-Mirror-Base` (the
client-visible base URL of the source, which the forwarder and the internal prefill endpoint set,
[§3.6](#36-the-huggingface-adapter), [§3.11](#311-the-npm-adapter)), and, only with prefill origin, `X-OP-Mirror-Expect-SHA256`
(the hash a files prefill entry names, [§3.7](#37-the-files-adapter)).

**The sync routes.** The same listener serves, to other storage servers only, two routes per
source below `/v1/mirror-sync/` ([§3.14](#314-sync-between-storage-servers)); every path there
goes to them, never to an adapter:

| Route | Answer |
|---|---|
| `GET`, `HEAD /v1/mirror-sync/{source}/index?after=<key>&limit=<n>` | One page of the source's stored **artifacts** (never a meta entry) after `after` in byte order of the key: `{"entries":[{key, sha256, size, unverified?}], "next"}`, `next` the key to ask after for the following page, empty on the last. `limit` is decimal 1 to 1000 (absent: 500), `after` at most 1024 bytes of valid key text; a key that cannot be listed ([§3.8](#38-cache-listings)) is left out. A page is at most 1 MiB of JSON (encoded without HTML escaping): a page that would outgrow it ends early, with `next` its last key, and always holds its first entry. `Content-Type: application/json`, `Cache-Control: no-store`; `HEAD` sends the headers only |
| `GET`, `HEAD /v1/mirror-sync/{source}/blob?key=<key>` | The stored bytes of the artifact `key` (1 to 1024 bytes of valid key text), whole (no `Range`), with `Content-Length`, `Content-Type: application/octet-stream`, `X-OP-Mirror-SHA256`, `X-OP-Mirror-Unverified: 1` for an unverified entry and **`X-OP-Mirror-Content-Type`**, the content type stored with the entry (an OCI manifest's media type). The read leaves the entry's last access alone ([§3.4](#34-store-and-retention)). A key not held as an artifact is `404 mirror.not_held` |

Any method but `GET` and `HEAD` is `405`. The checks then run in this order:

1. no key, or a key that matches no grant: `401 mirror.unauthorized` with `WWW-Authenticate: Bearer`;
2. a key that is not a `storage` (peer) key: `403 mirror.sync_forbidden`, **before any source
   check**, so an AI server's read key learns nothing about the sources;
3. a source the server does not serve: `404 mirror.source_unknown`;
4. a served source whose document spec does not have `sync` on: `404 mirror.sync_off`;
5. a key whose scope does not include the source: `403 mirror.source_forbidden`.

Only then is the path checked: anything but `index` and `blob` below the source is a plain `404`,
so no route is discoverable without a key. A malformed `after`, `limit` or `key` is
`400 mirror.bad_request`. Neither route ever calls an upstream or an adapter: both read the local
store only. The sync toggle comes from each document's spec, not from the cached handlers of a
source (whose rebuild ignores it), so turning sync off closes the routes with the next document.

### 3.2 Source types and the pypi adapter

A source type is an **adapter** in the agent. Each reports a descriptor in the storage agent's
`mirror` capability block: `type`, `adapter_version`, the prefill `tool` (empty for a type that
needs none), its `config_fields`, `target_fields` and `presets`, and three flags: **`primary`** (a
profile holding sources of the type names exactly one of them primary, the source a target's
setup points at), **`unverified`** (the type may store artifacts without a published hash;
only `files` sets it) and **`own_port`** (a profile's sources of the type get a gateway-assigned
port offset and a forwarder listener of their own on the AI servers, because a client of the type
addresses a host and port, not a path prefix; only `oci` sets it, [§5](#5-the-forwarder),
[§11](#11-documents-reports-and-budgets)). The gateway's type list (`GET /api/portal/mirror/types`) is the union over
the storage servers, the highest `adapter_version` per type, and a source's config is validated
against it; a stored source whose config no longer validates is not served. A `pypi` descriptor
of adapter version 1 (from a 0.30.0 agent, which predates the flag) is read as `primary`.

| Type | Adapter version | Tool | Base URL field | `primary` | `unverified` | `own_port` | Presets |
|---|---|---|---|---|---|---|---|
| `pypi` | 2 | `uv` | `index_url` | yes | no | no | `pypi`, `pytorch-cu126`, `pytorch-cu128`, `pytorch-cpu` |
| `huggingface` | 1 | none | `endpoint` | yes | no | no | `hf` ([§3.6](#36-the-huggingface-adapter)) |
| `files` | 1 | none | `base_url` (plus `mutable_paths`) | yes | yes | no | `github` ([§3.7](#37-the-files-adapter)) |
| `apt` | 1 | `apt-get` | `base_url` (plus `suite_suffixes`, `components`) | no | no | no | `ubuntu`, `ubuntu-security`, `debian`, `debian-security` ([§3.9](#39-the-apt-adapter)) |
| `oci` | 1 | none | `base_url` (plus `auth_host`, `library_prefix`) | no | no | yes | `dockerhub`, `ghcr`, `nvcr` ([§3.10](#310-the-oci-adapter)) |
| `npm` | 1 | `npm` | `base_url` | yes | no | no | `npmjs` ([§3.11](#311-the-npm-adapter)) |
| `maven` | 1 | `mvn` | `base_url` | yes | no | no | `maven-central` ([§3.12](#312-the-maven-adapter)) |
| `conda` | 1 | `micromamba` | `base_url` (plus `channel`) | no | no | no | `conda-forge` ([§3.13](#313-the-conda-adapter)) |

The `pypi` adapter serves the PEP 503 and PEP 691 simple API below `/<source>/`:

| Route | Behaviour |
|---|---|
| `simple/` | The index root, stored as fetched; fresh for 1 h |
| `simple/<project>/` | A project page (JSON preferred upstream, HTML accepted), every file link rewritten page-relative to `../../files/<project>/<host>/<path>` with its hash fragment and every other field kept; fresh for 10 min. A page stored as JSON is answered as JSON only to a client whose `Accept` asks for `application/vnd.pypi.simple.v1+json` or `…latest+json`; any other client (an older pip) gets a PEP 503 HTML page rendered from it (hash fragment, `data-requires-python`, `data-yanked`, `data-dist-info-metadata`/`data-core-metadata`). A page stored as HTML is served as stored. The answer carries `Vary: Accept` |
| `files/<project>/<host>/<path...>` | A file, verified against the sha256 the stored page publishes for it |
| `files/.../<file>.metadata` | The PEP 658 metadata file, verified against its own published hash |

A link to a host that is not allowed (by the fetcher's own rule, wildcard redirect hosts
included, [§3.3](#33-the-upstream-fetcher-no-open-proxy)), or that is not `https`, is dropped from
the page. Offline, the last good copy of a page is served whatever its age. Presets: `pypi`
(`https://pypi.org/simple`, redirect host `files.pythonhosted.org`) and `pytorch-cu126`,
`pytorch-cu128`, `pytorch-cpu` (`https://download.pytorch.org/whl/<variant>`, redirect host
`download.pytorch.org`, variant group `pytorch`). A profile's target has `platform`
(`linux-x86_64` or `linux-aarch64`), `python_version` (`3.N`) and `manylinux` (`2_17` to `2_40`,
default `2_28`); `apt` adds `codename` and `arch` ([§3.9](#39-the-apt-adapter)), `oci` adds
`oci_platform` ([§3.10](#310-the-oci-adapter)), `npm` adds `npm_os` and `npm_cpu`
([§3.11](#311-the-npm-adapter)) and `conda` adds `conda_subdir`, `conda_cuda` and `conda_glibc`
([§3.13](#313-the-conda-adapter)), each named apart from pypi's `platform` because the
gateway checks a field name against every type of a profile. **`python_version` is shared**:
`conda` declares it under pypi's name with pypi's pattern (`^3\.[0-9]{1,2}$`, byte for byte), so
a profile holding both types has one Python version that satisfies both descriptors (optional for
conda, where it pins Python, [§9](#9-prefill)). The `huggingface`, `files` and `maven` types
have no target fields.

**Signed metadata is never rewritten.** An adapter passes signed metadata to the client byte
for byte; only unsigned pages are rewritten, and a rewrite keeps every hash. The pypi indexes
publish no signed metadata, so the rule applies to the index root (stored as fetched) and the
metadata files (served as published); the project pages are unsigned and rewritten. The Hugging
Face tree pages are unsigned too; their rewrite drops only `xetHash` ([§3.6](#36-the-huggingface-adapter)).
The apt release files (`InRelease`, `Release`, `Release.gpg`) and OCI manifests are passed
through unchanged and never rewritten ([§3.9](#39-the-apt-adapter), [§3.10](#310-the-oci-adapter)).
An npm packument is unsigned and rewritten in its `dist.tarball` members only: `integrity`,
`shasum` and the registry's `dist.signatures` pass unchanged ([§3.11](#311-the-npm-adapter)). Maven
files, their sidecars and `.asc` signatures, and conda repodata and `channeldata.json` pass byte
for byte ([§3.12](#312-the-maven-adapter), [§3.13](#313-the-conda-adapter)).

### 3.3 The upstream fetcher: no open proxy

- Only `https`, through no proxy (`Proxy: nil`), TLS 1.2 or newer.
- **The host allowlist** is the source's base host plus its `redirect_hosts` (at most 16). A
  redirect host is a bare host name or a **wildcard `*.<domain>`** whose domain has at least two
  labels: it matches one or more labels before `.<domain>`, never the domain itself, and `*.co`
  matches nothing. The gateway accepts a redirect host only in these two forms. At most 5
  redirects, each to an allowed host; anything else is `502 mirror.host_not_allowed`. The fetcher
  never fetches a URL a client names: a client names a source and a path, and the adapter maps
  that to the source's own base URL. Wildcards exist because huggingface.co redirects a download
  to a regional CDN host below `hf.co`, so a fixed list would break downloads by region.
- A source's `credential_env` names an environment variable of the storage agent; its value is
  read per request and sent as `Authorization` to the base host only, never to a redirect host.
  The one exception is `oci`: its value (`user:token`) goes as `Basic` to the registry's token
  realm only, the base host or the source's `auth_host`, and the registry itself gets only the
  pull token ([§3.10](#310-the-oci-adapter)).
  The gateway stores only the name, and shows it only to the storage server's managers. The name
  must start with **`OP_MIRROR_CRED_`**: the gateway chooses the variable and the base URL, so
  without a namespace a gateway administrator could make the agent send its own secrets
  (`OP_AGENT_*`) or the variables `storage_hf_token_env` and `storage_github_token_env` name to a
  host of their choice. The
  gateway refuses any other name (`400 mirror.config_invalid`, naming the field), and the agent
  refuses it on its own: it sends no credential and logs one warning naming the variable, never
  a value.
- An idle timeout of 2 min, and metadata bodies capped at 256 MiB (also a conda repodata, which
  `MetaStream` stores without holding it in memory per request, [§3.4](#34-store-and-retention)).
- An upstream error answer keeps only its status and the headers `X-Error-Code` and
  `X-Error-Message`, each cut to 256 bytes of printable ASCII; it is marked as coming from
  another host than the base host when a followed redirect led there (a CDN's answer is not the
  upstream's own).

**What a file is verified against.** A file is stored only after its bytes matched:

| Type | Artifact | Verified against |
|---|---|---|
| `pypi` | A wheel or sdist, a `.metadata` file | The `sha256` the stored project page publishes for it |
| `huggingface` | An LFS file | The SHA-256 in `lfs.oid` of its entry in the tree page of its directory at the commit, and its size |
| `huggingface` | Any other file | The git blob id in `oid` of that entry (SHA-1 over `blob <size>\0` and the bytes) and its size |
| `files` | Any file | The `sha256` of a prefill entry naming it; else nothing: it is stored and served **marked unverified** ([§3.7](#37-the-files-adapter)) |
| `apt` | An index file below `dists/<suite>/` (`Packages`, `Translation`, …) | The SHA-256 the suite's stored release (`InRelease` or `Release`) lists for it ([§3.9](#39-the-apt-adapter)) |
| `apt` | A package file below `pool/` (`.deb`, `.udeb`, `.ddeb`) | The SHA-256 a held `Packages` file of the source lists for it |
| `oci` | A manifest by digest, a blob | Its `sha256` digest ([§3.10](#310-the-oci-adapter)) |
| `oci` | A tag manifest | The registry's `Docker-Content-Digest` when it sends one; stored with its own SHA-256, the digest it is served with and the key of its digest copy |
| `npm` | A tarball `<name>/-/<file>.tgz` | Every hash its packument publishes for it: each SRI token of `dist.integrity` (`sha512-`, `sha256-`, `sha1-`) and `dist.shasum` (SHA-1), all of them ([§3.11](#311-the-npm-adapter)) |
| `maven` | An artifact (`.jar`, `.pom`, …) | Its published `.sha1` sidecar, else its `.sha256` ([§3.12](#312-the-maven-adapter)) |
| `maven` | `maven-metadata.xml` | Its published `.sha1` when one is published; a mismatch keeps the last good copy |
| `conda` | A package (`.conda`, `.tar.bz2`) | The `sha256` the held repodata of its subdir lists for it ([§3.13](#313-the-conda-adapter)) |

An MD5 is never a check, wherever it is published (a Maven `.md5` sidecar, a conda record's
`md5`); a SHA-1 is one only where it is what the upstream publishes (npm's `shasum`, Maven
Central's `.sha1`, a Hugging Face git blob id).

Adapter failures answer with a code:

| Failure | Answer |
|---|---|
| A redirect or file host outside the allowlist | `502 mirror.host_not_allowed` |
| The upstream publishes no hash for the file (never for `files`) | `409 mirror.integrity_unknown` (never served) |
| Hash mismatch | `502 mirror.integrity_failed`, or the connection is aborted once bytes were sent |
| Quota reached under `keep` | `507 mirror.space_exhausted` |
| Upstream unreachable or `5xx` | `502 mirror.upstream_failed` |
| A malformed path or query (`huggingface`, `files`, `apt`, `npm`, `maven`, `conda`) | `400 mirror.bad_request` (for `oci` the OCI errors of [§3.10](#310-the-oci-adapter)) |
| A `files` path that names a moving pointer | `409 mirror.mutable_path` |
| Anything else | `500 mirror.io_failed` |
| A miss while effective internet is off | `404` with `X-OP-Mirror: miss-offline` (pypi's own `404`; for Hugging Face without `X-Error-Code`; for `oci` an OCI error body) |

### 3.4 Store and retention

Content-addressed blobs (`blobs/sha256/<2 hex>/<hash>`) with a journal per source, every access
through `os.Root` below `mirror_dir`. A blob is renamed into place before its index record is
written, so a record never names a missing blob. Entries are **artifacts** (immutable files) or
**meta** (replaceable pages, never evicted), and record their origin: on-demand, prefill or sync.
An entry stored without a checked hash carries the **`unverified`** mark in its record (its
SHA-256 is then only what the store computed); a later request that publishes the hash compares
it, and a match clears the mark, but only while the key still holds that content.

**Checks, streamed metadata and held artifacts.** An artifact's check holds a SHA-256, a git
blob id with its size, a SHA-512 and a SHA-1 (hex, upper case accepted), any of them; **every hash
set must match**. The store verifies the SHA-256 itself; the other hashes are computed while the
bytes arrive, and an unverified stored entry is rehashed for them in one pass. A check with no
hash, or a malformed SHA-512 or SHA-1, is `mirror.integrity_unknown`. Two core entry points serve
the newer adapters: **`MetaStream`** is the metadata path (single flight, a refresh with
`If-None-Match` from the stored etag, the stale copy when a refresh fails, a miss offline) without
a transform, answering with a stream of the stored blob, so a repodata of tens of megabytes is
never copied into memory per request (the refresh itself stays bounded by the 256 MiB metadata
rule); and a **held artifact** is a stored, verified artifact opened without any check (an
unverified or meta entry never is), so an immutable file verified once is served whatever the
state of the metadata it was checked against (npm's `ci` asks a lockfile's tarballs without their
packuments). An adapter reads its own metadata as the **local entry**: the held one, else, on a
fill's peer cache that refetches metadata, the one the fill already stored.

**Origin.** What a prefill request fetches is stored with origin prefill, metadata documents
included. A prefill request served from an on-demand entry marks it prefill, as does a path a
prefill run reports or a fill takes, so a copy stored on demand becomes part of the prefill that
found it; prefill and sync entries keep their origin.

**Synced entries are never metadata.** A sync pass stores artifacts only, with origin sync
([§3.14](#314-sync-between-storage-servers)). Such an entry is never read as a metadata
document, also when it sits under a key the adapter reads as one (a peer could list any key): the
cache's metadata reads (`Meta`, `MetaStream`) and the adapters' **`HeldMeta`** and
**`LocalMeta`** report it absent without touching it, and the next document fetched for the key
removes it before it is stored. Artifact reads (`Held`, `LocalEntry`, held artifacts) serve
synced artifacts as any other. So an adapter that reads a metadata document directly (an apt
release, a conda repodata, an npm packument) must use `LocalMeta` or `HeldMeta`, never `Held`,
`Stored` or `LocalEntry`.

**One download per key.** Concurrent misses share one fetch, and every caller streams the bytes
as they arrive. A caller with a hash joins a download only when it verifies exactly what that
caller asks for (an equal check) and never joins an unverified one; otherwise it waits for that
download to end and looks again. The download runs under its own context and is cancelled only
when no stream of it remains.

**Serving.** A complete stored blob is served with `HEAD`, `Range` and `Accept-Ranges: bytes`. A
download in flight is served whole (`200`, `Content-Length` when known) and sends no
`Accept-Ranges`; a `HEAD` lets it run to completion. The one exception is a client resuming a
partial file: a `GET` with a single open-ended `Range: bytes=N-` (and no `If-Range`) on a
download in flight of known size is answered `206` from byte N once N bytes have arrived, or `416`
when N is not below the size, and the download keeps running even when that client leaves while
waiting. Any other `Range` form on a download in flight is served whole. The last byte is held
back until the download ended cleanly, so a client never receives a body that looks complete
before it was verified.

Retention is per storage server: **`keep`** (the default) never evicts and fails a new file
with `mirror.space_exhausted` at the cap; **`lru`** evicts on-demand and sync entries first and
prefill entries last, each by last access. The cap is the smaller of the portal's `max_bytes`
and the local `mirror_max_bytes` (`0` means none); it applies to the stored blobs, each counted
once however many sources share it. The `mirror` capability block reports per source the
entries, bytes and prefill bytes (a blob two sources share counts in both), the store's total
**`used_bytes`** (each blob once, the figure the cap applies to), and **`space_exhausted`**: the
store refused a new file for lack of space (`mirror.space_exhausted`) and no room was made since
(a delete that freed bytes, a larger or removed cap, or under `lru` an eviction that made room
clears it; a smaller file that still fits without one does not). The volume is reported as disk
kind `storage_mirror`. The portal's storage mirror view shows
`used_bytes` against the effective cap ("Used X of cap") and, under `keep`, warns that the store
is full when the agent reports `space_exhausted` or `used_bytes` reached the cap.

**What sync adds to the store.** Synced entries count as on-demand entries for retention: `lru`
evicts them first, by last access, and a prefill or fill does not change their origin. Three
store entry points serve sync ([§3.14](#314-sync-between-storage-servers)):

- **`ListArtifacts`** pages a source's artifact keys in byte order (1 to 1000 per page, default
  500) from a per-source **sorted key snapshot**. Taking a snapshot costs one O(n) copy of the
  listable keys under the store lock, at most once a minute while the source's artifact keys
  change; the sort runs outside the lock, and a page then costs O(log n + limit) under it, each
  key looked up in the live index. A key added after the snapshot is missing until the next one
  (a later pass finds it); a key removed since, or now a meta entry, is skipped. A snapshot unused
  for 10 minutes is dropped, and so is every snapshot on `Close` and a source's on a delete of the
  whole source.
- **`BeginNoEvict`** is the sync writer: its reservations **never evict**, under `lru` as under
  `keep`; a write that does not fit the effective limit as the store stands fails with
  `mirror.space_exhausted`, which latches the store's `space_exhausted` only under `keep` (under
  `lru` an on-demand fetch can still make room). Its commit **never replaces** an entry: any entry
  (artifact or meta) held under the key at commit time keeps it and the commit is refused.
- **`OpenBlobQuiet`** opens a blob for the sync blob route without touching its last access, so a
  peer copying a whole source does not make every entry look recently used to `lru`.

**Log lines.** Agent log lines of the mirror never carry a file path from a file-system error;
they name the source, the run or the peer and the error class. A store read or write that fails
names its blob or journal path in its error, and a prefill's temporary tree or a client config
file names a path below the agent's temporary directory or the user's home, so every error the
mirror logs (the store side, its adapters, sync, the forwarder and prefill) goes through
`mirror.PathFree` (the forwarder `fsx.PathFree`): an upstream answer's status (`upstream
answered 503`), an upstream transport failure's host and class (`upstream <host>: dns lookup
failed`), a WSL helper error's code, the errno text, the own text of a known mirror error
(`mirror store: space exhausted`), a TLS, DNS or timeout class, a tool's exit status, a prefill
endpoint answer's status, or `unclassified error`. Upstream and peer hosts and redacted URLs are
not file paths and keep their own fields (redacted where they carry a run token). The one
exception is a failed prefill tool's own stdout and stderr: they are logged at debug level only,
with the run token removed ([§9](#9-prefill)), and since they are the tool's text, not an error
the agent formats, they may name paths inside the run's private temporary tree. The rule is
Storage Servers' ([Storage Servers §22](storage-servers.md#22-failure-and-restart-behaviour)).

### 3.5 Cache deletes

A storage server's manager can delete cached entries by source and path prefix
(`POST .../mirror/cache-deletes` with `{source, prefix, exact}`, a prefix of at most 1024 bytes of
printable UTF-8; an empty prefix covers the whole source). With **`exact: true`** the delete
removes only the one entry whose key is the prefix (an exact delete needs a non-empty prefix);
the cache browser's row button sends it ([§12](#12-rights-and-the-portal)). The flag is persisted
with the delete (migration 134), because a delete may wait in the document until the agent acts
on it. The source must be a valid name but need not be served any more, so a leftover cache of an
unserved source stays deletable. The request is refused (`400 mirror.config_invalid`) only when
the agent is known to lack `mirror_serve` or the server serves no source at all. An exact delete
also needs an agent known to declare `mirror_cache_list`, else
`409 mirror.cache_list_unsupported` as for a listing; a prefix delete needs only `mirror_serve`.
The delete travels in the document: a prefix delete in `cache_deletes {id, source, prefix}`, an
exact one only in its own array `cache_entry_deletes {id, source, key}` and only to a server that
declares `mirror_cache_list`. The split keeps a downgraded agent safe: an agent before 0.31.0
knows only `cache_deletes`, would read any exact delete there as a prefix delete (every key
starting with the named key), and ignores the unknown array, also when it restarts from its
disk-cached document ([ADR-141](../09-architecture-decisions.md)). The agent runs a delete in the
background, once per id, and reports the entries and bytes removed in the report's
`cache_deletes` by id, for both arrays (an exact delete of a missing key removes nothing and is
done). A pending delete fails with `mirror.source_unknown` when its server loses the storage role
or is known to lack `mirror_serve`; an exact one fails with `mirror.cache_list_unsupported` when
its server is known to lack `mirror_cache_list` (downgraded after the delete was queued), while an
unknown declaration holds it back (not carried, its clock not started) until the declaration
arrives. Any delete fails with `mirror.delete_stalled` after 6 h without progress.

### 3.6 The huggingface adapter

The `huggingface` adapter serves the Hugging Face Hub (huggingface.co or a compatible endpoint,
config field `endpoint`) as `huggingface_hub` and the libraries built on it use it with
`HF_ENDPOINT` pointing at the mirror ([§6](#6-client-configuration)). Its routes below
`/<source>/`:

| Route | Behaviour |
|---|---|
| `api/{models,datasets}/<repo>` and `.../revision/<rev>` | Repo metadata, passed through as published under a canonical query (`blobs` and `securityStatus` as booleans, at most 32 letter-only `expand` values sorted and deduplicated, every other parameter dropped). Fresh for 10 min for a branch or tag revision; at a commit id it never changes. The revision document resolves a branch or tag to its commit; offline, the last good copy answers whatever its age |
| `api/{models,datasets}/<repo>/tree/<rev>[/<dir>]` | A tree page **at the revision's commit**, stored forever under the canonical tree query (`recursive` and `expand` always, `cursor` of at most 2048 printable bytes (the hub's cursors are base64 of a base64 JSON object naming the last file, so they grow with the file name and exceed a few hundred bytes for a deep path) and `limit` 1..1000 when set; the booleans in any case of `true`/`false`/`1`/`0`; a repeated or malformed one is `400 mirror.bad_request`). Stored **without `xetHash`**; a next page is announced in `Link` (below) |
| `[datasets/]<repo>/resolve/<rev>/<path>` | A file at the revision's commit (below) |

A repo id is an optional `<namespace>/` and a name, each 1 to 96 bytes of `[A-Za-z0-9._-]`
starting alphanumeric; a revision is 1 to 128 bytes of `[A-Za-z0-9._/-]` without `..` (a quoted
`refs%2Fpr%2F1` is one segment). A decoded request path over 1024 bytes, not valid UTF-8, or with
`?` or a control character (`unicode.IsControl`, the gateway's rule for a cache key, so every
stored key can be listed and deleted) is `400 mirror.bad_request`; a `spaces/` path, or any other
path, is `404`.

**`resolve`.** The revision is resolved to its commit; the file's hash and size
come from its entry in the tree page of its parent directory at that commit (following that
listing's stored next pages, at most 1000): `lfs.oid` (SHA-256) for an LFS file, otherwise the
git blob id `oid` ([§3.3](#33-the-upstream-fetcher-no-open-proxy)). The parsed pages are kept in
memory (at most 20 000 in total, each page counting its file entries plus one, so pages without
files are bounded too; least recently used out, shared by the source's on-demand and prefill
handlers), so a `HEAD` and `GET` of one file, or the files of one snapshot,
do not read and parse every page again; a kept page is used only while the stored page is still
the blob it was parsed from, so a cache delete of the page (or a replaced page) is read again. The answer carries what
`huggingface_hub` reads of a file answer: `X-Repo-Commit` (the commit), `ETag` and
`X-Linked-Etag` (the published hash, quoted) and `X-Linked-Size`. **The client is never
redirected:** `HEAD` is answered `200` from the metadata alone (with `Content-Length`, without
`Accept-Ranges`, never fetching the file), and `GET` serves the stored file or, on a miss, fetches
`<endpoint>/[datasets/]<repo>/resolve/<commit>/<path>` itself, following the hub's redirects (a
relative one to its resolve cache, one to a CDN host) within the allowlist, verifying and storing
it. An error answer goes without the file headers, so a client never takes an error for a file at
that commit. In-flight downloads resume as [§3.4](#34-store-and-retention) describes. The `Accept`
a Xet-aware client sends is ignored.

**`xetHash` is stripped** from every stored tree page: `huggingface_hub` downloads a file over Xet
straight from a cached tree entry that carries one, bypassing the mirror. The published `oid` and
`lfs.oid` stay as published; only the Xet content address goes. The client environment also sets
`HF_HUB_DISABLE_XET=1`.

**The base header and `Link`.** `huggingface_hub` follows a
tree page's `Link: <url>; rel="next"` verbatim, so the URL must be absolute and point at whatever
the client used. Pages are stored with the upstream's `Link`, and the answer carries a rewritten
one: absolute below the request's `X-OP-Mirror-Base` when that is valid (http or https, a host
without userinfo, a path ending in `/<source>/`, at most 512 bytes of printable ASCII without
space, quote, angle bracket, comma, semicolon, backslash, `?` or `#`), else a query-only
reference that resolves against the request URL. The forwarder always sets the header to
`http://<Host>/<source>/` (replacing any value a client sent; its `Host` is already restricted,
[§5](#5-the-forwarder)); the internal prefill endpoint sets its own `/r/<token>/<source>/` base
and does **not** pass it to peers, whose relative `Link` the prefill resolves against its own
request URL.

**Errors.** An upstream `401`, `403` or `404` **from the hub itself** keeps its status and the
hub's `X-Error-Code` and `X-Error-Message`, with the body `{"error": <message>}`, so
`huggingface_hub` raises `GatedRepoError`, `RepositoryNotFoundError` and the like. This is the
one place upstream text reaches an answer: only the client's answer, cut to 256 bytes of
printable ASCII, never logged and never put in a report. The same status from a redirect host (a
CDN refusing an expired signed URL) is not the hub's answer and stays
`502 mirror.upstream_failed`. A file not listed in its directory at the commit is `404` with
`X-Error-Code: EntryNotFound` -- only when the listing ends (its last page names no next page).
A listing that does not end (a next page that names an earlier one, or more than 1000 pages) or
names an unusable next page is `502 mirror.upstream_failed`, never `EntryNotFound`, which
`huggingface_hub` records as a missing file (`.no_exist`) and stops asking for. A listed entry without a usable hash is
`409 mirror.integrity_unknown`. A miss offline is a plain `404` with `X-OP-Mirror: miss-offline`
and **no** `X-Error-Code`, so the client does not report the repository as missing.

**Preset `hf`:** `endpoint` `https://huggingface.co`, redirect hosts `*.hf.co`,
`cdn-lfs.huggingface.co`, `cdn-lfs-us-1.huggingface.co`, `cdn-lfs-eu-1.huggingface.co`. The hub
redirects LFS downloads to regional CDN hosts below `hf.co`; the `cdn-lfs` hosts serve older
links.

### 3.7 The files adapter

The `files` adapter serves plain file downloads below a base URL (config field `base_url`; GitHub
release assets, for one). Every path below `/<source>/` is a file: the store key is the decoded
path and the upstream URL is the base URL plus the escaped path. A path must be 1 to 1024 bytes
of UTF-8 without an empty, `.` or `..` segment, `?` or a control character (`unicode.IsControl`,
as for huggingface), and a request with any query
(even an empty `?`) is refused: both `400 mirror.bad_request`, since a query string would make two
keys of one file and a signed URL's query would be stored as part of the key.

**Moving pointers** (`releases/latest`, a branch archive) are refused with
`409 mirror.mutable_path`, as a cached copy would silently go stale. The source's
`mutable_paths` holds comma-separated `path.Match` patterns (at most 1024 bytes of
`[A-Za-z0-9._*/,-]`), each matched against every segment prefix of the path (`a`, `a/b`, …); a
malformed pattern matches nothing.

**The unverified rule.** The upstream publishes no hash, so what is fetched on demand is stored
**unverified** ([§3.4](#34-store-and-retention)). This is possible only because the type's
descriptor sets `unverified`: the agent copies the flag into the source, and the cache's
unverified entry point refuses any source without it, while its checked entry points refuse an
empty hash on every source. A `pypi` or `huggingface` source therefore cannot store an unverified
file, by construction. A prefill request that names the file's hash
(`X-OP-Mirror-Expect-SHA256`, honoured only with prefill origin) is verified against it, and a
stored entry with another hash, unverified or not, is removed and fetched again, once; if it
comes back with another hash the request fails `502 mirror.integrity_failed`. The admin's hash is
the authority.

**Hash headers.** Every answer from a stored blob carries `X-OP-Mirror-SHA256` (the lower-hex
SHA-256 of the body) and, when the entry is unverified, `X-OP-Mirror-Unverified: 1`. A peer fill
or a prefill read from a peer verifies the body against the holder's `X-OP-Mirror-SHA256` and
copies its mark ([§9](#9-prefill)). An upstream `404` or `410` is a plain native `404` without the
miss-offline header (so a forwarder does not fail over to another storage server for it).

**Preset `github`:** `base_url` `https://github.com`, `mutable_paths`
`*/*/releases/latest,*/*/archive/refs/heads`, redirect hosts `objects.githubusercontent.com` and
`release-assets.githubusercontent.com`.

### 3.8 Cache listings

A storage agent that declares `mirror_cache_list` answers list requests from its transfer
document ([§11](#11-documents-reports-and-budgets)): the entries of a source whose key starts with
a prefix and sorts after a cursor (`after`), ordered by key in byte order, at most `limit`
(1 to 200, `0` = 100), whether or not the source is still served. Each entry carries `key`,
`size`, `kind` (`artifact` or `meta`), `origin` (`on_demand`, `prefill` or `sync`), `fetched_at`,
`last_access` and `unverified`. `next` is the last returned key when more entries match, else
empty; `matched` counts every entry matching the prefix, whatever the cursor. A key longer than
1024 bytes, or one that is not valid UTF-8 or holds a control character, is never listed but
counts in `matched` (a Hugging Face tree page key with a long cursor can pass 1024 bytes: it is
stored and served, not listed). A result is at most 64 KiB encoded: a longer
one is cut to its leading entries and `next` set to the last kept key. A request with an invalid
source name, or a prefix or cursor over 1024 bytes, fails `mirror.config_invalid`. A list is
answered once, from the store's index, as soon as the document carries it, and its result repeats
in every report until the request leaves the document; at most **two** results are held at a
time, and a further request stays unanswered until a held one leaves.

The gateway takes a result apart from the rest of the report: one over its bounds (more than 200
entries, a key or `next` over 1024 bytes) fails its listing with `mirror.bad_response` while the
other results are ingested, and more than two results drop the list results only. Within a
usable result, an entry the gateway cannot show (an empty or non-printable key, a negative size,
a `kind` or `origin` that is not a token `^[a-z][a-z0-9_-]{0,31}$`) is left out of the page rather
than failing it; a `kind` or `origin` the gateway does not know but that is such a token passes
through, and the portal shows an unknown origin as sent, so a newer agent does not break an older
gateway.

The key layouts a prefix names: `simple/<project>/` and `files/<project>/` for `pypi`;
`api/<kind>/<repo>…` (revision documents, tree pages with their query) and
`[datasets/]<repo>/resolve/<commit>/<path>` for `huggingface`; the decoded path for `files`;
`dists/<suite>/` (the release files, and index files under
`dists/<suite>/[<dir>/]by-hash/SHA256/<hex>`) and `pool/` for `apt`; `v2/<name>/manifests/<tag or
digest>` and `v2/<name>/blobs/<digest>` for `oci` (`<name>` as the registry names it, Docker Hub's
official images with `library/`); `<name>` (a full packument), `-/op-mirror/corgi/<name>` (an
abbreviated one), `<name>/-/<file>.tgz` and `-/npm/v1/keys` for `npm`; the repository path
(`<group path>/<artifact>/<version>/<file>`, its sidecars beside it, and `maven-metadata.xml`)
for `maven`; `<channel>/channeldata.json` and `<channel>/<subdir>/<file>` (the repodata variants
and the packages) for `conda`.

### 3.9 The apt adapter

The `apt` adapter serves a Debian or Ubuntu archive as `apt-get` uses it. Its config: `base_url`
(the archive root; a missing trailing `/` is added, and the gateway refuses a comma in it, since
the setup command joins `NAME=URL` pairs with commas, [§8](#8-system-setup-mirror-setup)),
`suite_suffixes` (optional: comma-separated suffixes of the suites per codename, each `-` and a
lower-case word that may hold inner hyphens (the suite `bookworm-proposed-updates`), an empty entry standing
for the codename itself; absent means the codename only) and `components` (required,
comma-separated). A decoded request path is at most 1024 bytes of segments of `[A-Za-z0-9._+~-]`
without an empty, `.` or `..` segment, and carries no query; anything else is
`400 mirror.bad_request`. Its routes below `/<source>/`:

| Route | Behaviour |
|---|---|
| `dists/<suite>/InRelease` | Passed through byte for byte; fresh for 5 min, then refreshed; offline, or when the refresh fails, the stored copy whatever its age |
| `dists/<suite>/Release`, `dists/<suite>/Release.gpg` | The same, **refreshed as a pair**: a request for either refreshes `Release` first, then `Release.gpg`, and a stored signature fetched before its `Release` is refreshed whatever its age, so a renewed `Release` never goes out with an older signature (equal stamps are a matching pair: every signature fetch follows the `Release` read) |
| `dists/<suite>/<path>` | An index file the suite's release lists in its `SHA256` section, served from its by-hash key (below) and checked against the listed hash. A path the release does not list (an architecture or component the client added, `Contents-*` of a release without them, `Packages.zst`) is a plain `404` without an upstream request, and nothing is stored |
| `dists/<suite>/[<dir>/]by-hash/SHA256/<hex>` | The same content, when the suite's release lists a file of `<dir>` with that hash; any other hash is a plain `404` without an upstream request |
| `pool/…/<file>.deb` (also `.udeb`, `.ddeb`) | A package file a held `Packages` file lists (below), checked against its SHA-256 |
| Anything else | A plain `404` |

**The suite's release.** Index lookups read the suite's stored release **without refreshing
it**: of a stored `InRelease` and `Release` the one fetched last (`InRelease` on a tie); only when
neither is stored is one fetched (`InRelease`, then `Release`). `apt-get update` fetches the
release first, so one update has its index files checked against the release it just received.
The release is parsed for its `Acquire-By-Hash` flag and its `SHA256` section, with a cleartext
signature stripped, never verified; a release that does not parse is kept as one listing nothing.

**Index files under their by-hash key.** A listed index file `P` is stored as the artifact
`dists/<suite>/<dir of P>/by-hash/SHA256/<hex listed for P>`, fetched from the upstream by-hash URL
when the release says `Acquire-By-Hash: yes`, else from `P` (also for a by-hash request: an archive
without the flag need not publish a by-hash tree, while the listed path is what the release vouches
for). `P` changes content with every release; a by-hash key never does, so the artifact rule holds
and modern apt's by-hash requests hit the same entry. Every such answer names its store key in
**`X-OP-Mirror-Key`**, which the internal prefill endpoint records ([§9](#9-prefill)).

**The pool index.** A pool lookup walks the suites the source holds a release of (a list per
source, reused for 1 min and renewed at once when the adapter stores a release of a suite it lacks;
at most 256 suites), for each its fresher release, and for each binary `Packages` group that
release lists (`<component>/binary-<arch>/` and `<component>/debian-installer/binary-<arch>/`) the
first variant whose by-hash entry is stored, in the order `Packages.xz`, `Packages.gz`, `Packages`,
`Packages.bz2`. Such a file is parsed on first use (xz, gzip, bzip2 or plain; each stanza's
`Filename`, `SHA256` and `Size`, a stanza missing one skipped; a line over 1 MiB or more than
512 MiB decompressed fails the file, which is then kept as an empty index) and kept in memory by
the stored entry's SHA-256: **at most 500 000 stanzas over all apt sources**, the least recently
used file first out and parsed again when needed; parses run one at a time, so concurrent lookups
of one file parse it once. A `Packages` file served from its complete stored entry is parsed right
away. The size the stanza states is implied by the SHA-256 and not checked apart.

**Not listed, and cannot judge.** A pool path no held `Packages` file lists is a plain `404`
without an upstream request. When the source holds **no** `Packages` file at all, the mirror
cannot judge (the client's update may have gone to another storage server), and the `404` also
carries `X-OP-Mirror: miss-offline`, so the forwarder tries the next server. An upstream `404` or
`410` is a plain native `404` without that header.

**No signature check.** The mirror never verifies an apt signature: the release files reach
`apt-get` unchanged, and the client checks them against its own keyring (the entry's `Signed-By`);
every other file is bound to that release by hash, an index file directly and a package file
through a listed `Packages` file. `Valid-Until` stays the client's check as well
([§8](#8-system-setup-mirror-setup), [§13](#13-netbird-and-the-trust-model)).

**Target fields** (prefill only, [§9](#9-prefill)): `codename` (required, `[a-z][a-z0-9-]{1,31}`)
and `arch` (`amd64`, the default, `arm64`, `armhf`, `i386`, `ppc64el`, `riscv64` or `s390x`).

**Presets** (none has a redirect host): `ubuntu` (`https://archive.ubuntu.com/ubuntu/`, suffixes
`,-updates,-backports`, components `main,restricted,universe,multiverse`), `ubuntu-security`
(`https://security.ubuntu.com/ubuntu/`, `-security`, the same components), `debian`
(`https://deb.debian.org/debian/`, `,-updates`, `main,contrib,non-free,non-free-firmware`) and
`debian-security` (`https://security.debian.org/debian-security/`, `-security`, the same
components). Ubuntu's ports archive for other architectures is no preset ([§14](#14-limits)).

### 3.10 The oci adapter

The `oci` adapter is a read-only registry for image pulls (`docker`, containerd, podman). A
client reaches it at the root `/v2/` of the source's own forwarder port ([§5](#5-the-forwarder));
on the storage listener its paths lie below `/v1/mirror/<source>/v2/`. Its config: `base_url` (the
registry), `auth_host` (optional: the host of the token realm when it is not the base host) and
`library_prefix` (`true` maps a one-component name to `library/<name>`, Docker Hub's official
images; default `false`, at most one such source per profile). Every answer carries
`Docker-Distribution-API-Version: registry/2.0`.

| Route | Behaviour |
|---|---|
| `v2/` | `200 {}`, the API check; never a challenge |
| `v2/<name>/manifests/<tag>` | The tag's manifest: the stored copy while younger than 10 min, else refreshed; when the refresh fails for another reason than a refused pull (offline, an upstream outage, a `5xx`, an upstream `404`) the stored copy whatever its age, else the error. A refused pull is never hidden behind the stored copy: the registry's own `401` or `403`, a `Basic` challenge, a token realm that refuses the credential or lies outside the source's hosts answer as the refusal, so a revoked or mistyped pull credential shows at once. A fetched manifest is stored unchanged with its media type and **also under its digest**, so a pull by digest is a hit |
| `v2/<name>/manifests/sha256:<hex>` | A manifest by digest, verified against the digest; stored as an artifact |
| `v2/<name>/blobs/sha256:<hex>` | A blob (an image config or layer), verified against its digest; a `HEAD` of a blob that is not stored starts its download ([§3.4](#34-store-and-retention)) |
| Anything else (`tags/list`, `_catalog`, referrers, uploads) | `404 UNSUPPORTED`; a method other than `GET` and `HEAD` is `405 UNSUPPORTED` |

A name follows the distribution grammar (at most 255 bytes, else `400 NAME_INVALID`), a tag
`[A-Za-z0-9_][A-Za-z0-9._-]{0,127}` (`TAG_INVALID`), and the only digest taken is `sha256` in
lower-case hex (`DIGEST_INVALID`). A manifest the registry answers must be one of the four
manifest media types (OCI index and image manifest, Docker manifest list and image manifest v2),
at most 4 MiB, and match the registry's `Docker-Content-Digest` when it sends one; another type or
a larger body is `502 mirror.upstream_failed` and not stored, a digest mismatch
`502 mirror.integrity_failed`. A stored copy that breaks the type or size bound is removed, so the
next request fetches it again.

**`Accept`.** The mirror asks the registry with all four manifest types, and serves a stored
manifest only when the client's `Accept` allows its type: no `Accept` at all, `*/*`, `<type>/*` or
the type itself, each media range taken without its parameters (`q=` included); otherwise
`404 MANIFEST_UNKNOWN`. A manifest is answered with its stored type, `Docker-Content-Digest` and
`Content-Length`.

**Pull tokens.** The mirror fetches the registry's pull tokens itself; a client never sees a
challenge (no `WWW-Authenticate` is sent) or a redirect (the adapter never answers with a
`Location`; a registry's blob redirect to its CDN is followed by the fetcher within the
allowlist). A registry `401` with a `Bearer` challenge makes the mirror request a token from the
challenge's realm, with its `service` and the scope `repository:<name>:pull` (the challenge's own
scope is ignored: ghcr names a foreign one on `/v2/`), and repeat the request once with it. **The
realm rule:** the realm must be `https` without userinfo or fragment, and its host and port (a
default `:443` dropped) must equal the source's base host or its `auth_host`; a redirect host is
never a realm. Any other realm is `502 mirror.host_not_allowed`: nothing is requested, the
credential is not read, and the refusal is logged once per source and realm host. The realm request
follows no redirect; its answer is at most 64 KiB, and its token (`token`, else `access_token`) 1
to 8192 printable ASCII bytes. A realm answering `401` or `403` gives the client
`401 UNAUTHORIZED`. Concurrent fetches for one source and repository share one request (bounded at
60 s). A token is cached per source and repository until its issue time plus `min(expires_in,
3600 s)` less 10 s (an absent `expires_in` or one under 60 s counts as 60 s), at most 1024 tokens,
the soonest-expiring evicted first. A learned challenge is kept per source, so a later request for
another repository fetches its token before it asks. A `Basic` challenge is not supported
(`401 UNAUTHORIZED`).

**The credential.** A source's `credential_env` value, `user:token`, is sent as
`Authorization: Basic` **to the token realm only**; a value without `:` sends nothing and warns
once per variable. Requests to the registry carry only the pull token, requests to a redirect host
nothing.

**OCI errors.** Every error answer is the registry error body
`{"errors":[{"code", "message", "detail":{"mirror_code"}}]}` with a fixed message per code, never
the registry's text. A registry `401` is `401 UNAUTHORIZED`, a `403` `403 DENIED`, a `404`
`404 MANIFEST_UNKNOWN` or `404 BLOB_UNKNOWN` by route (never `NAME_UNKNOWN`: the registry's body is
never read). A miss while effective internet is off is that route's `404` code with
`X-OP-Mirror: miss-offline` and `detail.mirror_code` `mirror.miss_offline`. Every other failure
answers the status of its mirror code ([§3.3](#33-the-upstream-fetcher-no-open-proxy)) with
`UNKNOWN` and the code in `detail.mirror_code`, the field a prefill run reads; the same applies to
a `401`, `403` or `404` from a redirect host, which is not the registry's own answer.

**Target field** (prefill only, [§9](#9-prefill)): `oci_platform`, `os/architecture[/variant]`
(`[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?`, default `linux/amd64`).

**Presets**, with the blob redirect hosts observed for each registry: `dockerhub`
(`https://registry-1.docker.io`, `auth_host` `auth.docker.io`, `library_prefix` `true`, redirect
hosts `production.cloudfront.docker.com` and
`docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com`, the latter listed
by Docker for its CDN and included so a CDN switch does not break pulls), `ghcr` (`https://ghcr.io`,
`auth_host` `ghcr.io`, redirect host `pkg-containers.githubusercontent.com`) and `nvcr`
(`https://nvcr.io`, `auth_host` `nvcr.io`, redirect host `layers.nvcr.io`). No preset needs a
wildcard.

### 3.11 The npm adapter

The `npm` adapter serves an npm registry (config field `base_url`, a missing trailing `/` added)
as `npm` uses it. A decoded request path is at most 512 bytes of segments of `[A-Za-z0-9@._~+-]`
without an empty, `.` or `..` segment; a path that breaks it, and any query (npm's
`-/v1/search?text=…` included), is `400 mirror.bad_request`. A package name is `<name>` or
`@<scope>/<name>`, each part of `[A-Za-z0-9._~-]` not starting with `.` or `_`, at most 214 bytes
in all; a path naming no valid package is a plain `404`. Its routes below `/<source>/`:

| Route | Behaviour |
|---|---|
| `<name>` | The packument: the **abbreviated** form when the client's `Accept` names `application/vnd.npm.install-v1+json`, else the **full** form (npm 11 asks for full packuments). Fresh for 5 min (the registry's `max-age=300`); answered with `Cache-Control: public, max-age=300` and `Vary: Accept, X-OP-Mirror-Base` (the tarball URLs follow the request's base) |
| `-/op-mirror/corgi/<name>` | The abbreviated packument whatever the `Accept`: the requestable path of its store key, which fills and the prefill records use |
| `<name>/-/<file>.tgz` | A tarball (the registry layout, the file 1 to 255 bytes of `[A-Za-z0-9._~+-]`): held verified, as stored; else when the packument lists it, fetched from `<base_url><name>/-/<file>.tgz` and verified (below) |
| `-/ping` | `{}`, answered locally |
| `-/npm/v1/keys` | The registry's signing keys, passed through, fresh for 1 h, so `npm audit signatures` still verifies the unchanged `dist.signatures` |
| Any other `-/…` path, the source's root | A plain `404` without an upstream request (search, dist-tags, `-/op-mirror/not-mirrored`) |

**Two packument keys.** The full form is stored under `<name>`, the abbreviated form under
`-/op-mirror/corgi/<name>`, each fetched with its own `Accept` (`application/json` or the
abbreviated type; a scoped name's slash is sent as `%2f`, as npm does). An answer whose served key
differs from its request path names it in **`X-OP-Mirror-Key`**, and the abbreviated form always
does. An abbreviated request that cannot be fetched (offline, or an upstream failure; an upstream
`404` or `410` is final) while the full form is held is answered with the full form, which npm
accepts (at the abbreviated path, under `X-OP-Mirror-Key: <name>`).

**The sentinel rewrite.** npm takes a tarball URL from the packument as an absolute URL and cannot
resolve a relative one, while the clients see the mirror under different bases (the forwarder on
`127.0.0.1`, the `docker0` address, the prefill endpoint). So the fetch transform rewrites every
`versions.*.dist.tarball` to a stored form that names no host: a tarball whose URL lies below the
source's base URL (`http` or `https`, the normalized host and the base path, then
`<name>/-/<file>.tgz` with a valid file, no query, fragment or userinfo) becomes the JSON string
`"\u0000op-mirror\u0000/<name>/-/<file>.tgz"`; any other becomes
`"\u0000op-mirror\u0000/-/op-mirror/not-mirrored"`, a plain `404`. Every other member is copied as
raw JSON, so `integrity`, `shasum` and `signatures` stay byte-equal. **At serve time** the bytes
`"\u0000op-mirror\u0000/` become `"<base>`, where base is the request's valid `X-OP-Mirror-Base`
([§3.6](#36-the-huggingface-adapter)), else the **fallback base** `http://mirror.invalid/<source>/`
(an RFC 2606 name that never resolves). Only a request without the header sees the fallback: a
peer's fill, whose cache stores the holder's answer verbatim, so the adapter reads that prefix as
a second stored form of the sentinel; and a prefill run that reached the source through a peer,
which maps it back ([§9](#9-prefill)). An upstream body that holds `\u0000` (NUL's only JSON
spelling, compared case-insensitively) or the fallback host, names another package, or is no JSON
object is `502 mirror.upstream_failed` and not stored.

**Tarball verification.** A held verified tarball is served as stored, without any packument:
`npm ci` from a lockfile asks for tarballs only, and npm's `replace-registry-host` turns a
lockfile's `registry.npmjs.org` URLs into exactly the `<name>/-/<file>.tgz` path. Otherwise the
tarball is checked against the packument (the local abbreviated form, else the local full form,
else the full form, fetched only when none is stored): **every hash it publishes** must match,
each SRI token of `dist.integrity` (`sha512-`, `sha256-`, `sha1-`, base64; other algorithms
ignored) and `dist.shasum` (40 hex digits, SHA-1). An `integrity` SHA-1 that disagrees with
`shasum`, one algorithm given two digests, two versions naming one file with different sums, or a
version without a usable hash make the tarball `409 mirror.integrity_unknown`, and nothing is
requested. A tarball the packument does not list refreshes the packument once through the
metadata path with its 5 min TTL (a younger copy, or any copy offline, comes back without a
request) and is looked up again when the copy changed; still not listed, it is a plain `404`. With
no packument obtainable offline the answer is the miss offline. Tarballs keep the upstream's
`Content-Type`.

**The parse cache.** A parsed packument is kept per (source, key) by the stored entry's SHA-256:
per tarball file name its digests as fixed-size arrays with presence flags (no hex strings),
about 200 bytes per version. At most **1 000 000 versions** in all, each packument counting at
least 1 953, so at most 512 packuments (about 200 MB at the bound); least recently used first out,
parsed again when needed; a packument that does not parse is kept as one listing nothing.

**Not served:** search and audit (the forwarder answers npm's `POST` audit with `405`, which npm
ignores; `GET -/v1/search` carries a query and is `400`), dist-tags, publishing, and a tarball
whose URL is not below the source's base URL.

**Target fields** (prefill only, [§9](#9-prefill)): `npm_os` (`linux`, the default, `darwin` or
`win32`) and `npm_cpu` (`x64`, the default, or `arm64`). **Preset `npmjs`:** `base_url`
`https://registry.npmjs.org/`, no redirect host.

### 3.12 The maven adapter

The `maven` adapter serves a Maven 2 release repository (config field `base_url`, a missing
trailing `/` added), such as Maven Central. A decoded request path is at most 1024 bytes of
segments of `[A-Za-z0-9._+~-]` without an empty, `.` or `..` segment, and carries no query;
anything else is `400 mirror.bad_request`. Its routes below `/<source>/`, by the last segment:

| Route | Behaviour |
|---|---|
| `<path>/maven-metadata.xml` | Metadata, fresh for 10 min, checked against its upstream `.sha1` (requested uncached, from the base host only, never a redirect host): a `.sha1` that is published and disagrees keeps the last good copy (none held: `502 mirror.integrity_failed`); an upstream `404` or `410` for the `.sha1` accepts the document unchecked. Served as `text/xml` |
| `<path>/maven-metadata.xml.{sha1,sha256,sha512,md5}` | **Computed from the stored copy** (fetched only when none is held), so a client's checksum check always matches the copy it got; the answer names the metadata's key in `X-OP-Mirror-Key` |
| `<group…>/<artifact>/<version>/<file>.{sha1,sha256,sha512,md5}` | An artifact sidecar, metadata **kept whatever its age** (a release on Central never changes), shape-checked before it is stored (at most 1 KiB: a bare hex digest of the algorithm's length, the `<hex>  <file>` form of the sum tools, or the openssl form `<ALG>(<file>)= <hex>`); any other body (an HTML page) is `502 mirror.upstream_failed` and not stored |
| `<group…>/<artifact>/<version>/<file>.asc` | A signature, kept whatever its age: at most 64 KiB starting (after whitespace) with `-----BEGIN PGP SIGNATURE-----`, else `502 mirror.upstream_failed`; passed through, never verified |
| `<group…>/<artifact>/<version>/<file>` | An artifact (at least four segments): held verified, as stored; else fetched and verified against the `.sha1` sidecar, or on its upstream `404` or `410` against the `.sha256`; neither published is `409 mirror.integrity_unknown` and the artifact is never requested |
| A snapshot, a listing, the catalog | A plain `404` without an upstream request (below) |

**The sidecar rule.** Maven Central publishes a `.sha1` for every artifact, while `.sha256` and
`.sha512` are rare (missing even for recent releases), so the check is the `.sha1`, else the
`.sha256`; the `.md5` is served to a client that asks but never checked. A sidecar's digest is
lower-cased; a peer's stored copy is parsed again on use.

**Not served** (each a plain `404`, no upstream request): a **snapshot**, any path whose version
position (the segment before the last: an artifact, a sidecar or a version-level
`maven-metadata.xml`) ends in `SNAPSHOT` in any case, as Maven reads it (Central has no snapshots);
a **directory listing** (the root or any path ending in `/`); `archetype-catalog.xml` and its
sidecars; a repository-root `maven-metadata.xml`; a first segment starting with `.` (repository
index directories); a sidecar or signature of fewer than four segments.

**Preset `maven-central`:** `base_url` `https://repo.maven.apache.org/maven2/`, no redirect host.
The type has no target fields.

### 3.13 The conda adapter

The `conda` adapter serves **one conda channel** per source. Its config: `base_url` (the
channel's upstream URL, a missing trailing `/` added) and **`channel`** (the channel name,
`^[a-z0-9][a-z0-9._-]{0,62}$`, required). A source serves its channel **below the channel name**:
`/<source>/<channel>/<subdir>/<file>` and `/<source>/<channel>/channeldata.json`. The channel
segment must equal the source's `channel` (another is a plain `404`) and is stripped for the
upstream request (`<base_url><subdir>/<file>`) but kept in the store key, which is the full
decoded path below the source. That lets `.condarc`'s `custom_channels` map a channel name onto
the forwarder whatever the source is called, since conda builds `<value>/<channel>`
([§6](#6-client-configuration)). libmamba (micromamba 2.x) does not append the channel name to a
`custom_channels` value that already ends with it, so a source named like its channel also
receives the **channel-less form** `/<source>/<subdir>/<file>` and `/<source>/channeldata.json`;
it is served from the full form's store key (verified with a real micromamba 2.10 run). Under any
other source name that form is a plain `404`. A source whose stored `channel` is invalid logs an error and
answers every path with a plain `404`. A decoded path is at most 1024 bytes of segments of
`[A-Za-z0-9._+-]` without an empty, `.` or `..` segment and carries no query
(`400 mirror.bad_request` otherwise); the root and a path ending in `/` are a plain `404`.

| Route | Behaviour |
|---|---|
| `<channel>/<subdir>/repodata.json`, `.json.zst`, `.json.bz2`, `current_repodata.json` | Repodata, **byte for byte** through `MetaStream` ([§3.4](#34-store-and-retention)), fresh for 20 min |
| `<channel>/channeldata.json` | The same, fresh for 1 h |
| `<channel>/<subdir>/<file>.conda`, `.tar.bz2` | A package (the file of `[A-Za-z0-9._+-]` starting with a letter, digit or `_`, at most 255 bytes): held verified, as stored; else verified against the package index (below) |
| `repodata_shards.msgpack.zst`, `shards/…`, `*.jlap`, `<channel>/label/…`, anything else | A plain `404` without an upstream request, so clients fall back to the whole repodata |

A subdir is `noarch` or `<platform>-<arch>` of `[a-z0-9]` (the arch also `_`), at most 32 bytes.
Every repodata and `channeldata.json` answer carries `Cache-Control: public, max-age=1200` and
`ETag: "<the stored entry's SHA-256>"`, and a request whose `If-None-Match` matches gets `304`. **No
repodata rewrite:** conda-forge's repodata carries no URL, so there is nothing to rewrite. A
channel whose repodata names a CEP-15 `info.base_url` (packages hosted elsewhere) is not
supported; the index warns once per source when it sees one. **The size bound:** a plain
`repodata.json` over the 256 MiB metadata bound (conda-forge's `linux-64` and `noarch` are) is
`502 mirror.upstream_failed` and not stored; clients take the `.zst` (conda 24.1 and later,
micromamba), which the prefill's configuration asks for too ([§9](#9-prefill)). The package
index's variant search (below) moves past an over-bound variant to the next one.

**The package index.** A package is verified against the `sha256` the held repodata of its subdir
lists for it, through an in-memory index per (source, subdir): sorted pairs of the FNV-1a 64 hash
of the file name and the SHA-256, 40 bytes per package (about 50 MB for conda-forge's `linux-64`
and `noarch`, about 1.24 million records). It is built by a streaming parse of the first held
variant, `repodata.json.zst`, else `repodata.json`, else `repodata.json.bz2` (never
`current_repodata.json`, which lists only the latest builds; with none held the first variant the
upstream has is fetched, a variant over the metadata bound counting as one it does not have, so
a channel without `.zst` whose plain repodata is too large is indexed from its `.bz2`), once per
held entry SHA-256, one build per (source, subdir) at a time.
The parse keeps no record: each value it buffers is at most 4 MiB, a document decompresses to at
most 2 GiB, and a zstd frame may declare a window of at most 128 MiB. **At most 3 000 000 entries
over all conda indexes**, least recently used index first out; a single repodata listing more is
indexed as empty (warned once per source: its packages are not served). Two names with one 64-bit
hash and different sums are dropped, and a repodata that does not parse is kept as an index
listing nothing (fail closed: "not listed"). The record's `md5` is never checked.

**The rebuild rule.** An index stays usable after its repodata is refreshed: a package file is
immutable once published, so what the index lists, a newer repodata lists with the same sum. A
file the index does not list rebuilds it only when the held repodata's SHA-256 differs from the
one it was built from; still not listed and the held repodata older than its 20 min TTL, the
repodata is refreshed once (offline: the stale copy, no request) and the index rebuilt when it
changed. A file that is then still not listed is a plain `404` without an upstream request; with
no repodata to judge by while effective internet is off, the answer is the miss offline.

**Target fields** (prefill only, [§9](#9-prefill)): `conda_subdir` (`linux-64`, the default,
`linux-aarch64` or `linux-ppc64le`), `python_version` (shared with pypi, [§3.2](#32-source-types-and-the-pypi-adapter)),
`conda_cuda` (`[0-9]{1,2}(\.[0-9]{1,2})?`) and `conda_glibc` (`2\.[0-9]{1,2}`), all but the
subdir optional. **Preset `conda-forge`:** `base_url` `https://conda.anaconda.org/conda-forge/`,
`channel` `conda-forge`, no redirect host. There is no preset for Anaconda's `defaults`
channels, whose terms do not allow a one-click mirror ([§14](#14-limits)).

### 3.14 Sync between storage servers

A source's **`sync`** flag (off by default, set in the source editor, [§12](#12-rights-and-the-portal))
makes every storage server serving the source pull the **immutable artifacts** it lacks from the
other servers serving it, over the storage listener's sync routes
([§3.1](#31-routes-and-authorization)) and with the existing peer keys
([§4](#4-keys-and-scopes)), also while effective internet is off on both ends. **Metadata is
never synced**: each server refreshes its own.

**Pairs.** The gateway gives a storage server that declares `mirror_sync` each served source's
`sync` flag and, for a source with sync on, its **`sync_peers`**: the other servers serving the
source, in failover order, that are known to declare `mirror_sync`, each as this server reaches
its listener (the endpoint rule of [§10](#10-endpoints-and-the-network-path); a peer without a
path is left out), at most 16 ([§11](#11-documents-reports-and-budgets)). A peer whose
declaration is not known yet (after a gateway restart, until its first telemetry sample) is left
out until it is known. The agent's **sync worker** turns the document into **pairs**, one per
(source, peer): the sources with sync on in document order, each peer once per server id and only
with a host and a port in 1..65535, at most **64 pairs** per agent (further pairs are not
scheduled, logged as a warning). A pair that leaves the document is cancelled and forgotten with
its result; one whose peer endpoint changed starts over. A source with sync on and no peer still
answers its peers' sync requests.

**Schedule.** One worker per agent runs one pass at a time, the earliest due pair first (ties by
document order):

| Event | Next pass of the pair |
|---|---|
| The pair appears (a new or changed pair, every pair after an agent start) | After 1 min plus 0 to 30 s of jitter, from the start |
| A pass ends `done`, or `failed` | After 30 min plus 0 to 5 min of jitter, from the start; after a failure-cap end from its cursor (below) |
| A pass ends `partial` | After 1 min, from its cursor |

Durations are monotonic, so a wall-clock jump neither starts nor stalls a pass.

**A pass** pages the peer's index from its cursor, 1000 entries a page, and handles the entries in
key order:

- A key the local store holds, **under any kind or hash, is skipped: local wins** and is never
  replaced. The commit makes the same check (a no-replace commit, [§3.4](#34-store-and-retention)),
  so a key stored meanwhile by a client's fetch is kept and counted skipped too.
- Otherwise, after the room checks (below), the blob is pulled. The answer must state the listed
  SHA-256 in `X-OP-Mirror-SHA256` and the listed size as its length, else the entry fails
  `mirror.integrity_failed` with its body unread. The bytes go through a non-evicting writer
  reserved for the listed size, are hashed as they arrive and are committed with origin `sync`
  only when they match the listed SHA-256 and size; a body of another length or hash fails the
  entry and leaves nothing behind. The listed `unverified` mark is copied, and the content type
  the peer states in `X-OP-Mirror-Content-Type` is stored with the entry (1 to 255 bytes of
  printable ASCII, else none), so a synced OCI manifest by digest is served with its media type.
- A blob the peer no longer holds (`404 mirror.not_held`, gone since the listing) is skipped.
  A blob the peer cannot read (a `5xx` answer with code `mirror.io_failed`, such as a blob file
  removed on the holder at runtime) fails the entry: the failure cap applies and the pass goes on
  to the later keys. Any other refusal ends the pass (that pair's only: the other pairs keep their
  schedule).

A pass counts the entries `listed`, `pulled` (and `pulled_bytes`), `skipped` and `failed`. Its
**bounds**:

| Bound | Value | When reached |
|---|---|---|
| Entries pulled | 10 000 per pass | The pass ends `partial` and continues from its cursor |
| Entries listed | 200 000 per pass | The same |
| Running time | 10 min per pass, checked between entries | The same; a pull running then is cut only by the rule below |
| Entries failed | 16 per pass | The pass ends `failed` **and keeps its cursor**: the next pass goes on past the failing keys, which wait for the next pass from the start |
| One index page (request and body) | 2 min | `failed`, `mirror.peer_unreachable` |
| A refusal body | 2 min | `failed`, `mirror.peer_failed` (the peer's code when its JSON arrived whole) |
| A body (index or blob) that sends nothing | 2 min | `failed`, `mirror.peer_unreachable` |
| An index page | At most 1000 entries and 2 MiB (twice the 1 MiB a holder sends, [§3.1](#31-routes-and-authorization)); keys valid and ascending after the cursor, SHA-256 64 lower-case hex, sizes 0 to 1 TiB, `next` empty or the last key | Otherwise `failed`, `mirror.peer_failed` |

**A pull past the pass's running time.** A pull is cut only once it is past both the pass's
10 min bound and its own allowance, 2 min plus the time its received bytes take at
**64 KiB/s**: a large artifact arriving at least that fast finishes whatever its size, a
trickling one is cut. A cut pull ends the pass `partial` before that entry (it is listed again by
the next pass); a key cut in **3 passes of the pair in a row** is counted failed by the next pass
(`mirror.peer_unreachable`), which moves on past it, and the next pass from the start tries it
again.

**Room: sync never evicts.** A pull starts only while the store's used bytes (its blobs plus the
reservations of unfinished writers) and the listed size stay within **90 % of the effective
limit** (the smaller of the portal's `max_bytes` and `mirror_max_bytes`; without a limit there is
no such check), else the pass ends `failed` with `mirror.space_exhausted`; and only while the
mirror volume keeps at least **1 GiB** free beyond the listed size, else `mirror.sync_disk_low`
(so too when the free-space probe fails or does not answer within 5 s). The first check protects
the quota, the second the disk, and both apply. The remaining 10 % stays for on-demand fetches and
prefill, so under `keep` a sync never fills the store for them, and under `lru` sync never evicts
to make room for itself. The writer's reservation never evicts either; should another writer take
the room between the check and the reservation, the reservation is refused and the pass ends
`mirror.space_exhausted` (latched in the store's `space_exhausted` under `keep` only).

**States and codes.** A pass's result is `running` while it runs (updated after every entry), then
`done` (the peer's index was walked to its end), `partial` (a bound) or `failed` with a code:

| Code | Meaning |
|---|---|
| `mirror.peer_unreachable` | A transport error, a timeout, a body that broke off or stalled |
| `mirror.peer_failed` | A malformed index page, a refusal without a mirror code, or no peer key in the document |
| The peer's own code | A refusal whose body names a mirror code (`mirror.` and 1 to 48 of `[a-z_]`), such as `mirror.sync_off` (the peer's document does not have sync on yet), `mirror.unauthorized` or `mirror.source_unknown` |
| `mirror.space_exhausted` | The next pull would pass 90 % of the effective limit |
| `mirror.sync_disk_low` | The next pull would leave less than 1 GiB free on the volume |
| `mirror.io_failed` | A local store error, or the peer's own (its store could not read the blob; this fails the entry, not the pass) |
| `mirror.integrity_failed`, `mirror.peer_unreachable`, `mirror.io_failed` | The failure cap: the last failed entry's code |

A failed pass is logged with the source, the peer's server id and the code only; the peer key is
never logged, put in an error or reported. A pass cancelled because its pair left the document, or
because the service closes, reports nothing.

**Internet off and stopping.** Neither the sync routes nor a pass ever contact an upstream, so
sync works with effective internet off on both ends. A server whose document has no mirror
section, no source with sync on or no peer runs no pass; with `mirror_dir` unset the agent
declares neither `mirror_serve` nor `mirror_sync` and is never listed as a peer.

**Metadata is never synced, and what that means per type.** The index lists artifacts only, never
a meta entry, and an entry a pass stored is never read as metadata
([§3.4](#34-store-and-retention)). A server's index lists the artifacts it synced too, so they
travel on to its other peers. Whether a synced artifact is served before the server holds its own
metadata depends on what the adapter reads to serve it:

| Type | Synced | Served from a synced copy |
|---|---|---|
| `pypi` | Wheels, sdists, `.metadata` files | Once the server holds the project page that lists the file |
| `huggingface` | Files at a commit (`resolve` keys) | Once it holds the tree page of the file's directory at the commit (and, for a branch or tag, the revision document) |
| `files` | Every file, with its unverified mark | As stored |
| `apt` | By-hash index files and pool files | Once it holds the suite's release (an index file by a hash the release lists, a pool file listed by a held `Packages` file) |
| `oci` | Manifests by digest and blobs | By digest, as stored; a pull by tag needs the server's own tag manifest, which is metadata |
| `npm` | Tarballs | As stored (a held artifact); the packument a client reads first is metadata |
| `maven` | Artifacts | As stored (a held artifact); the sidecars and `maven-metadata.xml` are metadata, so a client's `.sha1` request to a server holding only the synced jar is a miss (offline `miss-offline`, so the forwarder fails over) |
| `conda` | Packages | As stored (a held artifact); the repodata a client reads first is metadata |

Online, a server fetches the metadata it lacks itself on the first request. Offline, it has it only
from a fill or an earlier online refresh; until then a client's metadata request is a miss offline
and the forwarder fails over to a server that holds it ([§5](#5-the-forwarder)).

## 4. Keys and scopes

Keys are 32 random bytes in hex, stored sealed in the gateway (a disk store without the secret
key refuses with `409 mirror.secret_key_required`). Only a key's SHA-256 travels to a storage
server; the key itself travels only to the server that holds it, in plaintext inside the TLS
WebSocket, and the agent seals it in its on-disk document cache (`transfer/cache_seal.go`).

| Identity | Issued | Deleted | Opens |
|---|---|---|---|
| `ai` (the AI server's **read key**, `mirror.read_key`) | On the server's first profile assignment; kept on reassignment | On unassignment | On each storage server, the profile's sources that server serves |
| `storage` (the storage server's **peer key**, `storage.mirror.peer_key`) | When the server first serves a source | When it serves none | On every **other** storage server, every source that server serves |

The peer key is what a storage server uses for peer routing during prefill, for fills
([§9](#9-prefill)) and for sync ([§3.14](#314-sync-between-storage-servers)): it is the one key
that opens the sync routes, on every other storage server, for the sources that server serves
with sync on. It is **per server, not per pair** of servers
([ADR-144](../09-architecture-decisions.md#adr-144--storage-servers-sync-a-sources-artifacts-by-pulling-from-their-peers-over-the-storage-listener-with-the-existing-per-server-peer-keys-metadata-is-never-synced-and-sync-never-evicts)):
a key per ordered pair would grow quadratically with the storage servers and open nothing the
scoped per-server key does not. `POST .../servers/{id}/mirror/rotate-key` rotates every identity the
server holds (`404 mirror.not_found` when it holds none); the new grants reach the storage
servers with their next document.

## 5. The forwarder

The forwarder listens on `127.0.0.1:<mirror_client_port>`, plain HTTP. With **container access**
(a per-AI-server setting in the portal) it also listens on the `docker0` IPv4 address and
accepts only peers from the `docker0` or `br-*` subnets (the list cached for 2 s). It routes
`/<source>/<rest>` to `https://<endpoint>/v1/mirror/<source>/<rest>` (`http://` for an endpoint
the document marks `tls:false`), adding the read key and `X-OP-Mirror-Base:
http://<Host>/<source>/` (always its own value; a client's header never passes), so an adapter
builds absolute links that resolve through the forwarder again ([§3.6](#36-the-huggingface-adapter)).
The read key never reaches a program: it is neither in a file nor in an environment variable,
and a `Location` under `/v1/mirror/` is rewritten back to the forwarder's path.

- A request whose `Host` is a name other than `localhost`, `host.docker.internal` or
  `host.containers.internal` (not an IP literal) is refused with `421 mirror.bad_request`: a
  browser page that rebinds a name of its own to the forwarder's address cannot read through it
  with the agent's key. The two container names are accepted because `.internal` is reserved for
  private use and absent from public DNS, so no page can serve its own content under them.
- Only `GET` and `HEAD` (`405 mirror.method_not_allowed`). Request headers passed on: `Accept`,
  `Range`, `If-Range`, `If-None-Match`, `If-Modified-Since`, `User-Agent`.
- **Failover.** Each source carries its endpoints in failover order (the storage servers'
  priority, then server id, [§11](#11-documents-reports-and-budgets)). The forwarder moves to the
  next endpoint on a connection error, a timeout, a `5xx` or a `miss-offline` answer, and only
  before it sent response headers; a body that breaks off later aborts the client's connection.
  A failed endpoint is backed off for 30 s (a `miss-offline` answer is not), which only reorders:
  backed-off endpoints stay as the last resort. Timeouts: dial 5 s, TLS 10 s, response header
  120 s. When every endpoint fails it passes the last `miss-offline` answer, else the last `5xx`,
  else `502 mirror.upstream_failed`.
- **Status** per source in the `mirror_client` block: `ok` (the first endpoint is not backed
  off), `degraded` (a later endpoint is the first healthy one), `down` (none healthy, or no
  endpoint, or an OCI port that cannot serve, below). A source the gateway sends with
  `endpoints: []` has no network path at all and is down; the portal shows
  `mirror.no_network_path` for it.

**OCI ports.** A registry client addresses a host and port, not a path prefix, so an agent that
declares `mirror_oci_ports` gives every `oci` source of its document that carries a
`port_offset` ([§11](#11-documents-reports-and-budgets)) a listener of its own on
`mirror_client_oci_base_port` (default `7481`) plus the offset: on `127.0.0.1`, and with container
access also on the `docker0` address with the same peer filter. It serves only `/v2` and the paths
below it (a `.`, `..` or empty inner segment is refused), forwarding `/v2/<rest>` to
`/v1/mirror/<source>/v2/<rest>` with the same `Host` rule, methods, headers, failover, key handling
and status bookkeeping as the main port; anything else is `404 mirror.source_unknown`. **A port is
usable** when it lies within `1024`..`65535`, is not `mirror_client_port` and is not an earlier
source's of the document (in document order). A source whose port breaks that rule, or whose
loopback listener (with container access, also its `docker0` listener) could not be bound (the
bind is retried every 30 s), is `down` with `code: mirror.port_unavailable`; otherwise its status
row carries its `port`. When ports move, every listener whose port changed is closed before any
is bound, so two sources that swap ports both listen again at once. The block also
reports `oci_base_port`. A base port equal to `mirror_client_port` is not a startup error (an agent
that uses no OCI source must not fail on it); the source that lands on the client port is down.
The listeners speak plain HTTP: Docker treats a registry on `127.0.0.0/8` as insecure by default,
and a container that pulls through the `docker0` address needs that address in
`insecure-registries` ([§8](#8-system-setup-mirror-setup)). The `apt` sources need no port of their
own: apt reaches them on the main port below `/<source>/`.

## 6. Client configuration

The agent derives the configuration from the profile's sources, all pointing at the forwarder:
its pypi sources (primary first, then the extras in profile order); for `huggingface`, `files`,
`npm` and `maven` one source each, the type's primary (else its first source of the type); and
its conda channels: every `conda` source whose `channel` is valid, in profile order, the first per
source and the first per channel (the gateway already refuses two sources of one channel in a
profile, [§11](#11-documents-reports-and-budgets)). **npm and Maven use the primary source only**:
one registry, one mirror of everything ([§14](#14-limits)).

- **apt and oci write no client file and set no environment** ([ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself)):
  neither has a primary source (a profile holds several apt sources, each for its own archive,
  and every oci source has its own port), so one `OP_MIRROR_APT_URL` or `OP_MIRROR_OCI_URL` would
  be arbitrary. apt reaches its sources through the system setup's sources file, Docker through
  `registry-mirrors` for Docker Hub, and any other pull through the rewritten image reference
  `127.0.0.1:<port>/<image>` the portal shows ([§8](#8-system-setup-mirror-setup),
  [§12](#12-rights-and-the-portal)).
- **Files** (native, Linux and macOS), of the agent's account: `$HOME/.config/pip/pip.conf`,
  `$HOME/.config/uv/uv.toml`, `$HOME/.condarc`, `$HOME/.npmrc` and `$HOME/.m2/settings.xml`. Every
  file the agent or `mirror-setup` writes starts with the marker line
  `# Managed by op-ai-server-agent (mirror). Remove this line to take ownership.`, an XML file
  (`settings.xml`, where a `#` line is no comment) with its XML twin
  `<!-- Managed by op-ai-server-agent (mirror). Remove this line to take ownership. -->`; either
  marker makes a file the agent's own. A file whose
  first line is anything else belongs to the user and is never written or removed (state
  `user_owned`). A profile without a source for a file removes that file if the agent owns it
  (no pypi source: `pip.conf` and `uv.toml`; no conda, npm or maven source: `.condarc`, `.npmrc`,
  `settings.xml`); without a
  mirror section at all (no profile) the forwarder stops listening, the owned files are removed
  and the environment is cleared. The `huggingface` and `files` types write no file; they reach
  programs through the environment.
- **The package-manager files.** `.condarc` sets `channels` (the profile's conda channels, in
  order), `channel_alias` (the forwarder root, so an unknown `-c name` asks the forwarder, which
  answers `404 mirror.source_unknown`, and never leaves the host), `custom_channels` (each channel
  to `http://127.0.0.1:<port>/<source>`, to which conda appends the channel name; micromamba
  does not when the source is named like the channel, see [§3.13](#313-the-conda-adapter)) and
  `default_channels` (every conda channel's forwarder URL, so `defaults` never reaches
  `repo.anaconda.com`), every scalar double-quoted. `.npmrc` sets `registry` to the npm source's
  root. `settings.xml` holds one `<mirror>` (`id` `op-ai-mirror`, `mirrorOf` `*`) at the maven
  source's root, so every repository a build names, plugin repositories included, goes through
  it. Each file exists only while the profile has its source.
- **Environment** for install scripts, the install helper and runtime children, in this order:
  `OP_MIRROR_URL` (the forwarder root), `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`,
  `OP_MIRROR_CA_FILE` (always empty: the forwarder speaks plain HTTP on loopback), `PIP_INDEX_URL`,
  `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY=unsafe-best-match`
  (the pypi names; without a pypi source only `OP_MIRROR_URL` and `OP_MIRROR_CA_FILE`), then
  `OP_MIRROR_HUGGINGFACE_URL` (the Hugging Face source's root, `…/<source>/`),
  `OP_MIRROR_FILES_URL` (the files source's root), `HF_ENDPOINT` (the Hugging Face root without
  the trailing slash) and `HF_HUB_DISABLE_XET=1`, then `OP_MIRROR_CONDA_URL` (the first conda
  channel's root, `…/<source>/<channel>/`), `OP_MIRROR_NPM_URL` (the npm source's root),
  `OP_MIRROR_MAVEN_URL` (the maven source's root) and **`npm_config_registry`** (the npm source's
  root again, lower case, the spelling under which npm reads a setting from the environment), each
  only when the profile has such a source.
  An install script always gets `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE`, empty without a
  mirror. For a runtime child these are defaults: a name the spec's own environment sets wins.
  Every consumer accepts only these names; `OP_MIRROR_CA_FILE` only empty and
  `HF_HUB_DISABLE_XET` only `1`.
- **WSL helper levels.** A distro's entries go through its install helper, which refuses names it
  does not know. There are three name levels: the 9 pypi names (`EnvNamesV1`), those plus the four
  Hugging Face and files names (`EnvNamesHF`, 13) and those plus the four conda, npm and Maven
  names (`EnvNames`, 17). A helper that lists `mirror_conda_npm_maven` gets every name above, one
  that lists `mirror_env_hf` the `EnvNamesHF` level, one that lists only `mirror_env` the pypi
  names alone (install scripts and runtime starts in that distro then have none of the other
  variables), and one without `mirror_env` gets none ([§7](#7-wsl-distros)).
- Source names follow `^[a-z0-9][a-z0-9-]{0,31}$`; `v1`, `r` and `files` are reserved (so the
  files preset is named `github` and the Hugging Face preset `hf`).
- **Windows:** the native agent writes no client file (pip and uv read `%APPDATA%` there); its
  WSL distros are configured as in [§7](#7-wsl-distros).

- **Containers** started by the operator get no automatic environment. With container access
  on and the bridge listener bound, the agent reports `container_env`: the same environment the
  host gets (the list above, made by the same function), with the forwarder at the `docker0`
  address instead of `127.0.0.1`, so a container resolves exactly as the host does: the
  primary, the extras, `UV_INDEX_STRATEGY` and the Hugging Face, files, conda, npm and Maven
  variables. The portal
  prints it as an env file (one `NAME=value` per line) to pass with `docker run --env-file`. An
  entry over 32 KiB leaves it out; the gateway keeps at most 32 entries of `NAME=value` without
  control characters, the name matching `^[A-Za-z][A-Za-z0-9_]*$` (lower case allowed for
  `npm_config_registry`).

The `mirror_client` block reports per target (`native`, `wsl:<distro>`) a config state
(`current`, `user_owned`, `helper_outdated`, `pending`, `failed`) with each file's state
(`written`, `unchanged`, `user_owned`, `removed`), and a `mirror-setup` row read from
`/etc/op-ai-mirror/state.json`: the state (`absent`, `current`, `outdated`, `unknown`) and the
optional `mirror-setup` **flags** the target's binary supports (`hf`, `no-pypi`, `apt`, `oci`,
`docker`, `conda`, `npm`, `maven`; the native binary all of them, a distro's helper `hf` and
`no-pypi` only when it lists `mirror_env_hf`, `apt`, `oci` and `docker` only when it lists
`mirror_setup_apt_oci`, and `conda`, `npm` and `maven` only when it lists
`mirror_conda_npm_maven`).
**`outdated`** means the state is marked `incomplete` (a `mirror-setup` run failed or was killed
part way, [§8](#8-system-setup-mirror-setup)), whatever else it records; or what `mirror-setup`
recorded no longer matches the client's document, which the portal's command would change: another
port; with a mirror section, another container access; when the system tools were set up, another
pypi primary or other extras (in order), or, for a target whose binary supports `hf`, another
Hugging Face source, since the system files name the sources, and likewise, per flag the binary
supports, other conda channels (source and channel, in the order above), another npm source or
another maven source; and, for a target whose binary
supports the flag, other `apt` sources (names and their `base_url`, in profile order, compared as
given), other OCI ports (names and ports, in profile order) or another Docker Hub source. The OCI
ports compared are those of **the static port rule**: within `1024`..`65535`, not the client port,
not an earlier source's; whether a port could be bound is ignored, since the portal's command names
the ports by the same rule and a port that failed to bind could otherwise never become current (the
source's own row shows `mirror.port_unavailable`). An absent recorded list reads as empty. The
state may be of version 1, 2, 3 or 4 ([§8](#8-system-setup-mirror-setup)); anything else is `unknown`.
The status is computed against the current document on every report, for the WSL rows too (from the
setup state of the last pass), so a profile change shows at once. The portal highlights an outdated
target and asks to run its command again.

## 7. WSL distros

A Windows AI server's WSL distros (the ones its `install_wsl_roots` name; a runtime-only distro
gets no mirror configuration or environment) are configured through the install helper
([Storage Servers §20.4](storage-servers.md#204-wsl-install-targets)): `install-helper version`
lists the features `mirror_env`, `mirror_config`, `mirror_env_hf`, `mirror_setup_apt_oci` and
`mirror_conda_npm_maven`, and `install-helper mirror-config` writes the user-level files under the
running user's `$HOME` in the distro, or removes the owned ones
([Agent runtime §3.8](agent-runtime-manager.md#mirror-configuration-in-a-distro)). The entries
use `127.0.0.1` and rely on WSL's mirrored networking. The forwarder runs its own WSL pass every
minute and addresses only distros that `wsl.exe --list --running` shows: **the mirror never
starts the WSL VM**; a stopped distro is configured at the first pass after it starts. Each
helper call is bounded at 30 s. A helper without `mirror_env` and `mirror_config` gives the state
`helper_outdated` and that distro no mirror environment; a helper without `mirror_env_hf` gives
it the pypi names only and its setup row no `hf`/`no-pypi` flags, one without
`mirror_setup_apt_oci` no `apt`/`oci`/`docker` flags, and one without `mirror_conda_npm_maven` no
`conda`/`npm`/`maven` flags, so the portal's command for it has no such
part and its status does not compare one ([§6](#6-client-configuration)).

**`mirror_conda_npm_maven`** covers all three helper-side changes of the package-manager types:
`run-script` accepts every `EnvNames` entry, the `mirror-setup` of the helper's binary takes
`--conda`, `--npm` and `--maven`, and `mirror-config` takes the **per-file header**
`{pip_conf, uv_toml, condarc, npmrc, m2_settings}`: any non-empty subset, each content
marker-owned and at most 64 KiB, a file whose content is absent removed when the agent owns it
(or `{remove:true}` alone, removing all five). Its answer lists the five files in that order. An
older agent's `{pip_conf, uv_toml}` header stays valid on such a helper, which then removes the
three newer files it owns. A helper without the feature gets the Phase 1 to 3 header exactly:
`pip_conf` and `uv_toml` both, or `remove` when the profile has no pypi source; it never receives
`.condarc`, `.npmrc` or `settings.xml`, and its config row still reads `current` when those are
the profile's only files ([§14](#14-limits)). The removal header (`{remove:true}`) is the same for
every helper, but a helper without the feature removes only `pip.conf` and `uv.toml`: after the
helper is **downgraded** below the feature, turning the mirror client off leaves the agent-written
`~/.condarc`, `~/.npmrc` and `~/.m2/settings.xml` in the distro, pointing at a forwarder that no
longer listens, so conda, npm and mvn there fail. Reinstalling a helper with the feature removes
them at its next pass; otherwise delete them by hand in the distro (only files whose first line
is the agent's marker are the agent's).

## 8. System setup (`mirror-setup`)

The agent never writes system files. For the system-wide tools, apt and the Docker daemon the
portal shows, per Linux target the agent reports (`native`, or `wsl:<distro>` with the helper
binary inside the distro), a command to run once:

```
sudo <agent binary> mirror-setup --port 7480 --system-tools --pypi pypi [--pypi-extra pytorch-cu128] [--hf hf] \
  [--conda cf=conda-forge] [--npm npmjs] [--maven maven-central] \
  [--apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/] \
  [--oci dockerhub=7481,ghcr=7482] [--docker dockerhub] [--containers]
sudo <agent binary> mirror-setup --port 7480 --system-tools --no-pypi --hf hf
sudo <agent binary> mirror-setup --port 7480 --system-tools --no-pypi --npm npmjs --maven maven-central
sudo <agent binary> mirror-setup --port 7480 --apt debian=https://deb.debian.org/debian/
```

The binary path comes from the AI server's report (it must be absolute, and is single-quoted
unless it is plainly safe). A list value (`--conda`, `--apt`, `--oci`) is one shell word,
single-quoted the same way only when it holds a character outside the plainly safe set
`[A-Za-z0-9_@%+=:,./-]`; a valid `NAME=CHANNEL` or `NAME=PORT` list never does, and a usual
`NAME=URL` list does not either, so the portal prints them bare (quoting them by hand is
harmless). The portal builds the flags from the profile and the flags the
target's binary supports, in this order:

- the **system tools**: `--system-tools` with `--pypi` and the extras when the profile has a pypi
  source, else `--no-pypi` (only for a binary that supports it: one without would apply its
  `--pypi` default); then, each when the binary supports its flag, `--hf` with the profile's
  Hugging Face primary (else its first Hugging Face source, the forwarder's choice), `--conda`
  with the profile's conda channels as `NAME=CHANNEL` pairs as one value, in the order the
  client configures them ([§6](#6-client-configuration), so a fresh setup reads `current`), and
  `--npm` and `--maven` with the type's primary (else first) source. Without a pypi source and
  without a usable Hugging Face, conda, npm or maven source this part is left out;
- **`--apt`** with every apt source of the profile whose stored config is readable as `NAME=URL`
  (the source's `base_url` as configured, the agent's setup status compares it as given), in
  profile order, as one value (quoted only when it needs it, see above), when the binary supports
  `apt`;
- **`--oci`** with every oci source whose port is usable by the static rule ([§5](#5-the-forwarder):
  the AI server's `oci_base_port` plus the source's offset, within `1024`..`65535`, not the client
  port, not an earlier source's) as `NAME=PORT`, in profile order, when the binary supports `oci`
  and the agent declares `mirror_oci_ports` (without it no source has a port); and **`--docker`**
  with the first of those whose `library_prefix` is `true`, when the binary supports `docker`;
- `--containers` with container access.

A target gets a command only when at least one of the system tools, `--apt` and `--oci` applies.
The answer marks a command that carries `--apt` with **`apt_toggles`**: the portal then offers
two toggles that only append `--exclusive` and `--apt-ignore-valid-until` to the printed command
(not persisted, the second with a warning), and one that carries `--docker` with
**`docker_restart`**, for the restart hint ([§12](#12-rights-and-the-portal)). `mirror-setup` runs
on Linux only, as root only, and never contacts the network.

| Flag | Meaning |
|---|---|
| `--port N` | The forwarder's port (default 7480, `1024`..`65535`) |
| `--system-tools` | Write `/etc/pip.conf` and `/etc/uv/uv.toml` pointing at the forwarder (not with `--no-pypi`), with `--hf` the `/etc/environment` block, and with `--conda`, `--npm` and `--maven` their system files |
| `--pypi NAME` | The primary pypi source (default `pypi`) |
| `--pypi-extra A,B` | Extra pypi sources in order |
| `--no-pypi` | Set up no pypi source: no `pip.conf`, no `uv.toml`; cannot be combined with `--pypi` or `--pypi-extra` |
| `--hf NAME` | The profile's Hugging Face source: with `--system-tools`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET` in `/etc/environment` |
| `--conda NAME=CHANNEL[,NAME=CHANNEL]` | The profile's conda sources and the channel each serves; repeatable, at most 16, names and channels each valid and unique. With `--system-tools`, `/etc/conda/.condarc` (the user file's content, [§6](#6-client-configuration)) |
| `--npm NAME` | The profile's npm source: with `--system-tools`, `/etc/npmrc` (`registry=`) |
| `--maven NAME` | The profile's maven source: with `--system-tools`, `/etc/maven/settings.xml` (one mirror of everything), only where `/etc/maven` is a directory |
| `--apt NAME=URL[,NAME=URL]` | The profile's apt sources and the upstream URL of each (`http` or `https` with a host, no credentials; the messages never show a URL); repeatable, at most 16 sources, names unique. Every host apt entry for a URL gets a mirror twin in `/etc/apt/sources.list.d/op-ai-mirror.sources` |
| `--exclusive` | With `--apt`: disable the matched host entries in place |
| `--apt-ignore-valid-until` | With `--apt`: `Check-Valid-Until: no` on the twins |
| `--oci NAME=PORT[,NAME=PORT]` | The profile's oci sources and the forwarder port of each (`1024`..`65535`, distinct, not `--port`); repeatable, at most 16 sources. Recorded for the setup status; with `--containers`, each port on the `docker0` IPv4 address goes into `insecure-registries` |
| `--docker NAME` | The `--oci` source that is Docker Hub's: `http://127.0.0.1:<its port>` is prepended to `registry-mirrors` in `/etc/docker/daemon.json`; needs `--oci` naming it |
| `--containers` | Record container access (needs `docker0`: "docker0 not found; is Docker installed?"); with `--oci` also its IPv4 address ("docker0 has no IPv4 address; is Docker running?"), and then recorded only when its `insecure-registries` entries were set up (not when `daemon.json` is left unchanged, see below) |
| `--remove` | Undo everything recorded; takes no other flag |

Usage errors exit 2, other failures 1.

**When to run it again.** The system files name the sources, so a change of the profile's conda
channels, npm source or maven source marks a system-tools setup `outdated` for a target whose
binary supports the flag, as a change of its pypi or Hugging Face sources does (and of its apt
sources, OCI ports or Docker Hub source), and the portal asks for the command again
([§6](#6-client-configuration)). This is deliberate: the system files would otherwise point at a
source the profile no longer has
([ADR-143](../09-architecture-decisions.md#adr-143--conda-npm-and-maven-join-the-storage-mirror-npm-packuments-are-rewritten-to-a-sentinel-base-and-absolutized-per-request-maven-artifacts-are-verified-against-their-published-sidecars-conda-packages-against-a-bounded-index-of-the-held-repodata-and-prefill-reads-what-the-tools-resolved)).

**The contract:**

- Every run first restores what the previous run recorded, then applies the new flags (the system
  tools, then apt, then `daemon.json`), so a rerun with other flags never stacks changes. What the
  restore would refuse is checked **before it changes anything**: a recorded `daemon.json` change
  whose file is now unreadable, larger than 1 MiB or no longer a JSON object fails the run with
  every file and the state as they were (the message names the file and says that nothing was
  changed). **A state marked `incomplete`** describes a setup the host does not fully have, and the
  client's setup status reads it as `outdated`, never `current` ([§6](#6-client-configuration)).
  Every state written while a run is under way carries the marker: once the up-front checks pass,
  the restore journals the previous state with it **before its first change**, so a run killed part
  way reads outdated; a restore that fails part way (an I/O error: a full disk, a read-only
  remount) keeps the entries it could not undo in the state, still marked, and applies nothing; and
  every journal write of the apply carries it, as does the final state of an apply that failed.
  Only the final state of a successful apply goes without it. An older agent ignores the field, so
  it needs no new state version.
- The state lives in `/etc/op-ai-mirror/state.json` (mode 0644 in a 0755 directory): port, flags,
  sources (the pypi primary and extras, the Hugging Face source, the `--conda` list, the `--npm`
  and `--maven` sources, the `--apt` list as given with the
  files `--exclusive` edited, the `--oci` list, the `--docker` source), each written file with its
  backup, the `/etc/environment` change, the `daemon.json` change, and the directories it created.
  Each change is journaled in the state **before** it is made, so an interrupted run is undone by
  the next. **The state version** is 4 when the state records a conda, npm or maven source, else
  3 when it records apt, OCI ports, a Docker source or a
  `daemon.json` change, else 2 when it records the `/etc/environment` block, else 1. This agent
  (and the client's setup status) reads all four; an older agent refuses a version it does not
  know ("not a setup state of this agent") instead of restoring only part of it, **`--remove`
  included**: to downgrade below 0.32.2 on a host with a version 4 state, first run
  `mirror-setup --remove` (or a run without `--conda`, `--npm` and `--maven`) with the current
  agent. An agent before
  0.32.1 also refuses a state whose `created_dirs` lists `/etc/docker` ("names a directory
  mirror-setup does not manage"): to downgrade on such a host, first run `mirror-setup --remove`
  with the current agent. A state is validated before anything is restored: a file, backup,
  directory, apt file or Docker entry it names that `mirror-setup` could not have written refuses
  the run. The recorded sources are what the client's setup status compares with the profile
  ([§6](#6-client-configuration)); `--conda`, `--npm` and `--maven` are recorded with or without
  `--system-tools` (as `--hf` is), and their files are written only with it.
- An existing file the operator owns (or a link) is **moved to a backup** in
  `/etc/op-ai-mirror/backup/` (0700) before the managed file is written; while an earlier backup
  is kept, the next one is numbered `.1` to `.99`. A takeover over an earlier takeover leaves the
  older backup unreferenced in that directory.
- Directories it creates (`/etc/uv`, `/etc/conda`, `/etc/apt/sources.list.d`, `/etc/docker`) are made
  world-readable (0755) regardless of the umask, and a parent that other users cannot search is
  reported as a warning naming the tools that cannot read the file then (pip and uv, conda, npm or
  Maven; not for apt, which reads its sources as root). A symlinked `/etc/uv` that
  points to a directory is followed; links are refused only inside `/etc/op-ai-mirror`.
- **The conda, npm and Maven system files** (with `--system-tools`), written in that order as
  managed files with the content of the user-level files ([§6](#6-client-configuration)):
  `/etc/conda/.condarc` (`/etc/conda` created when missing and recorded), `/etc/npmrc` (the
  global `npmrc` of Debian's and Ubuntu's `npm` package; an npm installed elsewhere reads its own
  prefix's file and relies on the user file and `npm_config_registry`, [§14](#14-limits)) and
  `/etc/maven/settings.xml`, **only when `/etc/maven` is a real directory** (a distribution Maven;
  a link there is not followed, and the directory is never created). Without it the run says
  "maven: no /etc/maven (no distribution Maven); settings.xml not written", still records the
  `--maven` source, and the setup is complete for it: the host has no distribution Maven to point
  at. An operator's file at any of the three paths is moved to the backup directory and restored by
  `--remove`, as `/etc/pip.conf` is. When the restore finds the file's directory gone (a purged
  package took `/etc/maven` and the agent's file along), the directory is not recreated: the
  backup stays in the backup directory, the run says where, and the entry counts as restored, so
  `--remove` and later runs complete.
- **`/etc/environment`** (with `--hf` and `--system-tools`) gets a marked block appended, every
  other line kept byte for byte:

  ```
  # BEGIN op-ai-server-agent mirror
  HF_ENDPOINT=http://127.0.0.1:7480/hf
  HF_HUB_DISABLE_XET=1
  # END op-ai-server-agent mirror
  ```

  The file is left untouched, with a warning, when it is a symlink or not a regular file, when
  one marker line of the block is missing, or when a line of the operator's own sets
  `HF_ENDPOINT` or `HF_HUB_DISABLE_XET` (with or without `export`). Otherwise the change is
  journaled first (whether the file was created, whether a final newline had to be added before
  the block), then a copy of the file is made in the backup directory (`environment`, numbered
  when an earlier one is kept), then the file is replaced atomically (a temporary file in `/etc`,
  fsynced and renamed) keeping its mode, owner and group (a new file is 0644, root).
- **apt twins** (with `--apt`). The host entries are read from `/etc/apt/sources.list` and the
  files of `/etc/apt/sources.list.d` that apt reads (a `.list` or `.sources` name of letters,
  digits, `_`, `-`, `:` and `.`, not starting with `.`), in name order, without `mirror-setup`'s
  own file; an unreadable file is skipped with a warning, and a symlinked one is read but never
  edited. Recognised are one-line entries `deb [options] URI suite [components…]` (the options
  `arch=`, `signed-by=` and `trusted=` are read) in `.list` files and `sources.list`, and deb822
  stanzas in `.sources` files whose `Types` names `deb`, whose `Enabled` is not false, whose
  `URIs` are all `http` or `https` and that have `Suites` (a paragraph with a field given twice is
  not recognised). `deb-src` entries, `cdrom:`, `file:` and `mirror+` URIs never match. An entry
  matches an `--apt` source when one of its URIs names the source's URL: the same host (lower
  case, default ports dropped) and path (trailing `/` trimmed), the scheme ignored. Each match,
  in source and file order, gets a twin stanza (identical stanzas once), written as a managed
  file:

  ```
  # Managed by op-ai-server-agent (mirror). Remove this line to take ownership.

  Types: deb
  URIs: http://127.0.0.1:7480/ubuntu/
  Suites: noble noble-updates noble-backports
  Components: main restricted universe multiverse
  Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
  ```

  `Components`, `Signed-By` (verbatim, an inline key included), `Architectures` and `Trusted` are
  copied from the original when it has them (without its architectures apt would fetch indexes
  the original never asked for and fail offline), and `--apt-ignore-valid-until` adds
  `Check-Valid-Until: no`. A source without a matching entry is reported and skipped (it stays in
  the recorded list); without any match no file is written. Originals that apt sees as two
  sources but that share one twin URI (an `http` and an `https` URL of one repository, or a
  default port spelled out) must not differ in `Signed-By` or `Trusted` for a common suite, as
  apt refuses its whole configuration on such a conflict: the later entry is reported and
  skipped (no twin, never disabled). A run that wrote the file ends with
  "apt: run apt-get update".
- **`--exclusive`** disables the matched originals in place: a one-line entry gets the prefix
  `# op-ai-server-agent mirror disabled: `, a deb822 stanza the two lines
  `# op-ai-server-agent mirror: disabled by mirror-setup --exclusive` and `Enabled: no` appended.
  A stanza is left enabled, with a warning, when it has an `Enabled` field of its own, when its
  `Types` also names `deb-src` (the twin carries `deb` only, so disabling it would drop the source
  packages the mirror does not serve), or when one of its URIs is not the URL of any `--apt`
  source (disabling it would also drop a repository the mirror does not serve). Each edited file
  is journaled with its backup name in the state, copied to the backup directory and replaced
  atomically keeping its mode and owner; a file that changed after it was read is left alone (its
  journal entry and copy go again). A state may name only
  `/etc/apt/sources.list` and `/etc/apt/sources.list.d/<name>.list` or `.sources` (a name apt
  reads: letters, digits, `_`, `-`, `:` and `.`, not starting with `.`) as edited files.
  The restore removes exactly those markers, keeping every other line byte for byte, and deletes
  the copy; the copy is kept when no marker was found and the file differs from it. It re-enables
  the originals **before** it removes `op-ai-mirror.sources`, and keeps that file (with its record)
  while any original is still disabled, so a failed re-enable (a full disk, a read-only remount)
  leaves apt with the mirror's entries instead of none.
- **`daemon.json`** (with `--docker`, and with `--containers` and `--oci`): the Docker Hub mirror
  `http://127.0.0.1:<port>` is **prepended** to `registry-mirrors` (the operator's entries stay,
  after it) and `<docker0 address>:<port>` of every `--oci` source appended to
  `insecure-registries`; an entry already there is not added again, and only the strings actually
  added and the keys created are recorded. A missing `/etc/docker` is created (0755, recorded with
  the directories the run created and removed again when empty) when `docker0` shows that Docker is
  installed, since `dockerd` does not need the directory and the setup could otherwise never
  converge; but not when Docker is the snap package (`/snap/docker` exists), which reads
  `/var/snap/docker/current/config/daemon.json`, so a file in `/etc/docker` would make the setup
  read current while Docker ignores it. The file is left untouched, with a warning, when
  `/etc/docker` does not exist and there is no `docker0` ("Docker not installed") or Docker is the
  snap package, when `/etc/docker` is not a directory, or when `daemon.json` is a link, not a
  regular file, unreadable, larger than 1 MiB, not a JSON object, or holds one of the two keys as
  anything but an array of strings; the state then records no `--docker` source and, when
  `--containers` with `--oci` asked for `insecure-registries` entries, no container access, so the
  setup status reads outdated (not current) until a run can configure Docker. Otherwise the change
  is journaled first, then a copy goes to the backup directory, then the file is replaced
  atomically keeping its mode and owner (a new file is 0644), every other key's value kept, with
  the keys sorted and indented by two spaces. A file that changed after it was read (or appeared
  before it was created) is left alone the same way: the record and the copy go again, and the
  state records neither the `--docker` source nor that container access. A rerun that asks for
  exactly the recorded entries while the file still holds them leaves file and record as they are,
  so an operator's reordering of `registry-mirrors` stays and no restart is asked for. A
  `daemon.json` that is no longer a JSON object when the restore comes fails the run before the
  restore changes any file (the apt files, the system files, the `/etc/environment` block and the
  state stay as they are) and keeps the record, so the run after the operator repaired it removes
  the entries. The restore removes exactly the added strings (a key it created and left empty goes,
  and a file it created goes when nothing else is left in it); when the copy holds the same JSON
  object, the copy's bytes come back, the operator's formatting with them, and the copy is kept
  when no added string was found and the file differs from it. **`mirror-setup` never restarts
  Docker:** when a run changed `daemon.json`'s JSON object it prints "docker: restart the Docker
  daemon to use the mirror (for example systemctl restart docker)" (after a removal: "to stop using
  the mirror"); a restart stops the running containers. The `--oci` list itself changes no file
  without `--docker` or `--containers`: other registries are pulled by their rewritten reference
  `127.0.0.1:<port>/<image>`.
- **`--remove` restores** each backup to its path; keeps a file the operator took over (the
  marker line removed), together with its backup; removes a directory only if it created it and
  it is still an empty real directory, never an operator's link or file that replaced it; deletes
  exactly the `/etc/environment` block (and the newline it added when the block was last, and the
  file when it created it and nothing else is left), then the copy, which is kept when no block
  was found and the file differs from it; restores the apt files and `daemon.json` as above; then
  removes the state.

## 9. Prefill

A profile's prefill list holds entries `{type, spec}` (at most 500, 4 KiB per stored spec,
256 KiB in all), each of one of the profile's source types. The spec forms:

| Type | Spec | Rules |
|---|---|---|
| `pypi` | One requirement line, such as `vllm==0.11.0` | Only plain name-based requirements (no URL, path, option or second line) |
| `huggingface` | `{"repo":"<id>","repo_type":"model","revision":"main","include":["*.json","*.safetensors"],"exclude":[]}` | `repo` a repo id ([§3.6](#36-the-huggingface-adapter)); `repo_type` `model` (default) or `dataset`; `revision` default `main`; 1 to 32 `include` and at most 32 `exclude` patterns of 1 to 200 bytes of printable text without a comma (the portal edits each list as one comma-separated field, so a comma would split a pattern; Hugging Face's fnmatch has no brace syntax; the agent accepts a superset) |
| `files` | `{"url":"https://github.com/<owner>/<repo>/releases/download/<tag>/<file>","sha256":"<64 hex>"}` | `url` absolute `https` without userinfo, query or fragment, at most 2048 bytes, naming a file (no empty, `.` or `..` segment, no `?`), and **below the `base_url` of one of the profile's `files` sources**; `sha256` optional, stored lower-case |
| `apt` | One package name, optionally pinned, such as `curl` or `libc6=2.39-0ubuntu8` | `^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$`, at most 200 bytes: no option, release or architecture qualifier, never starting with `-`; fetched with its dependencies from the profile's apt sources |
| `oci` | One image reference `[registry/]name[:tag\|@sha256:<hex>]`, such as `nvcr.io/nvidia/k8s-device-plugin:v0.17.0` | Docker's reference grammar: the first component is the registry when it holds a `.` or `:`, is `localhost` or has an upper-case letter (it is lower-cased); no tag means `latest`; a tag together with a digest, or another digest algorithm, is refused. The registry must be **covered**: `docker.io`, `index.docker.io`, `registry-1.docker.io` or none need a profile `oci` source with `library_prefix` `true`, any other registry one whose `base_url` host equals it (lower case, without `:443`) |
| `npm` | One package with an optional version range, such as `express@^4` or `@types/node@22` | An npm package name ([§3.11](#311-the-npm-adapter)) and optionally `@` and a range of 1 to 128 bytes of `[A-Za-z0-9.*^~<>=\| +_-]` (no URL, path, git or alias spec passes), at most 256 bytes, never starting with `-`; resolved from the profile's npm primary |
| `maven` | One coordinate `groupId:artifactId:version[:packaging[:classifier]]`, such as `org.slf4j:slf4j-api:2.0.13` | groupId, artifactId and classifier of `[A-Za-z0-9_.-]`, the version of `[A-Za-z0-9_.+-]` and **no snapshot** (ending in `SNAPSHOT`, any case), the packaging of `[a-z0-9-]`, none empty; at most 256 bytes, never starting with `-`; resolved with its transitive dependencies from the profile's maven primary |
| `conda` | One match spec without a channel, such as `numpy>=1.26`, `numpy 1.26.*` or `pytorch 2.5.* *cuda*` | A lower-case name (`[a-z0-9_][a-z0-9_.-]{0,127}`), optionally a version part (after spaces, or starting with an operator) and one space-separated build; no `::` channel, bracket selector, path or URL; at most 256 bytes, never starting with `-`; resolved against every conda channel of the profile |

The gateway stores the `huggingface` and `files` specs in canonical form: compact JSON, every key
in the order above (defaults filled in, `exclude` always present, `sha256` only when given), so a
formatted object is accepted; the canonical spec must fit 4 KiB, and a raw spec longer than the
whole list's bound is refused before it is parsed. Keys must be spelled exactly. The rules are
the agent's own, so a spec the agent would refuse is refused when the list is saved
(`400 mirror.config_invalid` naming the entry; an uncovered one as "no files source of the
profile covers the URL", or "no oci source … covers the registry"). A change to a `files` or
`oci` source's config rechecks the profiles holding it, so an entry is never left uncovered. The
`apt`, `oci`, `npm`, `maven` and `conda` specs are stored as given; the gateway re-implements the
agent's rules for the last three (the two modules share no code), so the agent refuses the same
specs before it runs a tool. The portal edits these entries as
fields.

`POST .../profiles/{id}/prefill-runs` starts a run (`409 mirror.prefill_running` while the
profile has an active one, `400 mirror.config_invalid` for an empty list). A change of what the
profile prefills supersedes the active run (`mirror.prefill_superseded`) and, while the list
holds entries, starts a run named after the change: `list_changed` (the entries or their order),
else `target_changed` (the target), else `sources_changed` (the profile's sources, their order or
the primary). A run therefore always resolves the profile as it is: its document is built from
the profile's current target and sources, and any change of them is a new run.

**Resolver choice.** Eligible are storage servers with the storage role that declare
`mirror_serve`, have effective internet, report every entry type (with its tool usable, for a type
that names one: `uv`, `npm`, `mvn` and `micromamba` an absolute path to a regular file,
`apt-get` the same on a Debian-family host only),
serve at least one of the profile's sources and reach the others; the one serving
the most sources wins, then the lowest id. None is `409 mirror.no_resolver` for a manual start; a
run started by a profile change is recorded as failed with that code.

**The run on the resolver.** The agent opens an internal endpoint per run: plain HTTP on
`127.0.0.1:0`, every path below `/r/<32-byte hex token>/<source>/`. Sources it serves itself are
read from its own mirror with origin prefill; the others are proxied to the servers serving them
with its peer key and the client's `Accept`, `Range`, `If-Range`, `If-None-Match`,
`If-Modified-Since` and `X-OP-Mirror-Expect-SHA256`, with the same 30 s failover; a run source no
reachable server serves answers `502 mirror.upstream_failed`. Each answer names its holder in
`X-OP-Mirror-Holder` (empty: the resolver itself). The run document carries each source's
`config`, so the resolver matches a files URL to a source it does not serve itself. Per entry:

- **`pypi`:** one `uv pip compile` against the profile's target, the indexes passed in uv's
  environment (not on the command line) and `--no-python-downloads`; then the wheels of every pin
  that match the target, from the first profile source that lists a matching one.
- **`huggingface`:** from the type's primary source (else its first): the revision document (its
  commit), the recursive listing at that commit page by page (a next page followed only within
  the same listing on the endpoint, at most 1000 pages, never back to a page already read), then
  every listed file that an `include` pattern and no `exclude` pattern matches, each once, in
  listing order. The patterns match as `huggingface_hub`'s `fnmatch` does (`*` also crosses `/`;
  a pattern ending in `/` matches everything below). The entry reports the revision document (for
  a revision without `/`), every listing page read (under the store key of the URL followed) and
  every file stored, and progress after each file; every file is tried, and the entry fails with
  the first failure's code.
- **`files`:** one `GET` below the `files` source whose `base_url` is the longest prefix of the
  URL, with the spec's hash in `X-OP-Mirror-Expect-SHA256`; it reports the decoded path.
- **`apt`:** `apt-get` against the endpoint, on a Debian-family resolver only. The run's first apt
  entry writes a private tree (a 0700 directory below the temporary directory, removed when the
  run ends): an `apt.conf` that `apt-get` reads through `APT_CONFIG` and that points every `Dir::`
  below the tree (so the host's apt configuration, sources, state and lock are never used), names
  the target architecture only, `Acquire::Languages "en"` (the clients' default `Translation-en`),
  no proxy, no retries, `APT::Update::Error-Mode "any"` (an index that fails fails the update) and
  `APT::Cmd::Pattern-Only "true"` (a spec that names no package fails instead of being read as a
  regular expression that downloads every package it matches), as root `APT::Sandbox::User "root"`
  (the sandbox user could not write the tree), and enables the optional index targets a stock
  Ubuntu client requests besides `Packages` and `Translation` (command-not-found's
  `cnf/Commands-<arch>` and AppStream's `dep11/Components-<arch>.yml`, `icons-48x48` and
  `icons-64x64`, as Ubuntu's own packages define them), so an offline client's `apt-get update`
  finds them; a `sources.list` with one
  `deb [trusted=yes arch=<arch>] <endpoint>/r/<token>/<source>/ <suite> <components>` line per
  suite (the target's codename plus each suffix) of every apt source of the run; and an empty dpkg status. The run token is only in
  these files and loopback URLs, never on a command line; `apt-get` gets the environment
  `APT_CONFIG`, a `PATH` of the system directories, `LC_ALL=C` and `HOME` (the tree) only. Then
  one `apt-get -q update` for the run and one `apt-get -q install --download-only -y <spec>` per
  entry, each bounded at 30 min. A failed update fails every apt entry of the run. A tool's
  buffered output is bounded (stdout 16 MiB, a larger one fails the call; the first 64 KiB of
  stderr). The path runs unprivileged: the opt-in test `TestRealAptPrefill` (`OP_TEST_REAL_APT=1`,
  Linux, a non-root user, internet access) drives the system `apt-get` against the real Debian
  archive.
- **`oci`:** from the source the reference selects (Docker Hub's spellings: the first `oci` source
  with `library_prefix` `true`, the name mapped to `library/<name>` when it has one component; any
  other registry: the first source whose base host equals it), the manifest of the tag or digest,
  asked with the manifest media types; for an index, the first entry for the target's
  `oci_platform` (operating system and architecture, and the variant when the target names one;
  attestation entries and `unknown` platforms skipped; none is `mirror.prefill_no_platform`) and
  that manifest by digest; then the image config and every layer blob, each once. Every blob is
  tried, and the entry fails with the first failure's code. It reports each manifest under its
  digest key (`v2/<name>/manifests/sha256:<hex>`, never the tag) and every blob stored.

The three package-manager types run their tool the way pypi runs uv: the tool resolves, and the
agent reads what it resolved. Each type's first entry of a run creates a **private tree**, a fresh
0700 directory below the temporary directory, taken as its real path (a tool that resolves
symbolic links, as npm does for `--prefix`, must see the path the agent uses) and refused when
that path holds `"`, `\`, CR, LF, `<`, `>` or `&` (a tool's configuration names it verbatim);
the tree is removed when the run ends. The tool's settings (registry, channels, mirror), which
carry the run token in the endpoint URL, live only in files of that tree (mode 0600), never on a
command line; the tool gets their paths through arguments or its environment, which is exactly
the list below. A failure of one type's tree fails every entry of that type in the run.

- **`npm`:** from the profile's npm primary (else first) source. The tree holds `npmrc`
  (`registry=<endpoint>/r/<token>/<source>/`) and an empty `npmrc-global`; npm's environment is
  `PATH` (npm's own directory, then `/usr/local/bin:/usr/bin:/bin`), `HOME` (the tree),
  `LC_ALL=C`, `npm_config_userconfig`, `npm_config_globalconfig`, `npm_config_cache` (the tree's
  `cache`) and `npm_config_update_notifier=false`. Each entry gets a project directory `e<index>`
  with a bare `package.json` and runs
  `npm install --package-lock-only --ignore-scripts --no-audit --no-fund --prefix <project> <spec>`
  (no script runs, no audit or funding service is asked) with **the tree as working directory**.
  npm's packument fetches are reported
  from the endpoint's records (below). The agent then reads the `package-lock.json` (at most
  64 MiB; one without a `packages` section, as npm before 7 writes, fails the entry) and takes, in
  sorted key order, every `node_modules/…` entry with a `resolved` URL that is not a link, not
  bundled and installable on the target by npm's `os`/`cpu` rule (`npm_os`, `npm_cpu`, default
  `linux`/`x64`; an empty list or `["any"]` allows all, a `!value` excludes, a plain item must
  name the value). A resolved URL must lie below the npm source on the endpoint (or below the
  fallback base `http://mirror.invalid/<source>/`, which an answer relayed from a peer carries,
  [§3.11](#311-the-npm-adapter)) and name a tarball; a package outside `node_modules` or a tarball
  outside the mirror fails the entry. The agent fetches every such tarball, then the abbreviated
  packument of each package name (an alias's real name), through the endpoint, each once per run,
  and reports each tarball under its key and each packument under the answer's
  `X-OP-Mirror-Key` (the full form when that was served), else its request path. Every fetch is
  tried; the entry fails with the first failure's code. The test
  `TestRealNPMPrefill` runs the real `npm` (skipped without one) through the real endpoint and
  adapter against a local test registry.
- **`conda`:** against every conda source of the run with a valid name and channel, for the
  target checked against the conda descriptor (an invalid target fails the entry with
  `mirror.prefill_resolve_failed`). The tree holds `condarc`: `channels` (each source's channel on
  the endpoint, `<endpoint>/r/<token>/<source>/<channel>`), `pinned_packages: ["python <v>.*"]`
  when the target names a `python_version` (a pin, so an entry without Python does not pull one
  in) and `repodata_use_zst: true` (the plain repodata of large channels is over the metadata
  bound, [§3.13](#313-the-conda-adapter)). Each entry runs
  `micromamba create --dry-run --json --yes --rc-file <tree>/condarc --prefix <tree>/env-<index> --platform <conda_subdir> <spec>`
  (an rc file on the command line replaces every other rc source) with **the tree as working
  directory** and the environment `PATH`
  (`/usr/local/bin:/usr/bin:/bin` only), `HOME` and `MAMBA_ROOT_PREFIX` (in the tree), `LC_ALL=C`,
  `CONDA_PKGS_DIRS` (a fresh package cache per entry, so the dry run's `FETCH` list is
  complete; it and the entry's prefix are removed right after the call, whatever its outcome,
  since libmamba keeps its repodata cache there), `MAMBA_NO_BANNER=1`, **`CONDA_OVERRIDE_CUDA`** always (the target's `conda_cuda`,
  else empty: no `__cuda`, so CPU builds, since the storage server's own GPU must not shape the
  target's solve; a profile that wants CUDA builds sets `conda_cuda`) and `CONDA_OVERRIDE_GLIBC`
  only when the target names `conda_glibc` (else libmamba's own value, the storage server's
  glibc, applies). The dry run's JSON must report `success`; every `FETCH` entry and every `LINK`
  entry carrying a `url`, once per URL, must be a package (`<subdir>/<file>`) of one of the run's
  conda channels on the endpoint, else the entry fails. The repodata and `channeldata.json` the
  tool read are reported from the endpoint's records; the agent then fetches every package through
  the endpoint, each once per run (the adapter verifies it), and reports it under
  `<channel>/<subdir>/<file>`. The opt-in test `TestRealCondaPrefill`
  (`OP_TEST_REAL_MICROMAMBA=1`, `micromamba` on `PATH` or its absolute path in
  `OP_TEST_MICROMAMBA_BIN`, internet access) drives the real `micromamba` against conda-forge, then
  installs the prefilled package with internet access off through a stand-in forwarder with the
  client's `.condarc` ([§6](#6-client-configuration)).
- **`maven`:** from the profile's maven primary (else first) source. The tree holds
  `settings.xml` (the tree's fresh local repository `repo`, no interactive mode, and one mirror
  `op-ai-mirror` of every repository, `mirrorOf *`, at the source on the endpoint, so the
  plugin's own and every POM's repositories go there too, every value XML-escaped). Each entry
  runs
  `mvn -B -q -s <tree>/settings.xml -gs <tree>/settings.xml org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get -Dartifact=<spec> -Dtransitive=true`
  (the same file as user and global settings, so the installation's `conf/settings.xml` is not
  read; the spec's `dependency:go-offline` needs a project) with **the tree as working
  directory** and the environment `PATH` (mvn's own directory, then the system directories),
  `HOME` (the tree), `LC_ALL=C`, `MAVEN_SKIP_RC=true`, `MAVEN_BASEDIR` (the tree), `MAVEN_OPTS`
  `-Duser.home=<tree>` (Java takes `user.home` from the passwd entry, not from `HOME`), an empty
  `MAVEN_ARGS` and the agent's `JAVA_HOME` when it is absolute. So no `.mvn` directory, `pom.xml`,
  `~/.mavenrc` or `~/.m2` of the agent's is read. A tree path holding a blank or a glob character
  (` `, tab, `*`, `?`, `[`) fails the entry, because the launcher expands `MAVEN_OPTS` unquoted. As
  for apt, mvn's fetches are not seen by the runner: after each call the endpoint's new records of
  the source (artifacts, POMs, sidecars, metadata, the dependency plugin's own files included) are
  the entry's artifacts. The opt-in test `TestRealMavenPrefill` (`OP_TEST_REAL_MAVEN=1`, `mvn` on
  `PATH`, internet access) drives the real `mvn` against Maven Central.

**The internal endpoint's records.** The fetches of `apt-get`, `npm`, `micromamba` and `mvn` are
not seen by the runner, so the endpoint records every `GET` it answered `200` with its whole body
(the source, the holder, and the key from the answer's `X-OP-Mirror-Key` when it is 1 to 1024
printable bytes without a `..` segment, else the decoded path below the source), each once, in
request order, at most 20 000 per run (further fetches are not recorded, and the agent warns once
per run). After each tool call, failed calls included, the run reports the new records of the
type's sources (its apt sources, the npm or maven source, the run's conda sources), per source and
holder, and publishes progress; reading the records first waits (at most 10 s) for the endpoint's
requests in flight, so every answer the tool received is in. A run's records, like any reported
artifacts, count against the 512 KiB bound.

Endpoint answers map to entry codes: a `404` with `X-OP-Mirror: miss-offline` is
`mirror.upstream_failed` (not a missing item), another `404` `mirror.prefill_not_found`, a `401`
or `403` `mirror.prefill_access_denied` (a gated or private repository), the endpoint's
`409 mirror.mutable_path` and `502 mirror.integrity_failed` keep their codes, anything else is
`mirror.upstream_failed`. All entry codes: `mirror.prefill_no_wheel`,
`mirror.prefill_resolve_failed`, `mirror.prefill_tool_missing`, `mirror.prefill_type_unsupported`,
`mirror.prefill_spec_invalid`, `mirror.prefill_no_source` (no source of the profile serves the
entry), `mirror.prefill_not_found`, `mirror.prefill_access_denied`, `mirror.prefill_no_match` (no
listed file matches the patterns), `mirror.prefill_host_unsupported` (an apt entry on a resolver
that is not a Debian-family host), `mirror.prefill_no_platform` (an image index without a manifest
for the target platform), `mirror.mutable_path`, `mirror.integrity_failed`,
`mirror.upstream_failed`; a failure of `apt-get`, `npm`, `micromamba` or `mvn`, timeout
included, is `mirror.prefill_resolve_failed`, a tool binary that is not there
`mirror.prefill_tool_missing`. An endpoint answer's code is read from the mirror's error body
`{"code"}` or from an OCI error body's `errors[0].detail.mirror_code`. Messages are fixed texts,
never tool output or upstream text; a failed tool's output is logged at debug only, with the run
token removed (also from the list file names `apt-get` derives from the URL). Bounds: uv and each
call of `apt-get`, `npm`, `micromamba` or `mvn` 30 min (a tool's stdout at most 16 MiB, an npm
lockfile at most 64 MiB), response header 120 s, idle 2 min, a project page or metadata document
at most 64 MiB. A run
fails only when it was cancelled, every entry failed, or it is too large.

**Fills.** The resolver reports the artifacts per source and holder. The gateway then gives
every other storage server serving a profile source a fill: **one holder per fill**, the holder
of the largest group. The filling agent takes each path through the source's adapter from the
holder (with its peer key), else from upstream when it is online. The adapter's own metadata
reads go to the holder too, so a fill checks a `pypi` artifact against the **holder's** project
page (which replaces the local one) and a Hugging Face file against the holder's tree page, and a
`files` file against the holder's `X-OP-Mirror-SHA256`, copying its unverified mark. An apt fill
takes the paths in the order the resolver recorded them, so the release and index files (by-hash
keys) arrive before the pool files, and the filling server's pool lookups read the `Packages`
files the fill already wrote; an OCI fill takes a prefilled image's tag manifest (a meta entry,
so the holder's copy, stored with its digest copy and served with the holder's
`Docker-Content-Digest`), its manifests by digest and its blobs, each digest path verified
against its digest. A path may carry a query (a Hugging Face tree page key): it is split at the
first `?` and sent as the query. A path already stored as **meta** (a revision document, tree
page or tag manifest) is taken from the holder again, so the fill replicates the holder's copy;
without a holder, or when the holder fails, the local copy counts. An entry a sync pass stored
(origin `sync`, [§3.14](#314-sync-between-storage-servers)) counts only once the adapter served
the path: under a metadata path it is no document and is taken like an absent path. Paths the
holder does not have count as the fill's failures, and the next run fills them again.

**States and codes.** A run moves `queued → resolving → filling → done | failed`. Codes:
`mirror.resolver_lost` (the resolver lost eligibility), `mirror.prefill_too_large` (more than
20 000 paths, or more than 512 KiB of encoded artifacts), `mirror.prefill_superseded`,
`mirror.prefill_stalled` (a queued or resolving run without progress for 6 h),
`mirror.prefill_failed`, `mirror.not_found`. A running report counts as progress when its results
or state changed **or its artifact path count grew** (kept in gateway memory per resolving run),
so a long Hugging Face entry, which reports files and not results for hours, does not stall. The
artifact bound limits what one run carries: a Hugging Face path is about 100 bytes encoded, so a
run holds roughly 5 000 Hugging Face files; the agent checks the bound before every progress
report and ends the run with `mirror.prefill_too_large` (without paths) once its artifacts would
exceed it, so a larger repository needs narrower patterns spread over several profiles. A fill
fails on its own with `mirror.prefill_stalled` after 6 h without progress, and with
`mirror.source_unknown` at once when its server loses the storage role or is known to lack
`mirror_serve`. A filling run ends `done` once every fill is done or failed, whatever made its
fills fail and in whatever order: fill failures, stalls included, do not fail the run, so the
outcome never depends on the order in which the reconcile meets its fills. The gateway reconciles
prefill work and cache deletes on mirror config writes, reports, capability changes and
declaration flips, and on the storage sweeper's tick (every 30 s), so stalled work ends within a
tick of its 6 h window even when no agent reports again.
`GET .../prefill-runs` lists the last 20 runs.

## 10. Endpoints and the network path

The gateway builds each AI server's endpoint list per source from the servers serving it,
including the AI server's own listener when it serves the source itself. An endpoint follows
the copy rule ([Storage Servers §16.3](storage-servers.md#163-network-path-and-transport)):
the mesh, else the LAN with TLS, or between loopback addresses; for the AI server's own listener
there is a plaintext `127.0.0.1` fallback only when that listener is plaintext. A TLS LAN
endpoint needs the client's LAN identity in the certificate rules, the same as copies. An
endpoint without a path is left out; a source left with none is sent as `endpoints: []`.
A storage server's `sync_peers` ([§3.14](#314-sync-between-storage-servers)) follow the same rule,
with the syncing server as the client: each peer as that server reaches its listener, a peer
without a path left out (a source may then sync with fewer peers, or none).
A change of a storage server's address or certificate does **not** push the AI servers'
documents; their poll interval bounds the delay, the same gap copies have.

## 11. Documents, reports and budgets

The mirror travels in the existing transfer document
([Storage Servers §8](storage-servers.md#8-the-transfer-document-and-reports),
[API surface §5.4](../reference/api-surface.md#54-the-transfer-document-and-report)). The gateway
lists the feature `storage_mirror`; without it the agent applies no mirror section.

- **`storage.mirror`** to a storage server that declares `mirror_serve` and holds the storage
  role: `internet`, `retention {mode, max_bytes}`, `sources` (name, type, config,
  redirect_hosts, credential_env), `keys` (key_sha256, kind, server_id, sources), `peer_key`,
  and the work: `prefill` (whose route sources also carry each source's decoded `config`, in
  prefill runs only), `fills`, `cache_deletes` (id, source, prefix), `cache_entry_deletes` (id,
  source, key: exact one-entry deletes, only to a server declaring `mirror_cache_list`,
  [§3.5](#35-cache-deletes)) and `cache_lists` (id, source, prefix, after, limit). A flip of
  `mirror_cache_list` pushes the document, like one of `mirror_serve`. For a server that
  declares **`mirror_sync`**, each source also carries **`sync`** (`true` when the source syncs,
  omitted otherwise) and, with sync on, **`sync_peers`**: the endpoints (`{server_id, host, port,
  tls, server_name}`) of the other servers serving it that are known to declare `mirror_sync`, in
  failover order, at most 16 ([§3.14](#314-sync-between-storage-servers)); an older agent's
  document carries neither. A flip of `mirror_sync` pushes the server's own document and
  publishes its dependents' (the AI servers routing to it, the servers with an open fill it holds,
  and every
  other server serving a source it serves with sync on, whose `sync_peers` list it), like one of
  `mirror_serve`; a change of a source's `sync` flag is a mirror write and republishes every
  mirror server's document.
- **`mirror`** to an AI server that declares `mirror_client`: `read_key`, `container_access`,
  `sources` (name, type, primary, endpoints `{server_id, host, port, tls, server_name}`). For an
  agent that also declares `mirror_oci_ports` a route source carries its `port_offset` (an `oci`
  source, below) and the **client config subset** the agent's setup status reads: `base_url` of
  an `apt` source (compared with the recorded `--apt` URL), `library_prefix` of an `oci` source,
  sent only as `"true"` (the Docker Hub source, `--docker`), and `channel` of a `conda` source
  (the channel the user-level `.condarc` and `--conda NAME=CHANNEL` map to it,
  [§6](#6-client-configuration)); no other config value, and none to an
  older agent, whose document stays as before. A source whose stored config cannot be read carries
  none. The `transfer_config` push goes to agents that declare `storage_role`, `storage_target`
  or `mirror_client`, and a flip of `mirror_oci_ports` pushes the document.
- **Report `mirror`**: `prefill` (run state, entry results, artifacts per source and holder),
  `fills` (done, failed counts), `cache_deletes` (entries, bytes; the results of both delete
  arrays, by id), `cache_lists` (per request: its
  state `done` or `failed` with a code, the entries, `next` and `matched`, [§3.8](#38-cache-listings)),
  and `sync` (per pair: `source`, `peer_server_id`, `state` `running`, `done`, `partial` or
  `failed`, `code`, `started_at`, `finished_at` (absent while running, both on the agent's clock),
  `listed`, `pulled`, `pulled_bytes`, `skipped`, `failed`, [§3.14](#314-sync-between-storage-servers)).
  The agent posts its transfer report every second while it is non-empty, so a pair's result is
  carried **only while its pass runs and for 60 s after it ended** (a dropped report is repaired by
  the next), in document order, at most 64; the part is omitted when no pair has one.

**Port offsets and profile rules.** The gateway gives every profile source of a type whose
descriptor sets `own_port` (today `oci`) a **port offset** (`mirror_profile_sources.port_offset`,
migration 135; the profile DTO's `port_offset`): a source keeps its offset across writes of the
profile, wherever it moves in the order, and a new one takes the lowest offset (from 0) no other
source of the profile holds; every other source has none (`-1`). A request cannot set an offset.
A source of a type that no storage server reports right now keeps the offset it had, so ports stay
stable while a storage server is offline. On an AI server a source's port is the agent's
`oci_base_port` plus its offset ([§5](#5-the-forwarder)). A profile holds **at most 16 `apt`,
16 `oci` and 16 `conda` sources** (the `mirror-setup` limits of `--apt`, `--oci` and `--conda`),
at most one `oci` source with `library_prefix` `true` and at most one `conda` source per channel
(a client's `.condarc` maps a channel name to one source); a profile write breaking a rule is
`400 mirror.profile_conflict`. A
source write rechecks the profiles holding it against these rules and the coverage rules of
[§9](#9-prefill), naming the profile in the refusal, and refuses a type change between a type with
`own_port` and one without while a profile holds the source (its offsets, the clients' listeners
and their setup would no longer fit). The profiles' offsets are then assigned again and stored in
a **second write** after the source, the partial-write pattern of the other source writes: when it
fails, the source change stays stored, the documents of the affected servers are still published,
and the error is answered. A port offset is no prefill input: a change of offsets alone starts no
run.

**Budgets.** A document carries at most 64 prefill runs, 256 fills and 64 cache deletes (both
delete arrays together), and at
most 640 KiB of work; the first item always fits. Work already delivered (with progress) goes
first, then the rest, each oldest first. Cache list requests are outside the work budget: at most
two pending per storage server, each a few KiB at most. The agent caps a prefill run's artifacts at
512 KiB (beyond, the run fails `mirror.prefill_too_large` without paths) and the report's prefill
part at 640 KiB **less the encoded size of the cache list results and the sync results** it
carries (at most two list results of up to 64 KiB each, at most 64 sync results of a few hundred
bytes each), deferring what does not fit as a bare `running`, so the mirror part stays within
640 KiB. The gateway drops an over-bound report mirror part on its own (64 runs, 256 fills,
64 deletes, 500 entries and 256 artifact groups per run) and still ingests the jobs. The cache
list results are bounded apart: one over its bounds (more than 200 entries, a key or cursor over
1024 bytes) fails its listing `mirror.bad_response` and the rest of the part stays; more than 2
results drop the list results only ([§3.8](#38-cache-listings)). The sync results are bounded
apart too: more than 64 drop the sync results only, and a result whose peer id or code is over
64 bytes is dropped alone. A frame is 1 MiB: the
rest of a report is assumed to fit in about 380 KiB, which 1024 job rows do well.

**Cache listings on the gateway.** A list request is recorded in gateway memory only, for
2 minutes: a pending request leaves the document when it expires, and an answer stays readable for
2 minutes after it arrived. Per storage server at most 2 requests are pending and 4 answered
listings kept (its oldest leave first); over all servers at most 64 listings and 8 MiB of
agent-supplied entries are held (the oldest answered listings leave first). A result counts only
from the server whose document carried the request and only while it is pending; recording it
takes the request out of the document, which is republished, and the agent's repeats are
ignored. A result outside the wire contract (an unknown state, more entries than asked for, a
malformed cursor, `matched` below the entries listed) fails the listing `mirror.bad_response`; an
unusable entry is left out of the page instead ([§3.8](#38-cache-listings)); a failure keeps the agent's code when it is one of `[a-z0-9_.]`, at most 64
bytes. A request the agent leaves unanswered stays pending until it expires.

**Sync results on the gateway.** The gateway keeps the latest result per (storage server, source,
peer) in memory only, stamped with its own receive time (`received_at`): a result replaces the
earlier one of its pair, and a report that lacks a pair's result never clears it, since the agent
carries a result only while its pass runs and for 60 s after. A result is recorded only when it is
well-formed (a valid source name, a peer id of 1 to 64 printable ASCII bytes without a space, a
known state, a code of at most 64 of `[a-z0-9_.]`, a start time, no negative count); an invalid one
is skipped alone. At most 64 results are kept per server, the oldest received leaving first. A
gateway restart loses them: the storage server's view shows no pass until each pair's next pass
reports (at most about 35 min). The results of a deleted server stay until a restart and are never
shown. Which results the view shows is decided when it is built ([§12](#12-rights-and-the-portal)).

**Aging and emission.** Stalls and delivery stamps count for a server with the storage role that
is not known to lack `mirror_serve`; a document carries the section only when the feature is
declared. The agent's latest `mirror` and `mirror_client` blocks live in gateway memory and win
over the stored copies (`server_transfer_capabilities.mirror_json`, `mirror_client_json`), which
serve after a restart. The gateway checks a setup row's `flags` (at most 16, each 1 to 32 bytes
of `[a-z0-9-]`) and drops a row that breaks them, and the block's container environment (at most
32 `NAME=value` entries, each name matching `^[A-Za-z][A-Za-z0-9_]*$`, so npm's lower-case
`npm_config_registry` passes), dropping the whole environment when one entry breaks them. In the `mirror_client` block it reads
`oci_base_port` and a source row's `port` as `0` outside `0`..`65535`, and keeps a source row's
`code` only as a token of `[a-z0-9_.]` within the token bound (the agent sends
`mirror.port_unavailable`), dropping it otherwise.

**Deleting a server** reads its dependents first, then reconciles prefill work and the policies
and notifies the dependents; it is never refused. Removing the `ai` role is refused
(`409 server.role_in_use`) while a profile is assigned, removing `storage` while the server
serves sources.

## 12. Rights and the portal

| Action | Who |
|---|---|
| Read types, sources, profiles, prefill runs | System scope, or a manager of at least one storage server |
| Write sources (their `sync` flag included) and profiles, a storage server's mirror settings, an AI server's assignment, rotate a key | System scope only (`403 portal.principal_forbidden` otherwise) |
| Start a prefill run | System scope, or a manager of a storage server serving one of the profile's sources |
| Read a storage server's mirror (its sync passes included) | Its viewers and managers (`can_manage` tells which) |
| List a storage server's cache (the cache browser) | Its viewers and managers |
| Delete a storage server's cache (by prefix, or one entry exactly) | Its managers (`403 storage.manage_forbidden` for a viewer) |
| Read an AI server's mirror | Who may view the server |

The read routes show other servers only as far as the caller may view them, the portal's
no-leak rule: for a caller without system scope, a source's `served_by` and a profile's
`assigned_servers` leave out the servers they cannot view, and a prefill run shows such a
resolver, fill server or fill holder with a blank id and name (the fill's progress stays; the
portal labels it "server not visible"). An AI server's mirror blanks a source's
`active_server_id` (the storage server its forwarder last used) when the caller cannot view that
server; the portal then shows `-`. A storage server's sync rows show a peer the caller cannot
view with a blank id and name (the portal labels it "server not visible"), and such rows sort
after the visible ones by values that do not derive from the hidden identity (start time, state,
receive time, counts, code), so neither the name nor the id leaks through the order. A manager of
one storage server thus learns nothing about the rest of the fleet.

**Cache listings over the API.** `POST .../storage-servers/{id}/mirror/cache-listings` with
`{source, prefix, after, limit}` answers `202` with a pending listing; `GET
.../cache-listings/{listing}` answers it (`pending`, then `ready` with the entries, `next` and
`matched`, or `failed` with `error_code`). A request is refused with `400 mirror.config_invalid`
(an invalid source name, a prefix or cursor over 1024 bytes or not printable text, a limit outside
0 to 200, an agent known to lack `mirror_serve` or a server that serves no source),
`409 mirror.cache_list_unsupported` (an agent not known to declare `mirror_cache_list`) or
`429 mirror.cache_list_limit` (two requests of the server pending, or no room among the cached
listings); an unknown or expired listing, or one of another server, is
`404 mirror.cache_list_expired`.

While the mirror is off the portal's mirror routes answer `409 mirror.module_disabled` (and
`409 storage.module_disabled` while storage is off, the master answering first, [Storage Servers
§25](storage-servers.md#25-the-module-switch)), the **Mirror** area, the mirror section of the
storage server page and the mirror action of the AI server row are hidden, and the mirror
cannot be switched off while a prefill run or a cache delete is queued or running
(`409 mirror.module_in_use` on the system-settings write). Neither can be cancelled: wait, or
clear the profile's prefill list, since a list change supersedes the active run and no new run
starts while the list is empty ([§9](#9-prefill)); a prefill run without progress fails after
6 h, and a cache delete ends at the latest 6 h after its last progress
([§3.5](#35-cache-deletes)). The agent-facing routes stay open.

The portal's **Mirror** area is shown in system admin mode only. A profile marks one primary
source per type whose descriptor sets `primary` (the editor offers the flag only there), and its
prefill editor shows structured fields for a `huggingface` entry (repository, type, revision,
include and exclude patterns) and a `files` entry (URL, optional SHA-256), sent as canonical JSON;
the source editor shows a note for a type whose descriptor sets `unverified`. A storage server's
page has a mirror section (settings, usage, the cache browser, prefill for the profiles that
include a source it serves); an AI server's page shows its profile, container access, per-source
state (with each OCI source's port, or the label of `mirror.port_unavailable`), the config and
setup states, the `mirror-setup` commands and the OCI routes.

The phase 3 additions: the profile editor shows the port offset of each source of an `own_port`
type ("port +N, relative to the OCI base port"), and its prefill editor has an `apt` entry (a
package field checked against the gateway's rule) and an `oci` entry (an image reference field,
with the profile's target platform shown, the default taken from the descriptor's `oci_platform`
field). A setup command marked `apt_toggles` gets two checkboxes, "Mirror only (exclusive apt
sources)" (`--exclusive`, with its explanation) and "Ignore Valid-Until"
(`--apt-ignore-valid-until`, with a warning that signed package lists are then accepted after
their validity while the mirror is offline); they only append the flag to the printed command
and are not stored. A command marked `docker_restart` gets the hint to restart Docker when
`mirror-setup` reports that `daemon.json` changed, and that this stops running containers. The
**OCI routes** (`oci_routes`: source, port, registry, Docker Hub flag, in profile order) say, per
OCI source, how to pull through the mirror: for the Docker Hub source the port to pull through or
to set as the daemon's mirror, for any other source the rewritten reference
(`<registry>/<image>` pulled as `127.0.0.1:<port>/<image>`), and "no port available" for a route
with port `0` (an agent that does not declare `mirror_oci_ports`, or an unusable port).

The phase 4 additions: the prefill editor has a `conda` entry ("Package spec", such as
`numpy>=1.26`; the channel comes from the profile), an `npm` entry ("Package", such as
`express@^4` or `@types/node@22`) and a `maven` entry ("Coordinate",
`groupId:artifactId:version[:packaging[:classifier]]`, no `SNAPSHOT`), each checked against the
gateway's rule before it is sent. A conda entry shows the profile's target subdir ("Subdir: …")
when the target carries `conda_subdir`, an npm entry the target platform ("Platform: os/cpu")
only when the target carries both `npm_os` and `npm_cpu`; the portal assumes no default of its
own (the gateway fills the descriptor's defaults into a target). The setup commands carry the
`--conda`, `--npm` and `--maven` flags the gateway builds ([§8](#8-system-setup-mirror-setup));
the portal adds no toggle for them.

The phase 5 additions: the source editor has a **"Sync between storage servers"** checkbox (the
source's `sync` flag) with a help text: the storage servers serving the source pull the files they
lack from each other every 30 minutes, also without internet; both ends need agent 0.33.0; only
files are synced, never package indexes or other metadata, which each server gets itself (offline
only through prefill or an earlier online fetch); a server serves a synced pypi, Hugging Face or
apt file only once it holds the matching metadata itself, other types are served as stored, but
clients still read the index first (for OCI, a pull by tag needs the tag;
[§3.14](#314-sync-between-storage-servers) has the per-type detail); synced files only use room up
to 90 % of the cache limit, always leave 1 GiB free on the disk, and never evict other cache
entries. The sources table's column is "Sync". A storage server's mirror view
(`GET .../storage-servers/{id}/mirror`) carries `sync` on each served-source row,
`agent.sync_declared` (the agent declares `mirror_sync`) and **`sync`**, the server's latest pass
per (source, peer): `source`, `peer_server_id`, `peer_name`, `state`, `code`, `started_at`,
`finished_at` (null while running), `listed`, `pulled`, `pulled_bytes`, `skipped`, `failed` and
`received_at`, the gateway's receive time, so staleness can be judged without trusting the agent's
clock. The rows are built from the in-memory results ([§11](#11-documents-reports-and-budgets)):
only for the sources the server serves with sync on (in the settings' order), and only for the
**current** sync peers of each, the other servers that serve the source, are known to declare
`mirror_sync` and still exist (reachability is left to the agent's own passes); a `running` row
not refreshed for 120 s (twice the report's 60 s linger) is dropped, so a pass whose agent stopped
reporting does not stay running for good, while `done`, `partial` and `failed` rows stay; visible
peers sort by name, then id. When the server serves a source with sync on, its mirror section
shows, under the heading "Sync between storage servers", a **sync table** (source, peer or "server
not visible", state, last pass (the finish time, else the start time), pulled count and bytes,
skipped, failed, the code's label; `mirror.space_exhausted` reads as the 90 % sync headroom reached
and `mirror.unauthorized` as the peer refusing this server's peer key), the note "No sync pass
reported yet" without rows (unless the agent-version note shows), and the note that the agent needs
0.33.0 when it reported but does not declare `mirror_sync`.

**The cache browser** lists one of the sources the server serves, filtered by a key prefix, page
by page (Next, Back), with each entry's key, size, origin, kind and an "unverified" mark, and the
count of matching entries. It requests a listing and polls it every second, at most 30 times,
while it is pending; an expired or failed listing ends the polling with its error. A manager also
gets a delete button per row (an exact delete of that key) and a delete of everything below the
filter prefix, each after a confirmation. Since no route reads a delete's progress, the browser
shows the queued delete and lists the page once more 3 s later; a manual "Show" refreshes it again
(an agent runs a delete in the background but answers a listing at once, so a listing right after
a delete can still show the entry). There is no list of earlier deletes.

## 13. NetBird and the trust model

**NetBird.** While policy management is on, the gateway reconciles one policy per storage server
that serves a source, `op-gw-mirror-<storage server id>`
([Networking §14](networking-mesh.md#14-storage-mirror-policies-op-gw-mirror)): accept, TCP,
unidirectional rules on its listen port, from each AI server whose profile holds a source it
serves (and is not known to lack `mirror_client`), and from every other storage server that
serves a source. There is no linger. Sync uses these storage-to-storage rules unchanged: every
storage server serving a source already has a rule into every other one's listen port, both
directions, so a sync pass needs no rule of its own (pinned by the existing NetBird rule test).

While the mirror is effectively off (storage off, or the `mirror_enabled` switch off) this family
desires no rules, so its managed policies are removed; switching it on restores them through the
same reconcile. A pass that cannot read the switches is skipped rather than guessed
([Storage Servers §25](storage-servers.md#25-the-module-switch)).

**Trust model.** The mirror guarantees completeness and integrity, not trust:

- Every file is checked against the hash its upstream publishes, a file without one is refused,
  signed metadata reaches clients unchanged, and rewritten unsigned pages keep every hash
  (a Hugging Face tree page loses only `xetHash`). What an upstream publishes is trusted as
  published.
- **The stated exception is `files`.** Its upstream publishes no hash: what a `files` source
  fetches on demand is stored and served marked unverified (`X-OP-Mirror-Unverified: 1`), and is
  verified only when a prefill entry names its SHA-256. Only a type whose descriptor sets
  `unverified` reaches that path.
- Reads need a key: a per-AI-server read key or a storage server's peer key, each scoped
  ([§4](#4-keys-and-scopes)). The storage server is not an open proxy
  ([§3.3](#33-the-upstream-fetcher-no-open-proxy)); a wildcard redirect host widens the allowlist
  to the subdomains an administrator names.
- On an AI server **any local process can use the forwarder** on loopback, and with container
  access, any container on the Docker bridges; the forwarder adds the key for them. The read
  key's scope bounds what they can reach.
- A fill trusts the holder's metadata (its project page, its tree page, its stated SHA-256 and
  unverified mark); the holder is a storage server the administrator configured, reached with a
  peer key.
- **A synced file is trusted on the peer's listed SHA-256**, the fill rule extended to sync
  ([§3.14](#314-sync-between-storage-servers)): the pass verifies the bytes against the hash and
  size the peer's index lists while they arrive and copies the listed unverified mark, but checks
  them against no hash an upstream published. A verified synced entry is then served like any
  verified artifact: on a hit **without a later comparison** with the hash the server's own
  metadata publishes (and for an npm tarball, a Maven artifact, a conda package or an OCI object by
  digest without any metadata). **Local wins** bounds it: a peer can add an artifact under a key a
  server does not hold, never replace an entry it holds.
- **Sync exposes the artifact keys and some room to the peers.** A peer key opens the index of
  every source the other server serves with sync on, so storage servers can enumerate each other's
  artifact keys of those sources (only storage servers hold peer keys). A peer that lists more makes
  its peers spend room, up to 90 % of their limit and their 1 GiB disk floor, never more. An
  artifact planted under a key a server reads as metadata is never read as metadata (it costs only
  space, and travels on to further peers as an artifact). An authenticated peer streaming at
  64 KiB/s or more can hold the single sequential sync worker for one artifact's size divided by
  64 KiB/s, delaying the other pairs; a slower one is cut within the pass's bounds.
- An AI server's read key on a sync route is `403 mirror.sync_forbidden` before any source check,
  so it learns nothing about the sources. A peer key whose scope does not cover a source still
  learns whether the source is served there and has sync on (the `404`s come before the scope's
  `403`, the order of `/v1/mirror/`).
- The Hugging Face `X-Error-Message` reaches the client's answer as the hub sent it (bounded to
  256 printable ASCII bytes); it is never logged or reported.
- **apt signatures** are checked by the clients only, against their own keyrings: the mirror
  passes the release files unchanged and binds every other file to them by hash
  ([§3.9](#39-the-apt-adapter)). The resolver's private `apt-get` tree marks every source
  `trusted=yes`, since `apt-get` there only fetches; nothing it fetches is installed, and every
  file is still checked against the release by the adapter. An AI server's twins keep the
  original's `Signed-By`.
- **`--apt-ignore-valid-until`** is the operator's trade-off: with it, an AI server's apt accepts
  a signed release after its `Valid-Until` (`security.debian.org` sets 7 days), so a long offline
  period keeps working, at the cost of apt's protection against a stale or frozen release; the
  portal warns before it adds the flag.
- **The OCI credential** goes to the token realm only, which must be the source's base host or
  its `auth_host` ([§3.10](#310-the-oci-adapter)); an administrator who sets `auth_host` sends the
  credential to that host.
- The OCI listeners ([§5](#5-the-forwarder)) are open to local processes and, with container
  access, to containers on the Docker bridges, like the main port; `--containers` makes the
  Docker daemon treat the `docker0` addresses of the OCI ports as insecure (plain HTTP) registries.
- **npm, conda and Maven signatures** are the clients' to check, as apt's are. The npm adapter
  rewrites only `dist.tarball` in a packument and leaves `dist.integrity`, `dist.shasum` and
  `dist.signatures` unchanged, and serves the registry's `-/npm/v1/keys`, so `npm audit
  signatures` keeps working against the registry's keys ([§3.11](#311-the-npm-adapter)). Maven
  `.asc` signatures are passed through and stored unverified: the mirror checks no PGP signature,
  and Maven itself does not either by default ([§3.12](#312-the-maven-adapter)). conda packages
  carry no signature the mirror could pass on; repodata is served byte for byte, and every package
  is checked against the `sha256` of the held repodata ([§3.13](#313-the-conda-adapter)).
- **SHA-1 where it is all the upstream publishes.** A Maven artifact is checked against its
  `.sha1` sidecar, the one hash Maven Central publishes for every file, and against `.sha256` only
  where no `.sha1` exists (its upstream answers `404` or `410`); an old npm version that lists
  only `shasum` is checked against that SHA-1. SHA-1 is broken for collisions, not for second preimages, so a file that matches the
  hash its upstream published is the file that upstream published; MD5 is never accepted
  ([§3.3](#33-the-upstream-fetcher-no-open-proxy)).
- Prefill lists are administrator input; `uv`, `apt-get`, `npm`, `micromamba` and `mvn` run with
  the storage agent's rights. `npm` runs with `--ignore-scripts`, `micromamba` only dry-runs and
  `mvn` only fetches through the dependency plugin; none of them installs anything, and every file
  they fetch passes the adapter's check.

## 14. Limits

- **npm:** the profile's npm primary is the one registry configured (`registry=`); scoped
  registries (`@scope:registry`) and further npm sources are not written, and a tarball whose URL
  is not below the registry's base is not mirrored (its packument link points at
  `-/op-mirror/not-mirrored`, which answers `404`). `npm audit` and `npm search` are refused
  (the bulk advisory `POST` and any query); `-/npm/v1/keys` and `-/ping` are served. The parse
  cache costs about 200 bytes per indexed version, so its bound of 1 000 000 versions (over at
  most 512 packuments) is about 200 MB of agent memory at its fullest. `/etc/npmrc` is the
  global config of Debian's and Ubuntu's npm package only (an npm installed elsewhere reads its
  own prefix's file, which `mirror-setup` does not write, and relies on the user-level `.npmrc`
  and `npm_config_registry`).
- **Maven:** only the profile's maven primary is configured, as a mirror of every repository
  (`mirrorOf *`); a build that needs another repository needs it as a maven source and its own
  settings. Snapshots (a version ending `SNAPSHOT`, at the version position), directory listings,
  the root `maven-metadata.xml` and `archetype-catalog.xml` are not served; an artifact whose
  artifactId ends in `snapshot` has its artifact-level `maven-metadata.xml` refused too, since the
  path cannot be told from a snapshot version's. Sidecars are kept for good: a sidecar the
  upstream published wrong and later fixed keeps failing its artifact until the entry is evicted
  or removed by a cache delete. `.asc` signatures are passed through unverified.
  `/etc/maven/settings.xml` is written only where a distribution Maven (`/etc/maven`) exists; a
  Maven unpacked by hand reads `<maven home>/conf/settings.xml`, which `mirror-setup` does not
  write (the user-level `~/.m2/settings.xml` covers it).
- **conda:** channel labels (`<channel>/label/<name>`), sharded repodata and `.jlap` patches are
  not served (clients fall back to the whole repodata), and a channel whose repodata names a
  CEP-15 `info.base_url` is not supported (warned once per source); `current_repodata.json` is
  served but never indexed. A plain `repodata.json` over the 256 MiB metadata bound is not
  served (`502`; clients that read `.zst` are not affected), and the package index then takes the
  `.bz2` when it fits. A single repodata with more than 3 000 000 package
  records is indexed as empty, so its packages are not served. An index outlives a refresh of its
  repodata (the rebuild rule, [§3.13](#313-the-conda-adapter)), so a package the channel has since
  removed from its repodata is still served while an index built from an older repodata lists it.
  There is no preset for Anaconda's `defaults` channels (their terms do not allow a one-click
  mirror); an administrator who may use them adds them as a source.
- **Prefill of npm, conda and maven** needs the tool on the storage server
  (`mirror_tool_npm`, `mirror_tool_micromamba`, `mirror_tool_mvn` with a Java runtime) and a
  Unix-style temporary path: a Windows storage server fails these entries
  `mirror.prefill_resolve_failed`, since the private tree's path rules refuse `\`. The internal
  endpoint records at most 20 000 fetches per run; beyond, further fetches are not reported (one
  warning per run), so a larger npm, conda or maven resolve fills only partly. The real-tool
  tests of conda (`TestRealCondaPrefill`) and Maven are opt-in and need internet access, so CI
  does not run them; the npm test runs the real `npm` when one is on `PATH`.
- **Prefill temporary space:** the private trees live in the temporary directory
  (`/tmp` by default, RAM-backed tmpfs on many distributions) and need room there. A conda
  entry's package cache holds libmamba's repodata cache (the decompressed repodata and its
  `.solv`, several hundred MB for conda-forge's `linux-64` and `noarch`) and is removed right
  after the entry, so the peak is one entry's cache, not the sum over the run's entries. The maven tree's local repository
  `repo` keeps a second copy of every artifact the run resolved until the run ends (GBs for large
  coordinates such as Spark or Hadoop), and npm's `cache` keeps the packuments the run read.
- **npm and pypi prefill can reach the internet directly for non-registry dependencies.** The
  top-level spec is registry-only, but a packument fetched through the mirror can declare a
  dependency as a git repository (`github:user/repo`, `git+https://…`) or a tarball URL; with
  `--package-lock-only` npm fetches that dependency's manifest itself (a `git ls-remote` or clone
  with the system `git`, or an HTTPS `GET`), past the mirror and past `mirror_allow_internet`.
  The entry then fails (its lockfile names a package outside the mirror), but the request has been
  made. uv's resolve has the same exposure for a PEP 508 direct-URL dependency.
- **Downgrade below 0.32.2:** an older agent refuses a setup state of version 4, `--remove`
  included; before downgrading, run `mirror-setup --remove` (or rerun it without `--conda`,
  `--npm` and `--maven`) with the 0.32.2 binary ([§8](#8-system-setup-mirror-setup)). A WSL distro
  whose install helper lacks `mirror_conda_npm_maven` gets only pip and uv files; with a profile
  that holds only conda, npm or maven sources its config row can show `current` although no file
  of those tools was written, and a helper downgraded below that feature leaves the agent's
  `.condarc`, `.npmrc` and `settings.xml` in the distro when the mirror client is turned off
  (reinstall the newer helper or delete them by hand, [§7](#7-wsl-distros)).
- **apt:** `deb-src` entries and source packages are not served (only binary `Packages` groups
  are indexed, and a twin is `Types: deb`). Only `Packages`, `Translation` and the optional index
  targets cnf `Commands-<arch>` and dep11 `Components-<arch>`, `icons-48x48` and `icons-64x64` are
  prefilled; other optional targets (`Contents-*`) are fetched on demand only, so an offline
  client that enables them fails its update on them. A by-hash request is served only for a hash
  the suite's held release lists: during a release roll-over a client still on the superseded
  release gets a plain `404` for its by-hash requests until it fetches the new release. A pool
  file listed only in a superseded `Packages` file the store still holds, or a newer `.deb` that
  an older held `Packages` does not list, is a plain `404` with no failover to another storage
  server (failing over would need staleness heuristics). Apt prefill needs a Debian-family storage
  server with `mirror_tool_apt_get`. `ports.ubuntu.com` (Ubuntu's archive for arm64 and other
  architectures) is no preset; an administrator adds it as a source.
- **OCI:** `tags/list`, `_catalog`, referrers and pushes are not served. A registry that
  challenges with `Basic` is not supported. Only Docker Hub is configured through Docker's
  `registry-mirrors` (Docker consults it for Docker Hub alone); every other registry is pulled by
  its rewritten reference `127.0.0.1:<port>/<image>`. containerd's `hosts.toml` and podman's
  `registries.conf` are not written. Docker Hub's anonymous pull limits apply to the storage
  server's address; a `credential_env` raises them.
- **Setup:** a profile holds at most 16 `apt`, 16 `oci` and 16 `conda` sources, one `conda`
  source per channel. `mirror-setup` never restarts
  Docker, and a `daemon.json` that is not a plain JSON object file is not changed.
- **Sync between storage servers** ([§3.14](#314-sync-between-storage-servers)): metadata is
  not synced, so a server serves a synced pypi, Hugging Face or apt file to a client only once it
  holds its own metadata, offline only from a fill or an earlier online refresh, and the forwarder
  fails over meanwhile; npm, Maven and conda artifacts are served as stored, but their clients ask
  for the metadata first (a Maven sidecar is metadata too). An OCI tag manifest is metadata, so only
  digest pulls of a synced image work offline on a server that never fetched the tag. Sync never
  evicts or overwrites, so a store at 90 % of its limit, or a volume with less than 1 GiB free,
  stops it (`mirror.space_exhausted`, `mirror.sync_disk_low`) until room is made. At most 64 pairs
  per agent and 16 peers per source are synced. A pass reads an index snapshot up to a minute old,
  so a key added since is found by a later pass. One worker runs the passes one at a time, so many
  pairs or a slow peer delay the others. The gateway keeps the results in memory only: a gateway
  restart loses them until each pair's next pass, and leaves out a peer whose `mirror_sync`
  declaration it does not know yet until its first telemetry sample, which drops and re-adds the
  pair (a partial pass's cursor is lost and its next pass waits about a minute). Both ends need
  agent 0.33.0: an older storage server is never listed as a peer and is never given a peer.
- No per-AI-server usage view: the read key identifies the AI server to the storage agent, but
  store entries do not record which key fetched them, and the portal shows usage per source and
  storage server only.
- **Hugging Face:** `POST .../paths-info` (`HfFileSystem.info` on an unlisted path, the `datasets`
  library's file system) is not served: the listener, the forwarder and the internal endpoint
  carry `GET` and `HEAD` only. Spaces are not served. A revision with `/` (`refs/pr/1`) works on
  demand, but its revision document is not reported by a prefill run and so not replicated by
  fills. A client that reaches a storage listener without `X-OP-Mirror-Base` (not through the
  forwarder) gets a query-only relative `Link`, which `huggingface_hub` does not follow. A run
  carries roughly 5 000 Hugging Face files ([§9](#9-prefill)).
- **Files:** a URL with a query, or whose path contains `?`, is refused, so a download that
  authenticates or selects through its query (a signed URL) is not supported; nor is a moving
  pointer a source's `mutable_paths` names. A file fetched on demand stays unverified until a
  prefill entry names its hash.
- A WSL distro whose install helper lacks `mirror_env_hf` gets the pypi environment only, also for
  runtime starts in it, and its setup row offers no `--hf`/`--no-pypi`.
- The cache browser lists only the sources the server serves now; the API also lists a leftover
  source. A delete's progress is not readable on its own ([§12](#12-rights-and-the-portal)).
- A source rename is a new source to the caches: the storage servers keep the old name's
  entries (under `keep` they still count against the cap) until a cache delete of the old name.
- Native Windows and macOS programs are not configured: the Windows agent writes no native file
  (its WSL distros are configured), and `mirror-setup` runs on Linux only.
- Query strings on pypi index file links are dropped when a page is rewritten, so an index that
  authenticates its file downloads through link queries (signed URLs) is not supported.
- The PyTorch index roots are HTML with root-relative links that break under the mirror; `pip`
  and `uv` never read an index root, only project pages.

**Known residuals.** An address or certificate change reaches AI servers only at their next
poll ([§10](#10-endpoints-and-the-network-path)). A fill's integrity rests on the holder's
metadata, and one holder serves a fill ([§9](#9-prefill)); a synced file's rests on the peer's
listed hash ([§13](#13-netbird-and-the-trust-model)). The report budget assumes the
non-mirror part of a report stays under about 380 KiB ([§11](#11-documents-reports-and-budgets)).
The key grants are outside the storage document's work budget, so a storage server with a few
thousand mirror clients would outgrow the 1 MiB frame. A cache delete does not stop a fetch
already in flight: an artifact committed after the delete stays until the next delete.

## 15. Error codes

Storage listener and forwarder: `mirror.unauthorized`, `mirror.source_unknown`,
`mirror.source_forbidden`, `mirror.host_not_allowed`, `mirror.integrity_unknown`,
`mirror.integrity_failed`, `mirror.space_exhausted`, `mirror.upstream_failed`, `mirror.io_failed`,
`mirror.method_not_allowed`, `mirror.bad_request` (a malformed Hugging Face or files path or
query; the forwarder's `421` for a foreign `Host`), `mirror.mutable_path` (a files moving
pointer), `mirror.port_unavailable` (a source row of the `mirror_client` block: the source's OCI
port cannot be used or bound, [§5](#5-the-forwarder)). The `oci` adapter answers in the OCI error
format (`UNAUTHORIZED`, `DENIED`, `MANIFEST_UNKNOWN`, `BLOB_UNKNOWN`, `NAME_INVALID`,
`TAG_INVALID`, `DIGEST_INVALID`, `UNSUPPORTED`, `UNKNOWN`), the mirror's code, `mirror.miss_offline`
for a miss offline, in `detail.mirror_code` ([§3.10](#310-the-oci-adapter)). The Hugging Face adapter also passes the hub's own `401`, `403` and `404` with its
`X-Error-Code` and answers `404 EntryNotFound` only for a listing that ended without the file
([§3.6](#36-the-huggingface-adapter)). The `npm`, `maven` and `conda` adapters add **no new
code**: they answer with the codes above (`mirror.bad_request` for a malformed path or any query,
`mirror.integrity_unknown` for a file without a usable published hash, `mirror.integrity_failed`,
`mirror.upstream_failed` for an upstream answer the adapter refuses, `mirror.host_not_allowed`,
`mirror.space_exhausted`, `mirror.io_failed`, and the miss offline as `404` with
`X-OP-Mirror: miss-offline`), and plain `404`s for the paths they do not serve
([§3.11](#311-the-npm-adapter), [§3.12](#312-the-maven-adapter), [§3.13](#313-the-conda-adapter));
their prefill entries use the existing entry codes ([§9](#9-prefill)). Prefill,
fills and deletes: see [§9](#9-prefill) (among them `mirror.prefill_host_unsupported` and
`mirror.prefill_no_platform`) and [§3.5](#35-cache-deletes); cache listings:
`mirror.config_invalid` and `mirror.bad_response` ([§11](#11-documents-reports-and-budgets)).
Sync routes ([§3.1](#31-routes-and-authorization)): `mirror.unauthorized`,
`mirror.sync_forbidden` (`403`, a key that is not a peer key), `mirror.source_unknown`,
`mirror.sync_off` (`404`, the source does not sync on this server), `mirror.source_forbidden`,
`mirror.not_held` (`404`, a blob not held as an artifact), `mirror.bad_request` (`400`, a
malformed `after`, `limit` or `key`), `mirror.io_failed`. Sync pass results
([§3.14](#314-sync-between-storage-servers)): `mirror.peer_unreachable`, `mirror.peer_failed`,
`mirror.space_exhausted`, `mirror.sync_disk_low`, `mirror.integrity_failed`, `mirror.io_failed`,
or the peer's own mirror code.
Module switch: `mirror.module_disabled` (`409`, every mirror portal route while storage is on and
the mirror is off; with storage off the same routes answer `storage.module_disabled`),
`mirror.module_in_use` (`409`, the system-settings write that would switch the effective mirror
off while a prefill run or a cache delete is queued or running; neither can be cancelled, so the
operator waits or clears the profile's prefill list, [§12](#12-rights-and-the-portal)).
Portal API: see [API surface](../reference/api-surface.md#storage-mirror).
