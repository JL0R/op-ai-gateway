# Workload images: build, store and roll out from the portal (#591)

Status: for approval. Branch-local working file (removed before the pull request); the
lasting decisions move into `docs/architecture/` and ADRs as the phases land.

## 1. Intent

Operators update the gateway with `git pull`, `docker compose build agent-builder &&
BUILD_AGENTS=true docker compose up -d` and `docker compose up --build -d`. The agent binaries,
the VM guest bundle and the VSIX come with that update, but workload images do not:

- the operator builds `images/agent-codex` by hand;
- pushes it to a registry they run themselves;
- copies the digest into every agent template;
- and keeps the registry reachable from every workload server.

That is the only external dependency left in an otherwise self-contained deployment, and the
step where versions drift between servers.

**What the operator wants (the user's words, condensed):** as few external dependencies as
possible, so images live on the **storage servers**. A new version has to reach the workload
servers essentially automatically, and whatever is left must take few clicks. If anything goes
wrong anywhere, the operator must see it.

The result:

- the reference images are **built with the gateway update** in the same `agent-builder` run,
  without a new command;
- the gateway **imports** them into storage;
- the gateway **pre-copies** them onto the workload servers that use an older version;
- each agent template or container definition then **switches**:
  - automatically when its auto-update switch is on and it is idle;
  - otherwise by one click on a "new version available" hint, with a preview and a rollback;
- every step reports a state and a stable reason, and the portal shows problems in one place.

## 2. Goals, non-goals, anti-goals

**Goals**

1. Reference images (first `agent-codex`) are built by the `agent-builder` run and offered by
   the gateway, with no registry involved.
2. A storage package kind **`image`**: an OCI image (multi-platform index) in the storage
   catalog, filled from the reference build automatically or from an uploaded OCI archive
   (portal and API, so any external pipeline can automate it).
3. An **image catalog** in the portal:
   - each image's versions with index digest, platforms, sizes, origin and build data;
   - which definitions pin which version;
   - "newer version available".
4. **Rollout** to workload servers as storage copy jobs:
   - the target pulls from the storage server and verifies every blob;
   - it imports locally, into Docker through the Engine API image load, or into the VM blob
     store with the rootfs prepared ahead;
   - progress is shown per server.
   - The path is the same for Docker and VM hosts and does not depend on #571.
5. **Switch**, for agent templates and workload container definitions:
   - a one-click move to a new version with a preview;
   - a rollback to the previous version;
   - a per-definition **auto-update** switch, and a "new version" hint where it is off.
6. **Monitoring**:
   - one end-to-end state model with stable reason codes;
   - drift detection with self-healing;
   - stall detection;
   - a problems overview in the portal;
   - structured logs and tracing spans at every step.

**Non-goals (this project)**

- A build workload, that is building images from git inside the system. It is a later,
  separate project that would feed the same catalog.
- Pulling images from a registry into storage. The mirror's OCI code makes this possible later.
- Publishing images to GHCR or another registry, and a project release pipeline.
- Signatures and provenance attestations. The trust root is the operator's own build from
  their git checkout, plus authenticated upload; digests bind everything after that.
- Changing the agent-local allowlist from the gateway.
- Images for the model runtime (`server_agent` AI servers); this is workload-only.
- Kubernetes deployment of the build step. The k8s manifests keep working without images.

**Anti-goals (a failure even if everything else works)**

- The gateway alone making a workload server run an image the host's operator did not permit.
  `workload_docker_allowed_images` stays the only gate.
- Any image byte reaching a workload server unverified against its digest, or a loaded image
  whose identity differs from the catalogued digest.
- An automatic switch that ends a live agent session or an in-flight container request.
- A silent failure:
  - a rollout step, an import, a drift or an auto-switch that is stuck or failed;
  - a reference build that did not produce an image;
  - any of these without a visible state and reason in the portal.
- The garbage collector removing an image that was pre-copied for an upcoming switch, or the
  previous version that a rollback needs.
- A plain gateway rebuild with no image change producing a "new version".

## 3. Constraints (fixed by the issue and the user)

- The agent's local image policy decides (Workload Containers §3.2); the portal may only
  explain it.
- Digest pinning stays. Tags or version labels only help to find a digest.
- `registry_auth` stays write-only and sealed. Storage-delivered images need no registry
  credential.
- No image builds inside the gateway process. The build runs in the `agent-builder` image
  build, on the operator's host, as the guest bundle already does.
- Bytes on the copy path go storage → target directly, never through the gateway (ADR-135).
- New agent behaviour is gated by an agent feature flag (append-only registry, minor version
  bump). An agent without it is sent nothing new, byte-identical on the wire.

## 4. Approaches considered

**Where images come from first.** The user chose storage over the operator's own registry or
project releases, to keep external dependencies minimal. New versions arrive with the
gateway update, so the reference build in the `agent-builder` comes first, and upload second.

**How the `agent-builder` builds the image.** It is a container without a Docker daemon.

| | Chosen? | Trade-off |
|---|---|---|
| **A. A build stage in `Dockerfile.agent-builder`**: the host's BuildKit builds the `agent-codex` stages while `docker compose build agent-builder` runs. `build-agents.sh` packs the stage's filesystem into an OCI image with a deterministic packer | **Chosen by the user** | No Docker socket in a container and no new command. The image config (entrypoint, user, env, workdir) is restated beside the Dockerfile, and a CI test must keep the two equal. One layer per image at first, so each version transfers in full |
| B. A one-shot compose service with the host's Docker socket that runs `docker buildx build --output type=oci` | Rejected | Real layers, and the Dockerfile is the only source. But a container gets root-equivalent access to the gateway host, and reproducible OCI export needs buildx driver and timestamp settings |
| C. A separate `make` target on the host | Rejected | Adds a command to the update the user runs today |

**How the image gets from storage to the workload server.**

| | Chosen? | Trade-off |
|---|---|---|
| **1. A copy job with a local import**: the target pulls the image package from the storage listener as any package, verifies each blob, and imports it into Docker (image load) or the VM blob store | **Chosen by the user** | No registry, no mirror profile, no per-server reference rewriting, independent of #571, and pre-pull comes with it. New: Docker knows a loaded image only by its ID, so the agent maps digests to IDs and collects the images it loaded |
| 2. The storage server serves the catalog as a registry through the mirror's OCI adapter, and targets pull through their forwarder at start | Rejected | Docker's own pull path. But the reference is rewritten per server (`127.0.0.1:<agent-local port>/…`), so allowlist entries and template strings differ per server. Every server also needs a mirror profile, and VM hosts wait for #571 |

**Pre-pull** (question 3 of the issue) is the copy job itself. The storage mirror's prefill is
not used.

**Verification** (question 2): digests from the build, or from the uploaded archive, bind every
later step. Signatures are deferred until a third-party registry becomes a source.

**Rights** (question 4) reuse the existing rights (§5.11).

## 5. Design

### 5.1 The flow

```text
git pull + docker compose build agent-builder        (host BuildKit builds the agent-codex stage)
  └─ BUILD_AGENTS=true docker compose up -d           build-agents.sh packs /agents/images/…
       └─ gateway (backend) reads /agents/images/manifest.json
            └─ new version?  → import into the image storage servers   [automatic]
                 └─ ready in storage → pre-copy to every workload server
                    whose definitions use an older version of that image [automatic]
                      └─ target: pull from storage → verify → import (Docker load / VM blobs+rootfs)
                           └─ ready on server →
                                auto-update on  : switch when the definition is idle [automatic]
                                auto-update off : "new version available" + one-click switch
                                                  (preview, rollback)
```

Uploaded images enter at "ready in storage". Their rollout targets are the servers whose
definitions use an older version of the same image. A manual rollout to chosen servers is
also possible.

### 5.2 Image names: a reserved registry host

A storage-delivered image is referenced as

```text
op-images.invalid/<name>@sha256:<index digest>
```

- `.invalid` is reserved (RFC 2606) and never resolves, so the reference cannot reach a real
  registry by accident.
- The agent treats this host specially: it **never pulls** such a reference. A missing image
  reads `backoff` / `image_not_delivered`, and the gateway answers that with a copy (§5.10).
- The allowlist entry is the repository `op-images.invalid/<name>`. It is added once per server
  and image name, and stays valid for every later version. The portal shows the exact entry.
- `<name>` follows the distribution name grammar. The reference build uses `agent-codex`; an
  upload names its image.
- The **index digest** is pinned, so one reference works on amd64 and arm64 servers. Each
  target resolves its own platform.
- Unchanged: `workload_docker_allow_gateway_images`, registry references, `registry_auth` and
  today's pull path for every other host.

### 5.3 The reference build in the `agent-builder`

- `Dockerfile.agent-builder` gains the `agent-codex` stages, restated from or shared with
  `images/agent-codex/Dockerfile`; the builder decides how to avoid two copies. The final
  stage copies the image's root filesystem to `/image-rootfs/agent-codex/<arch>/`. Ownership,
  modes, symlinks and hard links are kept.
- `build-agents.sh` runs a small Go packer (`server-agent/cmd/op-image-pack` or similar). It
  writes a deterministic OCI image-layout per image into `/agents/images/<name>/`:
  - **The layer:** one gzip layer per platform. Entries are sorted, mtimes normalized to a
    fixed epoch, and uid/gid and modes taken from the stage. Gzip runs with fixed settings.
  - **The config:** from a checked-in descriptor (`images/agent-codex/image.json`: entrypoint,
    user, workdir, env including the base image's `PATH` and `NODE_VERSION`, and the label
    `org.opencontainers.image.version` = the codex-acp version), plus the platform.
  - **Volatile metadata stays out of the image.** The git revision, the build time and the
    builder host go into the manifest (and so into the catalog) only, never into the config or
    an annotation. A gateway commit that does not change the image's content therefore gives the
    same digest.
  - **The structure:** an image manifest per platform and an OCI index over them.
  - **The packer strips volatile paths** before packing:
    - `/var/log/*`, `/var/cache/apt`, `/var/lib/apt/lists`, `/var/cache/debconf/*-old`;
    - npm's cache and logs (`/root/.npm`), `/tmp/*`;
    - the build's own `__pycache__` and `*.pyc`;
    - and it normalizes every mtime.
  - **The reproducibility goal:** the same content gives the same digest.
    - A rebuild with BuildKit's cache gives the same filesystem.
    - A rebuild after a cache prune gives the same digest when `apt-get` and `npm` installed
      the same packages.
    - A changed package gives a new version, which is a real change, for example a security
      update.
    - A CI test builds the stage twice without cache and compares the packed digests. It
      tolerates a difference only when the package lists differ, and then names the files that
      differ.
- **Platforms:** by default the `agent-builder` host's own architecture. Other architectures are
  optional through a build argument and need QEMU binfmt on the host; this is documented. The
  manifest records which platforms were built.
- `/agents/images/manifest.json` (schema 1) lists each image's name, version label, index
  digest, per-platform manifest and config digests and sizes, `built_at` and the git
  revision. It is written mktemp-then-rename like the other manifests.
- **The drift test:** a CI job builds `images/agent-codex/Dockerfile` with `docker build`,
  compares its `docker inspect` config with the descriptor (entrypoint, user, workdir, env,
  ignoring build-only keys), and compares a filesystem listing with the packed layer. The
  existing `agent-image` job runs its entrypoint, ACP smoke and live checks against the
  **packed** image, loaded into Docker, as well. That proves the shipped artifact and not only
  the Dockerfile.
- **A failing stage fails `docker compose build agent-builder`** in the operator's terminal, and
  the old builder image stays. That is visible and safe. With `BUILD_AGENTS=true`, a packer
  failure is recorded in the manifest as `{"name", "error"}` with no image, and the agent
  binaries are still built. The portal shows that error (§5.10).

### 5.4 The storage package kind `image`

- **Kind `image`** (gateway `routing.StorageKindImage`, agent `pkgfmt.KindImage`).
  - Key: `(name, version)`.
  - No category or variant. The platform set is metadata.
  - `storage_packages.kind` has no CHECK, so no schema change is needed for the kind itself.
- **On disk (storage agent):** an OCI image-layout directory
  `<binaries_dir>/../images/<name>/<version>/`, or a new `storage_images_dir`; the builder
  chooses, and the layout stays under an `os.Root`. It holds `oci-layout`, `index.json` and
  `blobs/sha256/<hex>`. The per-volume content store (ADR-153) dedups blobs shared between
  versions and images.
- **Catalog metadata** (a JSON column or a side table):
  - the index digest;
  - per platform: the manifest digest, config digest, layer digests and sizes;
  - the version label, the git revision, the origin (`reference_build` or `upload`) and
    `built_at`.
- **Version:** unique per name. The default is `<version label>-<first 12 hex of the index
  digest>`. Equal content never makes two packages: an import whose index digest is already
  catalogued for that name on that storage server is a no-op.
- **Ingest validation (agent):**
  - `index.json` must be an OCI index or a Docker manifest list, or a single manifest (then
    wrapped in an index);
  - every blob must match its digest;
  - media types must be known;
  - every manifest's config and layers must be present;
  - platforms must be `linux/amd64` or `linux/arm64`;
  - caps apply on the total size and the number of blobs.
  - Failures use the storage error-code scheme (`storage.image_invalid` with a fixed reason).
- **Sources:**
  - **The reference build:** the gateway reads `/agents/images/` (read-only mount) and uploads
    the layout to each image storage server over the existing chunked upload path, as an
    upload job. This is an upload, so bytes pass through the gateway once; that is the existing
    rule for uploads.
  - **An uploaded OCI archive:** a tar of an OCI layout, from `docker buildx build --output
    type=oci` or from `docker save` on Docker 25 and later, which writes an OCI layout. It goes
    through the portal upload dialog or the same API, with an image name and an optional version
    label. The storage agent unpacks it into the layout with the same validation.
- **Which storage servers hold images:**
  - a per-storage-server toggle "workload images";
  - with none set and exactly one storage server present, that server (my call);
  - with none set and several present, the portal shows "choose a storage server for workload
    images" as a problem (§5.10) and imports nothing.
- **Retention:** per image name, the newest 3 versions (a system setting) are kept per storage
  server. A version that a definition pins, or that is the rollback target of a definition, is
  never removed.

### 5.5 The image catalog (gateway)

- An **image** is a name; its **versions** are the `image` packages of that name across the
  storage servers, merged by index digest.
- **"Latest"** is the newest version by **build time**: the manifest's `built_at` for a reference
  build, the upload time for an upload. It must be `ready` on at least one image storage server.
  Import order does not matter, and an older build imported later never becomes "latest".
- **No automatic downgrade.** Hints and auto-update only ever move a definition to a version
  newer than its current one. An older version is reached only by a manual switch or a
  rollback.
- **Used by:** every workload container definition (agent templates included, through their
  definition) whose `image` is `op-images.invalid/<name>@sha256:<d>` for a catalogued digest.
  The view lists the definition, its server and its version.
- **Older version:** a definition on version `v` while `latest` is newer. Definitions on a
  digest that is not catalogued, a registry image for example, get no version hint (but see
  "Moving onto the catalog" below).

**Moving onto the catalog (the first step).** Every definition today pins a registry image, so
the automatic chain needs an entry point:

- **The image picker:** the template and container editors get "choose from catalog": an image
  and a version, default the latest. It writes `op-images.invalid/<name>@sha256:…`. Typing a
  registry reference stays possible.
- **New agent templates** default to the latest `agent-codex` from the catalog when one
  exists, with auto-update **on** (my call: an idle-gated switch never ends live work). An
  existing definition keeps auto-update off until someone turns it on.
- **"Move to the catalog image":** on a definition whose image is not catalogued, the portal
  offers the move when the catalog has an image whose name equals the reference repository's
  last path component, with an optional `op-` prefix dropped. For example `…/op-agent-codex` or
  `…/agent-codex` match `agent-codex`. Otherwise it offers the picker.
  - The move is a normal switch (preview, rollback).
  - The rollback target is the registry reference. It is not held on the server: Docker's
    image may still be there, otherwise it is pulled again as today.
- **The first copy:** selecting a catalog image for a definition, or confirming a move, queues
  the copy to the definition's server. The switch applies once the image is `ready` there
  (§5.8). So the first delivery to a server is always triggered by a definition, or by a manual
  rollout from the catalog.

### 5.6 Rollout to workload servers (copy and local import)

- **The copy job:** the existing copy job (ADR-135) with package kind `image`.
  - The document entry carries the target's platform. The target pulls only that platform's
    manifest, config and layers, plus the index.
  - Copy targets are workload servers (`workload` role, `docker` or `vm` kind) whose agent
    declares the new feature **`workload_images`**. Other targets read
    `copy.agent_too_old`, as `storage_versions` does today.
- **Pre-checks at admission, before any byte moves (target agent):**
  - **The allowlist:** the repository `op-images.invalid/<name>` must be allowed. Otherwise the
    job fails `image.not_allowed`, and the report names the exact entry to add.
  - **The disk:** the free space of the image root must hold the platform's bytes plus Docker's
    unpacked estimate (twice the layer sizes). Otherwise `install.no_space`.
  - **The platform:** the image must offer the host's platform. Otherwise `image.no_platform`.
  - **The backends:** at least one workload backend must be present (`workload_allow_docker` or
    `workload_allow_qemu`). Otherwise `copy.kind_not_configured`.
- **Staging:**
  - under an agent-local image root, by default `<workload state dir>/images`, overridable by
    the file or env setting `workload_image_dir` (my call);
  - verified blob by blob;
  - written to the ledger like any package, so the existing ledger and restart reconciliation
    apply.
- **The hand-over:**
  - After the verified install, the installer calls a new `Options.OnInstalled(Record)` hook.
    The wiring hands image records to the workload runtime's **image store**
    (`wlrt/images`, new). The hook runs in the job's flow, and the job reports `done` only once
    the import is through.
  - **Docker:** the agent reads which image store the daemon uses (`GET /info`: the containerd
    snapshotter in `DriverStatus` means the containerd image store, the default of fresh
    Docker 29 installs; otherwise the classic store) and imports accordingly. **Both stores are
    supported.**
    - **Classic store:**
      - the agent streams a docker-archive tar (`manifest.json` with `Config`, `Layers` and
        `RepoTags: ["op-images.invalid/<name>:<version>"]`) from the staged blobs to
        `POST /images/load` (Engine API 1.41);
      - the identity check: `GET /images/sha256:<config digest>/json` must exist, and its ID
        must equal the config digest.
    - **Containerd store:**
      - the agent streams the platform's OCI layout (the index narrowed to the host's platform,
        or the full index) to `POST /images/load`, which keeps manifest digests in this store;
      - the identity check: the loaded image's ID must equal the loaded index or manifest
        digest, and its inspected config digest the catalogued one.
    - A failed identity check removes the image again and fails `image.import_mismatch`.
    - The agent records, in a persisted local index (`server-agent-images.json`, `0600`),
      `index digest → {store kind, platform manifest digest, config digest, Docker image ID}`.
      Start and collection use the ID that index holds.
    - A daemon whose image store changes later (classic to containerd) loses the images. That
      is detected as drift and healed by a re-copy (§5.10).
  - **VM:**
    - the store registers the layout as a local image source behind the existing
      `vm.ImageSource` seam (the "disk source" its comment anticipates);
    - layers go into `<workload_vm_dir>/blobs/sha256/`;
    - the store then **prepares the rootfs ahead** in the preparation VM (state `preparing`), so
      the first start waits for neither download nor preparation.
