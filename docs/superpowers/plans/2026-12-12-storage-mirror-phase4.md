# Storage Mirror — Phase 4 (conda, npm, maven) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `conda`/`micromamba`, `npm` and `mvn` install offline through the storage mirror, with
every package file verified against the hash its upstream publishes, prefill for all three types
through the real tools, user-level and system-wide client configuration, and the mirror
environment for install scripts and runtime starts.

**Architecture:**
- **Agent core** (`internal/mirror`): `Check` gains `SHA512` and `SHA1` (side hashes fed during
  the download, like the git blob id); `Env.MetaStream` serves a large metadata document from the
  store as a stream instead of a byte slice; `Env.HeldArtifact` serves a stored, verified artifact
  without consulting its metadata.
- **Three adapters**: `internal/mirror/npm` (packuments stored with a sentinel tarball base and
  absolutized per request from `X-OP-Mirror-Base`, full and abbreviated forms under separate
  keys, tarballs verified against `dist.integrity` and `shasum`), `internal/mirror/maven`
  (`maven-metadata.xml` refreshed and checked against its upstream `.sha1`, its sidecars computed
  from the stored copy, artifacts verified against the upstream `.sha1`, else `.sha256`) and
  `internal/mirror/conda` (repodata byte-exact through `MetaStream` with ETag/304, packages
  verified against a bounded in-memory index of the held repodata's `sha256`).
- **AI side**: `.condarc`, `.npmrc` and `~/.m2/settings.xml` (an XML marker line), the
  environment `OP_MIRROR_CONDA_URL`, `OP_MIRROR_NPM_URL`, `OP_MIRROR_MAVEN_URL`,
  `npm_config_registry`; WSL helpers gated by a new helper feature `mirror_conda_npm_maven`;
  `mirror-setup --system-tools --conda/--npm/--maven` writing `/etc/conda/.condarc`,
  `/etc/npmrc` and `/etc/maven/settings.xml` (state version 4).
- **Prefill**: `npm install --package-lock-only`, `micromamba create --dry-run --json` and
  `mvn dependency:get`, each from a private 0700 tree against the internal endpoint; npm and conda
  then fetch the resolved files themselves (the uv pattern), maven reports the endpoint's records
  (the apt pattern).
- **Gateway**: per-type prefill spec checks, the conda profile rule and client config key, the
  setup command's new parts, and three report bounds raised.
- **Portal**: conda, npm and maven prefill editors.

**Tech Stack:** Go 1.26 (`server-agent`, `gateway/backend`), one new agent dependency
`github.com/klauspost/compress` (zstd only; BSD-3-Clause with an MIT xxhash part, pure Go),
React + TypeScript + vitest (`gateway/frontend`), Markdown docs. No migration.

**Spec:** `docs/superpowers/specs/2026-12-10-storage-mirror-design.md` (§8 item 4). Read §5 wherever
conda, npm, Maven, `.condarc`, `.npmrc`, `settings.xml` or the prefill tools appear, §5.9 and §7.
What Phases 1–3 built is `docs/architecture/cross-cutting/storage-mirror.md`, ADR-140, ADR-141 and
ADR-142; read all four before any task. Phase 1–3 rulings stand unless this plan says otherwise
(R4-15).

**Scope:** spec §8 phase 4, one PR (R4-1).

## Global Constraints

- **Repo rules:** English repo text (PRs, issues, commits, docs); no local host names or LAN IPs
  anywhere in repo text; conventional commits with a substantive body (the squash description is
  taken from it); no co-author trailer and no mention of Claude or AI in commits or PRs; never
  commit to `main`; all work on `feat/storage-mirror-phase4`.
- **Agent version:** `agent.Version = "0.32.2"` (bumped once, in Task 1; R4-1). No
  `agent.Features` entry is added, so no `sinceMirrorPhase4` constant. Every
  `Version != "0.32.1"` assertion in `server-agent/internal/agent/features_test.go` moves to
  `0.32.2` in the same commit.
- **ADR:** **ADR-143** (highest on origin/main d1ffc814 is ADR-142). **No migration** (the highest
  stays 135). Both, and 0.32.2, must be rechecked against `origin/main` right before the PR; a
  collision renumbers in this branch (memory: serial roadmap PRs collide).
- **Go, per module** (`server-agent`, `gateway/backend`): `golangci-lint fmt --diff`,
  `golangci-lint run` (gofumpt, gocritic), `go test ./...`, `GOOS=windows go vet ./...`, and
  `go test ./internal/archtest/` after any new package or import (exact edges; new packages need
  allowlist entries). Linux-tagged agent tests (`mirrorsetup` unix tests) run in the local
  `golang:1.26` container with the module cache mounted and `GOPROXY=off`; check `docker info`
  first and never start Docker Desktop (ask the user). The new zstd module must be in the mounted
  module cache before a container run (`go mod download` on the host first).
- **Dependencies:** only `github.com/klauspost/compress` is added (Task 4); run
  `scripts/gen-third-party-notices.sh` in the same task and commit `THIRD-PARTY-NOTICES.md`.
- **Gateway:** after new `portal.API` methods run `go generate ./internal/tracing/...` in
  `gateway/backend`, then `scripts/add-license-headers.sh` (this phase adds none and changes no
  store interface). Gateway tests run with
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable`
  set when a store test is touched (none is planned).
- **Frontend:** `npm run format:check`, `npm run lint`, `npm test`, `npm run build`; no ES2023 lib
  methods (`findLast`, `toSorted`, `toReversed`, …: use loops); every new i18n key in `de` and `en`;
  never `toBeInstanceOf(Blob)`.
- **Complexity:** Sonar cognitive complexity ≤ 15 per function (Go and TS), ≤ 7 parameters.
- **Secrets:** a key, token, credential value or the internal endpoint's run token is never
  logged, never in an error message or report, never on a command line. The run token appears
  only in loopback URLs and in files of the run's private 0700 tree (`npmrc`, `condarc`,
  `settings.xml`, all 0600); tools get paths to those files through arguments or environment.
- **Wire names:** source names `^[a-z0-9][a-z0-9-]{0,31}$`, reserved `v1`, `r`, `files`. The npm
  adapter's own paths start with `-/` (an npm package name never does).
- **Agent messages:** fixed English per code; never a path, URL, tool output or upstream body in a
  message.
- **Verification before the PR:** all of the above, `scripts/check-docs.sh`, and the local Sonar
  gate (`make sonar-scan`, then `make sonar-findings && make sonar-branch-findings`), judged by
  branch-attributed findings.

## Facts observed while planning (anonymous requests and local tool runs, 2026-12-12)

- **npm (`registry.npmjs.org`):**
  - `GET /lodash` with `Accept: application/vnd.npm.install-v1+json` → `200`,
    `Content-Type: application/vnd.npm.install-v1+json`, 69 555 bytes, top-level keys
    `name, dist-tags, versions, modified`; without it → `application/json`, 247 678 bytes. Both
    `cache-control: public, max-age=300`, an `etag`, `vary: accept-encoding, accept`.
  - Full vs abbreviated sizes: `@types/node` 11.2 MB / 2.3 MB, `typescript` 16.1 MB / 8.8 MB,
    `next` 31.7 MB / 25.8 MB (all far below the core's 256 MiB metadata bound).
  - `dist` carries `tarball` (absolute, `https://registry.npmjs.org/<name>/-/<file>.tgz`, scoped
    `https://registry.npmjs.org/@types/node/-/node-26.6.12.tgz`), `integrity` (`sha512-<base64>`),
    `shasum` (40 hex), `signatures` (ECDSA, keyid `SHA256:…`) and `npm-signature`. Old versions
    (`inherits@1.0.0`) carry a backfilled `sha512` integrity and the original `shasum`.
  - Tarballs are served by `registry.npmjs.org` itself: `200`, no redirect,
    `cache-control: public, immutable, max-age=31557600`. Scoped packuments answer the same under
    `@types%2fnode` and `@types/node`. An unknown package → `404 {"error":"Not found"}`.
    `/-/ping` and `/-/npm/v1/keys` → `200`.
  - Platform packages carry `os`/`cpu` (`@esbuild/linux-x64`: `os: [linux]`, `cpu: [x64]`; no
    `libc`); `esbuild` lists 26 `optionalDependencies`.
  - **npm 11.12.1 against a local stub registry with a path prefix (`/npm/`):**
    - `npm install --package-lock-only demo-pkg@1.0.0` requested only the two packuments, each
      with `Accept: application/json`, never a tarball, and wrote each packument's `dist.tarball`
      verbatim as `resolved` (also when it named the unresolvable `http://mirror.invalid/npm/…`).
    - `npm install` (named spec and from `package.json`) requested full packuments
      (`Accept: application/json`); only the update notifier asked for the abbreviated form (of
      `npm`). Tarballs with `Accept: */*`.
    - `POST /npm/-/npm/v1/security/advisories/bulk` answered `405` → npm printed nothing about
      audit and exited 0.
    - `npm ci` from a lockfile whose `resolved` named `https://registry.npmjs.org/…` requested
      `/npm/demo-pkg/-/demo-pkg-1.0.0.tgz` from the configured registry (host replaced, the
      registry's path prefix kept) and **no packument at all**.
  - Debian's npm ships a builtin config with `globalconfig=/etc/npmrc` and `prefix=/usr/local`
    (salsa.debian.org js-team/npm `debian/npmrc`); other installs (NodeSource, nvm) read
    `$PREFIX/etc/npmrc`.
- **conda (`conda.anaconda.org/conda-forge`):**
  - `linux-64/repodata.json` 481 399 011 bytes, `.zst` 62 029 247, `.bz2` 64 460 235,
    `current_repodata.json` 91 257 453; `noarch/repodata.json` 200 720 567, `.zst` 30 277 684;
    `channeldata.json` 24 114 517; `linux-64/repodata_shards.msgpack.zst` 586 596 (sharded
    repodata exists); `repodata.json.jlap` → `404`. All `cache-control: public, max-age=1200`
    with an `etag`. No redirect for any of them, nor for package files (a 29 KB `.conda`, a 9 KB
    `.tar.bz2`, the largest linux-64 package `libnvinfer-11.5.0.63-hd1021b4_0.conda` of
    1 946 214 767 bytes): all `200` from `conda.anaconda.org`.
  - `repodata.json` starts `{"info":{"subdir":"linux-64"},"packages":{…`; keys `info, packages,
    packages.conda, removed, repodata_version` (version 1); **no `base_url`, no absolute URL**.
    Package records carry `sha256` (64 hex), `md5`, `size`. Counted `"sha256":` records:
    linux-64 833 749, noarch 402 567 (116 757 `.tar.bz2` + 285 810 `.conda` in noarch).
  - `repo.anaconda.com/pkgs/main/linux-64/repodata.json.zst` and `conda.anaconda.org/main/…`
    both `206` of 15 189 749 bytes; `conda.anaconda.org/pytorch/linux-64/repodata.json` 1 374 719.
  - conda checks `repodata.json.zst` by default since 24.1.0 (`repodata_use_zst: true`) and falls
    back to `repodata.json` on most 4xx since 24.1.1; micromamba (mamba 1.2+) supports zst.
  - micromamba reads system rc files `/etc/conda/.condarc`, `/etc/conda/condarc`,
    `/etc/conda/condarc.d/`, `/etc/conda/.mambarc` (and `/var/lib/conda/…`), then root prefix,
    user (`~/.condarc`, `~/.mambarc`), target prefix, `$CONDARC`/`$MAMBARC`; rc files passed on
    the command line replace all other rc sources (mamba docs).
  - `micromamba create --dry-run --json` reports `actions.FETCH[]` with `url`, `fn`, `sha256`,
    `md5`; packages already in the package cache appear only under `LINK` (full fields only from
    mamba 2.6). A fresh `CONDA_PKGS_DIRS` makes `FETCH` complete.
- **Maven Central (`repo.maven.apache.org/maven2`):**
  - `org/slf4j/slf4j-api/2.0.16/slf4j-api-2.0.16.jar` `200` (69 435 bytes, no redirect); `.sha1`
    `200` (40 bytes, bare hex), `.md5` `200`, `.asc` `200` (317 bytes); `.sha256` and `.sha512`
    **`404`** (also for `junit/junit/4.12`). `org/slf4j/slf4j-api/maven-metadata.xml` `200`
    `text/xml` with `.sha1` and `.sha256` `200`. A version directory `…/2.0.16/` answers an HTML
    listing; `archetype-catalog.xml` is 18.7 MB. Served through Cloudflare with an `etag`.
  - Debian's `maven` package ships `/etc/maven/settings.xml` (and `m2.conf`, `toolchains.xml`);
    `/usr/share/maven/conf` is its only entry under that directory (the conf link).
- **Local tools on the planning host:** npm 11.12.1, Maven 3.9.10 (Java 17), conda; no micromamba.

## Rulings made while planning (R4-1..R4-15; copy into the ledger)

- **R4-1 Scope and version.** As given: conda, npm and maven adapters with integrity, prefill for
  all three, user-level and system-wide client config, the environment, gateway, portal, docs +
  ADR-143. **Version 0.32.2, not 0.33.0:** AGENTS.md makes the bump MINOR only when
  `agent.Features` gains a flag, and nothing here needs one: the gateway learns the new types from
  the descriptors, the prefill tools from `tools`, and the setup parts from the setup row's
  `flags`; an older agent never sees anything it cannot handle (a resolver needs the entry type's
  tool; a client ignores route sources of unknown types). The bump paragraph says so.
- **R4-2 Core.** `Check` gains `SHA512` and `SHA1` (lower hex, upper accepted), verified while the
  bytes arrive (the git-blob-id pattern) and by rehashing an unverified hit; every hash set must
  match. `Env.MetaStream` is `Meta` without a transform whose answer is a `Stream` of the stored
  blob, so a 62 MB repodata is never copied into memory per request (the refresh itself stays
  bounded by the 256 MiB metadata rule). `Env.HeldArtifact` opens a stored, verified artifact
  without a `Check`: an immutable file once verified is served whatever its metadata's state
  (npm `ci` from a lockfile asks for tarballs without packuments, observed).
- **R4-3 npm serve routes.** Two packument keys: the full form under `<name>`, the abbreviated
  form under `-/op-mirror/corgi/<name>` (a requestable path, so fills and records work; the answer
  names it in `X-OP-Mirror-Key`). A client whose `Accept` names
  `application/vnd.npm.install-v1+json` gets the abbreviated form; any other the full form (npm 11
  asks for full packuments, observed). An abbreviated request that cannot be fetched while the
  full form is held gets the full form (npm accepts `application/json`). TTL 5 min (upstream
  `max-age=300`).
- **R4-4 npm tarball rewrite.** The fetch transform rewrites every `versions.*.dist.tarball` below
  the source's base URL to the stored form `"\u0000op-mirror\u0000/<name>/-/<file>.tgz"` (a JSON
  string; a tarball not below the base, or not of that shape, gets
  `"\u0000op-mirror\u0000/-/op-mirror/not-mirrored"`); every other byte of meaning is kept
  (`integrity`, `shasum`, `signatures`). At serve time the bytes `"\u0000op-mirror\u0000/` become
  `"<base>` where base is the request's valid `X-OP-Mirror-Base`, else
  `http://mirror.invalid/<source>/` (an RFC 2606 name that never resolves; only a prefill run that
  reaches the source through a peer sees it, and that run maps it back, R4-10). An upstream body
  that already contains `\u0000op-mirror` is refused (`502 mirror.upstream_failed`, not stored).
  Tarballs keep the registry layout `<name>/-/<file>.tgz`, which is exactly what npm's
  `replace-registry-host` produces from a lockfile naming `registry.npmjs.org` (observed).
