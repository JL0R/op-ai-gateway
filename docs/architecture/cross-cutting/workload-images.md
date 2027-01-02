# Workload Images: Container Images as Storage Packages

A workload container runs a container image that the operator pins by digest. Until now
that image had to come from a registry the operator runs or trusts, reachable from every
workload server. **Workload images** keep the image on the **storage servers** instead: an
image is a storage package of the kind `image` (a multi-platform OCI image, kept as a
canonical OCI image layout), filled from an uploaded OCI archive, listed in a portal catalog
and referenced by a name under a reserved host that never resolves. From the catalog an operator
**rolls an image out** onto workload servers: a copy job moves the host's platform of it onto
the server, and the server's agent imports it into its local Docker daemon or prepares it for
its VM backend. A definition that names the image then starts from that local copy; the
reserved host is never pulled.

This chapter describes what the five stages of that feature do. The first: the reference
form, the storage kind and its on-disk layout, the upload and its verification, the catalog and
its "latest", retention ([§1](#1-the-reference-form) to [§5](#5-retention)). The second: the
rollout and its predicted refusals ([§8](#8-rollout-to-workload-servers)), the copy onto the
workload server ([§9](#9-the-copy-on-the-workload-server)), the image store and the local import
([§10](#10-the-image-store-and-the-local-import)), the start of a delivered image
([§11](#11-starting-a-delivered-image)), the held images and the collection
([§12](#12-held-images-and-collection)) and the states and the matrix
([§13](#13-states-and-the-matrix)). The third: **switching** a definition from one version to
another, manually with a preview and a rollback, or automatically with an idle gate and an
auto-rollback ([§17](#17-switching-image-versions)). The fourth: the **reference build** (the
agent-builder packs the reference image deterministically), its **automatic import** onto the
image storage servers and the **pre-copy** of a new version to the servers that run an older one
([§19](#19-the-reference-build-and-the-automatic-import)). The API, the portal view, the failure
table, the operator notes and the codes cover all five. The fifth: the **monitoring**, one state
model with stable codes, drift with its self-heal, stall detection, the problems list and the
attention badge ([§18](#18-monitoring)); every code with its operator text and remedy is in
[§20](#20-codes-and-remedies).

Decision records: [ADR-199](../09-architecture-decisions.md#adr-199--workload-images-are-storage-packages-kept-as-a-canonical-oci-layout-and-referenced-under-the-reserved-host-op-imagesinvalid)
(the storage kind and the reference form),
[ADR-200](../09-architecture-decisions.md#adr-200--images-reach-workload-servers-as-storage-copies-with-a-local-import-never-by-a-pull-of-the-reserved-host)
(the copy and the local import) and
[ADR-201](../09-architecture-decisions.md#adr-201--a-definition-switches-image-versions-through-recorded-switches-agent-definitions-switch-gateway-side-when-no-session-is-live-generic-and-mcp-definitions-agent-side-when-idle)
(switching) and
[ADR-202](../09-architecture-decisions.md#adr-202--the-reference-images-are-built-as-stages-of-the-agent-builder-and-packed-deterministically-with-volatile-metadata-kept-out-of-the-image)
(the reference build) and
[ADR-203](../09-architecture-decisions.md#adr-203--workload-images-keep-one-state-model-with-stable-codes-drift-heals-itself-at-most-three-times-a-day-and-every-problem-is-listed-in-the-portal)
(the monitoring).
Related chapters: [Storage Servers](storage-servers.md) (the catalog, uploads, ledger and
copy jobs this builds on) and [Workload Containers](workload-containers.md) (the definitions
that pin an image, the agent's local image policy and the VM backend).

## Intent, guarantees and the approaches taken

**Intent.** Operators update the gateway with `git pull` and a compose build, and every
component comes with it except the workload images. Those are built by hand, pushed to a
registry the operator runs, copied into every template as a digest and kept reachable from
every workload server. That registry is the last external dependency of an otherwise
self-contained deployment, and the place where versions drift between servers. The images
move onto the storage servers, which the deployment already has.

**Guarantees** (the first stage, the upload and the catalog):

- A stored image is exactly the image the archive declared: every blob is verified against
  its digest, and the catalog's digest is the digest of a canonical index the storage agent
  writes itself, so one image has one digest whatever tool produced the archive.
- Nothing in the archive is trusted for a path: the agent reads the tar in one streaming pass,
  accepts only known entries, writes only `blobs/sha256/<64 hex>`, and a refused archive leaves
  nothing behind.
- The reference `op-images.invalid/<name>@sha256:<index digest>` cannot reach a real registry
  by accident, and a definition on that host is accepted only in exactly that form.
- Retention never removes a version that a definition of any owner pins, one a job works on,
  one excluded from clean-up, or one that would leave fewer than the configured number of ready
  versions.
- The catalog shows a caller only what the caller may read: the images of the storage servers
  whose catalog the caller may read, and the definitions the caller manages.

**Guarantees** (the second stage, the rollout and the local import):

- An image on the reserved host is **never pulled** by a workload server, by Docker or by the VM
  backend: it starts only from the copy the agent imported, else it waits as
  `image_not_delivered`.
- The agent's allowlist stays the agent's decision: the gateway predicts its verdict from the
  agent's own report and names the entry to add, but never sends or widens an allowlist.
- A workload server receives only its own platform of an image (the index, that platform's
  manifest, config and layers), each blob verified against its digest; the gateway checks the
  done report against the platform it asked for.
- What the agent imports is checked after the import: the Docker image ID must be the digest the
  catalog names for that platform, else the image is removed again (`image.import_mismatch`).
- The agent removes only images its image store imported, and only once no current entry, no
  running instance and no held image names them; the gateway holds a delivered version until it
  is superseded, so a fresh delivery is not collected before anything runs it.
- An agent without the feature `workload_images` receives a byte-identical workload document
  and is never sent an image copy.

**Guarantees** (the third stage, switching):

- Every change of a definition's image from one catalog version to another, and every move onto
  the catalog, is a **recorded switch** with its mode, state, initiator and outcome; one service
  lock serializes every switch step with the editors' image saves, and each step re-reads the
  switch and its definition under it.
- A switch never applies early: a target that is not ready on the definition's server waits for
  its copy, so a switch never causes `image_not_delivered`.
- An **automatic** switch interrupts nothing live: an agent definition switches only while no
  session runs on it, and a session start waits while the switch applies; a generic or MCP
  definition is switched by its agent in the container's first quiet moment.
- Auto-update never moves a definition to an older version, and an auto switch whose new image
  fails to start is rolled back; that version is then not tried again on that server until a
  person switches to it.
- The previous catalog version of a switch stays on the server (held `rollback`) and on storage
  (retention skips it) while a rollback can go back to it.

**Guarantees** (the fourth stage, the reference build and its import):

- The reference image packs to the **same index digest** whenever its content is the same: the
  packer sorts every entry, sets every mtime to the epoch, strips volatile paths and lets neither
  a build time nor a git revision into the image; those two live in the build manifest only. An
  image that cannot be packed is an `error` entry in the manifest and never stops the agent
  binaries from being built.
- The gateway uploads only what the build manifest names, through the normal upload path, and a
  package whose index digest is not the manifest's is refused (`import.digest_mismatch`) and not
  catalogued.
- An import never repeats what was done: an image already ready on a server is not uploaded
  again, a version the gateway imported before is not brought back after retention removed it
  (not even after a restart), and a failing import backs off from one minute to one hour.
- The import and the pre-copy run as the system principal `system:image-rollout`; no request can
  name it. A person's "import now" needs the manage right on an image storage server.
- The pre-copy delivers a version to a server **once**: it never retries a copy that finished,
  and never starts a copy a predicted refusal stops.

**Guarantees** (the fifth stage, the monitoring):

- Every step (the build, the import, the copy and the local import per server, the switch) keeps a
  persisted record and reports a fixed code; nothing that can go wrong is visible only in a log.
  A code never carries a request value, a path, a registry URL or daemon text.
- A version the gateway wants on a server and the server lost is copied again by the gateway, at
  most **three times per 24 hours** per version and server, spaced by a backoff; after that it waits
  as `failed` with `image.drift_retries_exhausted` until an operator retries it.
- An image the agent reports `failed` keeps the agent's code and is never retried by the gateway on
  its own, and a copy that stalled twice stays failed until an operator retries it.
- Every open problem is listed in one place, from the persisted states on every read; only the
  dismissals are stored, and a problem that recurs is a new one.

**Anti-goals** (a failure even where everything else works): the gateway alone making a workload
server run an image the host's operator did not permit (the allowlist stays the only gate); an
image byte reaching a server unverified, or a loaded image whose identity differs from the
catalogued digest; an automatic switch that ends a live session or an in-flight request; a
silent failure, that is a stuck or failed step without a visible state and reason in the portal;
the collector removing an image pre-copied for a switch or the version a rollback needs; and a
gateway rebuild without an image change producing a new version.

**Constraints:** the agent's local image policy decides and the portal only explains it; digest
pinning stays; `registry_auth` stays write-only and sealed and a storage-delivered image needs no
credential; no image is built inside the gateway process (the build runs in the `agent-builder`
image build on the operator's host); image bytes go storage to target directly, never through the
gateway on the copy path ([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)); and every new agent behaviour
is gated by an agent feature flag, so an agent without it is sent nothing new.

**Not in scope of these stages:** a build workload (building images from git inside the system), Kubernetes deployment of the build step, images for the model runtime (`server_agent` AI servers), changing any agent-local image policy (the allowlist `workload_docker_allowed_images` stays the
only gate, [Workload Containers](workload-containers.md)), building images inside the gateway (the agent-builder builds them),
pulling images from a registry into storage, notifications outside the portal (e-mail, webhooks),
maintenance windows, and signatures or attestations (the trust root is the operator's own build plus the
authenticated upload; digests bind every step after that).

| Question | Chosen | Rejected, and why |
|---|---|---|
| Where an image lives | **A storage package of the kind `image`**, a canonical OCI layout on the storage server, catalogued like any package ([§2](#2-the-storage-kind-image)) | A registry the operator runs: it is the dependency this removes. A mirror-served catalog (the storage mirror's OCI adapter answering as a registry): it rewrites the reference per server, needs a mirror profile on every target and would leave VM hosts waiting for the mirror's VM path |
| How a definition names an image | **`op-images.invalid/<name>@sha256:<index digest>`**, one reference for every platform ([§1](#1-the-reference-form)) | A registry-shaped reference to a real host: it could be pulled by accident. The original archive's index digest: it changes with whatever the building tool wrote, so one image would have several names |
| Which digest identifies an image | **The digest of the canonical index the agent writes** over the accepted platforms | The index digest of the uploaded archive: a `docker save` of the same image may carry attestation manifests or other platforms, and the digest would differ per tool |
| How bytes enter | **The existing chunked upload** of one OCI archive ([§3](#3-uploads-and-their-codes)), verified by the storage agent | A dedicated image protocol: a second upload path to secure and keep in step |
| What "newest" means | **Build time, else first catalogued**, never import order ([§4](#4-the-catalog-and-latest)) | Upload order: an older build uploaded later would become "latest" |
| What retention keeps | **The newest N ready versions per storage server plus anything pinned** ([§5](#5-retention)) | Keeping everything: the volume fills. A plain age cut: it could remove a pinned version |
| How an image reaches a workload server | **A copy job of the image package** onto the workload server, then a **local import** by its agent ([§8](#8-rollout-to-workload-servers) to [§10](#10-the-image-store-and-the-local-import)) | The storage server serving the catalog as a registry through the storage mirror's OCI adapter, pulled at start: the reference would be rewritten per server (so allowlist entries and definitions would differ per server), every server would need a mirror profile, and VM hosts would wait for the mirror's VM path |
| What a workload server pulls | **Only its own platform**: the index, that platform's manifest, config and layers ([§9](#9-the-copy-on-the-workload-server)) | The whole multi-platform package: up to twice the bytes, for layers the host can never run |
| How Docker learns the image | **`POST /images/load` of a tar the agent streams from the verified layout**, then an identity check by ID ([§10](#10-the-image-store-and-the-local-import)) | A pull from a local registry the agent would run: a second server on the host, and Docker's pull keeps no record the agent can collect by |
| When a delivered image may be removed | **When no entry, no running instance and no held image names it**; the gateway holds every delivery until a newer one supersedes it ([§12](#12-held-images-and-collection)) | Removing what no entry names: a rollout of a version nothing pins yet would be collected before anything used it. Holding every delivery forever: the image root fills, and storage retention could no longer remove old versions |
| What the preview says about refusals | **The verdict the agent would give, predicted** from the agent's own sample (its allowlist verdict per image name, its image root, its free space) in a fixed order ([§8](#8-rollout-to-workload-servers)) | Letting the copy fail on the agent: the operator learns of a missing allowlist entry only after the job ran |
| How a definition changes version | **A recorded switch** (`workload_image_switches`) applied by rewriting the definition's image, the same write as an editor save ([§17](#17-switching-image-versions)) | Rewriting the image without a record: no rollback target, no auto-rollback, no way to tell an automatic change from a person's |
| Who waits for idle, agent definitions | **The gateway**: the agent hub applies the switch only while no session is live and holds session starts meanwhile ([§17.3](#173-who-waits-the-idle-rules-per-kind)) | The ServerAgent: the sessions live in the gateway's agent hub, which also starts them, so only the gateway can hold a session start back while the switch applies |
| Who waits for idle, generic and MCP definitions | **The ServerAgent**, told by `apply: "when_idle"` on the entry: it keeps the old spec until the container has no request in flight, open stream or waiter ([Workload Containers §3.4](workload-containers.md#34-lifecycle)) | The gateway: it does not see the calls in flight on a container, only the agent does |
| When an auto switch is undone | **When its new image fails to start** within the startup timeout plus 5 minutes, judged from the agent's report ([§17.6](#176-auto-rollback)) | A health check of the gateway's own: a second prober beside the agent's readiness check |
| Where the reference image is built | **As stages of the agent-builder** (`Dockerfile.agent-builder`), whose result is packed at container start by `op-image-pack` into the agents volume ([§19.1](#191-the-reference-image-and-the-agent-builder)) | A service with the Docker socket that builds and pushes: root-equivalent access to the host's Docker in a deployment that has none today. A separate `make` target: a step nobody runs on an update |
| What makes the digest reproducible | **A packer** that writes one canonical layer per platform with sorted entries, epoch mtimes and volatile paths stripped ([§19.2](#192-the-packer-and-the-build-manifest)) | The layers `docker build` exports: they carry build-time metadata, so every build would be a new version |
| How the reference image gets into storage | **The gateway uploads it itself** from the agents volume after an update, through the normal upload, onto the image storage servers ([§19.4](#194-the-automatic-import-and-its-backoff)) | A manual upload of the build: the step that was forgotten for the registry |
| How a new version reaches the servers that use an older one | **A pre-copy** queued by the system once per server, so a later switch finds the image ready ([§19.6](#196-the-pre-copy)) | Copying on switch only: every switch would wait for a copy |
| What happens when a server loses an image | **A self-heal copy**, at most three per version and server in 24 hours, then `image.drift_retries_exhausted` and an operator's retry ([§18.2](#182-drift-and-the-self-heal)) | Copying until it holds: a server that cannot keep an image would copy gigabytes in a loop. Showing `missing` only: the loss would wait for a person |
| A copy that stops moving | **Cancelled after 10 minutes without progress and retried once**, the retry's stall fails it ([§18.3](#183-stalls)) | Waiting: a hung transfer holds the version's state for ever. Retrying without a limit: a broken network path is retried for ever |
| Where problems are shown | **One list computed on every read**, with dismissals as the only stored part, shown as a panel, a column and a badge ([§18.4](#184-the-problems-list)) | Stored problem rows: their own resolve logic, able to disagree with the states they describe. E-mail or webhooks: outside this project, the monitoring stays in the portal |

## 1. The reference form

A storage-delivered image is referenced as

```text
op-images.invalid/<name>@sha256:<index digest>
```

- `.invalid` is reserved (RFC 2606) and never resolves, so a reference of this form cannot
  reach a registry by accident. The gateway constant is `routing.ImageRegistryHost`.
- `<name>` is an image name: 1 to 63 lower-case letters, digits, `.`, `_` or `-`, starting with a
  letter or digit, and a valid storage segment (`routing.ValidImageName`).
- The digest is the **index digest**, so one reference works on `linux/amd64` and `linux/arm64`
  hosts alike; each target resolves its own platform.
- The digest pin stays the rule of [Workload Containers §3](workload-containers.md): tags and
  version labels only help to find a digest.

**Definition validation.** A container definition whose image is on the reserved host must be
exactly the canonical form `op-images.invalid/<name>@sha256:<64 lowercase hex>`; a tag, a
missing or malformed digest or an invalid name fails with `400 container.image_reference_invalid`.
Every other image keeps the existing rule (`container.image_digest_required`). Only saving a
definition requires the canonical form. The catalog's used-by list and the retention read stored
definitions leniently: any reference on the reserved host that ends in `@sha256:<digest>`, with
or without a tag, pins that digest.

**On the agent**, an image whose host is `op-images.invalid` (`ociimage.RegistryHost`) in any
spelling (compared without case and without a port) is never pulled. Only the canonical form
can be delivered; another spelling of the host, or a malformed name or digest, is refused as
`not_permitted` with the reason `image_ref_invalid` before any start
([§11](#11-starting-a-delivered-image)).

## 2. The storage kind `image`

An `image` package is keyed by `(name, version)` on a storage server. It has no category,
variant or platform; the platform set is metadata.

| | Image |
|---|---|
| Key (unique per server) | `(name, version)` (the catalog's unique index is the usual `(server_id, kind, category, name, version, variant, platform)` with the other parts empty) |
| `name` | a valid image name ([§1](#1-the-reference-form)) |
| `version` | required, a safe segment; an operator's own label (the portal defaults it to the upload time, `YYYYMMDD-HHMM`) |
| Files | the canonical OCI layout: `oci-layout`, `index.json` and `blobs/sha256/<64 hex>`, one file per distinct blob |
| On disk (agent) | `<binaries root>/.images/<name>/<version>/` (`oci-layout`, `index.json`, `blobs/sha256/<hex>`) |
| Metadata | `storage_packages.image_json` ([Data Model](../reference/data-model.md#storage-servers), [migration 173](../reference/data-model.md#4-migration-history-177-migrations)) |
| Agent feature | `storage_images`, since agent 0.43.0 ([Agent Runtime §7](agent-runtime-manager.md#7-feature-negotiation)) |

The layout lives below the **binaries directory** (`storage_binaries_dir`); a storage server
without one cannot hold images (`409 storage.dir_not_configured`), and an agent that does not
declare `storage_images` is never sent an image upload (`409 storage.images_unsupported`).
The per-volume content store ([Storage Servers §7](storage-servers.md#7-the-storage-catalog))
keeps a blob shared between two versions or two images once. Removing a version removes its
layout and, once empty, the `.images/<name>` and `.images` directories.

**The metadata** (`image_json`, empty for every other kind) is a JSON document:

- `index_digest` and `index_size`: the canonical index;
- `platforms[]`: per platform `platform` (`linux/amd64` or `linux/arm64`), `manifest_digest`,
  `config_digest`, `bytes` (manifest, config and layers), `layers`, the config's `labels` and
  `created`;
- `version_label`: the `org.opencontainers.image.version` label of the first platform;
- `origin`: `upload`, or `reference_build` for a package the automatic import ingested
  ([§19.4](#194-the-automatic-import-and-its-backoff));
- `built_at` and `git_revision`: set by a reference build only (from its build manifest), so never for an upload.

The catalog DTO of a package carries this as `image` (`index_digest`, the pinned `reference`,
`platforms`, `version_label`, `origin`, `built_at`, `git_revision`); the storage server's
`status.images` says whether its agent accepts images.

## 3. Uploads and their codes

An image is uploaded through the **storage server's upload route**, the same chunked protocol
as any package ([Storage Servers §10](storage-servers.md#10-chunked-uploads)):
`POST /api/portal/storage-servers/{id}/uploads` with `kind: "image"`, `name`, `version`,
`archive_format: "oci"` and exactly one file of at most 64 GiB (the file's `rel_path` is named
`image.tar` by the server). No category, variant or platform. The storage right on that server
is needed, as for every upload.

**The archive** is a tar of an OCI image layout: from `docker buildx build --output
type=oci,dest=image.tar`, or from `docker save` on Docker 25 and later, which writes an OCI
layout ([§15](#15-operator-notes)). The storage agent reads it in one streaming pass and builds
the canonical layout in the job's staging directory:

- an index may be an OCI index, a Docker manifest list or a single manifest (wrapped in an
  index); an index may list further indexes one level deep, a deeper one is refused;
- attestation manifests (`vnd.docker.reference.type: attestation-manifest`) and platforms other
  than `linux/amd64` and `linux/arm64` are **skipped** and their blobs dropped; an `arm64`
  variant of `""` or `v8` is accepted as `arm64`;
- every blob must match its digest and the sizes the documents declare; every manifest's config
  and layers must be present; media types must be known (a zstd-compressed layer is **refused at
  upload** with `image.media_type`, because a workload server's agent reads gzip and uncompressed
  layers only); a layer with external URLs is refused;
- only regular files and the `blobs` directories are accepted (a symlink, a duplicate name or any
  other path is `image.unexpected_entry`);
- the limits are 512 blobs, 64 GiB in total and 4 MiB per document;
- the canonical index (platforms sorted, normalised) is written as a blob and `index.json` and
  `oci-layout` are written beside it; its digest is the image's **index digest**.

A refused archive fails the job with the agent's stable code and leaves nothing behind. The
layout is then installed through the shared install path (intent file, rename, manifest), so a
restart between the read and the install finalizes again from the staged archive.

**Gateway checks.** The gateway refuses an archive over 64 GiB when the upload is created
(`400 storage.image_invalid`, with a fixed reason for each other request fault: an invalid name,
a version that is no safe segment, a category, variant or platform, an archive format other than
`oci`, or not exactly one file). It reserves twice the archive size on the binaries volume,
since the layout is written beside the archive in staging. When the job reports done, the
gateway checks the report against what it asked for (defence in depth):

- platforms must be `linux/amd64` or `linux/arm64`, each platform's manifest and config must be
  in the reported layout and the reported blobs must be exactly the image's layers;
- the strings the metadata keeps are bounded: a label key of at most 256 bytes, a label value of
  at most 4 KiB, at most 64 labels per platform, `created` at most 64 bytes and the version
  label at most 128 bytes. Beyond a bound the result is a mismatch, never truncated.

A result that fails a check is `upload.result_mismatch`: the package becomes `deleting` and is
removed from the storage server like any rejected ingest ([Storage Servers §7](storage-servers.md#7-the-storage-catalog)).

**Duplicates.** A second image package of the same name on the same storage server whose index
digest equals a **ready** one's fails with `image.duplicate` and the message
`identical to version <v>`; the new package is removed like a mismatch. Equal content therefore
never makes two packages on a server. (The same image on two storage servers is two copies of
one version, [§4](#4-the-catalog-and-latest).)

**The portal upload** ([§7](#7-portal)) drives the same route and then reads the verifying job
until it ends; the error shown is the translated code, and for `image.duplicate` the message
that names the identical version.

## 4. The catalog and latest

An **image** is a name; its **versions** are the image packages of that name on all storage
servers the caller may read, **merged by index digest**. A package in the state `ready`,
`ingesting` or `failed` is a catalog version; `missing` and `deleting` packages are left out.
A package whose metadata is not readable (still ingesting, failed) is a version by itself with
an empty digest and reference.

- **A version** shows its pinned `reference`, its metadata, when it was first catalogued (its
  earliest copy), its **copies** (the package on each storage server with its state) and its
  **used-by** list.
- **The version label** of a merged version is the one of its head copy: a ready copy before any
  other, then the earliest catalogued, then the smallest package id.
- **Newest** is the version's build time when set, else when it was first catalogued on any
  storage server. A later copy of an old version does not make it newer. Ties fall back to the
  version label (descending) and the package id.
- **Latest** is the newest version with at least one **ready** copy. Versions still ingesting or
  failed are never latest. Import order does not matter: an older build that arrives later never
  becomes latest.
- **Used-by** lists the container definitions whose image pins that version's digest: the
  definitions the caller manages (the workload container list) plus the definitions behind the
  caller's own personal agent templates, which it manages through the template. A template has
  no image of its own; its definition carries it.
- There is **no automatic downgrade**: the "new version" hint and the auto-update only move a
  definition to a version that ranks newer than its current one ([§17.5](#175-auto-update)).

The list's `in_use` is the number of such definitions across all versions of the image.

## 5. Retention

After an image ingest settles as ready, the gateway applies the image retention of that name on
that storage server. The system setting `workload_images_retention` (default `3`, whole number
1 to 100, else `400 system.workload_images_retention_invalid`) says how many ready versions
stay.

- **Per `(storage server, name)`**, the newest N ready versions are kept. "Newest" is ranked like
  the catalog ([§4](#4-the-catalog-and-latest)): the build time when set, else the earliest
  `created_at` of that digest across **all** storage servers, so an older version that arrives
  later by copy never outranks a newer one.
- Among the older versions it deletes only those that **no workload container definition of any
  owner pins by digest** (an unfiltered read, not the caller-scoped list; a reserved-host
  reference of any tag form counts as a pin).
- It also skips a version with an active job (a copy included), one marked `ExcludeFromCleanup`,
  and one whose metadata does not parse (it can be neither ranked nor checked for pins; it is
  kept and logged).
- The deletion is the normal package delete, with reason `retention` and no initiating user. It
  re-checks under the catalog lock that the package is still ready with readable metadata, still
  beyond the newest N (so **at least N ready versions remain**), not excluded, not pinned and
  not busy.
- A refusal is logged and left for the next ingest of the name to retry; retention never fails
  the ingest. If the system settings cannot be read, nothing is deleted.

Retention also skips every version that the held images of **any** workload server's document
name ([§12](#12-held-images-and-collection)): the target of an open switch, the rollback target of
a definition's latest applied switch, a copy on its way and the newest done copy. The held digests
are computed once per retention pass and checked again, with the rest, under the catalog lock
(skipped with the reason "a workload server holds the image"). The copies on workload servers are
protected on those servers by the held images, not by storage retention.

## 6. API

The catalog routes answer `GET` only, the rollout and switch routes `POST` only, the import route `GET` and `POST` and the mark route `PUT`. All need
`gateway:use`, the workload module **and** the storage module on (`409 workload.module_disabled`,
`409 storage.module_disabled`), except the picker's choices, which need only the workload module.

| Route | Answer |
|---|---|
| `GET /api/portal/workload-images` | `{"data":[…]}`, one item per image name, ordered by name: `name`, `latest_version` (empty while none is ready), `latest_index_digest`, `versions`, `platforms` (of the latest version), `in_use`, `problems` (the open problems of the image the caller sees, info rows not counted, [§18.4](#184-the-problems-list)) |
| `GET /api/portal/workload-images/{name}` | One image: `name`, `latest_version` and `versions[]` newest first, each with `version`, `reference`, `index_digest`, `image` (the package's image metadata), `created_at`, `storage[]` (`server_id`, `server_name`, `package_id`, `state`), `used_by[]` (`container_id`, `name`, `workload_type`, `server_id`, `server_name`, `image_auto_update`, `latest_applied_switch`, [§17.8](#178-moving-onto-the-catalog-hints-and-the-picker)) and `servers[]`, the version's row of the matrix ([§13](#13-states-and-the-matrix)) |
| `POST /api/portal/workload-images/{name}/versions/{version}/rollouts` | Body `{"server_ids":[…]}`, 1 to 32 workload servers (each a safe segment; a repeated id counts once, request order kept). Answers `{"data":[…]}`, one row per server: `server_id`, `server_name`, `platform` (the image platform the server would receive, empty when its host platform is unknown), `bytes` (that platform's bytes), `eligible`, `reason` (the refusal code), `remedy` (what to do about it) and `job_id`. Without a query it is a **preview**; with `?confirm=1` every eligible row gets its queued copy job ([§8](#8-rollout-to-workload-servers)) |
| `POST /api/portal/workload-images/switches` | Body `{"definition_ids":[…], "name", "to_version", "image_auto_update"?}`: 1 to 64 definitions (each a safe segment; a repeated id counts once, request order kept), an image name, and a version (empty for the latest). Without a query a **preview**, `{"data":[…]}` with one row per definition: `definition_id`, `definition_name`, `workload_type`, `server_id`, `server_name`, `from_image`, `from_version` (empty for a reference the catalog does not know), `to_image`, `to_version`, `ready_on_server`, `wait_reason` (`image.not_ready_on_server` while the target is not ready there), `live_sessions` (an agent definition's live sessions), `live_instances` (what the agent reports pulling, starting or running), `refusal` (`image.no_platform` or `image.not_allowed`). With `?confirm=1` the switches are recorded and applied or queued, and the answer is `{"data":[…]}` with one recorded switch per definition that got one. The optional boolean `image_auto_update` also sets each definition's auto-update under the same lock (absent: unchanged) ([§17.2](#172-preview-apply-and-the-editors)) |
| `POST /api/portal/workload-images/switches/{id}/rollback` | Rolls the switch back ([§17.7](#177-rollback)); answers the recorded rollback switch |
| `POST /api/portal/workload-images/switches/{id}/force` | "Switch now": applies a `waiting_idle` switch at once ([§17.3](#173-who-waits-the-idle-rules-per-kind)); answers the switch |
| `GET /api/portal/workload-image-choices` | The editors' picker: `{"data":[{name, versions:[{version, reference, built_at, latest}]}]}`, every image with a ready version with metadata, by name, versions newest first (`built_at` is what "newest" compares: the build time, else when the version was first catalogued). It shows names, versions and references only, so it needs no storage right; with the storage module off the list is empty ([§17.8](#178-moving-onto-the-catalog-hints-and-the-picker)) |
| `GET /api/portal/workload-image-problems` | The open problems the caller sees, `{"data":[{key, kind, severity, code, server_id, server_name, image, version, definition_id, definition_name?, latest_version?, job_id, switch_id, remedy, since, actions, retry_at?}]}` ([§18.4](#184-the-problems-list)) |
| `POST /api/portal/workload-image-problems/{key}/retry`, `…/{key}/dismiss` | Run an action of a problem; `204`. `404 workload_image.problem_not_found`, `409 workload_image.problem_action_unavailable`, `409 workload_image.retry_refused` ([§18.4](#184-the-problems-list)) |
| `GET /api/portal/workload-image-imports` | The state of the reference image import ([§19.5](#195-the-import-view-and-import-now)) |
| `POST /api/portal/workload-image-imports` | "Import now" ([§19.5](#195-the-import-view-and-import-now)); `202` without a body |
| `PUT /api/portal/storage-servers/{id}/workload-images` | Body `{"enabled":true|false}`: marks or unmarks the storage server as an image storage server ([§19.3](#193-the-image-storage-servers)); `204` |

**A matrix cell** (`servers[]`) is `{server_id, server_name, source_server_id?, state, code,
job_id, bytes_done, bytes_total, since}`: the version's state on one workload server the caller
has the workload right on, sorted by server name, then id. `source_server_id` is the storage server
the cell's copy job came from, where that job is listed. It is present **only when the caller may
read that storage server** (`authorizeStorageCatalog`); otherwise the cell has no source, and the
portal shows no link.

An image name the caller sees no version of, an unknown name and an invalid name are all
`404 workload_image.not_found` (no existence leak); a path of another shape is a plain 404. The
rollout's `{version}` is the `version` of one of the version's storage copies. A version that
is unknown, invalid, invisible to the caller or without readable metadata is
`404 workload_image.not_found` too. A rollout body that is no JSON object is
`400 request.invalid_json`, one over 16 KiB `413 request.body_too_large`. No server, more than 32, or an id that is no safe segment is
`400 workload_image.rollout_invalid`, with a message naming the rule. Any other fault is
`500 workload_image.request_failed` without request values. The image **upload** is the storage
upload route ([§3](#3-uploads-and-their-codes)). The retention count is a system setting
(`PUT /api/system/settings`, `system` right).

**A recorded switch** (a confirmed switch row, the rollback and force answers) is `{id,
container_id, server_id, image_name, from_image, from_version, to_image, to_version, mode, state,
initiated_by, error_code, created_at, updated_at, applied_at}`; the versions are the catalog's
labels, empty for a reference it does not know. A switch body that is no JSON object is
`400 request.invalid_json`, one over 16 KiB `413 request.body_too_large`; no definition, more than
64, an id that is no safe segment, an invalid image name or a version that is no safe segment is
`400 workload_image.switch_invalid` with a message naming the rule. A target version that is not
ready with metadata on any storage server is `404 workload_image.not_found`; a definition the
caller may not switch is `404 container.not_found`. A switch id that is unknown, or whose
definition the caller may not switch or is gone, is `404 workload_image.switch_not_found`. The
rollback answers `409 workload_image.rollback_not_latest` for any switch but the definition's
latest applied one still in effect; "switch now" answers `409 workload_image.switch_not_waiting`
for a switch that is not `waiting_idle` and `409 image.not_ready_on_server` while its target is
not ready on the definition's server. A `GET` of `…/workload-images/switches` or
`…/workload-images/choices` is the detail of an image of that name, so no image name is shadowed.

**A storage catalog copy refuses images.** `GET …/packages/{pkg}/copy-targets` and `POST
…/packages/{pkg}/copies` ([Storage Servers §16.1](storage-servers.md#161-creating-copies)) answer
`400 storage.copy_invalid` ("images are rolled out from the Workload images view") for a package
of the kind `image`. Images reach workload servers only through the rollout route.

**Rights.** Seeing an image needs the storage catalog read right on at least one storage server
that holds it (`authorizeStorageCatalog`); a server the caller cannot read contributes nothing.
The used-by list is limited to definitions the caller manages. Uploading needs the storage
right on the target server. A rollout needs:

- the **workload right** on each target (`authorizeWorkloadServer`, never the AI right: a
  workload-only server has no `ai` role). A target without it is the row `server.not_found`,
  without a name, and its refusal does not stop the others. The storage job sweeper judges a
  queued or running image copy by the same role: its target needs the `workload` role (the `ai`
  role does not stand in for it), and one that lost it fails `server.not_found`; every other copy
  needs `ai` ([Storage Servers §16.3](storage-servers.md#163-network-path-and-transport));
- the storage catalog read right on the **source**: the source of a copy is the first ready
  package of the version on a storage server the caller may read, by server id.

The queued job records the caller as its initiator. **Cancelling an image copy** onto a workload
server (`POST /api/portal/storage-jobs/{job}/cancel`, from the matrix cell's job) needs the
**workload right on the target**; the copies of any other kind keep the storage right. A switch, a rollback and "switch now" need
the right to switch each definition (`authorizeImageDefinition`): an agent definition through the
management of its agent template (`authorizeAgentTemplate`, a personal template by its creator),
any other definition through the workload right on its server (`authorizeContainer`). Neither the
storage catalog right nor a right on the copy's source is needed: the switches read the whole
catalog, and the copies a switch needs are queued by the principal `system:image-rollout` (system
scope), which no request can name. The automatic steps (the auto-switch, the auto-rollback and the
rollout loop) act as that principal too, and it is the `initiated_by` of the switches they
record.

The problems list lives at `/api/portal/workload-image-problems`, deliberately not under
`/workload-images/`, so an image can never be named `problems`.

## 7. Portal

The **Workload images** page (route `/workload-images`, shown when both the workload and the
storage module are on) has:

- **The list**: one row per image with its latest version and the first 12 hex digits of the
  latest index digest, its platforms, how many definitions use one of its versions and how many
  versions exist; a row opens the detail (and scrolls it into view). The list re-reads every 30
  seconds and whenever an image import turns `imported`, so a freshly imported or uploaded image
  shows without a reload.
- **The detail**: the **matrix** first, then one card per version, newest first. The matrix has
  one row per version and one column per workload server that has a state for any version. A
  cell shows the state, the code's text for a failure, and the bytes: moved of total while a copy
  runs, the size once ready. A cell whose copy job names its source storage server links to
  `/storage-servers?server=<source id>&job=<job id>`. That page then opens the source's job list
  once, and the list highlights the job. A version card shows the version, the version label
  when it differs, the origin, the catalog date, the build time and the first 12 characters of the
  git revision of a reference build, a chip that copies the pinned reference, the platforms with
  their size and layer count and the manifest and config digests (first 12 hex digits, each with a
  copy button), the copies on the storage servers with their state, and the definitions that use
  it. A version without metadata shows a pending note instead of a reference and has no rollout.
  **While any cell is `queued`, `copying`, `verifying`, `importing` or `preparing`, the detail
  re-reads every 5 seconds**, so the bytes moved and the state changes show by themselves; when
  the last such cell ends, the list and the problems panel are re-read as well. A version card
  with more than one used-by definition and an older version than the latest has **Switch all to
  <latest>**, which opens the switch dialog with every definition of the card (up to 64; the
  preview lists a refusal per row). The auto-update chip of a used-by row is a toggle: it sends a
  switch request for that definition to its own version with `image_auto_update` set, so the
  rights are those of a switch. It changes only the flag and ends no open switch
  ([§17.2](#172-preview-apply-and-the-editors)); the portal reads the row back and reports an error
  if the flag did not change, instead of a success message.
- **The Roll out dialog** (a **Roll out** button per version card). It lists the workload servers
  the caller manages, the first 32 preselected. **Preview** then shows one row per server: the
  server, the platform it would receive, the size and the verdict. The verdict is eligible, or the
  refusal's text with its remedy; for `image.not_allowed` the exact allowlist entry
  `op-images.invalid/<name>` has a copy button. **Roll out** confirms and shows the queued jobs.
  The detail reloads once a job was queued, and the problems panel and the navigation badge
  follow.
- **The upload dialog**: the storage server (only servers the caller manages whose agent
  declares `storage_images`; a server marked as an image storage server is preselected, else the
  first), the image name, the version (default the local time as
  `YYYYMMDD-HHMM`) and the archive file. It streams the file in chunks through the storage
  upload route, then reads the storage server's job list at one-second intervals until the job
  ends (bounded: it gives up after 30 reads in a row that do not show the job, or 1800 reads in
  all, and then leaves the job running). Closing the page while bytes are still being sent
  aborts the upload and cancels the job; once all bytes are sent the verification is not
  cancelled.

**The reference image import** ([§19](#19-the-reference-build-and-the-automatic-import)), two panels
above the list:

- **The image storage servers** (shown when the caller sees a storage server): every storage
  server with a checkbox "workload images" (the manage right writes the mark,
  `PUT .../workload-images`; the checkbox is disabled for a server the caller may only read) and a chip on each server the gateway imports onto by default, as
  the import state lists them. Without a default, a notice asks to mark a server.
- **The reference images** (shown to a caller who may read an image storage server, or when the
  problem is `image.storage_images_unsupported`; with `image.no_storage_server` the panel is
  hidden and the storage panel's notice says what to do): the build the gateway last read (time and git revision, and a
  note that it is the last good read while the manifest on disk is unreadable), a notice while
  the automatic import is off, the problem's text, and one row per image of the build with its
  catalog version, the first 12 hex digits of its index digest and its state on each image
  storage server (imported, importing, failed with the code and the next attempt's time, or
  pending), or the build's error for an image that could not be built. **Import now** is shown to
  a caller who manages an image storage server and is disabled until a build was read. The panel
  re-reads the state every 5 seconds while an upload runs and every 30 seconds while an image
  waits (failed and backing off, or pending with the automatic import on).

**Switching** ([§17](#17-switching-image-versions)):

- **The image picker** in the container and agent template editors: a catalog image, then one of
  its ready versions (the latest preselected), written into the image field as the pinned
  reference; "enter your own reference" empties the field for a typed registry reference. Beside
  it the **auto-update** toggle. A new agent template starts on the latest `agent-codex` of the
  catalog with auto-update on, and on create the toggle follows whether the image is a catalog
  one until it is touched; an update sends the toggle only once touched, so an untouched one keeps
  the stored value.
- **The hints**: a definition on an older catalogued version with auto-update off shows a "new
  version" badge (current and latest version, and "copied to the server first" while the latest
  is not ready there) with a **Switch** button, in the container list, in the agent template list
  (its image column) and in the editor. A definition on a registry image the catalog has gets a
  **move** badge with a **Move** button in the same two lists, and **Move to the catalog image**
  in the editor; one with a latest applied switch still in effect offers **Roll back**. The
  editor's **Switch**, **Move to the catalog image** and **Roll back** act on the *saved*
  definition and close the form afterwards, so they stay disabled, with a "save the form changes
  first" note, while the form has unsaved changes (any edited field, or an image or auto-update
  value, or a Select (server, isolation, type, mode, approval, sync mode) that differs from the saved one).
- **The switch dialog** (from a hint, a move, or a used-by row of a version card in this view,
  which shows each definition's auto-update state, a **Switch** button to the latest version and
  **Roll back** on its latest applied switch) shows the preview rows: the definition, the server,
  from and to version (a registry reference for one the catalog does not know), ready or "waits
  for the copy", the live work (an agent definition's live sessions, any other definition's live
  instances that end now) and a refusal with its remedy, the allowlist entry with a copy button
  for `image.not_allowed`. **Switch** confirms and shows each recorded switch's state; a
  `waiting_idle` switch offers **Switch now**, confirmed once more, which ends the live work. In
  rollback mode the dialog asks to confirm and shows the rollback switch. A **move** (from the
  editor, or the list's move badge) shows a checkbox **Turn on auto-update**, ticked by default;
  while it stays ticked the request carries `image_auto_update: true`, so the definition follows
  new versions from then on (the same default as a new template). The **Switch** of an old-version
  row in the problems panel offers the same box **unticked**: it never turns the chain on for a
  definition the operator kept off unless asked. The intro says that an agent definition whose switch waits for
  its copy also waits for its sessions to end ([§17.3](#173-who-waits-the-idle-rules-per-kind)).
- **The problems panel** ([§18.4](#184-the-problems-list)): a row names its definition first
  (`definition_name`), then the server, image and version. **Switch now** on a `waiting_idle` row
  asks once more ("Yes, switch now and end live work"), as the switch dialog does. An
  `old_version` row offers **Switch**, which opens the switch dialog for the row's definition and
  `latest_version`. The panel re-reads after a switch, rollout, upload or storage mark made in
  this view, and the navigation badge with it.

The storage catalog offers no **Copy** action for an image package, and the storage job list
names the phases `importing` and `preparing`. The performance view labels the disk kinds
`workload_images` and `docker_root` ([§9](#9-the-copy-on-the-workload-server)). The automatic import has its own switch in the system settings
(`workload_images_auto_import`, beside the retention). Every string
exists in German and English ([Theming & i18n](theming-and-i18n.md)).

## 8. Rollout to workload servers

A rollout copies one version onto workload servers as **copy jobs** of the image package, the
existing copy job of [Storage Servers §16](storage-servers.md#16-copy-jobs)
([ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)):
the workload server pulls the bytes straight from the storage server's listener, never through
the gateway. The gateway decides which platform each server gets and refuses what the server
would refuse.

**The verdict** (`planImageCopy`). For each target, the first refusal that applies wins:

| # | Refusal | When |
|---|---|---|
| 1 | `image.server_offline` | The target's agent is not online, or its feature declaration is unknown in this gateway process |
| 2 | `copy.agent_too_old` | The agent does not declare `workload_images` (agent older than 0.43.0) |
| 3 | `copy.kind_not_configured` | The agent's `install` block does not report `images_dir` (no image root, or no Docker or VM backend to import into, [§9](#9-the-copy-on-the-workload-server)) |
| 4 | `image.no_platform` | The image does not offer the host's platform (`linux-x86_64` is `linux/amd64`, `linux-aarch64` is `linux/arm64`; any other or an unknown host platform offers nothing) |
| 5 | `image.not_allowed` | The agent's own allowlist verdict for the image name is `false`. The remedy is `add op-images.invalid/<name> to workload_docker_allowed_images`. An unknown verdict (none reported yet) refuses nothing |
| 6 | `install.no_space` | The newest known free space of the volume holding the image root (disk kind `workload_images`) is below **3 ×** the platform's bytes: the staged blobs plus Docker's unpacked estimate. An unknown free space refuses nothing |
| 7 | `image.no_source` | No ready copy of the version, on a storage server the caller may read, has a network path to the target (a storage server is never its own source) |
| 8 | `copy.already_present` / `copy.already_running` | The version is `ready` on the target, or a copy of it is on its way (`queued`, `copying`, `verifying`, `importing`, `preparing`, [§13](#13-states-and-the-matrix)) |

The preview runs exactly this verdict, so it predicts the refusals the copy would meet. The
agent still decides at admission ([§9](#9-the-copy-on-the-workload-server)); the gateway reads
the allowlist verdict off the agent's sample and never sees, sends or widens the allowlist
itself ([Workload Containers §3.2](workload-containers.md#32-the-local-image-policy)).

**Queueing** (`queueImageCopy`, `insertImageCopy`). An eligible target gets a copy job from the
chosen source, natively (no WSL target), through the same insert as a storage catalog copy:

- the job's snapshot is the package's plus the platform variant it delivers: `image`
  (`index_digest`, `platform`, `manifest_digest`, `config_digest`, `bytes` of that platform),
  `image_layers` (the platform's layer count), `image_other_blobs` (the manifest and config
  digests of the image's other platforms) and `reason` (`rollout`, or `switch` for the copy a
  switch or an editor save needs, [§17.2](#172-preview-apply-and-the-editors); `pre_copy` for the
  pre-copy of a new version, [§19.6](#196-the-pre-copy); `self_heal` for the copy the drift self-heal queues, [§18.2](#182-drift-and-the-self-heal)). The package platform of the snapshot is the
  image platform;
- `bytes_total` is the platform's bytes plus `oci-layout`, `index.json` and the index blob;
- a package that changed or became busy since the verdict is that row's code
  (`storage.package_not_ready`, `storage.package_busy`), and a store failure on one target is
  `storage.copy_failed` for that row only.

After the inserts the storage policy pass runs, the queued jobs of each source are released,
and each target's **workload document is pushed**, so its held images name the copy before the
import ends ([§12](#12-held-images-and-collection)). The transfer document's copy entry carries the
snapshot's `image` object, set exactly for a package of the kind `image`
([Storage Servers §8](storage-servers.md#8-the-transfer-document-and-reports)).

**Document pushes.** The gateway pushes a workload server's workload document when an image copy
onto it is queued, when one ends (done, failed or cancelled) and, for every server whose agent
declares `workload_images`, when a new catalog version becomes ready (an image ingest that
settles as ready): each of these changes the document's held images or image names.

**The done report** (`imageCopyResultMismatch`). The target pulls only its platform, so it
reports a subset of the package's layout. The gateway accepts a done copy only when:

- every reported file is a file of the snapshot, reported once, with the snapshot's size and
  SHA-256;
- `oci-layout`, `index.json`, the index blob and the platform's manifest and config blobs are
  among them;
- no reported blob is another platform's manifest or config (`image_other_blobs`);
- the other blobs number **from 1 up to the platform's layer count**. A manifest may name one
  layer twice, and a repeated layer is pulled once, so the count is a bound, not an equality;
  a platform without layers has no other blob.

Anything else fails the job `copy.result_invalid` ([Storage Servers §16.5](storage-servers.md#165-outcomes-cancel-and-progress)).
The bound cannot prove that every layer arrived; the agent can: it pulls every layer the manifest
names, verifies each blob and re-verifies the layout before its import, and reports `done` only
after the import.

## 9. The copy on the workload server

The workload server's agent takes image copies through its installer, the same copy target as
for binaries and models ([Storage Servers §16.4](storage-servers.md#164-the-target-pulls-verifies-and-installs)),
into its own **image root**.

**The image root** is `workload_image_dir` (file or environment `OP_AGENT_WORKLOAD_IMAGE_DIR`,
no flag form; [config](../reference/config-env.md)). **On Linux** it defaults to `images` next to
the runtime cache file while `workload_allow_docker` or `workload_allow_qemu` is set, and is empty
otherwise; **on Windows and macOS it is never derived** and has to be set explicitly. (A store-less
or install-dir-less host, whose runtime cache sits in a directory the agent does not own, would
otherwise get a derived root nobody chose.) An explicit value must be absolute and must not overlap another managed directory
or hold the install ledger (a startup error). A derived default that collides with one turns
images off with one warning instead, so an upgraded agent still starts. Copies stage in
`<image root>/.staging/<job>/` and install at `<image root>/<name>/<version>/`. The image store's
index is `server-agent-images.json` next to the runtime cache (mode `0600`). The image root is
reported in the disk telemetry as the kind `workload_images`, and Docker's data root as
`docker_root` when the daemon names one the agent can read as a directory
([Storage Servers §5](storage-servers.md#5-disk-telemetry)). The install ledger opens, and the
installer starts, when an install directory **or** an image root is configured.

**The image store exists** only with an image root and at least one backend that can import
(the Docker client or the VM backend). A host **without an image store** sets no image root in
its installer: an image copy fails `copy.kind_not_configured` at once, before any allowlist
verdict. The sample's `install` block reports `images_dir: true` only while the image root is
open, which is what the gateway's verdict reads.

**The entry.** An image copy must carry `image` with one accepted platform, equal to the
package's platform, a valid image name, version and digests (the index, manifest and config
distinct), a size within the image limit (64 GiB), no category, variant, shared-package fields or
WSL target, and files that are only `oci-layout`, `index.json` and `blobs/sha256/<64 hex>`
(each blob's SHA-256 its name), including the layout files and the index, manifest and config
blobs. Otherwise it is `copy.invalid_job`; `image` on a copy of another kind is too.

**Admission**, before any byte moves, in this order:

1. the **image check**:
   - the agent's allowlist must admit `op-images.invalid/<name>`
     (`workload_docker_allowed_images`, or `workload_docker_allow_gateway_images`), else
     `image.not_allowed`;
   - the copy's platform must be the host's (`linux/amd64` or `linux/arm64`), else
     `image.no_platform`;
   - `workload_allow_docker` or `workload_allow_qemu` must be set, else
     `copy.kind_not_configured`;
2. the final path `<image root>/<name>/<version>` (`copy.kind_not_configured` without an image
   root or an image store, `install.ledger_unavailable` without the ledger);
3. the final path must be free. A committed layout of **another** job already there is
   **replaced** when the image store no longer holds that job's image: no entry names the job,
   its entry reads `missing` (Docker lost the image), or its reference's last import failed. The
   installer then removes the old record and its layout, as a collection would (the record is
   re-read under the install lock), logs both job ids, and installs afresh; a failed removal
   fails the copy with its code. The old layout stays, and the copy fails
   `install.target_exists`, when the store still holds the image (`present`, or an import in
   flight, `importing` or `preparing`), when the current transfer document still names the old
   job (its own copy hands it over again), or when the old layout directory keeps a file the
   record does not list (a removal deletes only recorded files, so the directory stays);
4. the space: the bytes it pulls plus Docker's unpacked estimate of twice the platform's bytes,
   reserved on the image root's volume, else `install.no_space`. On a host that is also a
   storage server the storage transfers, the installs and the image copies reserve from one
   shared space tracker, so none overcommits a volume another writes to.

**The pull** takes `oci-layout`, `index.json` and the index blob first. The index must list the
copy's `manifest_digest` for its platform (the gateway's digest is not taken on trust), else
`image.manifest_invalid`. Then it takes the manifest blob, parses it, and pulls its config and
layers in manifest order. A config other than the copy's `config_digest`, or a size other than
the manifest's, is `image.manifest_invalid`; a layer the package does not hold is
`image.blob_missing`. Every other file of the package (the other platforms' blobs) is skipped,
and the job's byte total becomes the sum of the pulled files. Every file is verified against its
SHA-256 as for any copy.

**Install and hand-over.** The pulled files are installed like a model's (rename into the final
path, a ledger record) as a record of the kind `image` whose files are the pulled ones; hard-link
deduplication never applies. The job then reports the phase **`importing`** and hands the record
to the workload runtime's image store ([§10](#10-the-image-store-and-the-local-import)), which may
report **`preparing`**. The job is `done` only once the import returned, and its result lists the
pulled files. A failed import removes the record and its files and fails the job with the
import's code (`image.import_failed` when it has none).

**Image records are no installed packages.** They are left out of the installed inventory
([Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion)); a document
delete naming one fails `install.image_not_deletable`. Their lifetime belongs to the image store,
which removes a record when it collects the image ([§12](#12-held-images-and-collection)).

**Restarts.** The agent can stop between the commit and the end of the hand-over:

- A committed image record of the job itself at admission skips the pull. It reserves only the
  unpacked estimate and hands the record over again; the ledger alone never makes an image job
  `done`. **When the image store already holds the image** (`ImageHeld`: the hand-over finished
  before the agent stopped), the resume reserves nothing at all and the image stays: a full volume
  must not fail a hand-over that is already done. A cancel while the installer closes keeps the record for the next start; a cancel of a
  job that left the document removes it.
- The **startup reconcile** removes every committed image record whose job no image store entry
  holds and that the **cached** transfer document does not name. It reads only the cached
  document and removes nothing when there is none. It runs on the startup goroutine, after the
  installer exists.
- A **second reconcile** runs once, on its own goroutine, after the first live transfer document
  (a 200, a 304 or a push) reached the installer: the cached document may still name a job the
  gateway dropped while the agent was down.

## 10. The image store and the local import

The image store (`internal/wlrt/images`) imports the installed layouts into the host's backends
and keeps a persisted index of what it imported.

**Import.** The store first re-verifies the layout at its path below the image root
(`ociimage.OpenPlatform`: the index blob, then only the platform's manifest, config and
layers, each re-hashed) and checks that it is the image the copy names (index, manifest and
config digest), else `image.import_mismatch` or the layout's own `image.*` code. It then
imports into **each** backend present:

- **Docker.** The store reads the daemon's image store from `GET /info`: a `DriverStatus` value
  `io.containerd.snapshotter.v1` is the **containerd** image store, anything else the
  **classic** store. It streams a tar through `POST /images/load?quiet=1` from the staged blobs
  (the layers as stored, compressed or not) and reads the whole answer stream, since a failed
  load can answer HTTP 200 with the error only in the stream. It then checks the identity:
  - **classic:** a docker-archive (`manifest.json` with `Config`, `Layers` and `RepoTags`).
    The image inspected as `sha256:<config digest>` must have the **config digest** as its ID;
  - **containerd:** the OCI layout with an `index.json` narrowed to the platform's manifest,
    annotated `io.containerd.image.name`. The image inspected by its tag must have the
    **platform manifest digest** as its ID. That store does not address an image by its config
    digest, so the config is checked through the layout the store verified itself.
  The tag is `op-images.invalid/<name>:<version>`, or `op-images.invalid/<name>:idx-<index hex>`
  for a version Docker's tag grammar refuses. It only names the image for collection: starts and
  checks go by ID. A load and its check are bounded by 15 minutes (`image.import_timeout`); any
  other daemon failure is `image.import_failed`, with the reason class logged, never the daemon's
  text. A failed check removes what the load produced and is `image.import_mismatch`.
- **VM.** The store reports **`preparing`** and asks the VM backend to prepare the image's rootfs
  ahead ([§11](#11-starting-a-delivered-image)), bounded by 6 minutes (`image.prepare_timeout`;
  any other failure `image.prepare_failed`), so the first start waits for neither a download
  nor a preparation.

An import is **idempotent**: a backend that already holds the reference (a Docker image that
still inspects under its ID, a prepared VM image) is not asked again, so the installer may hand
the same record over after every restart. The job joins the entry's jobs. A reference whose
platform manifest changed is imported anew, and its earlier Docker image is removed afterwards.
Every state change writes one log line with the image, the version, the job and the code, never a
path. The code `image.docker_store_unsupported` is reserved: both Docker image stores keep a
checkable identity, so no daemon produces it.

**The index** (`server-agent-images.json`) keeps, per reference
(`op-images.invalid/<name>@<index digest>`), the name, version, platform, manifest and config
digests, the copy jobs that delivered it, the Docker store, image ID and tag, whether the VM
prepared it, and when it was imported. It is written through a synced temp file and a rename. A
file that cannot be read or decoded, or that holds a malformed entry, is renamed aside to
`<index>.corrupt-<unix seconds>` and logged without its path; the well-formed entries are kept
and written back. Only finished imports are persisted; an import in flight or a failure lives in
memory.

**Re-verification.** The store re-reads the daemon (`GET /info`) and inspects every Docker image it
holds at start and **before every sample**, bounded by the sample interval. An image whose ID is
gone (a prune) or that lives in another image store than the daemon's now reads `missing`, and
one found again reads `present`; an unreachable daemon changes nothing. The check at start is
bounded to about **5 s** (a daemon that accepts connections but does not answer delays the
start by that much at most, logged once).

## 11. Starting a delivered image

The local image policy runs first, on the reference as named: the digest pin and the allowlist
of [Workload Containers §3.2](workload-containers.md#32-the-local-image-policy) apply unchanged
(`image_digest_required`, `image_not_allowed`). An image on the reserved host in another
spelling, or without a valid name and digest, is then `not_permitted` with
`image_ref_invalid`.

- **Docker:** the container is created from the Docker image ID the store holds
  (`CreateConfig.Image = <ID>`); Docker is **never asked to pull** the reserved host. An image the
  store does not hold, or one Docker lost since, is `backoff` with the reason
  **`image_not_delivered`**. A request waiting for such a start is answered at once with that
  reason instead of after the backoff or the startup timeout. A request that arrives once the
  image is delivered cancels the backoff and starts the container at once.
- **VM:** the VM backend resolves the reference through its **disk source**, which hands every
  other host to the OCI pull unchanged. For the reserved host it asks the image store for the
  platform image (config and layers re-read and re-verified from the layout). It hard-links each
  layer into the VM backend's blob store (a copy across file systems, a temporary file renamed
  into place), and prepares the rootfs as after a pull. The blob store and the image root then
  share the layer **inodes**; the bytes stay until both links are gone. No registry request is
  made and no `pulling` state is shown. An image the store does not give, or a layer without its
  file, is `image_not_delivered`; a link that fails otherwise, or a start that gives up, is
  `rootfs_prepare_failed`. The OCI pull's per-layer size check (`too_large`) does not apply to a
  delivered image: a layer too large for `workload_vm_rootfs_max_mb` fails the preparation as
  `rootfs_prepare_failed`.

A container entry's status carries `running_image`, the reference its running instance was
started from ([Workload Containers §3.7](workload-containers.md#37-status-in-the-telemetry-sample)).

## 12. Held images and collection

**The document keys.** The workload document of an agent that declares `workload_images` gains
two keys ([Workload Containers §2](workload-containers.md#2-the-workload-document-and-its-delivery)):

- `held_images`: `[{image, reason}]`, sorted by image, then reason, the storage-delivered
  references the agent must keep although no container entry names them. The reason is `next`
  (an image a definition will run) or `rollback` (the image a rollback would go back to);
- `image_names`: the image names the server's definitions pin first, sorted, then every other
  catalogued name, sorted, at most 64 in all. The agent reports its allowlist verdict for each.

Neither key enters any `spec_hash`; both enter the ETag, so a change is pushed. An agent without
`workload_images` gets neither key, and its document is **byte for byte** what it was before the
feature. A server without an enabled kind still gets both keys (and no containers), so a
feature agent keeps what is delivered and pinned there. A catalog read that fails fails the
document's derivation (`500 workload_config.read_failed`), never an empty hold list. The
document's size budget counts both keys.

**What the gateway holds** (`heldImagesIn`), each as `next`:

- a reference a definition on the server pins that **no entry of the document names** (the
  server runs no kind, or the entry needs a feature the agent lacks). The agent keeps only what the
  document names, so without it the image would be gone once the definition runs again;
- for each pinned image, the **latest** catalogued version when it ranks newer than the pinned
  one (the retention ranking of [§5](#5-retention)); a pin the catalog does not know holds nothing;
- every **queued or running** image copy onto the server, unless a definition pins its version;
- per image name, the **single newest-ranked done copy** onto the server, while its version is
  still catalogued and ranks newer than every catalogued version of that name a definition on
  the server pins.

The switches ([§17](#17-switching-image-versions)) add, unless a definition on the server pins the
reference already:

- as `next`, the catalog target of every **open** (`queued` or `waiting_idle`) switch onto the
  server, and as `rollback` the catalog **from-image** of each such switch too, so the version a
  definition leaves stays on the server (and, through retention, in storage) while the switch
  waits and after it applies for as long as a rollback can go back. A queued switch's from-image
  is still the pinned image and is not held twice;
- as `rollback`, the catalog from-image of each definition's **latest applied switch** while it is
  still in effect (the definition runs that switch's target on that server). A registry
  from-image is not held: Docker keeps or pulls it as before.

**Failed and cancelled copies are never held.** The bound on done copies lets the agent collect a
superseded delivery (an older done copy, or one a newer pin overtook), so the image root does not
fill with every version ever delivered.

**What the agent keeps.** The runtime's keep set is every current spec's image, the image of a
spec waiting under `apply: "when_idle"` ([§17.3](#173-who-waits-the-idle-rules-per-kind)), every
image an instance is held with (running, or being stopped) and every held image. The image store
**collects** every reference outside it that no import is working on:

1. its Docker image. The store removes its own tag; Docker deletes the image once no other tag
   holds it. When the tag is already gone, the image is removed by ID, unless other tags now
   name it (then it is left to them). It never forces, and never touches another repository's tag or an image another entry holds. An image
   a container uses refuses, and the entry waits for the next run;
2. its prepared VM image. `image_in_use` keeps the entry; an image the VM backend does not hold
   counts as removed;
3. the install record (and files) of every job that delivered it. The entry goes only once all
   are gone.

Each finished step is persisted, so a kept entry resumes where it stopped; a stuck entry is
logged at warning level once per step and code. Images the store did not import are never
touched. A collection runs after every applied document, after an instance stopped and after
the startup adoption, one at a time and off the runtime's owner (it may wait for the installer's
lock). Nothing is collected before the first document is applied; the cached document is applied
at start before the gateway's, so the **startup collection already keeps the cached held
images**.

**The VM collector** keeps the held images too: besides the current VM entries and the held VMs,
every image `held_images` names stays in the rootfs cache, also at the startup sweep
([Workload Containers §14.3](workload-containers.md#143-images-and-the-rootfs)).

## 13. States and the matrix

**The agent's report.** The sample's `workload` block gains `images`
([Workload Servers §5.4](workload-servers.md#54-the-sample-block)):

```json
"images": {
  "entries":  [{"image": "op-images.invalid/agent-codex@sha256:…", "state": "present"}],
  "verdicts": [{"name": "agent-codex", "allowed": true}],
  "store": "classic"
}
```

- `entries`: one per reference of the keep set, sorted. The state is `present`, `importing`,
  `preparing`, `missing` (not held, or found gone) or `failed` with the import's `code`;
- `verdicts`: the agent's allowlist verdict per image name of `image_names` and of the keep set.
  The allowlist itself is never reported;
- `store`: `classic`, `containerd`, or absent without Docker.

The gateway keeps the block in memory with the rest of the workload block. It drops an invalid
entry alone (an image that is no canonical reference, an unknown state, a repeat), as it drops a
verdict whose name is no image name; a malformed code loses only itself, an unknown store reads
as none, and at most 256 entries and 256 verdicts are kept.

**The state of a version on a server** (`imageServerStatesFor`) comes from the **newest image
copy job** of that version onto the server that was not cancelled (a cancelled copy leaves what
was there):

| Job | Agent's entry | State |
|---|---|---|
| queued | | `queued` |
| running | the phase the target last reported: `queued` | `queued` |
| running | `transferring`, or no phase known | `copying` |
| running | `verifying`, `installing` | `verifying` |
| running | `importing`, `preparing` | `importing`, `preparing` |
| failed | | `failed`, with the job's code |
| done | `present` | `ready` |
| done | `failed` | `failed`, with the agent's code |
| done | `importing`, `preparing` | `importing`, `preparing`, with `bytes_done` equal to `bytes_total` |
| done | none, or `missing`, and no sample received **more than 2 minutes after the job finished** (`imageDriftGrace`, gateway receive time) judges it yet: the agent keeps and reports a version only once its workload document names it, so an early `missing` is not drift | `importing`, with `bytes_done` equal to `bytes_total` (the transfer is over) |
| done | none in a later sample, or `missing` | `missing` while the gateway wants the version there and the sample judges the copy ([§18.2](#182-drift-and-the-self-heal)), else no state |
| running | no progress for 10 minutes in a phase that can stall | `stalled` ([§18.3](#183-stalls)) |
| done, or failed but not by a stall | the agent reports it `missing`, or leaves it out of a sample that has an images block | `missing`; `failed` with `image.drift_retries_exhausted` once the self-heal bound is used up |

The two states of the monitoring, `missing` and `stalled`, are judged from the same copy job and the
newest sample ([§18](#18-monitoring)). A cancelled copy never decides a state, so a version whose
only copies were cancelled and that the agent reports `missing` has no state below the self-heal
bound, and `failed` with `image.drift_retries_exhausted` at it.

A done copy the agent has **not reported yet** reads `importing` until a sample received after
the job finished says otherwise: the agent reports an image's status only with its next sample.
Until then the verdict counts the copy as on its way (`copy.already_running`), so a second copy
is not queued. `since` is the job's creation, start or end; a running copy's bytes are its live
progress.

**The matrix** is, per version, the states on the workload servers the caller has the workload
right on ([§6](#6-api)).

## 14. Failure and restart behaviour

| Event | Behaviour |
|---|---|
| Agent stopped between the commit and the end of the import | The record stays; the job, still in the document, hands it over again at start ([§9](#9-the-copy-on-the-workload-server)). A job the gateway dropped meanwhile loses its record at the startup reconcile or after the first live document |
| Agent restart | The persisted index re-attaches the Docker images by ID and the prepared VM images; every entry is re-verified at start (bounded to about 5 s) and before every sample. A **VM-prepared** entry is verified against its staged layout too (`index.json`, the platform manifest blob and the config and layer blobs it names must be regular files in `<image root>/<name>/<version>`, also on a VM-only host): a lost layout reads `missing`, and restored files read `present` again. A Docker-only entry ignores the layout |
| Docker image pruned by hand | The entry reads `missing` in the next sample; a start of it is `image_not_delivered`. The state is `missing` while the gateway wants the version there and the sample judges the copy (else there is no state, and a new rollout is admitted). The self-heal queues a copy, within its bound ([§18.2](#182-drift-and-the-self-heal)). The new copy replaces the earlier record and layout at `<name>/<version>` ([§9](#9-the-copy-on-the-workload-server)), installs afresh and its import makes the image `present` again |
| Docker image store switched (classic to containerd) | The entries of the old store read `missing` |
| Image in use at collection | Docker refuses the removal; the entry is kept and retried at the next collection |
| Index unreadable | Moved aside to `<index>.corrupt-<time>`; the well-formed entries are kept. Images of lost entries stay in Docker untracked |
| Source storage server offline | The verdict finds another readable source with a network path, else `image.no_source`; a running copy behaves like any copy ([Storage Servers §22](storage-servers.md#22-failure-and-restart-behaviour)) |
| Copy cancelled | The target removes its staging; the version keeps the state of the copy before it |
| Catalog read fails while deriving a document | The document is not served or pushed (`500 workload_config.read_failed`); the agent keeps its last one |
| Gateway restart with open switches | The switches are rows: the rollout loop picks them up from its first pass, a minute after the start. An auto switch of a generic or MCP definition waits until the agent's features are known again |
| A switch's copy refused (server offline, allowlist, space) | The switch stays `queued` with the code as its `error_code`; the loop queues the copy again while the server has no state of the version |
| A switch's copy failed on the server | The switch stays `queued`; a new rollout of the version lets it apply, a newer switch supersedes it |
| The definition edited, moved or deleted while a switch is open | The editor's image change supersedes it, a move supersedes it at its next step, a delete cancels it |
| Agent definition never idle | The switch stays `waiting_idle`; "switch now" applies it and ends the sessions |
| Generic or MCP container never quiet | The auto switch stays `waiting_idle` with `switch_pending` reported; "switch now" applies it |
| Auto-switched image fails to start | Rolled back within the startup timeout plus 5 minutes; the version counts as failed on that server ([§17.6](#176-auto-rollback)) |
| Agent offline, or Docker or the VM kind not usable, after an auto switch | Not a failure of the image: no rollback |
| Gateway restart during an automatic import | The uploads of the earlier run that no plan of this process started are cancelled by the first plan (an earlier run left them streaming into nothing), which fails their packages so they are replaced at once; the ledger is seeded from the persisted upload jobs, so a version retention removed is not imported again ([§19.4](#194-the-automatic-import-and-its-backoff)) |
| The build manifest is unreadable, of another schema or without a valid build time | Nothing is imported from it; the import view shows `workload_image.reference_build_invalid` with the last good build marked stale; an unreadable file is not read again until its mtime changes |
| A layout changed while it streams | The stream fails (`import.stream_failed`), the upload is cancelled, the image backs off and the manifest is read again |
| An import the storage server or its agent fails | The image backs off on that server (one minute, doubling, at most one hour) with the job's code; a manual "import now" ignores the backoff |
| The pre-copy's copy finished, but the image later goes missing on the server | Not delivered again by the pre-copy, which delivers once; the self-heal delivers it ([§18.2](#182-drift-and-the-self-heal), [§19.6](#196-the-pre-copy)) |
| A copy makes no progress for 10 minutes | Cancelled as `image.copy_stalled` and retried once; a stalled retry fails with the same code and waits for an operator ([§18.3](#183-stalls)) |
| Gateway restart | The copy jobs, switches and dismissals are rows, so the self-heal bound, the copy history and the dismissals survive. The stall measure and the once-per-change log marks are in memory: a copy's 10 minutes start again from the first pass that sees it |
| The self-heal bound used up | `failed` / `image.drift_retries_exhausted`, shown in the problems list with a retry that resets the bound ([§18.4](#184-the-problems-list)); nothing is copied until then |
| An allowlist entry removed later | The start reads `image_not_allowed` as before, and the problems list shows the copy or the predicted refusal with the entry to add (`image.not_allowed`) |

## 15. Operator notes

**Building an archive.** Any of these produces a tar this stage accepts:

```sh
docker buildx build --platform linux/amd64,linux/arm64 --output type=oci,dest=image.tar .
docker save my-image:tag -o image.tar     # Docker 25 and later writes an OCI layout
```

An older `docker save` writes the legacy Docker layout (`<id>/layer.tar` entries and no
`blobs/sha256/`), which is refused (`image.unexpected_entry`); the files a Docker 25+ `docker save`
adds beside the layout (`manifest.json`, `repositories`) are read and ignored. A single-platform archive is fine. Other platforms in the
archive are skipped; an archive with no `linux/amd64` or `linux/arm64` image is
`image.no_platform`.

**Allowlist.** A workload server's agent runs, and accepts a copy of, an image only when its
repository is in the agent-local `workload_docker_allowed_images` (or
`workload_docker_allow_gateway_images` is on). The entry for a catalogued image is the
repository `op-images.invalid/<name>`, added **once per server and image name** and valid for
every later version of it. The gateway never changes that list. The rollout preview names a
missing entry with the exact text to add ([§8](#8-rollout-to-workload-servers)), and the portal
copies it.

**The digest to use.** Pin the `reference` shown in the catalog, not the digest `docker` prints
for the archive: the catalog's digest is of the canonical index the storage agent writes.

**A workload server** needs `workload_allow_docker` or `workload_allow_qemu`, which also set the
image root's default. It needs free space on the image root for about three times the platform's
bytes per version in flight. In Docker the image appears as `op-images.invalid/<name>:<version>`.
Do not remove it by hand: it then reads `missing`, and a start of it is `image_not_delivered`
until a new rollout of the same version delivers it again. That copy replaces the earlier layout
on the image root ([§9](#9-the-copy-on-the-workload-server), [§14](#14-failure-and-restart-behaviour)).
Do not put files into a layout directory either: a file the record does not list keeps the
directory, and the new copy then fails `install.target_exists`.

**Switching.** Auto-update suits the agent templates (on by default for a new one from the
catalog); for a generic or MCP definition it needs agents of 0.43.0 or later, else the switch
fails `copy.agent_too_old` once per version. An automatic switch waits for idle. A switch you
confirm yourself applies at once when its target is ready and ends the live work the preview
names; one that waits for its copy applies once the copy is done, at once for a generic or MCP
definition and through the idle gate for an agent definition.
A rolled-back version is not auto-switched to again on that server; switch to it by hand once it
is fixed, or upload a newer version. To see why a switch waits, read its `error_code` (a copy
refusal) and the matrix cell of its target on the server.

**The reference image.** The `agent-builder` packs the reference image `agent-codex` with every
update; nothing is built or pushed by hand:

```sh
docker compose build agent-builder && BUILD_AGENTS=true docker compose up -d
```

The gateway then reads `images/manifest.json` on the agents volume, uploads the image onto the image
storage servers and pre-copies it to the servers whose definitions use an older version
([§19](#19-the-reference-build-and-the-automatic-import)). Before that, mark the storage server
that holds images in the portal (Workload images, "workload images"), unless the deployment has
exactly one storage server. The build covers the builder's own architecture; to add the other
one, build the image with `AGENT_IMAGE_OTHER_ARCH=arm64` (or `amd64`), which needs QEMU binfmt on
the build host (for example `docker run --privileged --rm tonistiigi/binfmt --install all`). The
catalog version of the image is its version label and the first 12 hex digits of its index
digest (`2.16.1-3fa9c2d41b07`). A bump of the pinned Go image of the image's setup stage, of
`gateway-connect` or of the base image changes the bytes and therefore the digest, and the
update imports a new version; the older one stays until retention removes it ([§5](#5-retention)).
A definition that pins an older version keeps it until it is switched
([§17](#17-switching-image-versions)). The import can be switched off
(`workload_images_auto_import`); "import now" then still works.

**Known limitation: `docker_root` on Docker Desktop for Linux.** The agent reports Docker's data
root as the daemon names it (`DockerRootDir`) when a directory of that path exists on the host.
Docker Desktop runs its daemon in a VM, so the name is a path inside that VM. When the host has a
directory of the same name, the disk telemetry attributes `docker_root` to the host's disk, which
is the wrong disk. The image root (`workload_images`) is not affected.

**Known limitations.** These are properties of the code as it is, not faults to clear:

- **A native macOS ServerAgent cannot receive workload images.** The image platforms are
  `linux/amd64` and `linux/arm64`, and the host's platform has to be one of them
  (`image.no_platform` otherwise, [§8](#8-rollout-to-workload-servers)); any other or
  unknown host platform, a macOS one included, offers nothing.
- **The containerd store's identity check proves the tag, not the content.** That store loads and
  tags an image whose layer is no tar, whose index names a manifest blob it does not hold, or
  whose manifest names an absent config, without any error. The agent therefore relies on
  streaming every blob after verifying it, and a cut stream failing the request
  ([§10](#10-the-image-store-and-the-local-import)). Both stores can answer a failed load with
  HTTP 200 and the error only in the message stream, which the agent reads.
- **A queued switch whose copy failed on the server stays queued.** The apply-queued pass retries
  every minute; only a refusal to queue the copy fails the switch. Cancel it or fix the cause
  ([§17.1](#171-switches-their-modes-and-states)).
- **Auto-rollback judges only a clear state.** Any gateway-side state other than `unknown` keeps it
  from judging, an instance's `backoff` does not count, a definition that was deleted or moved is
  not looked at, and the window compares the gateway's and the agent's clocks, so clocks that
  disagree by minutes shift it ([§17.6](#176-auto-rollback)).
- **The gateway's 10-minute stall measure does not judge a copy in `queued`, `importing` or
  `preparing`.** The agent's own bounds end the import (15 minutes) and the preparation (6
  minutes) ([§18.3](#183-stalls)).
- **The portal's switch text is stricter than the backend.** A manual switch to a target that is
  ready applies at once, for every kind, and ends live agent sessions; only a switch the rollout
  loop applies waits for the idle gate ([§17.3](#173-who-waits-the-idle-rules-per-kind)).
- **Not yet run on real hosts:** see [Risks and Technical Debt](../11-risks-and-technical-debt.md)
  (workload images on real hosts).

## 16. Error codes

**The upload and the catalog** (stage one):

| Where | Code | Meaning |
|---|---|---|
| 400 | `storage.image_invalid` | The image upload request fails validation; the message states the fixed reason (name, version, category/variant/platform, archive format, file count, or an archive over 64 GiB) |
| 409 | `storage.images_unsupported` | The storage server's agent does not declare `storage_images`; update it |
| 400 | `container.image_reference_invalid` | A definition's image on `op-images.invalid` is not exactly `op-images.invalid/<name>@sha256:<64 hex>` |
| 400 | `system.workload_images_retention_invalid` | `workload_images_retention` outside 1 to 100 |
| 404 | `workload_image.not_found` | The image name is unknown, invalid or not visible to the caller; for a rollout also the version |
| 500 | `workload_image.request_failed` | Any other fault reading the catalog or queueing a rollout |
| job error | `upload.result_mismatch` | The agent's done report does not match the image upload (files, layout, platforms or the metadata bounds of [§3](#3-uploads-and-their-codes)); the package is removed |
| job error | `image.duplicate` | The image's index digest is already a ready package of the same name on this storage server; the message names that version |
| job error | `image.archive_corrupt` | The tar is unreadable or damaged |
| job error | `image.unexpected_entry` | The tar holds an entry type or name the layout does not allow |
| job error | `image.digest_mismatch` | A blob's bytes do not match its digest |
| job error | `image.blob_missing` | A manifest names a blob the archive does not hold |
| job error | `image.manifest_invalid` | An index or manifest is malformed or disagrees with a size, digest or platform it declares |
| job error | `image.media_type` | A media type is not one of the known OCI or Docker types, or a layer is zstd-compressed (refused at upload; re-export the image with gzip layers) |
| job error | `image.foreign_layer` | A config or layer points at external URLs |
| job error | `image.no_platform` | No `linux/amd64` or `linux/arm64` image in the archive |
| job error | `image.platform_duplicate` | Two entries for one platform |
| job error | `image.too_many_blobs` | More than 512 blobs |
| job error | `image.too_large` | More than 64 GiB in total, or a document above 4 MiB |
| job error | `upload.no_space` | The binaries volume cannot hold the layout |
| job error | `upload.io_failed` | The archive or layout could not be read or written (the agent log has the cause) |

**The rollout, the copy and the import** (stage two). A rollout row's `reason` is one of the
verdict codes; the same codes, and the agent's own, are a copy job's error code:

| Where | Code | Meaning and remedy |
|---|---|---|
| 400 | `workload_image.rollout_invalid` | No server, more than 32, or a server id that is no safe segment |
| 400 | `storage.copy_invalid` | A storage catalog copy (or its targets) of an image package: roll it out from the Workload images view |
| rollout row | `server.not_found` | The caller lacks the workload right on the server, or it does not exist |
| rollout row | `image.server_offline` | The server's agent is offline or its features are not yet known; retry when it reports |
| rollout row, job error | `copy.agent_too_old` | The agent does not declare `workload_images`; update it to 0.43.0 or later |
| rollout row, job error | `copy.kind_not_configured` | The server has no image root or no Docker or VM backend: set `workload_allow_docker` or `workload_allow_qemu` (and `workload_image_dir` when the default collides) |
| rollout row, job error | `image.no_platform` | The image does not offer the server's platform (gateway), or the copy is not for the host's platform (agent); upload an archive with that platform |
| rollout row, job error | `image.not_allowed` | The server's allowlist does not admit `op-images.invalid/<name>`; the remedy names the entry to add to `workload_docker_allowed_images` |
| rollout row, job error | `install.no_space` | The image root's volume lacks about 3 × the platform's bytes (gateway), or the pulled bytes plus twice the platform's bytes (agent); free space |
| rollout row | `image.no_source` | No ready copy of the version on a storage server the caller may read has a network path to the server |
| rollout row | `copy.already_present` | The version is ready on the server |
| rollout row | `copy.already_running` | A copy of the version onto the server is on its way, or done and not yet reported |
| rollout row | `storage.package_not_ready`, `storage.package_busy`, `storage.copy_failed` | The source package changed or became busy since the verdict, or the store failed for this row |
| job error | `copy.result_invalid` | The done report is not the platform's subset of the layout ([§8](#8-rollout-to-workload-servers)) |
| job error | `copy.invalid_job` | The copy entry's image fields or files are not a valid image copy |
| job error | `install.target_exists` | Another job's layout holds `<name>/<version>` on the image root and is kept: its image is still held, its job is still in the document, or its directory keeps a file the record does not list ([§9](#9-the-copy-on-the-workload-server)) |
| job error | `image.manifest_invalid`, `image.blob_missing`, `image.digest_mismatch` | The index names another manifest for the platform, the manifest's config or a size differs, a layer is not in the package, or a blob fails its digest |
| job error | `image.import_mismatch` | The imported image's ID is not the digest the copy names (classic: the config digest; containerd: the platform manifest digest), or the layout is not the image the copy names; the image was removed again |
| job error | `image.import_timeout` | The Docker load and its check took longer than 15 minutes |
| job error | `image.import_failed` | The Docker daemon or the image store failed otherwise (the agent log has the reason class) |
| job error | `image.prepare_failed`, `image.prepare_timeout` | The VM backend could not prepare the rootfs ahead, or took longer than 6 minutes |
| container reason | `image_not_delivered` | A definition names a reserved-host image the store does not hold; roll the version out to the server |
| container reason | `image_ref_invalid` | A reserved-host image in another spelling, or with a malformed name or digest |
| document delete | `install.image_not_deletable` | A document delete named an image record; images are removed by the image store |

**Switching** (stage three):

| Where | Code | Meaning and remedy |
|---|---|---|
| 400 | `workload_image.switch_invalid` | No definition, more than 64, an id that is no safe segment, an invalid image name, or a version that is no safe segment; the message names the rule |
| 404 | `workload_image.not_found` | The switch target is not a ready version with metadata |
| 404 | `container.not_found` | The caller may not switch a definition of the request, or it does not exist |
| 404 | `workload_image.switch_not_found` | The switch id is unknown, or its definition is gone or not the caller's to switch |
| 409 | `workload_image.rollback_not_latest` | A rollback of a switch that is not the definition's latest applied switch still in effect |
| 409 | `workload_image.switch_not_waiting` | "Switch now" on a switch that is not `waiting_idle` |
| 409, preview `wait_reason` | `image.not_ready_on_server` | The target is not ready on the definition's server: the preview says the switch waits for the copy; "switch now" is refused and the switch keeps waiting |
| preview `refusal` | `image.no_platform`, `image.not_allowed` | The server can never take the target; the definition gets no switch |
| switch `error_code` | `copy.agent_too_old` | A generic or MCP definition's auto switch on an agent without `workload_image_apply_when_idle`; update the agent to 0.43.0 or later. Recorded once per definition and version |
| switch `error_code` | `storage.copy_failed` | The switch's copy could not be queued; the switch failed |
| switch `error_code` | a copy refusal code ([§8](#8-rollout-to-workload-servers)) | The switch's copy was refused; the switch stays queued and the copy is queued again |
| switch `error_code` | `start_failed`, `crashed`, `backoff` | The state that rolled an auto switch back |

**The reference import** (stage four):

| Where | Code | Meaning and remedy |
|---|---|---|
| 409 | `workload_image.no_reference_build` | "Import now" while the gateway has read no build manifest; build the agent-builder image and start it with `BUILD_AGENTS=true` |
| 409, import `problem` | `image.no_storage_server` | No storage server is marked as an image storage server and there is not exactly one storage server; mark one |
| 409, import `problem` | `image.storage_images_unsupported` | The marked storage servers (or the only one) run a ServerAgent that does not declare `storage_images`; update it |
| 403 | `storage.manage_forbidden` | "Import now" or the mark by a caller without the manage right on an (image) storage server |
| import `manifest_error` | `workload_image.reference_build_invalid` | The build manifest is unreadable, of another schema or without a valid build time; the build is rebuilt or the file repaired |
| image `error` | `pack.failed`, `pack.rootfs_missing` | The packer failed for the image, or its root filesystem was missing; the agent binaries were built anyway |
| image `error`, job error | `import.entry_invalid` | A manifest entry the gateway does not import: an invalid name, digest or directory, or a layout it could not read |
| server `code`, job error | `import.stream_failed` | The layout could not be streamed to the storage listener; the upload was cancelled and the image backs off |
| server `code`, job error | `import.digest_mismatch` | The ingested image's index digest is not the one the manifest names; the package is not catalogued |
| server `code` | `import.start_failed` | The upload could not be started for a reason without a code of its own |
| server `code` | `storage.package_exists` | A package of the version exists that is neither ready nor being written (missing, or failed with files on disk); delete it in the storage catalog |
| server `code` | the codes of an upload that could not be started | `storage.agent_unreachable`, `storage.no_secure_path`, `storage.space_unknown`, `storage.space_insufficient`, `storage.dir_not_configured`, `storage.images_unsupported`, `storage.image_invalid`, `storage.upload_invalid`, `storage.agent_too_old`, `storage.manage_forbidden`, `server.not_found`, `system.smtp_key_required` (a missing encryption key of the gateway); see [Storage Servers §10](storage-servers.md#10-chunked-uploads) |
| server `code` | the upload job's own code | `image.*` of the ingest ([§3](#3-uploads-and-their-codes)), `upload.*`, or `job.failed` / `job.cancelled` without one |

Codes never carry a request value, a path, a registry URL or daemon text.

## 17. Switching image versions

A **switch** moves one container definition (a generic, MCP or agent definition; an agent
template's definition is its container) from the image it runs to another version of a catalog
image. It is recorded, then **applied** by rewriting the definition's `image`: the same store
write as an editor save, followed by `dropIfChanged` (an agent definition's live sessions end,
[Agent Workloads §3](agent-workloads.md#3-agent-templates)) and the push of the server's workload
document. The code lives in `internal/portal` (`service_workload_image_switches.go`, the
auto-update and auto-rollback in `service_workload_image_autoswitch.go`, the picker and hints in
`service_workload_image_choices.go`), the idle gate in `internal/acphub` and the rollout loop in
`internal/gateway/workload_image_rollout.go`.

### 17.1 Switches, their modes and states

A switch is a row of `workload_image_switches`
([Data Model](../reference/data-model.md#workload-servers), [migration 174](../reference/data-model.md#4-migration-history-177-migrations)):
`id` (`wis_` + 32 hex), the definition (`container_id`), its `server_id`, the `image_name`, the
`from_image` and `to_image` references, `mode`, `state`, `initiated_by` (the user, or
`system:image-rollout`), `error_code`, `created_at`, `updated_at` and `applied_at` (null until it
took effect). It has no foreign key: a deleted definition keeps its history.

| Mode | Recorded by |
|---|---|
| `manual` | A person, from a catalogued version: the switch dialog, or an editor save that changes the image to a catalog version |
| `move` | The same, from an image the catalog does not know (a registry reference, or a catalog version no longer catalogued): a move onto the catalog ([§17.8](#178-moving-onto-the-catalog-hints-and-the-picker)) |
| `auto` | The auto-update ([§17.5](#175-auto-update)) |
| `rollback` | A rollback, by a person ([§17.7](#177-rollback)) or the auto-rollback ([§17.6](#176-auto-rollback)) |

| State | Meaning |
|---|---|
| `queued` | Open: the target is not ready on the server yet (its copy is queued), or it waits for the rollout loop |
| `waiting_idle` | Open: the target is ready, and the switch waits for the definition to be idle ([§17.3](#173-who-waits-the-idle-rules-per-kind)) |
| `applied` | The definition runs the target; `applied_at` is set |
| `failed` | It cannot apply: `copy.agent_too_old` (an auto switch the agent cannot take when idle) or `storage.copy_failed` (its copy could not be queued) |
| `rolled_back` | An applied (or, for a generic or MCP auto switch, a written) switch was reversed; an auto-rollback sets the failing state as `error_code` |
| `superseded` | A newer switch or an editor change of the image replaced it, or its definition moved to another server or runs another image since |
| `cancelled` | Its definition was deleted, an auto switch's auto-update was turned off, or a rollback whose apply failed |

**One lock.** A single service lock (`imageSwitchMu`; one gateway process) serializes every
switch step that writes, the apply, the queued and the auto pass, the confirmation, the
rollback, the auto-rollback, "switch now", the superseding and the cancelling, with the editors'
image writers (the container and agent template update, the admin actions, which rewrite the
whole row). Under it each step reads the switch and its definition **again**: a switch in another
state than expected is left as it is, one whose definition is gone is `cancelled`, and one whose
definition moved to another server or no longer runs the switch's from-image (a `waiting_idle`
switch: nor its target, which a generic or MCP switch has written already) is `superseded`;
nothing is written to the definition then. **Copies are queued outside the lock**: a holder only
decides and records, and the copies (which can run a NetBird policy pass of up to 30 s) are
queued once it is released; the outcome is written after the lock is taken again, and only onto
a switch still `queued` for the same target.

**The copy of a switch.** A target not ready on the server gets its copy queued as
`system:image-rollout` with the reason `switch` ([§8](#8-rollout-to-workload-servers)). A copy on
its way or done already is fine: the switch applies once the image is ready. **Any other refusal
code** (`image.server_offline`, `image.not_allowed`, …) is kept as the switch's `error_code`, and
the switch **stays `queued`**; the rollout loop queues the copy again whenever the server has no
state of the version at all (never queued, refused, or cancelled). Only a copy that **cannot be
queued** (a store failure) fails the switch with `storage.copy_failed`, so no later pass applies it
behind its initiator's back. A copy that failed on the server is left as it is: the switch waits
until a rollout delivers the version or a newer switch supersedes it.

**A lost applied record.** The apply writes the definition's image and then records the switch
`applied` in a separate store call (and, for a rollback, marks the reversed switch `rolled_back`).
When the record is lost (a store error between the two), the switch still reads open while the
definition already runs its target. The next pass that finds a switch for the same server whose
definition image *is* its target (from-image and target differing, and not a generic `waiting_idle`
switch, whose write is the idle write itself) records it applied ("switch found written, recorded
applied") instead of writing it again. The same recovery runs before a newer latest supersedes
an outdated auto switch ([§17.5](#175-auto-update)). Until that pass the switch shows as open.

**The latest applied switch** of a definition is the applied switch with the latest `applied_at`,
then `updated_at`, then `created_at`, then the greater id. A switch applied at a time not after
the previous one's `applied_at` is recorded a microsecond after it, so the latest is always the one
applied last. The rollback, its hold and the definition's `latest_applied_switch` use the same
order, and only **while it is still in effect** (the definition runs its target on its server).

Every state change logs one line with the image, the index digest, the server, the definition,
the switch, the state and the code.

### 17.2 Preview, apply and the editors

**The preview** (`POST …/workload-images/switches`, [§6](#6-api)) resolves the target (the given
version, else the latest, a ready version with metadata) and for each definition reads its server,
the target's state there ([§13](#13-states-and-the-matrix)) and the verdict of
[§8](#8-rollout-to-workload-servers) as `system:image-rollout` would get it. Only
`image.no_platform` and `image.not_allowed` are a **refusal** (the server can never take the
target); a target that is not ready otherwise is `wait_reason: image.not_ready_on_server`. It
counts the live work: an agent definition's live sessions (its template's), any definition's
instances the agent reports pulling, starting or running (else the container itself). Nothing is
written.

**Apply** (`?confirm=1`) plans the same way and then, under the lock, for each definition in
request order: a refused one gets nothing; one that is gone or moved since the preview is left
out. Its open switches are `superseded` (the latest choice wins), and one already on the target
gets nothing more (the exception: a request with `image_auto_update` for a definition already on the
target is the **flag-only toggle**, see below). Any other gets a switch initiated by the caller, `manual`, or `move` when the
catalog does not know its image. A target **ready** on the server is **applied at once**, for
every kind of definition: a generic or MCP definition's live instances restart on the new image,
an agent definition's live sessions end (the preview named both). Any other switch is `queued`,
its copy queued after the lock. A switch never applies early.

**The request's `image_auto_update`** (`true` or `false`) is applied to each definition first,
under the same lock; an omitted field leaves the value as it is, and the portal sends `true` with
a move. **For a definition that already runs the request's target it is the flag-only toggle** the
catalog's auto-update chip uses: only the flag changes, **no switch ends** (a generic or MCP
switch waiting for idle with its image written keeps its `apply: when_idle`) and the preview's
refusal does not skip the row; the answer lists no switch. Without the field, choosing the running
version again keeps the "latest choice wins" rule: open switches heading elsewhere are superseded,
one whose target is the written image is kept. Turning auto-update off cancels an unwritten auto
switch on the next auto-switch pass, as an editor save does.

**The rollout loop** applies what waits. Every minute (`RunWorkloadImageRollout`, started beside
the storage job sweeper, the first pass a minute after the gateway start) it runs four passes in
this order at the tick's time; one pass's error is logged and the later ones still run, and each
does nothing while the workload or the storage module is off:

1. **apply queued** (`ApplyQueuedImageSwitches`): the open `manual`, `move` and `rollback`
   switches. A target ready on the server is applied: a generic or MCP definition's at once, an
   agent definition's **through the idle gate** ([§17.3](#173-who-waits-the-idle-rules-per-kind)).
   A target with no state on the server gets its copy queued again;
2. **auto-switch** ([§17.5](#175-auto-update));
3. **confirm idle** (`ConfirmIdleImageSwitches`, [§17.3](#173-who-waits-the-idle-rules-per-kind));
4. **auto-rollback** ([§17.6](#176-auto-rollback)).

**The editors.** A definition's image can also change through its editor (the container editor,
the agent template editor):

- a save that changes the image supersedes the definition's open switches (else a queued switch
  could overwrite the edit later);
- a change **to a catalog reference** is recorded as a switch (`manual`, or `move` from an image the
  catalog does not know), initiated by the saver. Ready on the server, it is written and recorded
  `applied`, so rollback and its hold work as after a switch from the dialog. Not ready, the save
  **keeps the stored image** (everything else of the save is written) and records a `queued`
  switch with its copy;
- a change to a registry reference is written as before, with no switch;
- a create, and a move to another server, queue the first copy of the catalog image the definition
  runs onto its server when it is not there (reason `switch`); a refusal is logged only. On a move
  the catalog image the definition *left* on the new server does not count as pending there, and
  the copy is queued whether or not the image was pending; a move whose catalog image is unchanged
  but missing on the new server is delivered by that first copy plus the agent's
  `image_not_delivered` retry. A failure to queue the copy is logged with the saving user as the
  actor;
- a delete cancels the definition's open switches.

`image_auto_update` is a field of both editors ([§17.5](#175-auto-update)); an update that omits
it keeps the stored value.

### 17.3 Who waits: the idle rules per kind

An automatic switch must not end live work; a switch a person confirms may, and the preview
names what it ends. Who knows whether a definition is idle differs by kind, and so does who waits
and for which switches.

**Agent definitions: the gateway waits** (the agent hub's `SwitchWhenIdle`). The hub runs the
apply only while **no session is live** on the definition's container; the container is then
marked switching until the apply returns, and a session start for it waits meanwhile (`reserve`,
before the `max_sessions` check) and so lands on the new instance. With a live session the apply
does not run: the switch turns `waiting_idle` and is tried again on every pass. Without a hub
every apply runs at once. The gate applies to every switch of an agent definition that the rollout
loop applies (queued `manual`, `move` and `rollback` switches, and `auto` ones). It does not apply
to a confirmed switch whose target is ready, to "switch now", or to a person's rollback. The
**auto-rollback of an agent definition goes through the gate too**
([§17.6](#176-auto-rollback)): it never ends a live session.

**Generic and MCP definitions: the ServerAgent waits.** Only the **auto** switch waits
([§17.5](#175-auto-update)); any other switch applies at once, when confirmed or, after its copy,
in the apply-queued pass, and restarts the live instances. The
auto switch turns `waiting_idle` first and then writes the image, so the entry never goes out with
the new image and without `apply`. For an agent that declares
`workload_image_apply_when_idle` (since 0.43.0), the document entry of a definition with a
`waiting_idle` switch to the image the entry names carries **`"apply": "when_idle"`**; no other
agent's document carries the key, so it stays byte-identical. `apply` never enters a `spec_hash`;
it enters the ETag. The agent then keeps the running container on its old spec until it is quiet,
reports `switch_pending: true` meanwhile, and takes the new spec in its first quiet moment
([Workload Containers §3.4](workload-containers.md#34-lifecycle)). **The confirmation pass** marks
the switch `applied` once a sample received at or after the image write shows the entry without
`switch_pending` and either running the switch's target (`running_image`) or not running,
starting or pulling at all (a stopped container takes the new spec at its next start). Its
`applied_at` is the confirmation; its `updated_at` stays the time the new spec was sent. The push
that follows drops `apply`, an ETag-only change. A switch whose image write failed is written
again by the pass. A `waiting_idle` switch whose agent **no longer declares**
`workload_image_apply_when_idle` (an agent downgrade) is confirmed `applied` at once: an agent
without the feature applies the written spec immediately, so the definition already runs the
target, and failing or superseding the switch would contradict the image that is written.

**"Switch now"** (`POST …/switches/{id}/force`) applies a `waiting_idle` switch at once, which
ends the live work: an agent definition's sessions, or a generic or MCP container's old spec (the
push without `apply` makes the agent take the new one at once). It re-checks the definition first
(a changed one supersedes the switch, and the answer shows it) and refuses a target that is not
ready on the definition's server with `409 image.not_ready_on_server`; the switch keeps waiting.

### 17.4 The agent's `when_idle`

The agent side is described in [Workload Containers §3.4](workload-containers.md#34-lifecycle): a
new spec under `apply: "when_idle"` waits while the container is up or coming up and not quiet
(a pin or a waiter, or a pipeline in flight); the settings that never recreate a container
act at once; the pending image is kept from collection; a container that is down takes the new
spec at once; and a per-user instance still on the old spec is removed only once it no longer
holds it.

### 17.5 Auto-update

`workload_containers.image_auto_update` ([migration 175](../reference/data-model.md#4-migration-history-177-migrations),
an integer 0 or 1, default 0) moves a definition to the latest catalog version automatically.

- **Defaults.** A definition created without the field gets it **on** when it is an agent
  definition (an agent template) on a catalog reference, **off** otherwise; every definition from
  before the migration is off. An update that omits it keeps it. A new agent template created
  without an image gets the latest `agent-codex` of the catalog (while the storage module is on and
  the catalog has one), and so auto-update on; the portal prefills the same.
- **Candidates** (the auto-switch pass, every minute): a definition with auto-update on, a
  catalog image whose version is still catalogued and no open switch, when the latest ready
  version of its image **ranks newer** ([§4](#4-the-catalog-and-latest)): never a downgrade.
  A version that **failed on the server** is skipped: an auto switch to it there was
  `rolled_back`, and no `manual` or `move` switch to it there was applied after that
  ([§17.6](#176-auto-rollback)). A version whose auto switch could not queue its copy is not tried
  for the same definition again for 10 minutes.
- **The agent must apply when idle.** A generic or MCP definition needs an agent that declares
  `workload_image_apply_when_idle`. While the declaration is unknown (after a gateway start) the
  definition is skipped; on an agent known to lack it, the switch is recorded `failed` with
  `copy.agent_too_old` at once (no copy), **once per definition and version**, until the agent
  declares it. Agent definitions need no agent feature: the gateway waits for them.
- **Recording.** Under the lock the definition is read again (still the same image and server,
  auto-update on, no open switch), and an `auto` switch is recorded `queued`, initiated by
  `system:image-rollout`.
- **Advancing** every open auto switch (same pass): a definition gone or changed ends the switch
  as in [§17.1](#171-switches-their-modes-and-states); a definition whose auto-update was turned
  off **cancels** an auto switch that has not written its image yet. A target not ready waits for
  its copy (queued when the server has no state of it; a refusal keeps the switch queued with its
  code). A ready one: an agent definition's goes through the idle gate (`applied`, or
  `waiting_idle` and retried every pass); a generic or MCP definition's turns `waiting_idle` and
  writes the image with `apply: "when_idle"` ([§17.3](#173-who-waits-the-idle-rules-per-kind)), or,
  on an agent that lacks the feature, fails `copy.agent_too_old`.
- **A newer latest supersedes a stale auto switch** (same pass, under the lock, before the
  candidates are checked): an open queued auto switch whose target is no longer the latest, or has
  left the catalog, is `superseded`, and the definition gets a switch to the newer latest in the
  same pass. Without this a switch to a version that never reaches the server would block the
  newer one forever. A queued switch whose target failed on its server stays visible as a
  `switch_blocked` problem ([§18.4](#184-the-problems-list)).

### 17.6 Auto-rollback

An auto switch whose new image fails to start is switched back (the auto-rollback pass, every
minute, over the definitions on a catalog image). **A manual switch is never rolled back
automatically.** Two cases count:

- the definition's **latest applied switch, still in effect, is `auto`** and the window
  **startup timeout plus 5 minutes** has not ended. **The window starts at the new image's first
  start, not at the switch**: a definition that nothing starts for hours (an `on_demand` one, an
  agent definition with no session) is not judged, and is judged once its first start after the
  switch happens. The first start is **persisted on the switch** (`workload_image_switches.first_started_at`, set
  once, so the window survives a gateway restart). It is taken: for an agent definition from the stored sessions created since
  the switch was sent (when the session list is cut at its limit of 500, the send time stands
  for the first one), for a generic or MCP definition from the container state's `since` of a
  started state; the earliest seen is stored. If the gateway stops between a first start and the
  next pass (about a minute), that start is derived again. While nothing has started, nothing is judged;
- a generic or MCP definition's auto switch still **`waiting_idle` with its image written**, when
  the report shows the container on the switch's target: the agent took the new spec before the
  confirmation pass saw it. No window applies here, and no failure counts while the switch still
  waits.

**What counts as a failure** is judged from the agent's report and counts **only what belongs to
the new image**, from **the time the new spec was sent** (the switch's `updated_at`, or its
`applied_at` when earlier), so a failure of the old spec never counts:

- the gateway-side state of the definition must be clear: a gateway-side state such as
  `agent_offline`, `docker_not_usable` or `vm_not_usable` does not count;
- the server's sample must have been received at or after the spec was sent (a generic or MCP
  definition's instances count only in samples taken at or after `applied_at`);
- the container is `start_failed`, `crashed` or `backoff`, with its `since` not before the spec was
  sent **and its reason one of the start reasons of the image** (an allowlist:
  `image_not_delivered`, `image_pull_failed`, `image_load_failed`, `image_ref_invalid`,
  `image_not_allowed`, `image_digest_required`, `not_found`, `rootfs_prepare_failed`,
  `start_timeout`, `exited`, `oom_killed`, `no_port`; also `docker_error` and the VM's
  `start_failed`, but **only while the container state is `start_failed`**: in `crashed` or
  `backoff` they are the backend's, not the image's). Any other reason (`volume_lease_lost`,
  `area_sync_failed`, `docker_unreachable`, an empty one, …) is not the image's fault and does not
  count;
- an agent definition's **per-session instance** that is `start_failed` or `crashed` counts only
  when it maps to a session created since the switch. An instance reports no reason, so an
  instance failure counts whatever its cause; its `backoff` does not count;
- a container reported running an image other than the switch's target (`running_image`) fails
  on the old spec, which does not count.

**The rollback** goes back to the auto switch's from-image: a `rollback` switch initiated by
`system:image-rollout` is recorded (the definition's other open switches are superseded) and
applied at once when the from-image is ready on the server (a registry reference always is).
**An agent definition's rollback goes through the idle gate**
([§17.3](#173-who-waits-the-idle-rules-per-kind)): the auto-rollback never ends a live session,
so it may wait. When it must wait, the auto switch is marked `rolled_back` (with the failing
state as its `error_code`) and the rollback switch, `waiting_idle`, is applied by the
apply-queued pass once the definition is idle. A from-image not ready on the server makes the
rollback `queued` with its copy; the apply-queued pass applies it once the copy is done (through
the idle gate for an agent definition), and **only then** is the auto switch marked
`rolled_back`, with the failing state as its `error_code`. A rollback that fails leaves the auto switch as it was for the next pass; one that
wrote the definition's image before it failed took effect, and the auto switch is marked. A
queued rollback whose copy cannot be queued puts the auto switch back as it was. A `rolled_back`
auto switch marks its version **failed on that server** ([§17.5](#175-auto-update)) until a person
switches to it there.

### 17.7 Rollback

A person's rollback (`POST …/switches/{id}/rollback`) reverses **only the definition's latest
applied switch while it is still in effect** ([§17.1](#171-switches-their-modes-and-states)); any
other is `409 workload_image.rollback_not_latest`. Under the lock it supersedes the definition's
open switches and records a `rollback` switch from the switch's target back to its from-image,
initiated by the caller:

- a **registry** from-image, and a catalog from-image ready on the server, is applied at once, and
  the reversed switch becomes `rolled_back`;
- a **catalog** from-image not ready on the server (a copy lost since) is `queued` with its copy;
  the apply-queued pass applies it once ready (through the idle gate for an agent definition) and
  then marks the reversed switch `rolled_back`;
- a rollback whose apply fails is `cancelled`; one whose copy cannot be queued is `failed`.

The portal offers it on every definition whose DTO carries `latest_applied_switch` (the editor,
and the used-by rows of the catalog). The from-image stays on the server as a held `rollback`
image while the switch is in effect ([§12](#12-held-images-and-collection)), so a rollback is
normally immediate.

### 17.8 Moving onto the catalog, hints and the picker

- **Moving onto the catalog.** A definition on a registry reference whose repository's last path
  component, or that component without an `op-` prefix, equals a catalogued image name (for
  example `registry.example/op-agent-codex@sha256:…` and `agent-codex`) carries `image_move`
  (`name`, `latest_version`, `latest_reference`). The move is a normal switch to the latest version
  (mode `move`, preview, rollback). Its rollback target is the registry reference, which is not
  held. A catalog reference whose version is no longer catalogued matches its own name and gets
  the same offer.
- **The hint.** A definition on an older catalogued version carries `image_update` (`name`,
  `current_version`, `latest_version`, `latest_reference`, `ready_on_server`); at most one of
  the two is set. The portal shows it only while auto-update is off.
- **The DTOs.** A container definition and an agent template's `container` carry
  `image_auto_update`, `image_update`, `image_move` and `latest_applied_switch` (`id`, `mode`,
  `from_version`, `to_version`, `from_image`, `to_image`, `applied_at`); the catalog's used-by rows
  carry `image_auto_update` and `latest_applied_switch` of the definitions the caller manages, and
  the switch preview rows carry `workload_type`. The hints and the latest switch are read only
  while the storage module is on.
- **The picker** (`GET /api/portal/workload-image-choices`, [§6](#6-api)) lists every image with
  its ready versions. It lives outside `/api/portal/workload-images/`, so it can never collide with
  an image name.

### 17.9 Known limitation: the asynchronous document push

The gateway pushes a workload document asynchronously, coalesced on one worker per server
([Workload Containers §2](workload-containers.md#2-the-workload-document-and-its-delivery)). A
session start that the idle gate held while a switch applied continues once the image is written,
and its instance start can reach the agent **just before the new document**: that session then
runs on the old image until its instance is replaced. Manual switches and editor saves have the
same window. The gate guarantees that no live session is ended by an automatic switch, not that
the first session after it runs the new image.

## 18. Monitoring

The fifth stage makes every step of the feature visible and lets the gateway repair what it can.
**Principle:** every step has a persisted state and a stable code; nothing that can go wrong is
visible only in a log. Both modules (workload and storage) must be on, else the monitoring passes
do nothing and the problems list is refused like the rest of the catalog.

### 18.1 One state model

Each step keeps the record it always had and reports a state and a fixed code from it:

| Step | Record | States | Codes |
|---|---|---|---|
| Build | the manifest entry, or the manifest itself | ok, or an `error` | `pack.failed`, `pack.rootfs_missing`, `import.entry_invalid`, `workload_image.reference_build_invalid` ([§19.1](#191-the-reference-image-and-the-agent-builder), [§19.4](#194-the-automatic-import-and-its-backoff)) |
| Import | the reference upload job | queued, running, done, failed, cancelled | `import.*`, `image.*` of the ingest, `upload.*`, `storage.*` ([§19.4](#194-the-automatic-import-and-its-backoff)) |
| Copy and import per server | the copy job, and the phases and entry the agent reports | `queued`, `copying`, `verifying`, `importing`, `preparing`, `ready`, `failed`, `missing`, `stalled` | `copy.*`, `install.*`, `image.*` ([§13](#13-states-and-the-matrix)) |
| Switch | the switch record | `queued`, `waiting_idle`, `applied`, `failed`, `rolled_back`, `superseded`, `cancelled` | `start_failed`, `crashed`, `backoff`, copy codes ([§17.1](#171-switches-their-modes-and-states)) |

The codes are the `image.*` codes of every stage plus the existing `storage.*`, `copy.*`, `install.*`,
`import.*` and `upload.*` ones; each has a fixed operator text and remedy in
[§20](#20-codes-and-remedies). The rollout loop ([§17.6](#176-auto-rollback)) runs the passes of this
section once a minute, in this order at its end: the pre-copy, the **stall detection**
(`DetectWorkloadImageStalls`) and the **drift self-heal** (`HealWorkloadImageDrift`). A failing pass is
logged and does not stop the next; a server whose state cannot be read is skipped for the pass.

### 18.2 Drift and the self-heal

**The desired set** of a workload server is what its workload document names: the references its
definitions pin plus its held images ([§12](#12-held-images-and-collection)). The **report** is the
`images` block of the server's newest sample ([§13](#13-states-and-the-matrix)). A version is
**drifted** when

- the newest copy of it onto the server that was not cancelled **finished**: it is done, or it failed
  with any code but `image.copy_stalled`;
- the server's newest sample arrived more than two minutes after that copy finished (until then the
  agent's document may not yet hold the version, and the done copy reads `importing`);
- that sample reports the version `missing`, or carries an images block without an entry for it (a
  sample without an images block, from an agent that does not report images, judges nothing); and
- the version is in the desired set.

A version the agent reports `failed` keeps its code and **never drifts**, and neither does a copy that
failed with `image.copy_stalled` (a stalled retry waits for an operator). A version the agent reports
`missing` that no copy ever sent, or only cancelled ones, also counts, and so does a version whose copy
an operator cancelled: while the gateway wants it there and the agent reports it missing, the self-heal
copies it again. An unreported version whose copy never finished is not judged: there is no moment its
silence could be measured from.

**The self-heal pass** queues, for each drifted version, a copy as the system principal
`system:image-rollout` with the reason `self_heal`, the same copy as a rollout (the plan of
[§8](#8-rollout-to-workload-servers), with its verdicts), started together with the others of the pass
in one NetBird policy pass. It takes no switch lock. Its bound:

- at most **three** `self_heal` copies per version and server whose creation falls in the last 24
  hours, whatever their state;
- a backoff between them: the next may be queued 10 minutes after the first ended (or, not ended,
  was created), and one hour after the second, so copies that fail fast do not use up the bound in
  minutes;
- at the bound the state is `failed` with **`image.drift_retries_exhausted`**, a warning is logged
  once per change, and nothing is queued until an operator retries ([§18.4](#184-the-problems-list)).
  The retry writes a **reset point** for the version and server, and the bound then counts only the
  copies created after it.

A copy whose verdict refuses it (offline, allowlist, space, no source) is not queued; the state stays
`missing` and the pass judges again on the next tick. The remedy of a refusal is shown by the problems
list. An agent without the feature `workload_images` or without an images block is not judged.

### 18.3 Stalls

The gateway measures, in memory, the progress (phase and bytes) of every running image copy onto a
workload server, from the first pass that sees it. A copy whose progress has not changed for
**10 minutes** in a phase that can stall (the transfer and its verification, and a phase not reported
yet) is **stalled**: its state shows `stalled` until the pass ends it. A copy waiting for its slot on the
agent (`queued`), and the import and the VM preparation, which run under the agent's own bounds (15 and
6 minutes, `image.import_timeout` and `image.prepare_timeout`), are never judged a stall.

- The first stall of a copy **cancels** it with `image.copy_stalled` (through the portal's job cancel
  path) and queues **one retry** of the same version and reason as
  `system:image-rollout`, its snapshot naming the stalled copy (`retry_of`). A self-heal copy is
  retried only while the self-heal bound admits another attempt.
- A stall of that retry ends it as **failed** with `image.copy_stalled`. Nothing retries it
  automatically: neither the self-heal nor the pre-copy ([§19.6](#196-the-pre-copy)) starts another
  copy of that version onto the server until an operator retries it.

A switch that waits for its definition to be idle for **more than 24 hours** is a problem
(`image.switch_waiting_idle`) with a "switch now" action ([§17.3](#173-who-waits-the-idle-rules-per-kind)).
There are no maintenance windows: a definition that is never idle waits.

### 18.4 The problems list

`GET /api/portal/workload-image-problems` lists every open problem the caller sees, as
`{"data":[…]}`. It is computed from the persisted states on every read; **only the dismissals are
stored** (`workload_image_problem_dismissals`, [Data Model](../reference/data-model.md)). A row has
`key`, `kind`, `severity` (`problem`, or `info`), `code`, `server_id`, `server_name`, `image`,
`version`, `definition_id`, `definition_name` and `latest_version` (both only where the row is
about a definition: a switch row, and an `old_version` row with the catalog's latest version),
`job_id`, `switch_id`, a fixed English `remedy`, `since` and `actions` (never null). The list shows problems before info rows, then by kind in the order below, server name,
image and version.

| Kind | Code | Open while | Actions |
|---|---|---|---|
| `build_error` | the manifest entry's error (`pack.failed`, `pack.rootfs_missing`), `import.entry_invalid`, or `workload_image.reference_build_invalid` for a manifest that cannot be read (the last good build's rows stay) | the build manifest carries it | dismiss |
| `import_failed` | the code of the newest failed or cancelled reference upload of the image onto an image storage server, or of the refusal to start one | no package of the version is ready or being written there; it is read from the persisted upload history, so a restart, or the automatic import being off, keeps it. `retry_at` is when the backoff lets the next attempt run | retry (imports now), for a caller with the manage right on the storage server |
| `no_image_storage` | `image.no_storage_server` or `image.storage_images_unsupported` | the problem stops every import ([§19.3](#193-the-image-storage-servers)) | none |
| `copy_failed` | the state's code (the job's or the agent's), `storage.copy_failed` without one | a version's state on a server is `failed` | retry, dismiss |
| `stalled` | `image.copy_stalled` | a copy is stalled, or its retry stalled | retry, dismiss |
| `drift_exhausted` | `image.drift_retries_exhausted` | the self-heal bound is used up | retry |
| `auto_rollback` | the state that rolled the switch back (`start_failed`, `crashed`, `backoff`) | a definition's newest automatic switch is `rolled_back` | dismiss |
| `waiting_idle` | `image.switch_waiting_idle` | a switch has waited for idle more than 24 hours | switch now |
| `switch_blocked` | the state's code of the target on the server (`failed`, `missing`, …), or the switch's own error code when the server has no state of it | a queued switch's target version failed on its server or cannot be delivered; it waits for a version that does not reach the server. The remedy: fix the cause, or switch the definition to another version | dismiss |
| `predicted_refusal` | the verdict the pre-copy meets (`image.not_allowed`, `image.no_platform`, `install.no_space`, `image.server_offline`, `copy.agent_too_old`, `copy.kind_not_configured`, `image.no_source`, …) | a server whose definitions run an older version would refuse the latest version, **or a version a definition runs that the server lost** (state `missing`, or no state and the agent reports it missing) whose self-heal copy the same verdict refuses; a version ready or on its way is none. A refusal the pre-copy and the self-heal both meet is listed once | dismiss |
| `old_version` (info) | `image.newer_version_available` | a definition with auto-update off runs a version older than the latest | switch (when the caller may switch the definition), dismiss |

A copy, stall or drift row is kept only while its version is catalogued **and** the gateway still
wants it on the server (a definition pins it, or it is held: the pre-copy target of a pinned version, an
open switch's target, a rollback, the newest delivery, a copy on its way); a version no longer wanted,
or deleted, is no problem.

**Visibility and actions.** A server's problem is visible to a caller with the workload right on the
server, or the storage catalog read right on the storage server its copy came from; a switch's or
definition's problem also to whoever manages the definition. The build and import problems need the
read right on an image storage server, `no_image_storage` the read right on any storage server. A row
offers only the actions the caller may run; `dismiss` is offered on a row of the kinds that offer it (not `import_failed`, `no_image_storage` or `drift_exhausted`) to whoever sees the row.

**The key** is `kind|server|subject|code|id`, where the subject is the index digest (the image name for
a build entry, empty when neither applies) and the id is the job, switch, definition or build the
problem comes from (the manifest's mtime, or a digest of its content, for an unreadable manifest).
A problem that recurs after a dismissal therefore has a new key. The key holds `|`, so it travels
path-escaped.

- `POST /api/portal/workload-image-problems/{key}/dismiss` hides the problem **for everyone**, and
  dismissing again is harmless. Dismissals are global and never pruned.
- `POST …/{key}/retry`:
  - an `import_failed` retry imports the image now onto **that row's server only** (checking the
    manage right there; a server that is no image storage server any more answers
    `403 storage.manage_forbidden`), where "import now" plans every image storage server the
    caller manages ([§19.5](#195-the-import-view-and-import-now));
  - a `copy_failed` or `stalled` retry queues a copy of the version onto the server for the caller
    (the plan of [§8](#8-rollout-to-workload-servers)). A stalled copy still running is ended only
    once the new copy's verdict admits it;
  - a `drift_exhausted` retry queues a self-heal copy at once as the system principal, and, once
    its verdict admits it, resets the bound before the copy is inserted (the reset point is stored in the dismissals table under
    `drift_reset|<server>|<digest>`, which no problem key starts with).
- Both answer `204`. `404 workload_image.problem_not_found` is a key the caller sees no open problem of
  (including a problem that closed meanwhile), `409 workload_image.problem_action_unavailable` an action
  the problem does not offer, and `409 workload_image.retry_refused` a retry whose copy is refused, with
  the refusal code as its message and nothing changed.

The image list's `problems` ([§6](#6-api)) is the number of open problems of each image that the caller
sees; an info row is not counted.

### 18.5 The portal

The Workload images view ([§7](#7-portal)) gains three things:

- a **problems panel** at the top of the view. It lists the open problems with their server, image and
  version (a row about a definition names it first), the code's text, the remedy, when the state
  began, the time of the next automatic import attempt where there is one, and the actions the
  server offers (retry, switch, switch now, dismiss; "switch now" asks a second time, "switch"
  opens the switch dialog, [§7](#7-portal)). For
  `image.not_allowed` it names the exact `workload_docker_allowed_images` entry and copies it. The info
  rows are folded under "Notices". An action re-reads the list and the badge, and a stale row (404 or
  409) is shown as an error and re-read;
- a **"Status" column** in the image list: the number of open problems of the image, or "OK";
- an **attention badge** with the count of open problems (info rows excluded) on the Workload images
  navigation entry. The count is read once and then every 60 seconds while both modules are on, and
  after an action in the panel or after a switch, rollout, upload or storage mark made in the view;
  a failed poll keeps the last count silently.

The remedies are shown in German or English by code, then by kind (including `no_image_storage`
and `switch_blocked`), mirroring the gateway's fixed English ones; a code outside both tables
shows the server's text. The `no_image_storage` text covers both cases (no storage server, or
several unmarked ones) in one sentence. The matrix ([§7](#7-portal)) shows
the two new states, "Missing" and "Stalled".

### 18.6 Logs and spans

Every state change and step writes **one structured log line**, on both sides, which reaches the
portal's Logs view:

- **Gateway:** the message `workload image: <step>` with the attributes `image` and `version` (the
  catalog version only), `digest`, `package`, `server`, `job`, `switch`, `definition`, `state`,
  `code`, `outcome` (`retried`, `refused`, `exhausted`, `failed`, `manual`, `deleted`, `skipped`,
  `kept`), `actor` (a user id, or `system:image-rollout`) and `build`, each only when it has a
  value. The retention's skip lines carry **fixed codes** (`retention.referenced`,
  `retention.held`, `retention.busy`, `retention.has_dependants`, `retention.not_found`,
  `retention.skipped`), never a sentence. `code` holds fixed codes only: the **reason** a copy was
  queued (`rollout`, `switch`, `self_heal`, `pre_copy`, …) is its own attribute `reason`, on the
  `copy queued` line. A reference import whose stream fails writes
  `workload image: import: streaming failed` at **Warn** with `image`, `server`, `job`, `actor` and a
  fixed `code` (the listener's `upload.*` code, `storage.agent_unreachable`,
  `storage.agent_bad_response`, `import.layout_invalid`, `import.layout_changed`,
  `import.chunk_refused`, else `canceled`, `deadline_exceeded` or `failed`), never the error text.
- **ServerAgent:** the same message style with `image`, `version`, `job`, `state` and `code`; its
  codes are fixed (`docker:<reason>`, `index:<class>`, or the import's code).

No attribute holds a path, a registry URL, daemon text or a request value; the error behind a failed
step is recorded on its span, not in the line. With the opt-in tracing, each of the eight passes of
the rollout loop runs under its own span `gateway.WorkloadImageRollout.<pass>`, the portal calls it
makes nesting under it. Each reference import runs under `gateway.WorkloadImageImport`, and each
stream of an image under its child span `gateway.WorkloadImageImport.stream`, which records the
error and an Error status with the fixed code on failure. The attributes and the pass names are in
[Telemetry §8.5.3](telemetry-usage-observability.md#853-workload-image-log-lines-and-rollout-spans).

### 18.7 Failure and restart behaviour

The table of [§14](#14-failure-and-restart-behaviour) holds the rows of the whole feature; in short:

- **Gateway restart:** the switches, jobs, catalog and dismissals are persisted, so a queued
  auto-switch or pre-copy resumes, the self-heal bound is counted again from the copy jobs, and a
  dismissal holds. The in-memory stall measure restarts: a running copy is judged from its first pass.
- **Agent restart:** the ledger reconciles the staged and committed images, the persisted image index
  re-attaches Docker images by ID and the prepared VM images, and every entry is re-verified before the
  next sample. An image gone meanwhile is reported `missing` and healed.
- **Storage server offline:** a copy takes another image storage server that holds the version, else
  it waits as `queued` with the reason (`image.no_source`).
- **Docker pruned by hand:** `missing` at the next sample or start, then the self-heal, within its bound.
- **Allowlist entry removed later:** the start reads `image_not_allowed` as before, and the problems
  list shows the refusal with the entry.

## 19. The reference build and the automatic import

The reference image `agent-codex` is no longer built and pushed by hand. The **agent-builder**
(`gateway/deploy/Dockerfile.agent-builder`), which already cross-compiles the agents on every
update, also builds the image's root filesystem and packs it; the **gateway** finds the result on
the agents volume, uploads it onto the image storage servers and pre-copies it to the servers
that use an older version. From there on the image travels as in [§8](#8-rollout-to-workload-servers)
to [§13](#13-states-and-the-matrix).

### 19.1 The reference image and the agent-builder

The image is described by `images/agent-codex/`: its `Dockerfile` (for the local `make
build-agent-image` and the CI jobs), the entrypoint, and `image.json`, the **descriptor** the
packer reads: the image `name` (`agent-codex`), its runtime `config` (`User`, `WorkingDir`,
`Entrypoint`, `Env`) and its `labels`, among them `org.opencontainers.image.version` (the
pinned codex-acp version), which becomes the version label. An unknown field in it is an error.

`Dockerfile.agent-builder` holds the same `agent-codex` stages as `images/agent-codex/Dockerfile`
(the block between `BEGIN agent-codex stages` and `END agent-codex stages`; CI fails when the
two differ, `dockerfile_sync_test.sh`), and its final stage takes their root filesystems:

- `/image-rootfs/agent-codex/<arch>/` for the builder's own architecture, the stage built for
  `TARGETARCH`. The Go stage that builds `op-codex-setup` runs on the build platform and
  cross-compiles, so it needs no emulation.
- `/image-rootfs/agent-codex/<other>/` for `AGENT_IMAGE_OTHER_ARCH` (`amd64` or `arm64`, default
  `none`, passed on by the compose file as a build argument): the same steps with a fixed
  `--platform`, built by emulation (QEMU binfmt on the build host). With `none` the directory is
  an empty placeholder and is skipped.
- `/image-descriptors/agent-codex/image.json` and `/image-meta/git_revision` (the repository's
  `HEAD`, empty when it cannot be read: in a worktree, or in a build context without `.git`. The
  builder copies only `HEAD`, `packed-refs` and `refs/` of `.git` into a throw-away stage and
  reads the revision from that subset, so the history never enters the build context).
  `AGENT_IMAGE_OTHER_ARCH` must name the architecture the builder is **not** built for; the
  build refuses the builder's own. The builder's Go release is the repository's CI pin (both
  stages; change them together).

The root filesystems are baked into the builder image at **image build time**; nothing of the
image is built when the container runs. At container start `build-agents.sh` (`build_images`)
packs every image that has a root filesystem and a descriptor into `<agents volume>/images/<name>/`
with `op-image-pack pack`, then writes `<agents volume>/images/manifest.json` with
`op-image-pack manifest`; the build time is `AGENT_BUILT_AT` or the current time. Each image is
packed into `images/.staging/<name>` and **swapped in by two renames** (the replaced layout is
kept in `images/.previous/<name>` until the next build swaps the same image, so a gateway upload
streaming it can finish; it costs about one layout of extra volume space), and the manifest is replaced last, so a reader sees the old build or
the new one, never a half-written layout; a stale staging directory of a crashed run is cleared
at the start and an exit trap removes it. Every layout file is **world-readable** (blobs `0644`,
directories `0755`), because the gateway runs as a non-root user and reads the volume. It is gated by
`BUILD_AGENTS` like the rest of the builder: a start without it keeps the volume's earlier result.
A pack that fails writes an entry with an error code, the script goes on, and the agent binaries
are still built. With no root filesystem at all it writes no manifest and removes an earlier one.

### 19.2 The packer and the build manifest

`op-image-pack` (`server-agent/cmd/op-image-pack`, package `internal/imagepack`) has three
subcommands:

- **`pack`** writes the canonical OCI layout of one image (descriptor plus one root filesystem
  per platform, as a directory or a `docker export` tar) into an absent or empty directory and
  its manifest entry into a file. On any error nothing is left in the directory. A failed pack
  still writes an entry, with `pack.failed` or (root filesystem missing) `pack.rootfs_missing`,
  and exits 0.
- **`manifest`** collects the entry files into the build manifest, by image name, through a
  temporary file and a rename, mode 0644.
- **`docker-archive`** writes one platform of a packed layout as the archive `docker load` reads
  on the classic image store, tagged with a reference. CI loads the packed image with it. The
  writer, and the one for the containerd store's OCI archive, are the same code the agent's
  import uses (`ociimage.WriteDockerArchive`, `ociimage.WriteOCIArchive`).

**What makes the digest reproducible** ([ADR-202](../09-architecture-decisions.md#adr-202--the-reference-images-are-built-as-stages-of-the-agent-builder-and-packed-deterministically-with-volatile-metadata-kept-out-of-the-image)):

- One gzip layer per platform (best compression, no name, no mtime, unknown OS), one config and
  one manifest per platform, and the canonical index of [§2](#2-the-storage-kind-image) over
  them. Accepted platforms are `linux/amd64` and `linux/arm64`; an arm64 variant `""` or `v8`
  is normalised to `""`.
- The layer's entries are sorted by name; every mtime is the epoch, and no entry carries an atime
  or ctime. Owner and mode (with setuid, setgid and sticky) come from the file. A file with
  several links is one inode: its second and later paths become hard links to the first.
- **Volatile paths** are stripped with everything below them: `var/log/*`, `var/cache/apt`,
  `var/lib/apt/lists`, `var/cache/debconf/*-old`, `var/cache/ldconfig/aux-cache`, `root/.npm`, `tmp/*`, `**/__pycache__` and
  `**/*.pyc`. Regular files, directories, symlinks, hard links and named pipes go into the layer; devices
  and sockets do not belong in an image and are left out.
- The config has no created time and no history. **Neither the build time nor the git revision
  enters the image**; they are in the build manifest only.

**The build manifest** (`images/manifest.json`, schema 1): `schema`, `built_at` (RFC 3339),
`git_revision` and `images[]`, each `{name, version_label, index_digest, index_size, platforms[]
{platform, manifest_digest, config_digest, bytes}, dir}` or `{name, error}`. `dir` is the layout
directory next to the manifest.

**Checks in CI** ([Development & Quality](development-and-quality.md)): the drift check holds the
Docker-built image against the descriptor and against the packed layer; the packed image is loaded
into Docker and must carry the packed layers; the reproducibility job packs the stage twice without
the cache and compares the index digests. A difference that only lies in `var/lib/dpkg/status` or
in npm `package.json` files under `usr/local/lib/node_modules` is tolerated with a warning; any
other fails.

### 19.3 The image storage servers

A storage server is marked as an **image storage server** with `ai_servers.storage_workload_images`
(migration 176, `PUT /api/portal/storage-servers/{id}/workload-images`, the manage right on that
server). The reference images are imported onto:

- the marked storage servers; else
- the only storage server there is (no mark needed for a deployment with one); else
- nothing: the import state's `problem` is `image.no_storage_server`.

Of these, only servers whose agent declares `storage_images` count; when none does, the problem
is `image.storage_images_unsupported`. The set is sorted by server id. A mark on a server whose
agent cannot store images has no effect until it is updated.

### 19.4 The automatic import and its backoff

The gateway's rollout loop ([§17](#17-switching-image-versions)) runs once a minute and once at start. Its
import pass (`reference_import`, started in the background, because a stream may take minutes;
one import runs at a time) works like this:

0. **When it runs.** The automatic plan runs only while `workload_images_auto_import` is on
   **and both the workload and the storage module are on**; an explicit "import now" onto a named
   server is unchanged. Each started import runs in the background under **its own root span**
   `gateway.WorkloadImageImport`, linked to the pass span, so it does not outlive a finished parent
   ([Telemetry §8.5.3](telemetry-usage-observability.md#853-workload-image-log-lines-and-rollout-spans)).
   While the build manifest cannot be read, the pass still **settles** what earlier plans started
   (recover, settle, hand over) and streams what the settle returns; it only plans nothing new.
1. **Read the build manifest** `<agent binary dir>/images/manifest.json` (the agents volume,
   `OP_AI_GATEWAY_AGENT_BINARY_DIR`): at the first pass, whenever its mtime changed and for a
   manual import, otherwise the earlier read is used. At most 1 MiB, schema 1, a valid RFC 3339
   build time. An unreadable or invalid one is reported (`workload_image.reference_build_invalid`
   in the view) and not read again until its mtime changes. For each image without an `error`
   whose `dir` is a safe name the gateway lists the layout's files (`oci-layout`, `index.json` and
   `blobs/sha256/<hex>`, each a regular file; at most 4096 blobs) and computes the size of the tar
   it will stream; a layout it cannot read makes the entry `import.entry_invalid`.
2. **Plan** (`PlanReferenceImageImports`, serialised, as `system:image-rollout`). The first plan
   of a process cancels the reference uploads that are still running but that this process did
   not start: an earlier gateway run left them streaming into nothing, and cancelling fails their
   packages, so the plan replaces them at once instead of waiting for the upload's idle timeout.
   This assumes one gateway per store (`replicas: 1`,
   [Deployment View](../07-deployment-view.md)). Each plan then settles the uploads of earlier
   plans: a done one (or one refused as a duplicate of a ready image) marks its image imported; a
   failed or cancelled one backs it off.
3. **Decide per image and image storage server**, with the automatic import on
   (`workload_images_auto_import`, default on): an upload is started unless
   - a ready image package of that name there already has the manifest's index digest, or a
     package of that name and version is ingesting or being deleted there (the image counts as
     imported or importing);
   - an upload of it onto that server is running;
   - the **ledger** says the gateway imported it there before, or its backoff is not over.
   The upload is a normal image upload (`CreateStorageUpload`) of one OCI archive, version
   `<version label>-<first 12 hex digits of the index digest>` (or `ref-<hex>` without a label), with
   the build's time, git revision and index digest as its **reference**. The gateway then
   first **waits for the agent to know the upload session** (it probes `GET /v1/uploads/{job}` on the
   listener while it answers `404 upload.session_unknown`, with a backoff of 100 ms doubling to 2 s,
   for at most 30 s; a session still unknown is `upload.session_unknown`), because the one-pass tar
   cannot retry a chunk as the browser upload does. It then streams the layout as a deterministic tar (USTAR, mode 0644, mtime 0, files in a fixed order,
   no directories) in upload chunks straight to the storage listener, each chunk feeding the
   upload's idle timeout.
4. **Ingest**: the storage agent verifies the archive as for any upload ([§3](#3-uploads-and-their-codes)).
   The settle then stores origin `reference_build` with the build's time and revision, and
   **refuses an ingested index digest that differs from the manifest's**
   (`import.digest_mismatch`, not catalogued). Retention runs as after any ingest
   ([§5](#5-retention)).

**The ledger.** The gateway remembers which index digest it imported onto which server, so that a
version that retention removes right after its ingest (an older build, more versions than the
retention keeps) is not brought back minute after minute. The ledger is **seeded from the
persisted upload jobs** of the server (every done reference upload of the system principal, and
every one refused as a duplicate of a ready image), once per process and server, so a restart does
not re-import a version retention removed. Only a person's "import now" brings it back.

**The backoff.** A failure of one image on one server (an upload that could not be started, a
stream that failed, a failed or cancelled upload) is remembered with its code: the next attempt
waits one minute after the first failure, twice as long after each further one, at most one hour.
A stream that fails cancels its upload, which frees the version. A package of the version that
is neither ready nor being written (missing, or failed with its files on disk) blocks the import
as `storage.package_exists` until someone deletes it. The backoff and the ledger live in memory;
a restart forgets the backoff, not the ledger.

### 19.5 The import view and "import now"

`GET /api/portal/workload-image-imports` answers the state (`WorkloadImageImportsDTO`); both
modules must be on. What the caller sees follows the rights of [§6](#6-api) and the storage
catalog ([Storage Servers §2](storage-servers.md#2-rights)):

| Field | Meaning |
|---|---|
| `auto_import` | The system setting `workload_images_auto_import`; a caller without a read right on any image storage server gets it, and `problem` when it may read another storage server; `can_import` and the empty `servers` and `images` are always present |
| `built_at`, `git_revision` | The build manifest the gateway last read; empty before any |
| `manifest_error`, `stale` | `workload_image.reference_build_invalid` when the manifest on disk could not be read since; `stale` then marks the build and its images as the last good read, not the current file |
| `problem` | `image.no_storage_server` or `image.storage_images_unsupported` ([§19.3](#193-the-image-storage-servers)); shown only to a caller who may read some storage server |
| `can_import` | The caller manages an image storage server |
| `servers[]` | The image storage servers the caller may read |
| `images[]` | Per image of the build, by name: `name`, catalog `version`, `index_digest`, and either its `error` (the build's `pack.failed` or `pack.rootfs_missing`, or the gateway's `import.entry_invalid`) or `servers[]` |
| `images[].servers[]` | `server_id`, `state`, `job_id` (the running upload), `failures`, `code` (the last failure's) and `retry_at` |

A server's `state` is `imported` (the image is ready there, or the gateway imported it before),
`importing` (an upload is running, or the package is ingesting), `backoff` (the last attempt
failed; the next is due at `retry_at`) or `pending` (the next pass imports it, or, with the
automatic import off, the next "import now").

`POST /api/portal/workload-image-imports` ("**import now**") plans the uploads of the last read
build at once onto the image storage servers the caller manages, answers `202` and lets the
gateway stream them in the background under the rollout loop's context. It ignores the backoff,
the ledger and the automatic import being off, and hands the uploads over to the next plan when
an import is already running. `409 workload_image.no_reference_build` while no manifest was read;
with no usable image storage server a caller who manages a storage server learns which problem
(`409`), anyone else is refused (`403 storage.manage_forbidden`), as is a caller who manages none
of the image storage servers.

### 19.6 The pre-copy

After the import pass, the same loop runs the **pre-copy** (`pre_copy`,
`PreCopyWorkloadImages`). For each image name, L is its latest ready version on a storage server
([§4](#4-the-catalog-and-latest)), uploaded or imported alike. Every workload server with a
definition that pins a catalogued version of that name **older than L** gets a copy of L, queued as
`system:image-rollout` with reason `pre_copy`, so that a later switch ([§17](#17-switching-image-versions))
finds the image ready. The copy is held as `next` meanwhile ([§12](#12-held-images-and-collection)).
A definition on a registry image takes no part. A version the import has just made ready is
pre-copied by a later pass.

The pre-copy **delivers a version to a server once**. A server is skipped when

- L is ready there, or a copy of it is queued or running;
- a copy of L onto it is **done**, whatever its reason: a version the agent then reports failed is
  not retried automatically, and one the agent no longer reports is the drift self-heal's to
  deliver again ([§18.2](#182-drift-and-the-self-heal));
- a `pre_copy` job of L onto it failed less than an hour ago;
- a copy of L onto it **failed with `image.copy_stalled`**, whatever its reason and age: a stalled
  retry waits for an operator ([§18.3](#183-stalls));
- the verdict refuses the copy ([§8](#8-rollout-to-workload-servers): offline, too old an agent,
  allowlist, space, no source, and so on): the next pass judges again, and the problems list shows
  the refusal as a predicted refusal ([§18.4](#184-the-problems-list)).

Each pass reads a target server's copy history once, each version's plan input once, and starts
the copies it queued **together** in one NetBird policy pass. It takes no image switch lock (a copy
changes no definition) and does nothing while either module is off. The pre-copy does not depend on
the automatic import: it also delivers versions that were uploaded by hand, and it runs with the
import switched off.

## 20. Codes and remedies

Every code of the feature with its fixed operator text and remedy, in the style of
[Workload Containers §10](workload-containers.md#10-operator-notes). A code appears as a job's error
code, a verdict's reason, a state's code or a problem's code, as [§16](#16-error-codes) and
[§18.4](#184-the-problems-list) say; it never carries a request value, a path, a registry URL or daemon
text. The portal shows the text in German or English by code; the remedies of the problems list are
fixed.

**The archive and the upload**

| Code | Meaning and remedy |
|---|---|
| `storage.image_invalid` | The upload request is invalid: the message states the fixed reason (name, version, archive format, file count, or an archive over 64 GiB). Fix the request |
| `storage.images_unsupported` | The storage server's ServerAgent does not declare `storage_images`; update it to 0.43.0 or later |
| `image.archive_corrupt` | The tar is unreadable or damaged; build and upload it again |
| `image.unexpected_entry` | The tar holds an entry the layout does not allow, for example an old `docker save` layout; build with `docker buildx --output type=oci` or Docker 25 or later ([§15](#15-operator-notes)) |
| `image.digest_mismatch` | A blob's bytes do not match its digest: the archive is damaged, or (on a copy) the layout changed; upload or copy again |
| `image.blob_missing` | A manifest names a blob the archive (or the copied layout) does not hold; build the archive again |
| `image.manifest_invalid` | An index or manifest is malformed or disagrees with a size, digest or platform it declares; build the archive again |
| `image.media_type` | A media type is not one of the known OCI or Docker types, or a layer is zstd-compressed; build with a current builder and gzip layers |
| `image.foreign_layer` | A config or layer points at external URLs; build an archive that holds its layers |
| `image.no_platform` | No `linux/amd64` or `linux/arm64` image in the archive (upload), or the image has no variant of the server's platform (rollout); upload a build for that platform |
| `image.platform_duplicate` | Two entries for one platform; build the archive with one image per platform |
| `image.too_many_blobs` | More than 512 blobs; squash layers |
| `image.too_large` | More than 64 GiB, or a document above 4 MiB; slim the image |
| `image.duplicate` | The image's index digest is already a ready package of the same name on this storage server; the message names that version. Nothing to do |
| `upload.result_mismatch` | The agent's done report does not match the request; the package was removed, upload again |
| `upload.no_space` | The binaries volume of the storage server cannot hold the layout; free space there |
| `upload.io_failed` | The archive or layout could not be read or written; the storage agent's log has the cause |
| `container.image_reference_invalid` | A definition's image on `op-images.invalid` is not exactly `op-images.invalid/<name>@sha256:<64 hex>`; pin the catalog's `reference` |
| `system.workload_images_retention_invalid` | `workload_images_retention` is outside 1 to 100; correct it |

**Rollout and copy to a workload server**

| Code | Meaning and remedy |
|---|---|
| `server.not_found` | The caller lacks the workload right on the server, or it does not exist; ask for the right |
| `image.server_offline` | The server's ServerAgent is offline, or its features are not known yet; bring it online and retry |
| `copy.agent_too_old` | The ServerAgent does not declare `workload_images` (or, for an auto switch of a generic or MCP definition, `workload_image_apply_when_idle`); update it to 0.43.0 or later |
| `copy.kind_not_configured` | The server has no image root, or no usable Docker or VM kind; set `workload_allow_docker` or `workload_allow_qemu` (and `workload_image_dir` when the default collides) and restart the agent |
| `image.not_allowed` | The agent's allowlist does not admit `op-images.invalid/<name>`; add that entry **once per image name** to `workload_docker_allowed_images` on the server (the problems panel copies it). The gateway never changes the list |
| `install.no_space` | The image root's volume lacks about three times the platform's bytes; free space on it |
| `image.no_source` | No ready copy of the version on a storage server the caller may read has a network path to the server; make a storage server that holds it reachable, or upload the version there |
| `copy.already_present` | The version is ready on the server. Nothing to do |
| `copy.already_running` | A copy of the version onto the server is on its way, or done and not yet reported. Wait |
| `storage.package_not_ready`, `storage.package_busy`, `storage.copy_failed` | The source package changed, became busy, or the store failed for this target since the verdict; retry. `storage.copy_failed` is also the code of a copy failure that carries none of its own |
| `storage.copy_invalid` | A storage catalog copy of an image package; roll it out from the Workload images view |
| `copy.result_invalid` | The target's done report is not the platform's subset of the layout; copy again, and check the agent's version |
| `copy.invalid_job` | The copy entry's image fields or files are not a valid image copy; retry, and if it repeats update the agent and the gateway to matching versions |
| `install.target_exists` | Another job's layout still holds `<name>/<version>` on the image root (its image is held, its job is still in the document, or its directory keeps a file the record does not list); wait, or remove the stray file |
| `install.ledger_unavailable` | The agent has no install ledger to track the copy with, so it refuses an install that needs one; the agent log has the cause |
| `install.image_not_deletable` | A document delete named an image record; images are removed by the image store, not by a delete |
| `image.copy_stalled` | A copy made no progress for 10 minutes (first cancelled and retried once; a stalled retry is `failed`); check the network path between the storage server and the server, then retry |

**The import on the server**

| Code | Meaning and remedy |
|---|---|
| `image.import_mismatch` | The imported image's ID is not the digest the copy names, or the layout is not the image it names; the image was removed again. Copy again; if it repeats, upload the image again |
| `image.import_timeout` | The Docker load and its check took longer than 15 minutes; check the Docker daemon's load and the disk, then retry |
| `image.import_failed` | The Docker daemon or the image store failed otherwise; the agent log has the reason class. Fix the daemon, then retry |
| `image.prepare_failed` | The VM backend could not prepare the root filesystem ahead; the agent log has the reason class |
| `image.prepare_timeout` | The VM preparation took longer than 6 minutes; check the host's disk and load, then retry |
| `image.docker_store_unsupported` | Reserved: both Docker image stores keep the identity checks, so the agent does not report it today |
| `image_not_delivered` | A definition names a reserved-host image the store does not hold; roll the version out to the server, or wait for the self-heal |
| `image_ref_invalid` | A reserved-host image in another spelling, or with a malformed name or digest; pin the catalog's `reference` |

**Failures of the copy itself.** An image copy is a storage copy job, so a `copy_failed` problem and
a `failed` matrix cell can carry any code of the job; the full semantics are in
[Storage Servers §23](storage-servers.md#23-error-codes). The ones an image copy meets, and what to
do in the image context (retry the copy from the problems list once the cause is fixed):

| Code | Meaning and remedy |
|---|---|
| `copy.source_unreachable`, `copy.no_network_path`, `copy.tls_verify_failed`, `copy.plaintext_refused`, `copy.bad_response`, `copy.secret_missing`, `copy.secret_unavailable` | The server could not pull from the storage server: it is offline, has no network path or secure transport to it, or the grant could not be derived. Check the path between the two servers (NetBird, TLS), then retry |
| `copy.grant_expired`, `copy.refused`, `copy.source_refused`, `copy.source_changed` | The storage listener refused the pull, the grant ran out (24 h) or the source package changed meanwhile; retry |
| `copy.size_mismatch`, `copy.hash_mismatch`, `copy.verify_failed` | The pulled bytes do not match the layout; retry, and if it repeats check the source package and the storage server's disk |
| `copy.space_unknown`, `copy.space_insufficient`, `install.space_unknown` | The free space of the image root is unknown or too small for the copy; free space on its volume |
| `copy.io_failed`, `copy.transfer_failed`, `copy.helper_unavailable` | A read or write failed on the way; the agent log has the cause. Retry |
| `install.record_failed`, `install.verify_mismatch`, `install.target_nested` | The install could not be recorded, or the final path clashes with another package's directory; the agent log has the cause. Retry; if it repeats, leave no stray files under the image root |
| `copy.package_deleted` | The source package was deleted while the copy waited; roll the version out again if it still exists |

**Drift.** The state `missing` (the server reports a version the gateway wants there as missing: pruned by hand, a wiped image store) has no code; the self-heal copies it again within its bound and nothing needs doing. Only an exhausted bound has a code:

| Code | Meaning and remedy |
|---|---|
| `image.drift_retries_exhausted` | The version was copied again three times in 24 hours and is still missing; find out why the server loses the image (pruned by hand, a wiped or switched image store, too little space), then retry in the problems list |

**The reference build and the import**

| Code | Meaning and remedy |
|---|---|
| `workload_image.no_reference_build` | "Import now" while the gateway has read no build manifest; build the `agent-builder` image and start it with `BUILD_AGENTS=true` |
| `workload_image.reference_build_invalid` | The build manifest is unreadable, of another schema or without a valid build time; rebuild the reference images or repair the file |
| `pack.failed`, `pack.rootfs_missing` | The packer failed for the image, or its root filesystem was missing; check the build log of the gateway update and rebuild. The agent binaries were built anyway |
| `import.entry_invalid` | A manifest entry the gateway does not import (an invalid name, digest or directory, or an unreadable layout); rebuild the reference images |
| `import.stream_failed` | The layout could not be streamed to the storage listener; the upload was cancelled and the image backs off (one minute, doubling, at most one hour). Fix the cause on the storage server, then import now |
| `import.digest_mismatch` | The ingested image's index digest is not the one the manifest names; the package is not catalogued. Rebuild the reference images |
| `import.start_failed` | The upload could not be started for a reason without a code of its own; fix the image storage server, then import now |
| `image.no_storage_server` | No storage server is marked as an image storage server and there is not exactly one storage server; add one, or mark one in the Workload images view |
| `image.storage_images_unsupported` | The marked storage servers run a ServerAgent that does not declare `storage_images`; update it to 0.43.0 or later |
| `storage.package_exists` | A package of the version exists that is neither ready nor being written (missing, or failed with files on disk); delete it in the storage catalog |
| `storage.manage_forbidden` | "Import now" or the mark by a caller without the manage right on an (image) storage server; ask for the right |
| `storage.agent_unreachable`, `storage.no_secure_path` | The storage server's ServerAgent is not reachable, or the gateway has no secure path (TLS, NetBird or loopback) to its listener; bring it online or fix the path ([Storage Servers §10](storage-servers.md#10-chunked-uploads)) |
| `storage.space_unknown`, `storage.space_insufficient`, `storage.dir_not_configured` | The storage directory's free space is not known or too small, or the server has no active directory for images; free space or configure the directory |
| `storage.upload_invalid`, `storage.agent_too_old` | The upload request is invalid, or the storage agent is too old for it; update the storage agent |
| `system.smtp_key_required` | A missing encryption key of the gateway (an upload cannot be started without it); configure the key |
| `job.failed`, `job.cancelled` | The upload job failed or was cancelled without a code of its own; read the job in the storage job list |

**Switching**

| Code | Meaning and remedy |
|---|---|
| `workload_image.switch_invalid` | The switch request names no definition, more than 64, an unsafe id, an invalid image name or a version that is no safe segment; the message names the rule |
| `workload_image.switch_not_found` | The switch id is unknown, or its definition is gone or not the caller's to switch |
| `workload_image.rollback_not_latest` | A rollback of a switch that is not the definition's latest applied switch still in effect; roll back the latest one |
| `workload_image.switch_not_waiting` | "Switch now" on a switch that is not `waiting_idle`; nothing to do |
| `image.not_ready_on_server` | The target version is not ready on the definition's server: the switch waits for its copy, and "switch now" is refused until it is there |
| `start_failed`, `crashed`, `backoff` | The state that rolled an automatic switch back: the new image failed to start. The definition runs the earlier version again and the version is not tried again on that server; find out why the new one failed before switching to it by hand |
| `image.switch_waiting_idle` | A switch has waited for its definition to be idle for more than 24 hours; switch now (which ends the live work of the definition) or wait until it is idle |
| `image.newer_version_available` | Info: a definition with auto-update off runs a version older than the latest; switch it to the latest, or turn its auto-update on |

**The catalog and the problems list**

| Code | Meaning and remedy |
|---|---|
| `workload_image.not_found` | The image name (or, for a rollout or switch, the version) is unknown, invalid or not visible to the caller |
| `workload_image.rollout_invalid` | The rollout names no server, more than 32, or a server id that is no safe segment |
| `workload_image.request_failed` | Any other fault reading the catalog or queueing a rollout; the gateway log has the cause |
| `workload_image.problem_not_found` | The key names no open problem the caller sees (it may have closed meanwhile); re-read the list |
| `workload_image.problem_action_unavailable` | The problem does not offer this action to this caller; re-read the list |
| `workload_image.retry_refused` | A retry whose copy is refused; the message is the refusal code of the tables above, and nothing changed |
| `container.not_found` | The caller may not switch a definition of the request, or it does not exist |