- **Start:** for an `op-images.invalid/…` reference, `createOrPull` asks the image store:
  - Docker: present → create by image ID (`sha256:<config>`); missing → `image_not_delivered`;
    never a pull;
  - VM: `Lookup` through the disk source; no registry.
  - The allowlist and digest checks of §3.2 run exactly as before, on the reference as named.
- **Collection:**
  - The image store removes an image it imported once no current spec, no held instance and no
    **held image** (§5.7) names it, for Docker and VM alike.
  - The index is persisted, so collection survives agent restarts; today's in-memory `pulled`
    map does not.
  - Images it did not import are never touched.
  - **The existing VM collector must change, not only gain a neighbour.** Today it removes every
    rootfs and blob that no current VM entry and no held VM names, also at the startup sweep
    (Workload Containers §14.3). It must also keep everything a `held_images` entry names.
  - The startup sweep runs before the first document only with the cached document's
    `held_images`, so it never collects a `next` or `rollback` image prepared earlier.
- **Ledger and inventory:**
  - Image records live in the ledger (restart reconciliation) under their own kind. They are
    **not** listed as installed packages (Storage Servers §19) and cannot be deleted there.
  - Their lifetime belongs to the image store and `held_images`.
  - Staging is `<image root>/.staging/<job>/`.
  - The space verdict needs a disk sample for the image root, so the agent reports that volume
    in its disk telemetry as it does for the install directories, plus Docker's data root when
    it can read it.