- **R4-5 npm integrity.** A tarball is verified against every hash of `dist.integrity` (SRI
  tokens `sha512-`, `sha256-`, `sha1-`; base64 → hex; others ignored) and `dist.shasum` (sha1);
  an `integrity` sha1 that disagrees with `shasum` makes the version unusable
  (`mirror.integrity_unknown`); a version with none is refused the same way. `/-/npm/v1/keys` is
  served (TTL 1 h) so `npm audit signatures` still verifies the unchanged `dist.signatures`.
  Audit and search endpoints are not served: the forwarder already answers `POST` with `405`,
  which npm ignores (observed); `GET -/v1/search` and every other `-/…` path is a plain `404`.
- **R4-6 maven routes and integrity.** Artifacts are verified against the upstream `.sha1` (Central
  publishes it for every artifact; `.sha256`/`.sha512` are rare, observed even for a 2024
  release), else `.sha256`; MD5 is never a check; neither published → `mirror.integrity_unknown`,
  nothing stored. Artifact sidecars (`.sha1`, `.sha256`, `.sha512`, `.md5`, `.asc`) are metadata
  with an unlimited TTL (immutable on Central), shape-checked before they are stored.
  `maven-metadata.xml` is metadata with TTL 10 min, checked against its upstream `.sha1` when one
  is published (a mismatch keeps the last good copy); its own sidecars are **computed from the
  stored copy** at serve time, so a client's checksum check always matches the copy it got.
  Snapshots are not served (Central has none): any path with a `-SNAPSHOT` segment is a plain
  `404` without an upstream request. Directory listings and `archetype-catalog.xml` are not
  served.
- **R4-7 conda routes.** A source serves its channel **below its channel name**:
  `/<source>/<channel>/<subdir>/<file>` and `/<source>/<channel>/channeldata.json`, the channel
  segment checked against the source's `channel` config and stripped for the upstream request
  (`<base_url><subdir>/<file>`). That lets `.condarc`'s `custom_channels` map a channel name to
  the forwarder even when the source is named otherwise (conda builds `<value>/<name>`). Repodata
  (`repodata.json`, `.zst`, `.bz2`, `current_repodata.json`) and `channeldata.json` pass
  byte-exact through `MetaStream` (TTL 20 min, `channeldata` 1 h), answered with
  `Cache-Control: public, max-age=1200` and `ETag: "<entry sha256>"`, and `304` for a matching
  `If-None-Match`. **No repodata rewrite:** conda-forge's repodata carries no URL (observed); a
  channel whose repodata names a CEP-15 `info.base_url` is unsupported (§14 limit, warned once per
  source when the index sees one). A plain `repodata.json` over the 256 MiB metadata bound
  (conda-forge linux-64 and noarch, observed) is `502 mirror.upstream_failed`: clients take the
  `.zst` (conda ≥ 24.1, micromamba). Sharded repodata (`repodata_shards.msgpack.zst`,
  `shards/…`), `.jlap` and labels (`<channel>/label/…`) are plain `404`, so clients fall back to
  the whole repodata.
