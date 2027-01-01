# Workload Images: Container Images as Storage Packages

A workload container runs a container image that the operator pins by digest. Until now
that image had to come from a registry the operator runs or trusts, reachable from every
workload server. **Workload images** keep the image on the **storage servers** instead: an
image is a storage package of the kind `image` (a multi-platform OCI image, kept as a
canonical OCI image layout), filled from an uploaded OCI archive, listed in a portal catalog
and referenced by a name under a reserved host that never resolves.

This chapter describes what the first stage of that feature does: the reference form, the
storage kind and its on-disk layout, the upload and its verification, the catalog and its
"latest", retention, the API and the portal view. The later stages (copies to workload servers
and the local import, switching, the reference build and the monitoring) are listed in
[§10](#10-later-phases); nothing in them is described as behaviour here.

Decision record: [ADR-198](../09-architecture-decisions.md#adr-198--workload-images-are-storage-packages-kept-as-a-canonical-oci-layout-and-referenced-under-the-reserved-host-op-imagesinvalid).
Related chapters: [Storage Servers](storage-servers.md) (the catalog, uploads, ledger and
copy jobs this builds on) and [Workload Containers](workload-containers.md) (the definitions
that pin an image and the agent's local image policy).

## Intent, guarantees and the approaches taken

**Intent.** Operators update the gateway with `git pull` and a compose build, and every
component comes with it except the workload images. Those are built by hand, pushed to a
registry the operator runs, copied into every template as a digest and kept reachable from
every workload server. That registry is the last external dependency of an otherwise
self-contained deployment, and the place where versions drift between servers. The images
move onto the storage servers, which the deployment already has.

**Guarantees** (the first stage):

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

**Not in scope of this stage:** moving an image onto a workload server or running it there,
changing any agent-local image policy (the allowlist
`workload_docker_allowed_images` stays the only gate, [Workload Containers](workload-containers.md)),
building images inside the gateway, pulling images from a registry into storage, and
signatures or attestations (the trust root is the operator's own build plus the authenticated
upload; digests bind every step after that).

| Question | Chosen | Rejected, and why |
|---|---|---|
| Where an image lives | **A storage package of the kind `image`**, a canonical OCI layout on the storage server, catalogued like any package ([§2](#2-the-storage-kind-image)) | A registry the operator runs: it is the dependency this removes. A mirror-served catalog (the storage mirror's OCI adapter answering as a registry): it rewrites the reference per server, needs a mirror profile on every target and would leave VM hosts waiting for the mirror's VM path |
| How a definition names an image | **`op-images.invalid/<name>@sha256:<index digest>`**, one reference for every platform ([§1](#1-the-reference-form)) | A registry-shaped reference to a real host: it could be pulled by accident. The original archive's index digest: it changes with whatever the building tool wrote, so one image would have several names |
| Which digest identifies an image | **The digest of the canonical index the agent writes** over the accepted platforms | The index digest of the uploaded archive: a `docker save` of the same image may carry attestation manifests or other platforms, and the digest would differ per tool |
| How bytes enter | **The existing chunked upload** of one OCI archive ([§3](#3-uploads-and-their-codes)), verified by the storage agent | A dedicated image protocol: a second upload path to secure and keep in step |
| What "newest" means | **Build time, else first catalogued**, never import order ([§4](#4-the-catalog-and-latest)) | Upload order: an older build uploaded later would become "latest" |
| What retention keeps | **The newest N ready versions per storage server plus anything pinned** ([§5](#5-retention)) | Keeping everything: the volume fills. A plain age cut: it could remove a pinned version |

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
  hosts alike; each target will resolve its own platform.
- The digest pin stays the rule of [Workload Containers §3](workload-containers.md): tags and
  version labels only help to find a digest.

**Definition validation.** A container definition whose image is on the reserved host must be
exactly the canonical form `op-images.invalid/<name>@sha256:<64 lowercase hex>`; a tag, a
missing or malformed digest or an invalid name fails with `400 container.image_reference_invalid`.
Every other image keeps the existing rule (`container.image_digest_required`). Only saving a
definition requires the canonical form. The catalog's used-by list and the retention read stored
definitions leniently: any reference on the reserved host that ends in `@sha256:<digest>`, with
or without a tag, pins that digest.

In this stage no agent acts on the reserved host yet (the agent's handling of it arrives with
the copy stage, [§10](#10-later-phases)); the form is validated and catalogued so that
definitions can already name a catalogued image.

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
| Metadata | `storage_packages.image_json` ([Data Model](../reference/data-model.md#storage-servers), [migration 172](../reference/data-model.md#4-migration-history-171-migrations)) |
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
- `origin`: `upload` (the only origin this stage writes; `reference_build` is reserved for the
  automatic import of a later stage);
- `built_at` and `git_revision`: set by a reference build only, so never for an upload.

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
layout ([§8](#8-operator-notes)). The storage agent reads it in one streaming pass and builds
the canonical layout in the job's staging directory:

- an index may be an OCI index, a Docker manifest list or a single manifest (wrapped in an
  index); an index may list further indexes one level deep, a deeper one is refused;
- attestation manifests (`vnd.docker.reference.type: attestation-manifest`) and platforms other
  than `linux/amd64` and `linux/arm64` are **skipped** and their blobs dropped; an `arm64`
  variant of `""` or `v8` is accepted as `arm64`;
- every blob must match its digest and the sizes the documents declare; every manifest's config
  and layers must be present; media types must be known; a layer with external URLs is refused;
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
- There is **no automatic downgrade** in any later stage: hints and auto-updates will only move a
  definition to a version newer than its current one.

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

Rollback targets and copies prepared for an upcoming switch are added to the protected set in
the switching stage ([§10](#10-later-phases)).

## 6. API

Both routes need `gateway:use`, the workload module **and** the storage module on
(`409 workload.module_disabled`, `409 storage.module_disabled`), and only answer `GET`.

| Route | Answer |
|---|---|
| `GET /api/portal/workload-images` | `{"data":[…]}`, one item per image name, ordered by name: `name`, `latest_version` (empty while none is ready), `latest_index_digest`, `versions`, `platforms` (of the latest version), `in_use` |
| `GET /api/portal/workload-images/{name}` | One image: `name`, `latest_version` and `versions[]` newest first, each with `version`, `reference`, `index_digest`, `image` (the package's image metadata), `created_at`, `storage[]` (`server_id`, `server_name`, `package_id`, `state`) and `used_by[]` (`container_id`, `name`, `workload_type`, `server_id`, `server_name`) |

An image name the caller sees no version of, an unknown name and an invalid name are all
`404 workload_image.not_found` (no existence leak); a path with more than one segment is a plain
404. Any other fault is `500 workload_image.request_failed` without request values. The
image **upload** is the storage upload route ([§3](#3-uploads-and-their-codes)); the
retention count is a system setting (`PUT /api/system/settings`, `system` right).

**Rights.** Seeing an image needs the storage catalog read right on at least one storage server
that holds it (`authorizeStorageCatalog`); a server the caller cannot read contributes nothing.
The used-by list is limited to definitions the caller manages. Uploading needs the storage
right on the target server. The automatic and the workload-server side (copies, switches) carry
their own rights in the later stages.

A future problems list will live at `/api/portal/workload-image-problems`, deliberately not
under `/workload-images/`, so an image can never be named `problems`.

## 7. Portal

The **Workload images** page (route `/workload-images`, shown when both the workload and the
storage module are on) has:

- **The list**: one row per image with its latest version and the first 12 hex digits of the
  latest index digest, its platforms, how many definitions use one of its versions and how many
  versions exist; a row opens the detail.
- **The detail**: one card per version, newest first, with the version, the version label when it
  differs, the origin, the date, a chip that copies the pinned reference, the platforms with
  their size and layer count, the copies on the storage servers with their state, and the
  definitions that use it. A version without metadata shows a pending note instead of a
  reference.
- **The upload dialog**: the storage server (only servers the caller manages whose agent
  declares `storage_images`), the image name, the version (default the local time as
  `YYYYMMDD-HHMM`) and the archive file. It streams the file in chunks through the storage
  upload route, then reads the storage server's job list at one-second intervals until the job
  ends (bounded: it gives up after 30 reads in a row that do not show the job, or 1800 reads in
  all, and then leaves the job running). Closing the page while bytes are still being sent
  aborts the upload and cancels the job; once all bytes are sent the verification is not
  cancelled.

Every string exists in German and English ([Theming & i18n](theming-and-i18n.md)).

## 8. Operator notes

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

**Allowlist.** A workload server's agent runs an image only when its repository is in the
agent-local `workload_docker_allowed_images`. The entry for a catalogued image is the
repository `op-images.invalid/<name>`, added **once per server and image name** and valid for
every later version of it. The gateway never changes that list. (The copy stage reports a
missing entry with the exact text to add, [§10](#10-later-phases).)

**The digest to use.** Pin the `reference` shown in the catalog, not the digest `docker` prints
for the archive: the catalog's digest is of the canonical index the storage agent writes.

## 9. Error codes

| Where | Code | Meaning |
|---|---|---|
| 400 | `storage.image_invalid` | The image upload request fails validation; the message states the fixed reason (name, version, category/variant/platform, archive format, file count, or an archive over 64 GiB) |
| 409 | `storage.images_unsupported` | The storage server's agent does not declare `storage_images`; update it |
| 400 | `container.image_reference_invalid` | A definition's image on `op-images.invalid` is not exactly `op-images.invalid/<name>@sha256:<64 hex>` |
| 400 | `system.workload_images_retention_invalid` | `workload_images_retention` outside 1 to 100 |
| 404 | `workload_image.not_found` | The image name is unknown, invalid or not visible to the caller |
| 500 | `workload_image.request_failed` | Any other fault reading the catalog |
| job error | `upload.result_mismatch` | The agent's done report does not match the image upload (files, layout, platforms or the metadata bounds of [§3](#3-uploads-and-their-codes)); the package is removed |
| job error | `image.duplicate` | The image's index digest is already a ready package of the same name on this storage server; the message names that version |
| job error | `image.archive_corrupt` | The tar is unreadable or damaged |
| job error | `image.unexpected_entry` | The tar holds an entry type or name the layout does not allow |
| job error | `image.digest_mismatch` | A blob's bytes do not match its digest |
| job error | `image.blob_missing` | A manifest names a blob the archive does not hold |
| job error | `image.manifest_invalid` | An index or manifest is malformed or disagrees with a size, digest or platform it declares |
| job error | `image.media_type` | A media type is not one of the known OCI or Docker types |
| job error | `image.foreign_layer` | A config or layer points at external URLs |
| job error | `image.no_platform` | No `linux/amd64` or `linux/arm64` image in the archive |
| job error | `image.platform_duplicate` | Two entries for one platform |
| job error | `image.too_many_blobs` | More than 512 blobs |
| job error | `image.too_large` | More than 64 GiB in total, or a document above 4 MiB |
| job error | `upload.no_space` | The binaries volume cannot hold the layout |
| job error | `upload.io_failed` | The archive or layout could not be read or written (the agent log has the cause) |

A refused archive's code never carries a request value, path or registry text.

## 10. Later phases

Phases 2 to 5 of the same feature add, in this order (none of it is behaviour of this stage):

- **Copies to workload servers and the local import:** image copy jobs onto workload servers,
  the allowlist and disk pre-checks, and the import into Docker or the VM store.
- **Switching:** moving a definition to another version with a preview and a rollback, and an
  auto-update switch.
- **The reference build:** building the reference image with the `agent-builder` and importing
  it into storage automatically.
- **Monitoring:** drift detection with self-heal, stall detection and a problems overview.