- **States per (image version, server):**
  - the steps: `queued` → `copying` (bytes, rate) → `verifying` → `importing` → `preparing`
    (VM only) → `ready`;
  - or `failed` with a code;
  - later `missing`, when drift is detected (§5.10).

### 5.7 The workload document: held images

The workload document (Workload Containers §2) gains `held_images` with entries
`{"image": "op-images.invalid/<name>@sha256:…", "reason": "next" | "rollback"}`:

- **`next`**: a version pre-copied for a pending switch;
- **`rollback`**: the version a definition switched away from, held until the next successful
  switch of that definition (one previous version per definition).

An agent without `workload_images` gets no key, so the document is byte-identical. The list
does not enter any `spec_hash`.

### 5.8 Switching definitions

- **One-click switch**, from the image catalog, from a definition or in bulk:
  - **The preview:** for each selected definition, the server, the current and the target
    version, whether the target is `ready` on that server (otherwise the switch waits and says
    so), and the live sessions or instances that would end now.
  - **The confirmation:** the switch is recorded in `workload_image_switches` (id, definition,
    from, to, by, mode `manual`/`auto`/`rollback`, state, times, error) and applied by
    rewriting the definition's `image`. That is the existing update path: the push, and
    `dropIfChanged` for agent templates.
  - A manual switch to a target that is not yet `ready` on the server is **queued**: it starts
    the copy and applies once `ready`. It never applies early, which would cause a start-time
    `image_not_delivered`.