- **R4-8 conda package index.** A package file is verified against the `sha256` of the held
  repodata, through an in-memory index per (source, subdir): sorted pairs (FNV-1a 64 of the file
  name, sha256), 40 bytes per package (≈ 50 MB for conda-forge linux-64 + noarch), built by a
  streaming parse of the held variant (`.zst`, else plain, else `.bz2`; never
  `current_repodata.json`) once per held entry SHA-256, with a single flight. An index stays usable
  after a repodata refresh (a file name's hash never changes); a file it does not list rebuilds it
  only when the held repodata's SHA-256 differs from the one it was built from, and refreshes a
  held repodata older than its TTL once while online. Two names with the same 64-bit hash and
  different sums are dropped (fail closed: "not listed"). At most **3 000 000 entries** over all
  conda indexes, least recently used index first out. MD5 is not checked (R4-6's rule).
- **R4-9 Client config.** `.condarc`: `channels` = the profile's conda channels (profile order),
  `channel_alias` = the forwarder root (an unknown `-c name` then asks the forwarder, which
  answers `404 mirror.source_unknown`, and never leaves the host), `custom_channels` = channel →
  `http://127.0.0.1:<port>/<source>`, `default_channels` = every conda source's forwarder URL (so
  `defaults` never reaches `repo.anaconda.com`, whose terms forbid a one-click preset). `.npmrc`:
  `registry` = the primary npm source. `settings.xml`: one `<mirror>` (`mirrorOf *`) for the
  primary maven source. **npm and maven use the primary source only** (one registry, one
  `mirrorOf *`); scoped registries and per-repository mirrors are §14 limits. `settings.xml` starts
  with an XML comment marker (`MarkerXML`): a `#` line is no XML. Either marker makes a file the
  agent's own.
- **R4-10 Prefill tools.** As the spec names them, refined to the uv pattern where the tool can
  report what it resolved: **npm** `install --package-lock-only` in a private project, then the
  agent fetches every lockfile tarball the target can install (the `os`/`cpu` rule) plus each
  package's abbreviated packument through the endpoint; **conda** `micromamba create --dry-run
  --json` with a fresh package cache, then the agent fetches every `FETCH` (and `LINK` with a
  `url`) package; **maven** `mvn dependency:get` (the spec's `go-offline` needs a project) with
  the endpoint's records as the entry's artifacts (the apt pattern). The tools' settings
  (registry, channels, mirror) live in files of the run's tree, never on a command line.
- **R4-11 Targets.** conda: `conda_subdir` (`linux-64` default, `linux-aarch64`, `linux-ppc64le`),
  `python_version` (the **same name and pattern as pypi's**, optional for conda: one Python
  version per profile; for conda it is a pin, `pinned_packages: ["python <v>.*"]`, so an entry
  without Python does not pull one in), `conda_cuda`, `conda_glibc` (optional, passed as
  `CONDA_OVERRIDE_CUDA`/`CONDA_OVERRIDE_GLIBC`). npm: `npm_os` (`linux` default, `darwin`,
  `win32`), `npm_cpu` (`x64` default, `arm64`). maven: none. Named apart from pypi's `platform`
  and oci's `oci_platform` (R3-9).
- **R4-12 WSL helper feature.** One new helper feature, `mirror_conda_npm_maven`, covers all three
  helper-side changes: `run-script` accepts the new environment names, `mirror-config` takes the
  three new files per file (absent content = remove the owned file), and the helper's
  `mirror-setup` has the `conda`, `npm`, `maven` flags. A helper without it keeps the Phase 1–3
  behaviour exactly (pip/uv header, `EnvNamesHF` or `EnvNamesV1`, no new flags compared).
- **R4-13 mirror-setup.** `--conda NAME=CHANNEL[,…]` (≤ 16), `--npm NAME`, `--maven NAME`, each
  recorded with or without `--system-tools` (the `--hf` rule) and written only with it:
  `/etc/conda/.condarc` (`/etc/conda` created and tracked), `/etc/npmrc` (read by Debian's npm,
  observed; other installs rely on the user files and `npm_config_registry`, §14), and
  `/etc/maven/settings.xml` only when `/etc/maven` is a directory (Debian/Ubuntu's Maven, observed);
  otherwise a message and the name is still recorded (the host has no distribution Maven to point;
  the setup is complete for it). An operator's file there is moved to the backup directory and
  restored by `--remove`, as `/etc/pip.conf`. State version 4 when any of the three is recorded;
  readers accept 1..4.
- **R4-14 Gateway.** As given, **refined:** `npm_config_registry` is lower-case, so the gateway's
  container-env name rule widens to `^[A-Za-z][A-Za-z0-9_]*$`; the container environment grows to
  17 entries, so its bound goes from 16 to 32; the setup row's flags reach exactly 8 (`hf`,
  `no-pypi`, `apt`, `oci`, `docker`, `conda`, `npm`, `maven`), so that bound goes from 8 to 16.
  The conda `channel` travels in the client config subset (`mirrorClientConfigKeys`), behind the
  existing `mirror_oci_ports` gate of that subset (every agent since 0.32.0 declares it with
  `mirror_client`; no new gate).
- **R4-15** Everything Phases 1–3 decided stays; related minor findings are fixed in the same
  change.

## Review Focus

1. **`npm ci` from a lockfile on a cold or offline storage server.** npm asks only for
   `<source>/<name>/-/<file>.tgz` (observed). Expected: online, the mirror fetches the full
   packument first, verifies the tarball against its integrity and serves it; offline with the
   tarball held → served from the store without any packument; offline without it → `404` with
   `X-OP-Mirror: miss-offline`. → Task 2 `TestTarballWithoutPackument`.
2. **A packument whose tarball URL leaves the base** (another host, a path outside the base path,
   a file name with `..` or `%2f`, a non-`.tgz` file) **or whose text contains the sentinel.**
   Expected: that version's tarball becomes `<base>-/op-mirror/not-mirrored`, answered `404`
   without an upstream request; every `integrity`, `shasum` and `signatures` value byte-equal to
   upstream; a body with `\u0000op-mirror` → `502`, nothing stored. → Task 2
   `TestPackumentTarballRewriteEdges`.
3. **A conda client asks for a package the held repodata does not list** (its repodata came from
   another storage server, or upstream published since), and the same unknown name again.
   Expected: a held repodata older than 20 min is refreshed once while online and the index
   rebuilt once for the new SHA-256; the package then served or `404` "not listed"; the repeated
   name against the same repodata makes no rebuild and no upstream request. → Task 4
   `TestCondaPackageNewerThanHeldRepodata`, `TestCondaUnknownFilenameNoRebuild`.
4. **Maven sidecars in the forms Central and other repositories publish** (`.sha1` absent with
   `.sha256` present; `<hex>  <filename>`; upper-case hex; a `200` HTML page; both absent).
   Expected: the `.sha256` used; the trailing file name tolerated; upper case accepted; the HTML
   page → `502 mirror.upstream_failed`, nothing stored; both absent → `mirror.integrity_unknown`,
   nothing stored. → Task 3 `TestMavenSidecarForms`.
5. **A WSL distro whose helper predates `mirror_conda_npm_maven`, with a profile of only npm and
   conda sources.** Expected: the helper gets the old `{"remove":true}` header (no pip/uv
   content), the `EnvNamesHF` subset (no npm/conda names), a setup row without the new flags, and
   its status compares none of them. → Task 6 `TestWSLOldHelperGetsOldShape`.

---

## Phase A — Agent (`server-agent`)

### Task 1: Core: SHA-512/SHA-1 checks, streamed metadata, held artifacts, version

**Files:**
- Modify: `server-agent/internal/mirror/{integrity.go,cache.go,mirror.go}`, `integrity_test.go`, `cache_test.go`
- Modify: `server-agent/internal/agent/agent.go` (version block), `server-agent/internal/agent/features_test.go`

**Interfaces:**
- Consumes: `Check` (integrity.go:28), `Cache.lead`/`commitFlight`/`copyBody` (cache.go:449-605), `verifyHeld`/`matchGitBlob` (integrity.go:44-74), `Cache.meta`/`storedMeta`/`refreshMeta` (cache.go:664-890), `newBlobStream` (cache.go:976), `Cache.held` (cache.go:799).
- Produces:
  ```go
  // mirror
  type Check struct {
      SHA256, GitBlobSHA1 string
      SHA512, SHA1        string // lower hex (upper accepted); verified while the bytes arrive
      Size, MaxSize       int64
  }
  // MetaStream is Meta without a transform whose answer is a stream of the stored blob: the
  // fresh path opens the blob without reading it; a refresh (single flight, If-None-Match from
  // the stored etag, stale copy on failure, ErrMissOffline on a miss offline) commits as Meta
  // does and each waiter then opens the committed blob. The caller closes the stream.
  func (e Env) MetaStream(ctx context.Context, key, upstreamURL string, h http.Header, ttl time.Duration) (Stream, error)
  // HeldArtifact opens the stored KindArtifact entry of key when it is verified (not
  // unverified), touching it for retention and recording the env's origin as a hit does; false
  // otherwise (nothing stored, a meta entry, an unverified entry). Every cache, peer caches too.
  func (e Env) HeldArtifact(key string) (Stream, bool)
  ```
- Rules:
  - `Check.valid()`: at least one of `SHA256`, `GitBlobSHA1`, `SHA512`, `SHA1`; a set
    `SHA512` must be 128 hex, `SHA1` 40 hex (else `valid()` is false → `ErrIntegrityUnknown`).
  - The download feeds one hasher per set side hash (git blob id, SHA-512, SHA-1) in `copyBody`;
    `commitFlight` aborts with `store.ErrIntegrity` when any differs. Replace the single
    `gitHash` field by a slice of `{h hash.Hash; want string}` built in `lead`.
  - `verifyHeld` with `SHA256` empty rehashes the blob for every set side hash in one pass (the
    `matchGitBlob` pattern) and marks the entry verified only when all match.
  - `sameCheck` compares all six fields.
  - `MetaStream` adds a `stream bool` to `metaRequest`: the fresh test reads `c.st.Lookup` only,
    the held body is read solely when a refresh needs it (a `304` re-stores it). Not for
    adapters with a transform.
  - Agent version 0.32.2 with the bump paragraph "0.32.1 -> 0.32.2 is the single bump for the
    storage mirror's fourth phase (the conda, npm and maven source types; the settings
    mirror_tool_npm, mirror_tool_mvn and mirror_tool_micromamba; the client files .condarc,
    .npmrc and settings.xml and the environment for them; the mirror-setup flags conda, npm and
    maven). PATCH: agent.Features gains no entry; the gateway negotiates the new types by their
    descriptors, the tools by the tools block and the setup parts by the setup row's flags."

- [ ] **Step 1: Write the failing tests:**
  - `integrity_test.go` / `cache_test.go`:
    - `TestCheckSHA512AndSHA1`: body `"tarball"`, `Check{SHA512: <hex>, SHA1: <hex>}` → stored,
      verified; a wrong `SHA512` → `store.ErrIntegrity`, nothing stored; a wrong `SHA1` with a
      right `SHA512` → the same; `Check{SHA1: "xyz"}` → `ErrIntegrityUnknown`, 0 requests.
    - `TestCheckSideHashOnUnverifiedHit`: an unverified entry (via a files-type source) then a
      checked call with only `SHA512` → equal marks it verified; different →
      `ErrUnverifiedMismatch`.
    - `TestMetaStreamFreshNoRead`: a stored 8 MiB document within TTL → `MetaStream` returns a
      stream of size 8 MiB, 0 upstream requests, and the store's blob was opened, not read
      (a test hook counting `storedMeta` calls stays 0).
    - `TestMetaStreamRefreshAndStale`: stale copy, upstream `200` new body → the stream yields the
      new body; upstream `304` → the old body, `FetchedAt` renewed; upstream `500` → the old body;
      nothing stored and internet off → `ErrMissOffline`.
    - `TestHeldArtifact`: a verified artifact → stream with its bytes, `LastAccess` moved; a meta
      entry, an unverified entry and a missing key → false.
  - `features_test.go`: every `Version != "0.32.1"` becomes `"0.32.2"`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/mirror/ ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/agent/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror core checks SHA-512 and SHA-1, streams large metadata and serves held artifacts`.

### Task 2: npm adapter (`internal/mirror/npm`)

**Files:**
- Create: `server-agent/internal/mirror/npm/{npm.go,routes.go,packument.go,integrity.go,npm_test.go,packument_test.go,integrity_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`internal/mirror/npm: {internal/mirror, internal/mirror/store, internal/sample}`), `server-agent/mirror_wiring.go` (adapter list)

**Interfaces:**
- Consumes: Task 1 (`Check.SHA512/SHA1`, `Env.HeldArtifact`), `Env.Meta` (mirror.go:122), `mirror.ValidBase` (mirror.go:177), `HeaderBase`, `HeaderKey`, `Cache.ArtifactChecked`, `mirror.ServeStream`, `mirror.WriteError`.
- Produces:
  ```go
  func New() mirror.Adapter
  const (
      BaseURLField = "base_url"; TargetOS = "npm_os"; TargetCPU = "npm_cpu"
      CorgiPrefix = "-/op-mirror/corgi/"           // key/path prefix of an abbreviated packument
      NotMirroredPath = "-/op-mirror/not-mirrored" // where an off-base tarball points
      FallbackHost = "mirror.invalid"              // the base host without a valid X-OP-Mirror-Base
      AcceptCorgi = "application/vnd.npm.install-v1+json"
  )
  func ValidName(name string) bool  // (@<scope>/)?<name>: [A-Za-z0-9._~-], not starting with . or _, ≤ 214 bytes, scope likewise
  func ValidSpec(spec string) bool  // <name>(@<range>)?, range [A-Za-z0-9.*^~<>=| +_-]{1,128}, no ':' or '/', ≤ 256 bytes
  func TarballPath(name, file string) string // "<name>/-/<file>"
  func ParseIntegrity(integrity, shasum string) (mirror.Check, bool) // false: no usable hash or sha1 disagreement
  ```
- `Type()`: `{Type:"npm", AdapterVersion:1, Tool:"npm", Primary:true,
  ConfigFields:[{base_url, url, required}],
  TargetFields:[{npm_os, enum, Enum:[linux darwin win32], Default:"linux"}, {npm_cpu, enum, Enum:[x64 arm64], Default:"x64"}],
  Presets:[{Name:"npmjs", Config:{base_url:"https://registry.npmjs.org/"}, RedirectHosts:[]}]}`.
- Routes below `/<source>/` (GET and HEAD, others `405` with `Allow: GET, HEAD`; the decoded
  path, `%2f` included, split on `/`; a segment outside `[A-Za-z0-9@._~+-]`, `.`/`..`, a query or
  a path over 512 bytes → `400 mirror.bad_request`):

  | Route | Behaviour |
  |---|---|
  | `-/ping` | `200` `{}` locally, no upstream request |
  | `-/npm/v1/keys` | `Meta` key = path, TTL 1 h, stored as fetched, `application/json` |
  | `-/op-mirror/corgi/<name>` | The abbreviated packument of `<name>` (below), whatever the `Accept` |
  | any other `-/…` (search, `not-mirrored`, dist-tags) | plain `404`, no upstream request |
  | `<name>` (`ValidName`) | `Accept` contains `AcceptCorgi` → the abbreviated form, else the full form. `Meta` key `CorgiPrefix+<name>` / `<name>`, upstream `<base_url><name>` (a scoped name sent as `@scope%2fname`), upstream `Accept` `application/vnd.npm.install-v1+json` / `application/json`, TTL 5 min, transform `rewriteTarballs`. Answer: the stored body absolutized (`absolutize`), `Content-Type` `application/vnd.npm.install-v1+json` / `application/json`, `Cache-Control: public, max-age=300`, `Vary: Accept`, `X-OP-Mirror-Key: <key>` on the abbreviated form. An abbreviated fetch failing (`ErrMissOffline` or upstream) while the full form is held → the full form. Upstream `404`/`410` → plain `404` (never stored); a miss offline → `404` + `X-OP-Mirror: miss-offline` |
  | `<name>/-/<file>` (`file` `[A-Za-z0-9._~+-]{1,255}` ending `.tgz`) | `HeldArtifact(path)` → served (`application/octet-stream`); else the check from the packument lookup (below); listed → `ArtifactChecked(path, <base_url><path>, check)`; listed without a usable hash → `mirror.integrity_unknown`; not listed → plain `404`; no packument obtainable offline → `404` + `miss-offline` |
  | anything else | plain `404` |

  - **`rewriteTarballs(body, resp)`** (packument.go): refuse a body containing `\u0000op-mirror`
    (ASCII case-insensitive) with `mirror.ErrUpstream`; decode the top level as
    `map[string]json.RawMessage`, require `name` == the requested name; each `versions` value as
    `map[string]json.RawMessage`, its `dist` likewise; the tarball URL (http or https) is "on
    base" when its normalized host equals the base host and its path starts with the base URL's
    path; its rest must equal `TarballPath(name, file)` with a valid `file`; on base →
    `"\x00op-mirror\x00/" + rest`, otherwise `"\x00op-mirror\x00/" + NotMirroredPath`. Encode with
    `SetEscapeHTML(false)`. Every other key and value is copied as raw JSON.
  - **`absolutize(body, base)`**: `bytes.ReplaceAll(body, []byte("\"\\u0000op-mirror\\u0000/"), []byte("\""+base))`;
    `base` = `mirror.ValidBase(r.Header.Get(HeaderBase), source)` when valid, else
    `"http://" + FallbackHost + "/" + source + "/"`.
  - **Packument lookup** for a tarball: the held abbreviated form, then the held full form
    (`Env.Held`; on a fill's refetch cache `Env.Stored`), else `Meta` of the full form with an
    unlimited TTL (fetched only when none is stored). Parsed into a map stored-rest → `Check`
    (`ParseIntegrity`), cached per (source, key) by the entry's SHA-256: at most 512 packuments
    and 1 000 000 versions in total, least recently used first out. Not listed and the copy
    older than 5 min while online → one `Meta` refresh (TTL 5 min), parse, look again.
  - **`ParseIntegrity`**: SRI tokens split on spaces, each `alg-base64[?opts]`; `sha512` →
    `SHA512`, `sha256` → `SHA256`, `sha1` → `SHA1` (base64 std, then hex); unknown algorithms
    ignored; `shasum` (40 hex) → `SHA1`, and when both give a SHA-1 they must be equal (else
    false); no hash at all → false.

- [ ] **Step 1: Write the failing tests** (fixtures built in the test: packuments for `demo-pkg`
  and `@demo/scoped` with tarball bodies, their SRI and shasum; a real store in `t.TempDir()`;
  an in-memory transport counting requests; requests carry
  `X-OP-Mirror-Base: http://127.0.0.1:7480/npmjs/` unless a test says otherwise):
  - `integrity_test.go` `TestParseIntegrity` table: `sha512-<b64>` → `SHA512` hex; two tokens
    `sha512-… sha1-…` plus a matching `shasum` → both; `sha1-<b64>` with a different `shasum` →
    false; `md5-xx` alone → false; only `shasum` → `SHA1`; `sha512-<b64>?foo` → `SHA512`.
  - `packument_test.go`:
    - `TestRewriteKeepsHashes`: the stored body's `integrity`, `shasum` and `signatures` are
      byte-equal to upstream's per version; tarball values are `\u0000op-mirror\u0000/demo-pkg/-/demo-pkg-1.0.0.tgz`.
    - `TestPackumentTarballRewriteEdges`: tarballs on `https://evil.example/demo-pkg/-/x.tgz`,
      `https://registry.npmjs.org/other/-/x.tgz` (another name), `…/demo-pkg/-/../x.tgz`,
      `…/demo-pkg/-/x.zip`, `…/demo-pkg/-/a%2fb.tgz` → each `…/-/op-mirror/not-mirrored`;
      `http://registry.npmjs.org/demo-pkg/-/demo-pkg-0.1.0.tgz` (old http) → on base; a body with
      a description containing `\u0000op-mirror` → `ErrUpstream`; `name` ≠ requested → `ErrUpstream`.
    - `TestAbsolutize`: valid base → `"tarball":"http://127.0.0.1:7480/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz"`;
      no header → `http://mirror.invalid/npmjs/…`; an invalid header (`http://x/other/`) → the fallback.
  - `npm_test.go`:
    - `TestPackumentFormsByAccept`: `Accept: application/vnd.npm.install-v1+json; q=1.0, application/json; q=0.8, */*`
      → upstream saw `Accept: application/vnd.npm.install-v1+json`, store key
      `-/op-mirror/corgi/demo-pkg`, answer `X-OP-Mirror-Key` set, `Content-Type` abbreviated;
      `Accept: application/json` → key `demo-pkg`, no key header; both carry
      `Cache-Control: public, max-age=300` and `Vary: Accept`; a second GET within 5 min → 0 requests.
    - `TestCorgiFallsBackToFull`: full held, internet off, abbreviated never fetched → `200` with
      the full form (`application/json`), 0 requests.
    - `TestScopedNameEncodedAndPlain`: GET `@demo%2fscoped` and `@demo/scoped` → the same key
      `@demo/scoped`; upstream saw `/@demo%2fscoped`.
    - `TestTarballVerified`: after the packument, GET `demo-pkg/-/demo-pkg-1.0.0.tgz` → `200`,
      stored; a tampered body → aborted or `502 mirror.integrity_failed`, nothing stored.
    - `TestTarballWithoutPackument`: nothing stored, online → upstream saw the full packument,
      then the tarball; served. Then a new store holding only the tarball, internet off → `200`
      from the store, 0 requests. Nothing held, internet off → `404` + `X-OP-Mirror: miss-offline`.
    - `TestTarballNotListedRefreshesOnce`: held packument 6 min old without version 1.1.0 →
      one refresh, then `200`; a version still absent → plain `404`, exactly one refresh request.
    - `TestTarballNoUsableHash`: a version with neither `integrity` nor `shasum` → `409`
      `mirror.integrity_unknown` (the core's status), nothing stored.
    - `TestNpmSpecialRoutes`: `-/ping` → `200 {}`, 0 requests; `-/npm/v1/keys` → stored, TTL 1 h;
      `-/v1/search?text=x` → `400` (query) and `-/v1/search` → `404`, 0 requests;
      `-/op-mirror/not-mirrored` → `404`; `PUT` → `405`.
    - `TestUpstream404NotStored`: unknown package → plain `404`, nothing stored.
    - `TestNpmDescriptor`: `Tool == "npm"`, `Primary`, preset `npmjs` with `https://registry.npmjs.org/`
      and no redirect hosts, targets `npm_os` (default `linux`) and `npm_cpu` (default `x64`);
      `ValidSpec` true for `lodash`, `lodash@^4.17.0`, `@types/node@>=20 <23`, `JSONStream@1.3.5`;
      false for `-g`, `.hidden`, `npm:lodash@1`, `user/repo`, `git+https://x`, `file:../x`, `a@b:c`.
- [ ] **Step 2: Run** `go test ./internal/mirror/npm/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; add `npm.New()` to `Adapters` in `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/ && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): npm mirror adapter with rewritten packuments and verified tarballs`.

### Task 3: maven adapter (`internal/mirror/maven`)

**Files:**
- Create: `server-agent/internal/mirror/maven/{maven.go,routes.go,sidecar.go,maven_test.go,sidecar_test.go}`
- Modify: archtest (`internal/mirror/maven: {internal/mirror, internal/mirror/store, internal/sample}`), `server-agent/mirror_wiring.go`

**Interfaces:**
- Consumes: Task 1 (`Check.SHA1`, `Env.HeldArtifact`), `Env.Meta`, `Cache.Get` (cache.go:186), `Cache.ArtifactChecked`, `mirror.ServeStream`, `mirror.WriteError`.
- Produces:
  ```go
  func New() mirror.Adapter
  const BaseURLField = "base_url"
  func ValidCoordinate(spec string) bool // groupId:artifactId:version[:packaging[:classifier]]; parts [A-Za-z0-9_.-]+, version [A-Za-z0-9_.+-]+ not ending "-SNAPSHOT", packaging [a-z0-9-]+; ≤ 256 bytes; no leading '-'
  func ParseSidecar(alg string, body []byte) (string, bool) // first whitespace-separated token, hex of the alg's length (sha1 40, sha256 64, sha512 128, md5 32), lower-cased; body ≤ 1 KiB
  ```
- `Type()`: `{Type:"maven", AdapterVersion:1, Tool:"mvn", Primary:true,
  ConfigFields:[{base_url, url, required}], TargetFields:[],
  Presets:[{Name:"maven-central", Config:{base_url:"https://repo.maven.apache.org/maven2/"}, RedirectHosts:[]}]}`.
- Routes below `/<source>/` (GET and HEAD, others `405`; a segment outside `[A-Za-z0-9._+~-]+`,
  `.`/`..`, a query or a path over 1024 bytes → `400 mirror.bad_request`; key = the path):

  | Route | Behaviour |
  |---|---|
  | a path with a segment ending `-SNAPSHOT`, a path ending `/`, the root, `archetype-catalog.xml`, a first segment starting `.` | plain `404`, no upstream request |
  | `…/maven-metadata.xml` (≥ 1 segment before it) | `Meta` TTL 10 min, transform `checkMetadataSHA1`, `Content-Type: text/xml` |
  | `…/maven-metadata.xml.{sha1,sha256,sha512,md5}` | The digest (lower hex, no newline) of the stored `maven-metadata.xml` (`Meta` with an unlimited TTL: fetched only when none is held), `text/plain`; not stored as an entry of its own |
  | `<path>.{sha1,sha256,sha512,md5}` (other) | `Meta` key = path, TTL unlimited, transform: `ParseSidecar` must accept it (else `mirror.ErrUpstream`), stored as fetched, `text/plain` |
  | `<path>.asc` | `Meta` key = path, TTL unlimited, ≤ 64 KiB, must start (after whitespace) with `-----BEGIN PGP SIGNATURE-----`, `text/plain` |
  | `<g…>/<a>/<v>/<file>` (≥ 4 segments) | `HeldArtifact` → served; else the check: the `.sha1` sidecar (the sidecar route's `Meta`), on its plain `404` the `.sha256`; both `404` → `mirror.integrity_unknown`, no artifact request; `ArtifactChecked(path, <base_url><path>, Check{SHA1} or Check{SHA256})`; `Content-Type` as upstream, else `application/octet-stream` |
  | fewer segments | plain `404` |

  - `checkMetadataSHA1(body, resp)`: `Cache.Get(<url>.sha1)` (uncached, the source's base host
    only); `200` → `ParseSidecar("sha1", …)` must parse and equal the body's SHA-1 (else
    `store.ErrIntegrity`, so `Meta` serves the last good copy); `404`/`410` → accepted (no
    published hash); anything else → `mirror.ErrUpstream`. On a peer cache (`ErrNoUpstream`) the
    holder's copy is accepted as is.
  - Upstream `404`/`410` of any route → plain `404` (never stored); a miss offline → `404` +
    `X-OP-Mirror: miss-offline`; other errors → `mirror.WriteError`.

- [ ] **Step 1: Write the failing tests** (fake Central behind the transport: `org/demo/lib/1.0/lib-1.0.jar`
  with `.sha1`, `.md5`, `.asc` and no `.sha256`; `org/demo/lib/maven-metadata.xml` with `.sha1`):
  - `sidecar_test.go` `TestParseSidecar` table: bare 40 hex; `<hex>  lib-1.0.jar\n`; upper-case
    hex → lower; `<hex>` of 39 chars → false; `<!DOCTYPE html>` → false; 2 KiB body → false;
    sha256 with 64 hex → true.
  - `maven_test.go`:
    - `TestMavenArtifactVerifiedAgainstSHA1`: GET the jar → upstream saw `lib-1.0.jar.sha1`, then
      the jar; `200`, stored; the `.sha1` stored under its own key; a tampered jar → integrity
      failure, nothing stored.
    - `TestMavenSidecarForms`: `.sha1` `404` with `.sha256` present → verified against SHA-256;
      `.sha1` `<hex>  lib-1.0.jar` → accepted; upper-case hex → accepted; `.sha1` answering `200`
      with an HTML page → `502 mirror.upstream_failed`, neither sidecar nor jar stored; both
      `404` → `409 mirror.integrity_unknown`, jar never requested, nothing stored.
    - `TestMavenHeldArtifactOffline`: jar stored, a new adapter, internet off → `200`, 0 requests.
    - `TestMavenMetadataChecked`: GET `org/demo/lib/maven-metadata.xml` → stored; within 10 min
      0 requests; at 11 min a refresh whose `.sha1` disagrees → the old copy served, the store
      still holds the old SHA-256; with internet off → the old copy, 0 requests.
    - `TestMavenMetadataSidecarsComputed`: `…/maven-metadata.xml.sha1`, `.sha256`, `.md5` → the
      digests of the stored copy (not upstream's sidecars: upstream saw no sidecar request after
      the metadata's own check); a stale copy served offline → its own digests.
    - `TestMavenNotServed`: `org/demo/lib/1.1-SNAPSHOT/lib-1.1-SNAPSHOT.jar`, `org/demo/lib/1.0/`,
      `archetype-catalog.xml`, `.index/x`, `org/x.jar` (2 segments) → `404`, 0 requests;
      `org/demo/../x` → `400`.
    - `TestMavenAscShape`: a valid `.asc` → served and stored; a `.asc` that is HTML → `502`,
      not stored.
    - `TestMavenDescriptor`: `Tool == "mvn"`, `Primary`, preset `maven-central` with
      `https://repo.maven.apache.org/maven2/`, no target fields; `ValidCoordinate` true for
      `org.slf4j:slf4j-api:2.0.16`, `com.example:app:1.0:jar:tests`; false for `a:b`,
      `a:b:1.0-SNAPSHOT`, `a:b:[1.0,2.0)`, `-Dx:y:1`, `a:b:1:c:d:e`.
- [ ] **Step 2: Run** `go test ./internal/mirror/maven/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; add `maven.New()` to `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): maven mirror adapter verifying artifacts against their published sidecars`.

### Task 4: conda adapter (`internal/mirror/conda`)

**Files:**
- Create: `server-agent/internal/mirror/conda/{conda.go,routes.go,index.go,decompress.go,conda_test.go,index_test.go}`
- Modify: `server-agent/go.mod`, `go.sum` (`github.com/klauspost/compress`), `THIRD-PARTY-NOTICES.md` (regenerated), archtest (`internal/mirror/conda: {internal/mirror, internal/mirror/store, internal/sample}`), `server-agent/mirror_wiring.go`

**Interfaces:**
- Consumes: Task 1 (`Env.MetaStream`, `Env.HeldArtifact`), `Env.Held`/`Env.Stored` (mirror.go:156, :166), `Cache.Fresh` (cache.go:792), `mirror.StreamEntry` (cache.go:982), `Cache.ArtifactChecked`, `mirror.ServeStream`.
- Produces:
  ```go
  func New() mirror.Adapter
  const (
      BaseURLField = "base_url"; ChannelField = "channel"
      TargetSubdir = "conda_subdir"; TargetPython = "python_version"; TargetCUDA = "conda_cuda"; TargetGlibc = "conda_glibc"
      DefaultSubdir = "linux-64"
  )
  func ValidChannel(name string) bool  // ^[a-z0-9][a-z0-9._-]{0,62}$
  func ValidSubdir(s string) bool      // ^(noarch|[a-z0-9]+-[a-z0-9_]+)$, ≤ 32 bytes
  func ValidFilename(fn string) bool   // ^[A-Za-z0-9_][A-Za-z0-9._+-]*\.(conda|tar\.bz2)$, ≤ 255 bytes
  func ValidSpec(spec string) bool     // name [a-z0-9_][a-z0-9_.-]{0,127}, then optionally a version part [A-Za-z0-9.*+_!,|<>=~-]{1,128} (after spaces or an operator) and one space-separated build [A-Za-z0-9_.*+-]{1,64}; no "::", "[", "/", ":"; ≤ 256 bytes
  ```
- `Type()`: `{Type:"conda", AdapterVersion:1, Tool:"micromamba",
  ConfigFields:[{base_url, url, required}, {channel, pattern, required, Pattern:"[a-z0-9][a-z0-9._-]{0,62}"}],
  TargetFields:[{conda_subdir, enum, Enum:[linux-64 linux-aarch64 linux-ppc64le], Default:"linux-64"},
  {python_version, pattern, Pattern: <pypi's pythonPattern, byte-identical>}, {conda_cuda, pattern, Pattern:"[0-9]{1,2}(\\.[0-9]{1,2})?"},
  {conda_glibc, pattern, Pattern:"2\\.[0-9]{1,2}"}],
  Presets:[{Name:"conda-forge", Config:{base_url:"https://conda.anaconda.org/conda-forge/", channel:"conda-forge"}, RedirectHosts:[]}]}`.
  The python pattern string must equal pypi's `pythonPattern` exactly (a test compares them): the
  gateway checks a shared field against both descriptors.
- Routes below `/<source>/` (GET and HEAD, others `405`; a query, a segment outside
  `[A-Za-z0-9._+-]`, `.`/`..` → `400`). The first segment must equal `Config[channel]` (else plain
  `404`); the rest:

  | Route | Behaviour |
  |---|---|
  | `channeldata.json` | `MetaStream` key `<channel>/channeldata.json`, upstream `<base_url>channeldata.json`, TTL 1 h |
  | `<subdir>/repodata.json`, `repodata.json.zst`, `repodata.json.bz2`, `current_repodata.json` | `MetaStream` key = path, upstream `<base_url><subdir>/<file>`, TTL 20 min; `If-None-Match` equal to `"<entry sha256>"` → `304`; answer `ETag: "<entry sha256>"`, `Cache-Control: public, max-age=1200`, `Content-Type` as stored. Upstream `404` → plain `404`; a body over the metadata bound → `502 mirror.upstream_failed` |
  | `<subdir>/repodata_shards.msgpack.zst`, `<subdir>/shards/…`, `<subdir>/*.jlap`, `label/…` | plain `404`, no upstream request |
  | `<subdir>/<file>` (`ValidFilename`) | `HeldArtifact` → served; else `lookup(subdir, file)` → `ArtifactChecked(path, <base_url><subdir>/<file>, Check{SHA256})`; not listed → plain `404`; cannot judge (no repodata held, miss offline) → `404` + `miss-offline` |
  | anything else | plain `404` |

  - **`lookup(subdir, fn)`** (index.go), the algorithm the tests pin:
    1. `idx := indexes[(source, subdir)]` (any build); `idx.find(fn)` → sum: done.
    2. `e` := the first held of `<channel>/<subdir>/repodata.json.zst`, `…/repodata.json`,
       `…/repodata.json.bz2` (`Env.Held`; on a fill's refetch cache `Env.Stored`). None held →
       `MetaStream` of `.zst`, then plain, then `.bz2`, each only on the previous one's plain
       `404` (a miss offline → "cannot judge"); `e` := the one stored.
    3. `e.SHA256 != idx.from` → build from `e` (single flight per (source, subdir)), replace;
       `find` → done.
    4. Not found and `e` older than 20 min with effective internet → `MetaStream` refresh of the
       same key; a changed SHA-256 → rebuild once, `find`.
    5. Not found → "not listed".
  - **Build** (index.go): decompress (zstd via `zstd.NewReader(r, zstd.WithDecoderConcurrency(1))`,
    bzip2 stdlib, plain) bounded to 2 GiB decompressed; `json.Decoder` over the top-level object,
    for `packages` and `packages.conda` read each key (file name) and `Decode` its value into
    `struct{ SHA256 string \`json:"sha256"\` }`, skipping other top-level values; a record without
    a 64-hex `sha256` is skipped; `info.base_url` present → one warning per source. Pairs
    (FNV-1a 64 of the name, sum) sorted by hash; equal hashes with different sums → both dropped
    (one warning per index). Index bound: 3 000 000 entries over all indexes, least recently used
    first out; an index alone over the bound serves the lookup that built it and is not kept.
- [ ] **Step 1: Write the failing tests** (a fixture repodata with three packages under
  `packages` and `packages.conda`, written plain, `.zst` (`zstd.NewWriter`) and `.bz2` (a
  committed small testdata file, since the stdlib has no bzip2 writer); real store; counting
  transport):
  - `index_test.go`:
    - `TestBuildIndexAllVariants`: the three variants give the same three sums; a record without
      `sha256` is absent; `info.base_url` set → one warning.
    - `TestIndexHashCollisionDropped`: two names forced to one hash (test hook replacing the hash
      function) with different sums → neither found, one warning.
    - `TestIndexBound`: bound 3 in the test; two indexes of 2 → the first evicted and rebuilt on
      its next lookup (build counter 3).
  - `conda_test.go`:
    - `TestCondaRepodataByteExactETag`: GET `conda-forge/linux-64/repodata.json.zst` → byte-identical,
      `ETag` = `"<sha256>"`, `Cache-Control: public, max-age=1200`; with `If-None-Match` of it →
      `304`, no body, 0 requests; at 21 min one refresh; offline → the stored copy.
    - `TestCondaChannelSegment`: a source `cf` with channel `conda-forge`: `conda-forge/noarch/repodata.json.zst`
      → upstream `<base_url>noarch/repodata.json.zst`; `other/noarch/repodata.json.zst` → `404`, 0 requests.
    - `TestCondaPackageVerified`: after the repodata, GET a `.conda` → `200`, stored; tampered →
      integrity failure, nothing stored; a `.tar.bz2` likewise.
    - `TestCondaPackageWithoutHeldRepodata`: nothing held, online → upstream saw
      `repodata.json.zst`, then the package; the plain `repodata.json` is fetched only after a
      `.zst` `404`. Internet off, nothing held → `404` + `miss-offline`; package held → `200`, 0 requests.
    - `TestCondaPackageNewerThanHeldRepodata`: held repodata 25 min old without `newpkg-1.0-0.conda`,
      upstream's new repodata lists it → one refresh, one rebuild, `200`; with the held copy 5 min
      old → plain `404`, no refresh.
    - `TestCondaUnknownFilenameNoRebuild`: the same unknown name twice against the same held
      repodata → `404` twice, build counter 1, 0 upstream requests after the first build.
    - `TestCondaNotServed`: `repodata_shards.msgpack.zst`, `shards/abc.msgpack.zst`,
      `repodata.json.jlap`, `conda-forge/label/rc/linux-64/repodata.json` → `404`, 0 requests.
    - `TestCondaPlainRepodataOverBound`: a plain repodata over the bound (bound lowered by a test
      hook) → `502 mirror.upstream_failed`, nothing stored.
    - `TestCondaOfflineAfterRestart`: online: repodata `.zst` and a package; new store on the same
      dir, new adapter, internet off, clock +30 days → repodata `200`, package `200` (held), 0 requests.
    - `TestCondaDescriptor`: `Tool == "micromamba"`, not `Primary`, preset `conda-forge`, target
      default `linux-64`; the `python_version` pattern equals `pypi`'s; `ValidSpec` true for
      `numpy`, `numpy>=1.26`, `numpy 1.26.*`, `pytorch 2.5.* *cuda*`, `python=3.12`; false for
      `conda-forge::numpy`, `-c`, `numpy[build=x]`, `./local`, `https://x/y.conda`.
- [ ] **Step 2: Run** `go test ./internal/mirror/conda/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `go get github.com/klauspost/compress@latest`, then
  `scripts/gen-third-party-notices.sh`; add `conda.New()` to `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/ && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): conda mirror adapter with byte-exact repodata and packages verified against it`.

### Task 5: Client config generators (`internal/mirror/clientcfg`)

**Files:**
- Modify: `server-agent/internal/mirror/clientcfg/{clientcfg.go,files.go}`, `clientcfg_test.go`, `files_test.go`

**Interfaces:**
- Consumes: `Profile`, `Env`, `ValidSourceName`, `Managed`, `inspect` (files.go:162).
- Produces:
  ```go
  const MarkerXML = "<!-- Managed by op-ai-server-agent (mirror). Remove this line to take ownership. -->"
  type CondaChannel struct{ Source, Channel string }
  // Profile gains:
  //   Conda []CondaChannel // profile order
  //   NPM, Maven string    // the primary npm and maven sources ("" = none)
  func ValidCondaChannel(name string) bool // ^[a-z0-9][a-z0-9._-]{0,62}$ (the conda adapter's rule)
  func (p Profile) CondaChannels() []CondaChannel // valid source and channel, first per source and per channel, profile order
  func Condarc(p Profile) []byte       // nil without conda channels
  func Npmrc(p Profile) []byte         // nil without a valid NPM
  func MavenSettings(p Profile) []byte // nil without a valid Maven
  var EnvNamesHF []string // EnvNamesV1 + OP_MIRROR_HUGGINGFACE_URL, OP_MIRROR_FILES_URL, HF_ENDPOINT, HF_HUB_DISABLE_XET
  var EnvNames []string   // EnvNamesHF + OP_MIRROR_CONDA_URL, OP_MIRROR_NPM_URL, OP_MIRROR_MAVEN_URL, npm_config_registry
  ```
- Exact contents (port 7480, host 127.0.0.1; `<B>` = `http://127.0.0.1:7480/`):
  - `Condarc`, every scalar double-quoted:
    ```
    <Marker>
    channels:
      - "conda-forge"
    channel_alias: "<B>"
    custom_channels:
      "conda-forge": "<B>cf"
    default_channels:
      - "<B>cf/conda-forge"
    ```
    (source `cf`, channel `conda-forge`; one list item and one map line per channel, in order).
  - `Npmrc`: `<Marker>\nregistry=<B><npm>/\n`.
  - `MavenSettings`:
    ```
    <MarkerXML>
    <settings xmlns="http://maven.apache.org/SETTINGS/1.0.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="http://maven.apache.org/SETTINGS/1.0.0 https://maven.apache.org/xsd/settings-1.0.0.xsd">
      <mirrors>
        <mirror>
          <id>op-ai-mirror</id>
          <name>OP AI Gateway mirror</name>
          <url><B><maven>/</url>
          <mirrorOf>*</mirrorOf>
        </mirror>
      </mirrors>
    </settings>
    ```
  - `Env` appends, after the storage part and each only with its source:
    `OP_MIRROR_CONDA_URL=<B><first source>/<its channel>/`, `OP_MIRROR_NPM_URL=<B><npm>/`,
    `OP_MIRROR_MAVEN_URL=<B><maven>/`, `npm_config_registry=<B><npm>/`.
- Rules:
  - `Managed(content)`: starts with `Marker+"\n"` or `MarkerXML+"\n"`; `inspect` accepts a first
    line equal to either (one ownership rule for every file).
  - `EnvNamesV1` is unchanged; the old `EnvNames` value becomes `EnvNamesHF`; every current
    user of `EnvNames` that meant "the hf level" moves to `EnvNamesHF` (Task 6 does the gating).

- [ ] **Step 1: Write the failing tests:**
  - `TestCondarcExact`: profile conda `[{cf, conda-forge}, {anaconda-main, main}]` → the exact
    text above with two items, map lines and default channels in order; a source with channel
    `Bad Name` is skipped; a second source with channel `conda-forge` is skipped.
  - `TestNpmrcAndMavenSettingsExact`: the exact bytes; invalid names → nil.
  - `TestEnvPackageEntries`: profile pypi + conda + npm + maven → `Env` ends with the four new
    entries in that order; no conda/npm/maven → none of them; `ValidEnvEntry("npm_config_registry=http://x/")` ok.
  - `TestEnvNamesLevels`: `EnvNamesV1` ⊂ `EnvNamesHF` ⊂ `EnvNames`, lengths 9, 13, 17.
  - `files_test.go`:
    - `TestXMLMarkerOwnership`: `WriteManaged` of `MavenSettings` → written; again → unchanged;
      `RemoveManaged` → removed.
    - `TestMavenSettingsUserOwned`: an operator's `settings.xml` starting `<?xml version="1.0"?>`
      → `user_owned`, byte-identical; a file whose first line is `MarkerXML` without a newline →
      `user_owned`.
- [ ] **Step 2: Run** `go test ./internal/mirror/clientcfg/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/clientcfg/ ./internal/install/ ./internal/runtime/ ./internal/installhelper/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): client config for conda, npm and maven and their environment`.

### Task 6: Mirror client and WSL helper: files, environment levels, setup status

**Files:**
- Modify: `server-agent/internal/mirror/forward/{client.go,wsl.go,cleanup.go}`, `client_test.go`, `wsl_test.go`
- Modify: `server-agent/internal/installhelper/{commands.go,mirrorconfig.go,protocol.go}` and tests

**Interfaces:**
- Consumes: Task 5 (`Condarc`, `Npmrc`, `MavenSettings`, `EnvNamesHF`, `EnvNames`, `CondaChannel`), `profileOf` (client.go:427), `writeNative` (client.go:500), `wslHeaderLocked`/`wslConfigure` (wsl.go:179-212), `publishEnvLocked` (client.go:336), `setupState`/`setupWant`/`setupMatches` (client.go:550-700), `setupRow` (wsl.go:125).
- Produces:
  ```go
  // forward
  const featureMirrorCondaNPMMaven = "mirror_conda_npm_maven"
  const (flagConda = "conda"; flagNPM = "npm"; flagMaven = "maven")
  func setupFlagsPkg() []string // ["conda","npm","maven"]; setupFlags() = HF + AptOCI + Pkg
  type setupConda struct{ Name string `json:"name"`; Channel string `json:"channel"` }
  // setupState gains Conda []setupConda `json:"conda"`, NPM string `json:"npm"`, Maven string `json:"maven"`
  // setupWant gains Conda []setupConda, NPM, Maven string
  const setupStateVersionV4 = 4 // read 1..4
  // mirrorConfigHeader (both sides) gains:
  //   Condarc    string `json:"condarc,omitempty"`
  //   Npmrc      string `json:"npmrc,omitempty"`
  //   M2Settings string `json:"m2_settings,omitempty"`
  // installhelper
  helperFeatures = ["mirror_env","mirror_config","mirror_env_hf","mirror_setup_apt_oci","mirror_conda_npm_maven"]
  ```
- Rules (client):
  - `profileOf`: conda route sources with a valid name and `Config["channel"]` valid → `Conda`
    (profile order; `CondaChannels` dedups); npm and maven through `storageSource.consider`
    (primary, else first).
  - The client keeps `condarc`, `npmrc`, `m2Settings` beside `pipConf`/`uvToml`; the fingerprint
    includes them.
  - `writeNative` handles five files: `pip.conf` (`.config/pip/pip.conf`), `uv.toml`
    (`.config/uv/uv.toml`), `.condarc` (`$HOME/.condarc`), `.npmrc` (`$HOME/.npmrc`),
    `settings.xml` (`$HOME/.m2/settings.xml`); nil content removes the owned file.
  - WSL header per distro: a helper listing `mirror_conda_npm_maven` gets every non-nil content
    (absent = remove), `{"remove":true}` when all five are nil or the section is inactive; any
    other helper gets today's header (pip+uv both, else remove). `wslPass` builds both headers
    once; `wslConfigure` picks by the distro's features.
  - Environment levels: `mirror_conda_npm_maven` → `EnvNames`; `mirror_env_hf` →
    `EnvNamesHF`; `mirror_env` → `EnvNamesV1`.
  - Setup: the native row's flags are all eight; a WSL row gets `conda`, `npm`, `maven` only with
    `mirror_conda_npm_maven` (else `want.Conda/NPM/Maven` cleared). `pkgMatches(s, want, flags)`:
    true unless `s.SystemTools`; then, per flag present, the recorded `conda` list (name and
    channel, order-sensitive), `npm` and `maven` equal want's. `setupMatches` ANDs it in.
  - `cleanup.go` (the opt-out removal) removes the three new native files and sends the WSL
    remove as today.
- Rules (helper):
  - `checkMirrorConfig`: `remove` alone; or at least one non-empty content, each non-empty one
    `clientcfg.Managed` and ≤ 64 KiB (an old agent's pip+uv header stays valid).
  - `cmdMirrorConfig` handles the five files under the running user's `$HOME` (same names and
    paths as native); an absent content removes the owned file; answers carry the five states.

- [ ] **Step 1: Write the failing tests:**
  - `client_test.go`:
    - `TestNativeWritesPackageFiles`: route sources `cf` (conda, channel `conda-forge`), `npmjs`
      (npm, primary), `maven-central` (maven, primary), no pypi → `.condarc`, `.npmrc`,
      `.m2/settings.xml` written with Task 5's contents; `pip.conf`/`uv.toml` removed (absent);
      the config row lists five files.
    - `TestEnvForLevels`: a WSL helper with `mirror_conda_npm_maven` → `EnvFor` includes
      `npm_config_registry`; with `mirror_env_hf` only → no package names; native → all.
    - `TestSetupOutdatedOnPackageChange`: recorded `system_tools: true`, `conda: [{cf, conda-forge}]`,
      `npm: npmjs`, `maven: maven-central`; the document's npm primary changes → `outdated`;
      equal → `current`; `system_tools: false` → package parts not compared.
    - `TestSetupReadsV4State`: a v4 state → not `unknown`; v5 → `unknown`.
  - `wsl_test.go`:
    - `TestWSLNewHelperPerFileHeader`: helper with the feature, profile npm only → header
      `{"npmrc": "<…>"}` (no `remove`, no pip/uv); flags all eight.
    - `TestWSLOldHelperGetsOldShape`: helper with `mirror_env`, `mirror_config`, `mirror_env_hf`
      only, profile npm + conda → header `{"remove":true}`; `EnvFor` = the `EnvNamesHF` subset
      (no `npm_config_registry`, no `OP_MIRROR_CONDA_URL`); setup flags `[hf no-pypi]` and a
      changed npm source leaves the status `current`.
  - `installhelper`:
    - `TestMirrorConfigPerFile`: header `{"condarc": "<managed>"}` → `.condarc` written,
      `pip.conf` and `uv.toml` removed (owned) or `removed` (absent); answer has five files.
    - `TestMirrorConfigOldHeaderStillValid`: `{"pip_conf","uv_toml"}` → both written, the three
      new files `removed`.
    - `TestMirrorConfigRefusals`: `{}` → `bad_args`; `{"npmrc":"registry=x"}` (no marker) →
      `bad_args`; `remove` with content → `bad_args`.
    - `TestVersionListsHelperFeatures` expects the five features.
- [ ] **Step 2: Run** `go test ./internal/mirror/forward/ ./internal/installhelper/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; keep the per-file header building in its own
  function so `wslConfigure` stays under the complexity cap.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/forward/ ./internal/installhelper/ ./internal/install/ ./internal/runtime/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror client writes conda, npm and maven config and gates WSL helpers by feature`.

### Task 7: `mirror-setup --conda`, `--npm`, `--maven`

**Files:**
- Modify: `server-agent/internal/mirrorsetup/setup.go` (flags, paths, state, usage), `setup_test.go`, `setup_unix_test.go`; create `server-agent/internal/mirrorsetup/{pkgtools.go,pkgtools_test.go}`

**Interfaces:**
- Consumes: Task 5 (`Condarc`, `Npmrc`, `MavenSettings`, `ValidCondaChannel`), `writeManaged` (setup.go:841), `listValues` and the `--apt` parsing pattern (setup.go:361), `applySystemTools` (setup.go:815), `managedPaths`/`trackedDirs` (setup.go:48-56), `writeState` (setup.go:1025), `readState` (setup.go:470).
- Produces:
  ```go
  type condaChannel struct{ Name string `json:"name"`; Channel string `json:"channel"` }
  // flags gains: conda []condaChannel; npm, maven string
  // state gains: Conda []condaChannel `json:"conda,omitempty"`; NPM string `json:"npm,omitempty"`; Maven string `json:"maven,omitempty"`
  const (
      condarcPath = "/etc/conda/.condarc"
      npmrcPath = "/etc/npmrc"
      mavenSettingsPath = "/etc/maven/settings.xml"
      stateVersionV4 = 4 // written when Conda, NPM or Maven is recorded
  )
  // managedPaths += condarcPath, npmrcPath, mavenSettingsPath; trackedDirs += "/etc/conda"
  ```
- Rules:
  - `--conda NAME=CHANNEL[,NAME=CHANNEL]` (repeatable), ≤ 16, names `ValidSourceName` and
    unique, channels `ValidCondaChannel` and unique: usage errors otherwise (exit 2). `--npm` and
    `--maven` take a `ValidSourceName`.
  - All three are recorded in the state whatever `--system-tools` says (the `--hf` rule); the
    files are written only with `--system-tools`, after pip/uv and the environment block, in the
    order `.condarc`, `npmrc`, `settings.xml`, each through `writeManaged` (the operator's file
    moved to the backup directory first, journaled).
  - `settings.xml` only when `/etc/maven` is a directory (`Lstat`, not a link); otherwise print
    `mirror-setup: maven: no /etc/maven (no distribution Maven); settings.xml not written`.
  - The profile handed to the generators: host `127.0.0.1`, `--port`, the flags' values.
  - `writeState`: version 4 when `Conda`, `NPM` or `Maven` is set (checked before the v3 case);
    `readState` accepts 1..4. `usageText` lists the three flags and the three files.

- [ ] **Step 1: Write the failing tests:**
  - `pkgtools_test.go`:
    - `TestCondaNPMMavenFilesWritten`: root with `/etc/maven/` →
      `--system-tools --no-pypi --conda cf=conda-forge --npm npmjs --maven maven-central` →
      the three files hold Task 5's contents for port 7480; state `version: 4`, `conda`, `npm`,
      `maven` recorded, `files` lists the three paths; `/etc/conda` in `created_dirs`.
    - `TestOperatorFilesBackedUpAndRestored`: an operator's `/etc/npmrc` and
      `/etc/maven/settings.xml` → moved to the backup directory; `--remove` → both byte-identical
      again, `/etc/conda` removed when empty, the state gone.
    - `TestMavenSkippedWithoutEtcMaven`: no `/etc/maven` → the message, exit 0, `maven` still
      recorded, no `settings.xml` entry in `files`; `/etc/maven` a symlink → the same.
    - `TestPackageFlagsRecordedWithoutSystemTools`: `--npm npmjs` alone → no file, state
      records `npm`, `system_tools: false`.
    - `TestPackageFlagValidation`: `--conda cf` (no `=`), `--conda cf=Bad`, `--conda a=x,a=y`,
      `--conda a=x,b=x`, 17 entries, `--npm v1` → exit 2.
    - `TestStateV4ReadAndOlderStillRead`: a v4 state restores; a v3 and a v2 state still restore.
  - `setup_unix_test.go` `TestPackageFilesKeepOwnerAndMode` (root in the container): an
    operator's `0640 root:adm` `/etc/npmrc` is restored with mode and owner.
- [ ] **Step 2: Run** `go test ./internal/mirrorsetup/` (and the unix tests in the container). Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** the same. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror-setup writes the system conda, npm and maven config`.

### Task 8: Prefill tool settings and npm prefill

**Files:**
- Create: `server-agent/internal/mirror/prefill/{npm.go,npm_test.go,tree.go}`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (`Options`, dispatch), `server-agent/internal/mirror/serve/service.go` (`Options`, `toolUsable`) and `service_test.go`, `server-agent/internal/config/{config.go,config_test.go}`, `server-agent/mirror_wiring.go`; archtest (`internal/mirror/prefill` gains `internal/mirror/npm`)

**Interfaces:**
- Consumes: Task 2 (`npm.ValidSpec`, `npm.ValidName`, `npm.CorgiPrefix`, `npm.FallbackHost`, `npm.TargetOS`, `npm.TargetCPU`, `npm.AcceptCorgi`), `fetchArtifact`/`fetchDoc` (prefill.go:428-475), `primarySource` (prefill.go:347), `entryEnv.records` (prefill.go:310), `artifacts.add`, `toolNotFound`, `redact`, `boundedOutput`.
- Produces:
  ```go
  // config
  Config.MirrorToolNPM, MirrorToolMvn, MirrorToolMicromamba string
  // mirror_tool_npm / OP_AGENT_MIRROR_TOOL_NPM, mirror_tool_mvn / OP_AGENT_MIRROR_TOOL_MVN,
  // mirror_tool_micromamba / OP_AGENT_MIRROR_TOOL_MICROMAMBA; absolute, else a startup error naming the setting
  // serve
  Options.ToolNPM, ToolMvn, ToolMicromamba string // toolUsable("npm"|"mvn"|"micromamba") = regularFileAt
  // prefill
  Options.NPM, Mvn, Micromamba string
  Options.Getenv func(string) string // nil: os.Getenv (JAVA_HOME for mvn)
  func newTree(tempDir, prefix string) (string, error) // MkdirTemp 0700 below tempDir; a path with ", \, CR, LF, <, >, & refused
  func writePrivate(path, content string) error        // 0600
  ```
- **npm entry** (`npmEntry`):
  - Refusals in order: `!npm.ValidSpec` → `prefill_spec_invalid`; `NPM == ""` →
    `prefill_tool_missing`; no npm source (`primarySource(run.Sources, "npm")`) →
    `prefill_no_source`; unusable endpoint base → `prefill_resolve_failed`.
  - Tree per run (`newTree(TempDir, "op-mirror-npm-")`, removed when the run ends), per entry a
    project dir `<tree>/e<index>/` with `package.json`
    `{"name":"op-mirror-prefill","version":"0.0.0","private":true}`. `<tree>/npmrc`:
    `registry=<internalBase><npm source>/\n`; `<tree>/npmrc-global` empty.
  - Env exactly: `PATH=<dir of NPM>:/usr/local/bin:/usr/bin:/bin`, `HOME=<tree>`, `LC_ALL=C`,
    `npm_config_userconfig=<tree>/npmrc`, `npm_config_globalconfig=<tree>/npmrc-global`,
    `npm_config_cache=<tree>/cache`, `npm_config_update_notifier=false`. Args exactly:
    `["install","--package-lock-only","--ignore-scripts","--no-audit","--no-fund","--prefix",<tree>/e<index>,<spec>]`.
    Timeout `Options.Timeout`; non-zero exit → `prefill_resolve_failed`; not found →
    `prefill_tool_missing`.
  - The call's new endpoint records of the npm source → artifacts (full packuments).
  - `<tree>/e<index>/package-lock.json` (≤ 64 MiB): each `packages` entry whose key starts
    `node_modules/`, with a `resolved`, not `link`, not `inBundle`, and whose `os`/`cpu` allow the
    target (`npm_os` default `linux`, `npm_cpu` default `x64`; npm's rule: a list containing
    `!v` excludes; a list with any non-negated item must contain `v`). Its path: `resolved` minus
    `<internalBase><npm>/`, else minus `http://mirror.invalid/<npm>/`; any other prefix → the
    entry fails `prefill_resolve_failed` (logged without the URL). Each path is fetched
    (`fetchArtifact`, deduplicated per run), progress after each; then each package name (the
    last `node_modules/` part, `@scope/name` kept) once per run:
    `fetchDoc(<internalBase><npm>/-/op-mirror/corgi/<name>, Accept: npm.AcceptCorgi)` →
    artifact `-/op-mirror/corgi/<name>` with the answer's holder.
  - Codes per fetch as HF (`answerCode`); every fetch is tried; the entry fails with the first
    failure's code.

- [ ] **Step 1: Write the failing tests:**
  - `config_test.go` `TestMirrorToolPathsAbsolute`: `npm`, `mvn`, `micromamba` (relative) →
    errors naming `mirror_tool_npm`, `mirror_tool_mvn`, `mirror_tool_micromamba`; env values read.
  - `serve/service_test.go` `TestToolUsableNPMMvnMicromamba`: existing files → `Tools` true for
    the three keys; missing → false.
  - `prefill/npm_test.go` (fake `Run` writing a `package-lock.json` into the `--prefix` dir and
    capturing name, args, env and the tree's files; fake endpoint):
    - `TestNPMEntryPrivateTree`: args and env exactly as specified; `npmrc` holds the registry
      with the run token; no argument contains `/r/`; tree mode 0700, files 0600; the tree is
      gone after the run.
    - `TestNPMEntryFetchesLockfile`: a lockfile with `demo-pkg`, `demo-dep`, an optional
      `@esbuild/darwin-arm64` (`os: [darwin]`), a bundled entry and a link → fetched in order
      `demo-dep/-/demo-dep-2.1.0.tgz`, `demo-pkg/-/demo-pkg-1.0.0.tgz`, then corgi docs of
      `demo-dep`, `demo-pkg`; artifacts include the records' `demo-pkg` and `demo-dep` (full),
      both tarballs and both corgi keys; target `npm_os: darwin, npm_cpu: arm64` → the esbuild
      package fetched too.
    - `TestNPMEntryFallbackBase`: `resolved` `http://mirror.invalid/npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz`
      → fetched as `<internalBase>npmjs/demo-pkg/-/demo-pkg-1.0.0.tgz`; `https://registry.npmjs.org/…`
      → `prefill_resolve_failed`, nothing fetched for that entry.
    - `TestNPMEntryCodes`: spec `npm:x@1` → `prefill_spec_invalid`; no `NPM` → `prefill_tool_missing`;
      no npm source → `prefill_no_source`; exit 1 → `prefill_resolve_failed`; a tarball `502`
      `mirror.integrity_failed` → `integrity_failed`, the other tarballs still fetched.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/ ./internal/mirror/serve/ ./internal/config/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; move the apt tree's quoting check into `newTree`
  (apt keeps its own tree layout); wire the three settings into `serve.Options` and
  `prefill.Options` in `mirror_wiring.go`; add the three keys to the config's settings table.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/config/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): npm prefill from a lock-only resolve against the internal endpoint`.

### Task 9: conda prefill

**Files:**
- Create: `server-agent/internal/mirror/prefill/{conda.go,conda_test.go}`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (dispatch); archtest (`internal/mirror/prefill` gains `internal/mirror/conda`)

**Interfaces:**
- Consumes: Task 4 (`conda.ValidSpec`, `ValidChannel`, `ValidSubdir`, `ChannelField`, `TargetSubdir`, `TargetPython`, `TargetCUDA`, `TargetGlibc`, `DefaultSubdir`), Task 8 (`newTree`, `writePrivate`, `Options.Micromamba`), `fetchArtifact`, `entryEnv.records`.
- **conda entry** (`condaEntry`):
  - Refusals: `!conda.ValidSpec` → `prefill_spec_invalid`; `Micromamba == ""` →
    `prefill_tool_missing`; no conda source with a valid name and channel →
    `prefill_no_source`; an invalid target value → `prefill_resolve_failed`.
  - Tree per run (`op-mirror-conda-`), `<tree>/condarc` (0600), every value double-quoted:
    ```
    channels:
      - "<internalBase><source>/<channel>"   (each conda source of the run, run order)
    pinned_packages:
      - "python <python_version>.*"           (only when the target sets python_version)
    repodata_use_zst: true
    ```
  - Env exactly: `PATH=/usr/local/bin:/usr/bin:/bin`, `HOME=<tree>`, `LC_ALL=C`,
    `MAMBA_ROOT_PREFIX=<tree>/root`, `CONDA_PKGS_DIRS=<tree>/pkgs-<index>` (fresh per entry, so
    `FETCH` is complete), `MAMBA_NO_BANNER=1`, plus `CONDA_OVERRIDE_CUDA=<conda_cuda>` and
    `CONDA_OVERRIDE_GLIBC=<conda_glibc>` when set. Args exactly:
    `["create","--dry-run","--json","--yes","--rc-file",<tree>/condarc,"--prefix",<tree>/env-<index>,"--platform",<subdir>,<spec>]`.
  - stdout ≤ 64 MiB, JSON with `success: true`; the packages are `actions.FETCH[]` plus
    `actions.LINK[]` entries carrying a `url`, deduplicated by URL. Each URL must start with
    `<internalBase><source>/<channel>/` of one of the run's conda sources; the path below
    `<internalBase><source>/` is fetched with `fetchArtifact` (the adapter verifies it), progress
    after each. Any other URL → the entry fails `prefill_resolve_failed` (logged without it).
  - The call's endpoint records of the run's conda sources (repodata, channeldata) → artifacts.
  - Exit ≠ 0, unparsable output or `success` false → `prefill_resolve_failed`.

- [ ] **Step 1: Write the failing tests** (fake `Run` printing a dry-run JSON with two `FETCH`
  entries and one `LINK` with a `url`; fake endpoint):
  - `TestCondaEntryPrivateTree`: args and env exactly; `condarc` lists
    `<base>cf/conda-forge` and pins `python 3.12.*` for `python_version: 3.12`; without it no
    `pinned_packages`; overrides present only when set; no argument contains `/r/`.
  - `TestCondaEntryFetchesPackages`: the three URLs fetched as `cf/conda-forge/linux-64/<fn>` and
    `cf/conda-forge/noarch/<fn>`; artifacts include the records' repodata keys and the packages;
    a duplicate URL in `FETCH` and `LINK` fetched once.
  - `TestCondaEntryForeignURL`: a `FETCH` url on `https://conda.anaconda.org/…` →
    `prefill_resolve_failed`.
  - `TestCondaEntryCodes`: spec `conda-forge::x` → `prefill_spec_invalid`; no `Micromamba` →
    `prefill_tool_missing`; no conda source → `prefill_no_source`; `{"success": false}` →
    `prefill_resolve_failed`; a package `404` → `prefill_not_found`.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `runEntry` dispatches `conda`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): conda prefill from a micromamba dry run against the internal endpoint`.

### Task 10: maven prefill

**Files:**
- Create: `server-agent/internal/mirror/prefill/{maven.go,maven_test.go}`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (dispatch); archtest (`internal/mirror/prefill` gains `internal/mirror/maven`)

**Interfaces:**
- Consumes: Task 3 (`maven.ValidCoordinate`), Task 8 (`newTree`, `writePrivate`, `Options.Mvn`, `Options.Getenv`), `entryEnv.records`, `primarySource`.
- Produces: `const mavenDependencyPlugin = "org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get"`.
- **maven entry** (`mavenEntry`):
  - Refusals: `!maven.ValidCoordinate` → `prefill_spec_invalid`; `Mvn == ""` →
    `prefill_tool_missing`; no maven source → `prefill_no_source`.
  - Tree per run (`op-mirror-maven-`), shared by the run's entries; `<tree>/settings.xml` (0600,
    every value XML-escaped):
    ```
    <settings>
      <localRepository><tree>/repo</localRepository>
      <interactiveMode>false</interactiveMode>
      <mirrors><mirror><id>op-ai-mirror</id><mirrorOf>*</mirrorOf><url><internalBase><maven>/</url></mirror></mirrors>
    </settings>
    ```
  - Env exactly: `PATH=<dir of Mvn>:/usr/local/bin:/usr/bin:/bin`, `HOME=<tree>`, `LC_ALL=C`,
    `MAVEN_SKIP_RC=true` (no `/etc/mavenrc`), `MAVEN_OPTS=`, `MAVEN_ARGS=`, plus
    `JAVA_HOME=<value>` when `Getenv("JAVA_HOME")` is absolute. Args exactly:
    `["-B","-q","-s",<tree>/settings.xml,"-gs",<tree>/settings.xml,mavenDependencyPlugin,"-Dartifact="+<spec>,"-Dtransitive=true"]`.
  - After the call: its new records of the maven source → the entry's artifacts (artifacts,
    POMs, sidecars, metadata; the plugin's own files included), progress; exit ≠ 0 →
    `prefill_resolve_failed`; not found → `prefill_tool_missing`.

- [ ] **Step 1: Write the failing tests** (fake `Run`, fake `fetched` appending records between calls):
  - `TestMavenEntryPrivateTree`: args and env exactly; `settings.xml` holds the endpoint URL
    with the run token and the tree's repo; `-gs` names the same file; `JAVA_HOME` passed only
    when absolute (`relative/jdk` → absent); no argument contains `/r/`.
  - `TestMavenEntryReportsRecords`: records of `maven-central` between the calls → artifacts per
    holder; records of another source ignored; two entries → two calls, one tree.
  - `TestMavenEntryCodes`: `a:b:1.0-SNAPSHOT` → `prefill_spec_invalid`; no `Mvn` →
    `prefill_tool_missing`; no maven source → `prefill_no_source`; exit 1 →
    `prefill_resolve_failed`, the next entry still runs.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `runEntry` dispatches `maven`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/ && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): maven prefill with dependency:get against the internal endpoint`.

## Phase B — Gateway (`gateway/backend`)

### Task 11: Types, prefill checks, profile rule, client config key, report bounds

**Files:**
- Modify: `gateway/backend/internal/portal/{service_mirror.go,service_mirror_prefill_spec.go,service_mirror_document.go}` and tests; create `service_mirror_prefill_spec_pkg_test.go`
- Modify: `gateway/backend/internal/gateway/agent_transfers.go` and test

**Interfaces:**
- Consumes: the agent descriptors of Tasks 2–4 (`tool`, `primary`, target fields), Task 5's env names, Task 6's flags.
- Produces:
  ```go
  const (mirrorCondaType = "conda"; mirrorNPMType = "npm"; mirrorMavenType = "maven"; mirrorCondaChannelField = "channel")
  func checkCondaPrefillSpec(spec string) (string, string) // canonical = trimmed; the agent's conda.ValidSpec, re-implemented
  func checkNPMPrefillSpec(spec string) (string, string)   // npm.ValidSpec
  func checkMavenPrefillSpec(spec string) (string, string) // maven.ValidCoordinate
  // mirrorPrefillSpecCheckers gains the three (canonicalIsSubject); no coverage rule
  // mirrorProfileRules gains conda: checkMirrorSetupListCap + unique channel
  // mirrorClientConfigKeys gains conda: {mirrorCondaChannelField}
  // gateway/agent_transfers.go: maxMirrorClientEnvEntries 16 → 32, maxMirrorClientSetupFlags 8 → 16,
  //   mirrorEnvNameRE = ^[A-Za-z][A-Za-z0-9_]*$
  ```
- Rules:
  - The three checkers mirror the agent's validators byte for byte (comment naming the agent
    file each mirrors, as the pypi screen does); a refusal reason is a fixed text per type
    ("not a conda package spec", "not an npm package spec", "not a Maven coordinate").
  - conda profile rule: more than 16 conda sources → the list-cap text; two conda sources whose
    `channel` is equal → "two conda sources for channel %q in one profile"
    (`ErrMirrorProfileConflict`).

- [ ] **Step 1: Write the failing tests:**
  - `TestCondaPrefillSpec`, `TestNPMPrefillSpec`, `TestMavenPrefillSpec` tables: the agent tests'
    accepted and refused examples of Tasks 2–4, identical lists.
  - `TestProfileTwoCondaSourcesSameChannelRefused` → `ErrMirrorProfileConflict`; different
    channels → ok.
  - `TestTargetFieldsSharePythonVersion`: a profile with pypi and conda validates
    `{platform: linux-x86_64, python_version: 3.12, conda_subdir: linux-aarch64}` and fills
    `conda_subdir: linux-64` when absent; conda alone without `python_version` → valid;
    `python_version: 2.7` → refused (both patterns).
  - `TestClientSectionCondaChannel`: an agent with `mirror_oci_ports` → the conda route carries
    `config {"channel":"conda-forge"}`; npm and maven routes no config.
  - `gateway` `TestMirrorClientCapsPackageBounds`: a container env of 17 entries including
    `npm_config_registry=http://172.17.0.1:7480/npmjs/` is kept; 33 entries → dropped; a setup row
    with the eight flags is kept.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'Prefill|Profile|Target|ClientSection|ClientCaps'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): conda, npm and maven mirror types with prefill checks and widened client bounds`.

### Task 12: Setup command with `--conda`, `--npm`, `--maven`

**Files:**
- Modify: `gateway/backend/internal/portal/service_mirror_keys.go` and `service_mirror_test.go`

**Interfaces:**
- Consumes: Task 11 (`mirrorCondaType`, `mirrorNPMType`, `mirrorMavenType`, `mirrorCondaChannelField`), `mirrorSetupInput`/`newMirrorSetupInput` (service_mirror_keys.go:166-180), `mirrorPrimarySources` (:407), `systemToolsArgs` (:236), `shellQuote`.
- Produces:
  ```go
  const (mirrorSetupFlagConda = "conda"; mirrorSetupFlagNPM = "npm"; mirrorSetupFlagMaven = "maven")
  type mirrorSetupConda struct{ name, channel string }
  // mirrorSetupInput and mirrorSetupProfile gain: conda []mirrorSetupConda; npm, maven string
  func mirrorPackageSources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, configs map[string]map[string]string) (conda []mirrorSetupConda, npm, maven string)
  ```
- Rules:
  - `mirrorPackageSources`: conda sources in profile order with their decoded `channel` (≤ 16;
    a source without a valid channel skipped); npm and maven: the primary source of the type, else
    the first.
  - The system-tools part appends, after `--hf`, each only when the binary's flags include it:
    `--conda NAME=CHANNEL,…` (one `shellQuote`d value), `--npm NAME`, `--maven NAME`. The part is
    emitted when any of pypi, hf, conda, npm or maven can be expressed; without pypi it needs
    `no-pypi` (else no part, as today).

- [ ] **Step 1: Write the failing tests:**
  - `TestSetupCommandsPackageTools`: profile pypi (primary), `cf` (conda, channel `conda-forge`),
    `npmjs`, `maven-central`; all eight flags →
    `sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --conda cf=conda-forge --npm npmjs --maven maven-central`.
  - `TestSetupCommandsPackageOnly`: profile npm only → `… --system-tools --no-pypi --npm npmjs`;
    a binary without `npm` → no command; without `no-pypi` → no command.
  - `TestSetupCommandsCondaOrder`: two conda sources → `--conda a=main,cf=conda-forge` in profile order.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run SetupCommand`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; keep the package part in its own function under the complexity cap.
- [ ] **Step 4: Run** `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror-setup commands for conda, npm and maven`.

## Phase C — Portal (`gateway/frontend`)

### Task 13: conda, npm and maven prefill editors

**Files:**
- Modify: `gateway/frontend/src/components/mirror/PrefillSpecFields.tsx` and test, `components/MirrorProfilesSection.test.tsx`, `src/i18n.ts`

**Interfaces:**
- Consumes: Task 11 (the gateway's spec rules), the descriptors' target fields.
- Produces:
  ```ts
  export function validCondaSpec(spec: string): boolean // the gateway's conda rule
  export function validNpmSpec(spec: string): boolean   // the gateway's npm rule
  export function validMavenCoordinate(spec: string): boolean
  ```
- `conda` rows: `CheckedSpecField` (`mirrorPrefillCondaSpec`, `mirrorPrefillCondaSpecHelp`,
  `mirrorPrefillCondaSpecInvalid`) with the line
  `mirrorPrefillCondaSubdir(target.conda_subdir || 'linux-64')`; `npm` rows (`mirrorPrefillNpmSpec`,
  `…Help`, `…Invalid`) with `mirrorPrefillNpmPlatform(target.npm_os || 'linux', target.npm_cpu || 'x64')`;
  `maven` rows (`mirrorPrefillMavenCoordinate`, `…Help`, `…Invalid`). The mode switch gains the
  three types.
- New i18n keys (de and en): the nine field keys above, `mirrorPrefillCondaSubdir` and
  `mirrorPrefillNpmPlatform` (functions). Help texts (en): conda "A package spec such as
  numpy>=1.26 or pytorch 2.5.*; the channel comes from the profile."; npm "A package with an
  optional version range, such as express@^4 or @types/node@22."; maven
  "groupId:artifactId:version, optionally :packaging:classifier; no SNAPSHOT versions."

- [ ] **Step 1: Write the failing tests:**
  - `PrefillSpecFields.test.tsx`: `validCondaSpec('numpy>=1.26') === true`,
    `validCondaSpec('conda-forge::numpy') === false`; `validNpmSpec('@types/node@22') === true`,
    `validNpmSpec('npm:x@1') === false`; `validMavenCoordinate('org.slf4j:slf4j-api:2.0.16') === true`,
    `validMavenCoordinate('a:b:1.0-SNAPSHOT') === false`; a conda row with
    `target {conda_subdir: 'linux-aarch64'}` shows "linux-aarch64"; typing `a:b` in a maven row
    shows the invalid text and still calls `onChange('a:b')`.
  - `MirrorProfilesSection.test.tsx`: saving an npm row sends `{type: 'npm', spec: 'express@^4'}`.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run PrefillSpecFields MirrorProfilesSection`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): conda, npm and maven prefill entries`.

## Phase D — Documentation

### Task 14: Architecture docs and ADR-143

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-mirror.md`, `docs/architecture/09-architecture-decisions.md`, `docs/architecture/reference/api-surface.md`, `docs/architecture/reference/openapi.yaml`, `docs/architecture/cross-cutting/configuration.md`, `docs/architecture/reference/config-env.md`, `docs/architecture/cross-cutting/agent-runtime-manager.md` (the bump paragraph, the mirror configuration in a distro), `docs/architecture/cross-cutting/storage-servers.md` (helper feature table), `docs/architecture/cross-cutting/security-auth-rbac.md` (mirror threat rows), `docs/architecture/cross-cutting/licensing.md` (only if it lists agent dependencies by name), `server-agent/README.md`

**Interfaces:** Consumes everything above; produces no code.

- [ ] **Step 1: storage-mirror.md**: intro and §1 (eight types); §3.2 descriptor table rows for
  `conda` (tool `micromamba`, `base_url` plus `channel`, preset `conda-forge`), `npm` (`npm`,
  primary, `npmjs`) and `maven` (`mvn`, primary, `maven-central`), the shared `python_version`
  and the new target fields; new **§3.11 "The npm adapter"** (routes, the two packument keys and
  `Accept`, the sentinel rewrite and absolutizing from `X-OP-Mirror-Base`, the fallback base,
  tarball verification and the lockfile path, keys and ping, what is not served), **§3.12 "The
  maven adapter"** (routes, the sidecar rule, metadata check and computed sidecars, snapshots and
  listings not served) and **§3.13 "The conda adapter"** (the channel segment, byte-exact
  repodata with ETag/304, the size bound and `.zst`, the package index and its bound and rebuild
  rule, shards/jlap/labels not served); §3.3/§3.4 the core's SHA-512/SHA-1 checks,
  `MetaStream` and held artifacts; the integrity table rows (npm tarball: every SRI hash and
  `shasum`; maven artifact: `.sha1`, else `.sha256`; conda package: the held repodata's `sha256`;
  MD5 never); §6 the three files, the XML marker, the four environment names and the env levels
  (`EnvNamesV1`, `EnvNamesHF`, `EnvNames`), primary-only for npm and maven, the `.condarc` keys;
  §7 the helper feature `mirror_conda_npm_maven` and the per-file header; §8 the three flags,
  the three system files, the Maven skip rule, state version 4, the flags a binary reports and
  the outdated rule; §9 the three prefill tools with their trees, arguments, environment and
  results; §11 the conda `channel` client config key and the raised report bounds; §12 the
  portal editors; §13 trust (npm signatures pass unchanged, Maven `.asc` passed through unverified,
  SHA-1 where it is all upstream publishes); §14 limits (scoped npm registries and extra npm or
  maven sources are not configured on clients; tarballs off the registry base not mirrored;
  conda labels, sharded repodata, CEP-15 `base_url` channels; plain repodata over 256 MiB;
  Maven snapshots, listings and `archetype-catalog.xml`; `/etc/npmrc` read by Debian's npm only;
  `/etc/maven/settings.xml` only for distribution Maven; npm audit and search refused); §15 no
  new codes (state which existing codes the new adapters use).
- [ ] **Step 2: ADR-143** "conda, npm and Maven join the storage mirror: npm packuments are
  rewritten to a sentinel base and absolutized per request, Maven artifacts are verified against
  their published sidecars, conda packages against a bounded index of the held repodata, and
  prefill reads what the tools resolved" — context (the facts: no conda URLs to rewrite, 481 MB
  repodata, npm 11 full packuments and lockfile behaviour, Central's sidecars), decision (R4-2 to
  R4-14 with their refinements; no Features flag, 0.32.2), alternatives (page-relative tarball
  links, which npm cannot resolve; one packument form; streaming every repodata through a new
  streamed-refresh path; scanning repodata per request; `npm install`/`micromamba
  --download-only`/`go-offline`; `/etc/environment` for npm), consequences (index memory, the zstd
  dependency, SHA-1 as Central's only published hash, the setup rerun when a profile's conda,
  npm or maven sources change).
- [ ] **Step 3: reference docs**: api-surface and openapi (the conda/npm/maven prefill spec forms,
  the conda `channel` in a client route's config, the setup flags `conda`/`npm`/`maven`, the
  widened container-env rule and bounds); config-env and configuration (`mirror_tool_npm`,
  `mirror_tool_mvn`, `mirror_tool_micromamba` with env names); agent-runtime-manager (the
  `0.32.1 → 0.32.2` bump paragraph; the distro section lists the new helper feature and files);
  storage-servers helper table (`mirror_conda_npm_maven`); security-auth-rbac (the manipulated-file
  row gains npm, Maven and conda hashes; a forged npm/conda/Maven signature is the client's to
  check; the system-files row gains the three files); README (`mirror-setup` flags and files, the
  three tool settings, the client files).
- [ ] **Step 4: Run** `scripts/check-docs.sh`. Expected: PASS (the branch-local plan and spec naming
  the spec path are the only tolerated failures, as in Phases 1–3).
- [ ] **Step 5: Commit** `docs: storage mirror phase 4 (conda, npm, maven) and ADR-143`.

---

## Self-review notes

| Spec | Tasks |
|---|---|
| §2 G7 user-level conda, npm, Maven config; G8 prefill with all dependencies | T5, T6 (files, env), T8–T10 (prefill) |
| §3 Anaconda terms (no defaults preset), no root, WSL helpers | T4 (only `conda-forge` preset), T5 (`default_channels` to the mirror), T6 (helper feature), T7 (manual sudo) |
| §5.1 types `conda`, `npm`, `maven`, presets, conda channel name, no hard-coded lists | T2–T4, T11 (generic descriptors, per-type registries) |
| §5.2 profile target: conda subdir and Python version, npm os/cpu | T4 (target fields), T2, T11 (`TestTargetFieldsSharePythonVersion`) |
| §5.3 tool paths `mirror_tool_npm`, `mirror_tool_mvn`, `mirror_tool_micromamba`; rewrite npm tarballs and conda repodata where it carries URLs; integrity: npm `integrity`, Maven sidecars, conda `sha256`; TTLs; offline answers | T8 (settings), T2 (rewrite), T4 (no URLs to rewrite, R4-7), T1–T4 (checks), T2–T4 (TTLs, miss-offline) |
| §5.4 gateway data, documents, portal | T11, T12, T13 (no new table: configs carry the channel) |
| §5.5 `.condarc` channels/custom_channels/default_channels, `.npmrc` registry, `~/.m2/settings.xml` `mirrorOf *`; ownership marker; `OP_MIRROR_<TYPE>_URL`, `npm_config_registry` | T5, T6 |
| §5.6 `--system-tools`: `/etc/npmrc`, `/etc/conda/.condarc`, Maven's global `settings.xml` when installed; exact `--remove`; rerun on profile change | T7, T6 (outdated rule), T12 |
| §5.7 prefill: conda specs (subdir, Python), npm specs (os/cpu), maven coordinates; tools run as the agent user against the internal endpoint; fan-out | T8–T10 (fills through T2–T4 routes) |
| §5.9 trust: every published hash, signed metadata unchanged | T1–T4, T14 |
| §7 items 2, 3, 9, 11, 12, 13, 15 | T2–T4, T5–T6, T8–T10 |
| §8 item 4 | the whole plan |

Not in this phase: §5.8 sync.

Deliberate decisions to confirm (spec text vs this plan):
- **Version 0.32.2, not 0.33.0** (R4-1): no `agent.Features` flag is needed, and AGENTS.md ties MINOR to one.
- §5.3 "conda `repodata.json` where it carries URLs" → no rewrite (conda-forge carries none, observed);
  CEP-15 `base_url` channels are a §14 limit (R4-7).
- §5.5's `.condarc` mapping is made concrete by serving each channel below its channel name
  (R4-7) and setting `channel_alias` to the forwarder root (R4-9).
- §5.7's tools: `npm install --package-lock-only` + fetch, `micromamba create --dry-run --json` +
  fetch, `mvn dependency:get` instead of `npm`, `micromamba create --download-only` and
  `mvn dependency:go-offline` (R4-10).
- §5.9 "every hash the upstream published" is refined to every hash of SHA-1 or stronger that the
  adapter reads: MD5 is never a check, and Maven uses `.sha1` (else `.sha256`) rather than
  probing every sidecar (R4-6).
- npm and Maven clients use the primary source only (R4-9).
- `/etc/npmrc` covers Debian's npm only; no `/etc/environment` entry for npm (R4-13).

## Carried to later phases

- Phase 5 (sync): npm tarballs, conda packages and Maven artifacts are immutable artifacts and
  sync as such, and `Env.HeldArtifact` serves a synced one without its metadata; packuments,
  repodata, `channeldata.json`, `maven-metadata.xml`, the npm keys and Maven sidecars are
  metadata and do not sync (a client's `.sha1` request to a peer holding only the synced jar is
  a miss, answered `miss-offline` offline so the forwarder fails over). Whether to sync Maven
  sidecars with their artifacts is phase 5's call.
- Later: npm scoped registries (a `scope` config field) and Maven per-repository mirrors
  (`mirrorOf <id>`); conda labels; CEP-15 `base_url` rewrite; sharded repodata.