- **Auto-update**, a new boolean `image_auto_update` on `workload_containers` (one migration),
  shown on agent templates and container definitions. It is **off** for existing definitions
  and for new generic or MCP definitions, and **on** for new agent templates created from the
  catalog (§5.5):
  - When on and a newer version is `ready` on the definition's server, the switch is applied
    only when **nothing live is interrupted**:
    - **An agent definition:** the gateway applies it when the definition has no live session
      (`ActiveAgentSessions`). The idle check and the apply happen under one lock per
      definition, with the session start taking the same lock, so a session starting in
      between either holds the switch back or lands on the new instance.
    - **A generic or MCP definition** (`on_demand`, `pinned` or `manual` alike): the gateway
      sends the new spec with `"apply": "when_idle"` on the document entry, only to an agent
      with `workload_images`.
      - The agent keeps the running instance on the old spec until it has no in-flight request,
        open WebSocket, open stdio relay or waiting request.
      - It then recreates it. The agent knows this exactly (Workload Containers §3.4), the
        gateway does not.
      - While waiting it reports `switch_pending`. A stopped instance takes the new spec at once.
      - So a `pinned` container switches in its first quiet moment, with a short restart, but
        never while serving.
    - **Never idle:** a definition still waiting after 24 h raises a warning "waiting for idle
      since …" with a "switch now" button. Long agent sessions (`max_session_seconds` up to 30
      days) are covered by this. No maintenance windows (§8).
  - **Auto-rollback** (my call): if an auto-switched definition's first start on the new version
    ends in `start_failed`, `crashed` or `backoff` with a start or image reason within its
    startup timeout plus 5 minutes, the gateway switches it back to the held rollback version.
    It records `rolled_back` with the cause, and marks the version `failed on <server>`, which
    stops further auto-switches to it on that server until a manual switch.
- **The hint:** definitions without auto-update that are on an older version show "new version
  available" with the version and a switch button: in the template and container lists (a
  badge), in the editor and in the image catalog.
- **Rollback:** one click on a switched definition goes back to the held previous version. It
  is immediate, because the version is still on the server.

### 5.9 Automatic import of the reference build

- The gateway reads `/agents/images/manifest.json` at start and whenever its mtime changes.
  This is a **new** 60 s poller: the binaries manifest is read on demand today
  (`loadAgentManifest`), with no polling.
- **For each image version not yet in the catalog of the image storage servers,** it starts the
  import (§5.4). When `ready`, it queues pre-copies to every workload server with a definition
  on an older version of that image (`held_images` reason `next`).
- **Idempotent:** a manifest version already imported, or already being imported, starts
  nothing. A failed import is retried with backoff (1 min doubling to 1 h), and its state is
  visible.
- The system setting "import reference images automatically", default **on**, can turn this off.
  A manual "import now" button then remains.

### 5.10 Monitoring

**Principle:** every step has a persisted state and a stable reason code. Nothing that can go
wrong is visible only in a log.

- **One state model** across the steps:
  - build (manifest entry or error);
  - import (upload job);
  - copy and import per server (copy job plus the target's phases);
  - switch (switch record).
  - Codes are new stable codes (`image.*`) plus the existing `storage.*`, `copy.*` and
    `install.*` codes. Each code has a fixed operator text and remedy in the docs table, the
    style of Workload Containers §10.
- **Drift and self-healing:** the agent reports its image store in the workload part of the
  telemetry sample: per held or used image, the digest and the state `present`, `importing`,
  `preparing`, `missing` or `failed` with a code. The gateway compares that with the desired
  set (the images definitions use, plus `held_images`):
  - **desired but not reported:** an `image_not_delivered` at start, a pruned Docker image, or
    a wiped VM blob store. The state is `missing`, and the gateway starts a re-copy
    automatically, bounded at 3 attempts per 24 h per (image, server), then `failed` and
    needing attention;
  - **reported `failed`:** the code is shown, and nothing retries automatically except as above.
- **Stall detection:**
  - a copy with no progress for 10 minutes is `stalled` (shown, then cancelled and retried
    once);
  - an import or preparation over its bound (Docker load 15 min; VM preparation as today, 6 min)
    is `failed` with a timeout code;
  - an auto-switch waiting more than 24 h for idleness is a warning "waiting for idle since …",
    with a "switch now" button.
- **Predicted refusals before a rollout:** servers that would refuse the image because of a
  missing allowlist entry, a missing platform, too little disk, an old agent or an
  offline agent are listed in the rollout preview with their remedy, for example the exact
  `workload_docker_allowed_images` entry. The allowlist verdict comes from the agent, which
  reports, per image name it is asked about or holds, whether its local policy allows the
  repository. The agent never reports the allowlist itself, only the verdict.
- **The problems overview:**
  - an **attention badge** on the Workload images navigation entry, with a count;
  - a problems panel at the top of the image catalog listing every open problem: build error,
    import failure, no image storage server chosen, copy or import failure, stall, drift beyond
    retries, an auto-rollback, an auto-switch waiting too long, a server predicted to refuse,
    and a version older than the latest still in use on a server whose auto-update is off
    (informational, not a problem);
  - each entry has its server, image, version, code, remedy and the action (retry, switch now,
    dismiss).
- **The matrix view** per image: versions × servers with the state per cell; a cell links to the
  copy job and its history (the existing storage job history).
- **Logs and traces:**
  - one structured log line per state change, at gateway and agent, with image, version,
    server, job and code, never a path or registry text;
  - an OpenTelemetry span per rollout step on the gateway (the existing opt-in tracing).
  - Both land in the portal Logs view as today.
- **Push notifications:** none in this project (§8).

### 5.11 Rights

| Action | Gate |
|---|---|
| View the image catalog, versions and used-by | `gateway:use` + workload module + the storage catalog read right on at least one image storage server; used-by only for definitions the caller manages |
| Upload an image, import now, delete a version, mark a storage server for images | the storage catalog management right on that storage server (as uploads today) |
| Roll out to a server (manual copy from the catalog) | the storage catalog read right on the source + **the workload right on the target** (`authorizeWorkloadServer`). Not `authorizeServer`: it requires the `ai` role, which a workload-only server lacks (`portal/service.go` `authorizeServer`; Storage Servers §16.1). Image copies therefore get their own target check, and the AI-server copy path stays as it is |
| See the "new version" hint, pick a catalog image in an editor, switch, roll back or set auto-update on a definition | the definition's right: the workload right on its server (generic and MCP) or template management (agent templates). No storage right is needed: the hint and the picker show only the image names and versions (no storage server data) |
| The system settings (auto import, retention) | `system` |

The automatic steps (import, pre-copy, auto-switch, self-heal) run as the system on behalf of
the settings and switches that someone with the rights above turned on. Each records
`initiated_by: system:image-rollout`. **The copy a switch needs** (the target is not yet `ready`
on the definition's server) also runs as `system:image-rollout`. The definition's right is
enough, because the copy brings only a catalogued image to a server that person already
manages.

### 5.12 API sketch (the builder may refine names)

- `GET /api/portal/workload-images`: images with versions, platforms, origin, latest, the
  used-by count and the problem count.
- `GET /api/portal/workload-images/{name}`: versions × servers matrix, used-by and problems.
- `POST /api/portal/workload-images/uploads`: an upload of an OCI archive (the chunked upload
  protocol of Storage Servers §10) with name and version label.
- `POST /api/portal/workload-images/{name}/versions/{version}/rollouts`: `{server_ids}`; the
  answer is the per-server preview with predicted refusals, or the queued jobs with
  `?confirm=1`.
- `POST /api/portal/workload-images/switches`: `{definition_ids, to_version}`; preview, or apply
  with `confirm`.
- `POST /api/portal/workload-images/switches/{id}/rollback`.
- `PUT /api/portal/workload-containers/{id}` and the agent template update gain
  `image_auto_update`.
- `GET /api/portal/workload-images/problems`: the problems list, which also feeds the badge.
- System settings: `workload_images_auto_import`, `workload_images_retention`.

### 5.13 Portal sketch

```text
Workload images                                              [ Upload image ]
┌ Problems (2) ────────────────────────────────────────────────────────────┐
│ ! wl-02  agent-codex 2.16.1-3f9a…  not allowed: add                       │
│          op-images.invalid/agent-codex to workload_docker_allowed_images  │
│ ! wl-05  agent-codex 2.16.1-3f9a…  copy stalled 12 min       [Retry]      │
└──────────────────────────────────────────────────────────────────────────┘
Image          Latest              Platforms     In use        Status
agent-codex    2.16.1-3f9a…  NEW   amd64 arm64   4 of 6 on it  2 problems  ›
my-tool        1.4-a0c2…           amd64         2 of 2 on it  ok          ›
```

The image detail has the matrix (versions × servers), the used-by list with switch and
auto-update toggles, and the version's metadata (digests, sizes, git revision, build time).

The server names in the sketch are placeholders. Every string exists in German and English.

### 5.14 Failure and restart behaviour (summary; full text goes into the chapter)

- **Gateway restart:** switch records, jobs and catalog state are persisted. A queued auto-switch
  or pre-copy resumes. In-memory stall timers restart.
- **Agent restart:** the ledger reconciles staged and committed images; the persisted image
  index re-attaches Docker images by ID; the VM rootfs cache works as today.
- **Storage server offline:** a copy picks another image storage server holding the version
  (§16.3 network path rules), otherwise it waits as `queued` with the reason.
- **Docker pruned by hand:** detected as drift at the next sample or start, then self-heal.
- **Allowlist entry removed later:** the start reads `image_not_allowed` as today, and the
  problems panel shows it with the entry.

## 6. Phases

All five phases ship in **one pull request** (user decision after approval); the phases order the work.

Each phase is shippable, with docs, ADRs and tests, and gated by the feature flag where agents
are involved. The phased plan details tasks per phase.

1. **The storage kind `image` and upload.**
   - Gateway and storage agent: the kind, the layout, validation, the catalog metadata, the
     upload of an OCI archive (portal and API), retention, and the image storage server toggle.
   - Portal: the image catalog (list and versions, no rollout yet).
2. **Copy and local import.**
   - The `workload_images` agent feature: the copy target for images, the pre-checks with the
     allowlist verdict, the `OnInstalled` hook, the image store (Docker load with ID check and
     the persisted index; the VM disk source and the rootfs prepared ahead), the reserved host
     handling in start and collection, `held_images`, and the image state in the sample.
   - Portal: the rollout with preview and predicted refusals, and the matrix.
3. **Switching.**
   - The switch records, preview and apply, rollback, `image_auto_update`, the idle-gated
     auto-switch with auto-rollback, and the "new version" hints.
4. **The reference build and the automatic import.**
   - The `agent-builder` stage, the packer, the descriptor, the manifest, the CI drift test, and
     the `agent-image` job against the packed image.
   - The gateway's manifest reader, the automatic import and the pre-copy.
   - This phase can run in parallel with 1–3 up to the manifest; the import needs phase 1.
5. **Monitoring completion.**
   - Drift with self-heal, stall detection, the problems overview with the badge, and logs and
     spans review across all steps.
   - Each earlier phase already ships its own states and codes; this phase adds the
     cross-cutting views and the self-healing.

ADR numbers start after the highest on `main` at finalization (currently ADR-197). The
migration number follows the highest in `store/migrate.go` (currently 171; 170 is skipped).

## 7. Left to the builder

- Sharing or restating the `agent-codex` stages between the two Dockerfiles, and the exact
  stage-to-rootfs hand-over in `Dockerfile.agent-builder` (its build context is the repository
  root).
- The packer's location and name, its tar and gzip determinism details, and multi-layer
  packing later. Splitting the base image's layers from our own is a possible later
  optimisation, not required now.
- The storage directory for images (beside the binaries and models roots, or a new setting).
- The upload transport for the reference build: one archive or many files; the existing
  chunked upload, with the multi-file cap raised for `image`.
- The exact JSON shapes, the metadata storage (a column or a side table), and the DTO names.
- How the image state rides in the telemetry sample (a new block or the workload block).
- Docker load details for both image stores (§5.6): the docker-archive layout for the classic
  store, the OCI layout for the containerd store, and whether layers are sent compressed. A
  short spike at the start of phase 2 confirms both identity checks against Docker 20.10 (API
  1.41, classic) and Docker 29 (containerd store default). If the containerd store cannot keep
  the manifest digest through a load, that store is refused with `image.docker_store_unsupported`
  and the design comes back to the user. It is not silently weakened.

## 8. Decided by the user after the review

1. **Monitoring stays in the portal** (badge, problems panel, matrix, logs and spans). No
   e-mail or other outbound notification in this project; a later addition could reuse the
   SMTP mailer.
2. **No maintenance windows.** A definition that is never idle waits. After 24 h a warning
   "waiting for idle since …" with a "switch now" button is enough.

## 9. Calls made by the designer (check these while reading)

- The reserved registry host `op-images.invalid` for storage-delivered images, and the one-time
  allowlist entry per image name (§5.2).
- No git revision or build time inside the image, only in the catalog; volatile paths stripped
  (§5.3).
- One layer per platform at first (§5.3).
- Default image storage server = the only one present (§5.4).
- Retention of 3 versions per image (§5.4).
- "Latest" by build time, never an automatic downgrade (§5.5).
- New agent templates default to the latest catalog `agent-codex` with auto-update on; existing
  definitions keep auto-update off (§5.5).
- "Move to the catalog image" matched by the repository's last path component (§5.5).
- Both Docker image stores supported, classic and containerd (§5.6).
- An agent-local image root `workload_image_dir`, defaulting under the workload state dir
  (§5.6).
- Generic and MCP definitions switch agent-side when idle (`apply: when_idle`), pinned
  included; agent definitions switch gateway-side when no session is live (§5.8).
- Auto-rollback after a failed first start of an auto-switched definition (§5.8).
- Copies a switch needs run as `system:image-rollout` under the definition's right; the target
  check for image copies is the workload right (§5.11).
- Self-heal bounded at 3 re-copies per 24 h (§5.10).
- Auto import on by default (§5.9).
