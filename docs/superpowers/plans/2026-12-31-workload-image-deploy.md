# Workload Image Deploy Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the reference workload images with the gateway update, keep them (and uploaded
images) as a storage package kind `image`, copy them to workload servers with a local Docker/VM
import, switch definitions with preview, rollback and an idle-gated auto-update, and make every
step visible.

**Architecture:**
- A new agent package `internal/ociimage` validates and canonicalises OCI image layouts. The
  storage agent stores an `image` package as a canonical layout below its binaries root.
- The gateway records the image metadata on `storage_packages`, serves a Workload images
  catalog, and later drives copies, switches and monitoring.
- **All five phases ship in one pull request** from this branch, `feat/591-workload-image-deploy`
  (the user's decision). The phases are worked in order. This plan details Phase 1; Phases 2–5
  are outlined with their interfaces, and each gets its detailed task list in this file right
  before it starts, against the code as the earlier phases left it.

**Tech Stack:** Go 1.26 (gateway backend module `op-ai-gateway`, ServerAgent module
`op-ai-server-agent`), React/TypeScript/Vite portal (vitest), SQLite/Postgres via the shared
`SQLStore`, memory store.

**Spec:** `docs/superpowers/specs/2026-12-31-workload-image-deploy-design.md`. Read it first;
section numbers below refer to it.

## Global Constraints

- **Image reference form** for storage-delivered images:
  `op-images.invalid/<name>@sha256:<index digest>` (spec §5.2). The agent never pulls this host.
- Digest pinning stays everywhere. The agent-local allowlist `workload_docker_allowed_images` is
  never widened by the gateway (Workload Containers §3.2).
- `registry_auth` is unchanged, write-only and sealed.
- No image build inside the gateway process.
- Copy bytes go storage → target directly (ADR-135); upload bytes go gateway → storage as today.
- **New agent behaviour:**
  - It is gated by a named feature flag. An agent without the flag is sent nothing new, and
    the wire stays byte-identical.
  - One `const Version` bump per branch in `server-agent/internal/agent/agent.go`, MINOR when
    `agent.Features` grows. This branch makes it `0.43.0` once (Task 3); every flag the
    branch adds (`storage_images`, `workload_images`, `workload_image_apply_when_idle`) has
    `Since: "0.43.0"`. There is no second bump.
- **Platforms accepted** for images: `linux/amd64` and `linux/arm64`. An arm64 variant `""` or
  `v8` is normalised to `""`.
- **Image name:** `^[a-z0-9][a-z0-9._-]{0,62}$`, and it must be a valid storage segment.
  **Version:** a valid storage segment (`routing.ValidStorageSegment` / `pkgfmt.ValidSegment`).
- **Error messages** never quote a request value, a path, a registry URL or daemon text.
- **Strings:** every portal string exists in German and English (`gateway/frontend/src/i18n.ts`).
  Repo text is English, with no LAN host names and no AI attribution in commits.
- **Migration** `172` (171 is the highest; 170 is skipped). ADRs start at **ADR-198**. Re-check
  both against `origin/main` before the PR.
- **Before the PR** (and as a checkpoint at the end of each phase):
  - `make lint` (golangci-lint `fmt --diff` + `run` on every Go module);
  - `make test-go`;
  - `cd gateway/frontend && npm test && npm run build && npm run lint && npm run format:check`;
  - the archtest `TestAllowlistFrozen` (server-agent) when packages or imports were added;
  - the Postgres leg of store tests with a DSN as CI provisions it;
  - `make sonar-gate` + `make sonar-findings && make sonar-branch-findings` (advisory;
    branch-attributed findings are acted on).
- **Last step before the PR:** fold everything durable into `docs/architecture/`, then remove
  `docs/superpowers/` and `docs/implementation-status.md` from the branch, and verify with
  `git diff --name-only origin/main...HEAD`.

## Review Focus

1. **A `docker save` archive from a containerd-store Docker:** the index lists platforms whose
   blobs are absent, plus attestation manifests. Expected: those entries are skipped, the
   complete `linux/amd64`/`linux/arm64` manifests are kept, and the upload succeeds. It fails
   `image.no_platform` only when none is complete. Pinned in Task 2.
2. **A hostile tar:** `../` names, absolute names, symlinks, hard links, devices, a blob whose
   name is not its content's digest, or two entries for one name. Expected: a refusal with a
   stable `image.*` code, nothing outside the job's staging dir written, and staging removed.
   Pinned in Task 2 and Task 3.
3. **The same image uploaded twice to one storage server:** expected `image.duplicate`. The
   existing version is untouched, and the new package does not linger as `failed` in the
   catalog. Pinned in Task 5.
4. **The agent killed during the image install:** expected that the next start completes or
   rolls back from the intent, that no half layout is ever catalogued, and that the content
   store holds no orphans. Pinned in Task 3.
5. **Retention:** with `workload_images_retention` = 3 and a fourth version arriving, the
   oldest unpinned version is deleted. A version a definition references by digest is never
   deleted, even if it is the oldest. A version with an active job is skipped and retried on
   the next run. Pinned in Task 6.

---

## Phases (all in one PR)

| Phase | Content (spec §) | Agent flag / version |
|---|---|---|
| **1** | Storage kind `image`, OCI archive upload, canonical layout, catalog metadata, retention, the read-only Workload images catalog (§5.4, §5.5 without hints, §5.11 catalog rows) | `storage_images`, bump to 0.43.0 |
| 2 | Copies to workload servers and the local import: the image copy target with pre-checks and the allowlist verdict, the `OnInstalled` hook, the `wlrt/images` store (Docker load in both image stores with the identity check and the persisted index; the VM disk source with the rootfs prepared ahead), reserved-host handling at start and in collection, `held_images`, the VM collector change, the image state in the sample, the rollout preview and the matrix (§5.6, §5.7, §5.10 predicted refusals) | `workload_images` (0.43.0) |
| 3 | Switch records, preview and apply, queued switch, rollback, `image_auto_update`, the agent-side `apply: when_idle`, the gateway-side idle switch for agent definitions, auto-rollback, the catalog picker, "move to the catalog image", the "new version" hints, the defaults for new agent templates (§5.5 moving onto the catalog, §5.8) | `workload_image_apply_when_idle` (0.43.0) |
| 4 | The `agent-builder` stage, the `op-image-pack` packer with the descriptor, `/agents/images/manifest.json`, the CI drift and reproducibility tests, the `agent-image` job on the packed image, the gateway manifest poller, the per-storage-server "workload images" toggle with its default, automatic import and pre-copy (§5.3, §5.4 servers, §5.9) | none on the agent (packer only) |
| 5 | Drift with self-heal, stall detection, the problems endpoint and badge, the problems panel, and a review of logs and spans across all steps (§5.10) | none expected |

The packer (Phase 4) reuses `internal/ociimage` from Phase 1, so its canonical index matches
the storage's byte for byte.

### Interfaces later phases rely on (produced in Phase 1)

- Agent `internal/ociimage`:
  - types `Platform`, `Descriptor`, `PlatformImage`, `Image`;
  - `CanonicalIndex`, `LayoutIndexJSON`, `ReadArchive`, `OpenLayout`;
  - error type `*ImageError{Code string}`.
- Agent `pkgfmt.KindImage = "image"`, `pkgfmt.FormatOCI = "oci"`; storage layout
  `.images/<name>/<version>/` below the binaries root.
- Agent `transfer.JobResult.Image *transfer.ImageResult`.
- Gateway:
  - `routing.StorageKindImage = "image"`, `routing.StorageArchiveOCI = "oci"`;
  - `routing.StoragePackage.ImageJSON string`, with `routing.StorageImageMeta` as its decoded
    form;
  - `routing.ImageRegistryHost = "op-images.invalid"`;
  - `routing.ImageReference(name, indexDigest string) string`;
  - `routing.ParseImageReference(ref string) (name, indexDigest string, ok bool)`.
- Gateway `Service.WorkloadImages(ctx, principal) ([]WorkloadImageDTO, error)` and
  `Service.WorkloadImage(ctx, principal, name) (WorkloadImageDetailDTO, error)`.

---

## Phase 1 tasks

### Task 1: `internal/ociimage`: OCI types, platform rules, canonical index

**Files:**
- Create: `server-agent/internal/ociimage/ociimage.go`
- Create: `server-agent/internal/ociimage/ociimage_test.go`
- Modify: `server-agent/internal/archtest/…` (the allowlist of packages and imports, if
  `TestAllowlistFrozen` requires an entry)

**Interfaces:**
- Consumes: the media type consts of `internal/ocipull` (`MediaTypeOCIIndex`,
  `MediaTypeDockerManifestList`, `MediaTypeOCIManifest`, `MediaTypeDockerManifest`,
  `MediaTypeOCIConfig`, `MediaTypeDockerConfig`, `MediaTypeOCILayer`, `MediaTypeOCILayerGzip`,
  `MediaTypeOCILayerZstd`, `MediaTypeDockerLayerGzip`, `DigestPrefix`). Import them; do not
  redefine them.
- Produces:
  ```go
  type Platform struct{ OS, Architecture, Variant string }      // JSON: os, architecture, variant,omitempty
  func (p Platform) String() string                              // "linux/amd64", "linux/arm64"
  func NormalizePlatform(p Platform) (Platform, bool)            // ok only for linux/amd64, linux/arm64 (variant ""|"v8" → "")
  type Descriptor struct {                                       // OCI descriptor JSON
      MediaType string `json:"mediaType"`; Digest string `json:"digest"`; Size int64 `json:"size"`
      Platform *Platform `json:"platform,omitempty"`; Annotations map[string]string `json:"annotations,omitempty"`
  }
  type PlatformImage struct {
      Platform Platform; Manifest, Config Descriptor; Layers []Descriptor
      Labels map[string]string; Created string                     // from the image config
  }
  func (p PlatformImage) Bytes() int64                           // manifest + config + layer sizes
  type Image struct{ IndexDigest string; IndexSize int64; Platforms []PlatformImage } // Platforms sorted by String()
  func CanonicalIndex(ps []PlatformImage) (raw []byte, digest string)
  func LayoutIndexJSON(indexDigest string, indexSize int64) []byte
  const OCILayoutJSON = `{"imageLayoutVersion":"1.0.0"}`
  type ImageError struct{ Code string }; func (e *ImageError) Error() string
  type Limits struct{ MaxBlobs int; MaxTotalBytes, MaxDocBytes int64 }
  var DefaultLimits = Limits{MaxBlobs: 512, MaxTotalBytes: 64 << 30, MaxDocBytes: 4 << 20}
  ```
- **Error codes** (consts in this file): `image.archive_corrupt`, `image.unexpected_entry`,
  `image.digest_mismatch`, `image.blob_missing`, `image.media_type`, `image.manifest_invalid`,
  `image.foreign_layer`, `image.no_platform`, `image.platform_duplicate`,
  `image.too_many_blobs`, `image.too_large`.

- [ ] **Step 1: Write the failing tests** in `ociimage_test.go`:
  - `TestNormalizePlatform`: `{linux amd64 ""}` → ok; `{linux arm64 v8}` → `{linux arm64 ""}` ok;
    `{linux arm v7}`, `{windows amd64}`, `{unknown unknown}` → not ok.
  - `TestCanonicalIndexIsDeterministic`: two calls with the platforms in a different order give
    identical `raw` and `digest`. `raw` is compact JSON
    `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[…]}`
    with the manifests sorted by platform string, each `{mediaType,digest,size,platform}`.
    `digest == "sha256:"+hex(sha256(raw))`.
  - `TestLayoutIndexJSON`: the bytes equal
    `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"<d>","size":<n>}]}`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test
  ./internal/ociimage/ -run 'TestNormalizePlatform|TestCanonicalIndex|TestLayoutIndexJSON'`.
  Expected: FAIL (the package does not exist).
- [ ] **Step 3: Implement the types and functions above.** Marshal with `encoding/json` on
  structs whose field order is fixed (no maps at the top level), so the output is stable.
- [ ] **Step 4: Run the tests to see them pass.** Same command. Expected: PASS. Then run
  `cd server-agent && go test ./internal/archtest/...` and expect PASS (add the allowlist entry
  if it fails).
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): OCI image types and a canonical index for workload images"`

### Task 2: `ociimage.ReadArchive` and `OpenLayout`: read an OCI archive into a canonical layout

**Files:**
- Create: `server-agent/internal/ociimage/archive.go`
- Create: `server-agent/internal/ociimage/archive_test.go`
- Create: `server-agent/internal/ociimage/ocitest/ocitest.go`: fixture builders for OCI tars
  from in-memory blobs (no binary fixtures in git). Its exported API is used by the `ociimage`
  and `storage` tests:
  - `ocitest.Image(t, platforms ...string) ocitest.Fixture` gives blobs, manifests, configs and
    the index;
  - `Fixture.BuildxTar()`, `Fixture.ContainerdSaveTar(missing ...string)` and
    `Fixture.DockerSaveClassicTar()` return `[]byte`;
  - `ocitest.Tar(t, entries ...ocitest.Entry) []byte` builds raw, hostile archives.

**Interfaces:**
- Consumes: Task 1.
- Produces:
  ```go
  // ReadArchive reads a tar of an OCI image layout (docker buildx --output type=oci, or docker save of
  // Docker 25+) from r and writes a canonical layout into dir below dst:
  // dir/oci-layout, dir/index.json (LayoutIndexJSON), dir/blobs/sha256/<hex> for the canonical index blob
  // and every blob of every accepted platform. Blobs of skipped platforms are not kept.
  func ReadArchive(ctx context.Context, r io.Reader, dst *os.Root, dir string, lim Limits) (Image, error)
  // OpenLayout re-reads and fully verifies a canonical layout written by ReadArchive (used by copy serve
  // checks and by Phase 2's import): every blob re-hashed, structure re-checked.
  func OpenLayout(ctx context.Context, src *os.Root, dir string, lim Limits) (Image, error)
  ```
- **Rules ReadArchive enforces:**
  - Tar entries may only be `oci-layout`, `index.json`, `manifest.json`, `repositories`,
    `blobs/`, `blobs/sha256/` or `blobs/sha256/<64 hex>`, regular files and directories only.
    `manifest.json` and `repositories` are read and discarded. Anything else, a symlink, a
    hard link, a device, a `..`, an absolute name or a duplicate name is
    `image.unexpected_entry`.
  - A blob is streamed to `dir/blobs/sha256/<hex>.tmp` while it is hashed. A hash different
    from its name is `image.digest_mismatch`. The blob is then renamed.
  - `index.json` is at most `MaxDocBytes`. Its manifests may be platform manifests or one level
    of nested index (the containerd-store `docker save` shape). Deeper nesting is
    `image.manifest_invalid`.
  - **Platforms:** from the descriptor's `platform`, otherwise from the config's
    `os`/`architecture`/`variant`.
    - These are skipped silently: an entry annotated `vnd.docker.reference.type:
      attestation-manifest`, an `unknown` platform, any platform outside linux/amd64|arm64, and
      a platform manifest whose manifest, config or any layer blob is absent from the archive.
    - Two complete manifests for one platform are `image.platform_duplicate`.
    - None left is `image.no_platform`.
  - Every manifest and config is checked like `ocipull.checkManifest`:
    - config media type and sha256 digest;
    - config at most `MaxDocBytes`;
    - layer media types in the OCI/Docker tar, gzip or zstd set (`image.media_type`);
    - no `urls` (`image.foreign_layer`).
  - Blob count over `MaxBlobs` is `image.too_many_blobs`, and total bytes over `MaxTotalBytes`
    is `image.too_large`, both checked while streaming.
  - `ctx` cancellation aborts. On any error, everything written below `dir` is removed.
  - The canonical index is written as blob `blobs/sha256/<hex of CanonicalIndex digest>`.
    `index.json` = `LayoutIndexJSON(that digest, len)`, and `oci-layout` = `OCILayoutJSON`.

- [ ] **Step 1: Write the failing tests** in `archive_test.go`. Each test builds its archive
  with the fixture builders:
  - `TestReadArchiveSinglePlatformBuildxShape`: one amd64 manifest. Assert one platform
    `linux/amd64`, `Image.IndexDigest` equals the digest of `CanonicalIndex` of the result, and
    the files `oci-layout`, `index.json`, the index blob, the manifest, config and layer blobs
    exist under `dir`, and nothing else.
  - `TestReadArchiveMultiPlatform`: amd64 + arm64/v8 → two platforms, sorted, and arm64's
    variant is `""`.
  - `TestReadArchiveContainerdSaveSkipsIncomplete`: a nested index with amd64 (complete), arm64
    (layer blob absent) and an attestation manifest → only amd64 kept. The arm64 config blob
    present in the tar is not kept under `dir`.
  - `TestReadArchiveDockerSaveClassic`: index.json with one manifest without `platform`, plus
    `manifest.json` and `repositories` → platform taken from the config (`linux/amd64`).
  - `TestReadArchiveRefusals` (table-driven, asserts the `*ImageError` code and that `dir` is
    empty afterwards):

    | Archive | Code |
    |---|---|
    | `../x` | `image.unexpected_entry` |
    | `/abs` | `image.unexpected_entry` |
    | symlink entry | `image.unexpected_entry` |
    | hard link entry | `image.unexpected_entry` |
    | duplicate `index.json` | `image.unexpected_entry` |
    | blob named not by its digest | `image.digest_mismatch` |
    | missing index.json | `image.manifest_invalid` |
    | a layer with `urls` | `image.foreign_layer` |
    | unknown layer media type | `image.media_type` |
    | only windows/amd64 | `image.no_platform` |
    | two complete amd64 manifests | `image.platform_duplicate` |
    | 3 blobs with `MaxBlobs: 2` | `image.too_many_blobs` |
    | total over `MaxTotalBytes` | `image.too_large` |
    | truncated tar | `image.archive_corrupt` |

  - `TestReadArchiveCanonicalIndexIndependentOfInput`: the same platform manifests packed once
    as a buildx index and once as a nested containerd index give the same `IndexDigest`.
  - `TestOpenLayoutVerifies`: after `ReadArchive`, `OpenLayout` returns an equal `Image`.
    Flipping one byte in a layer blob makes it return `image.digest_mismatch`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test
  ./internal/ociimage/ -run 'TestReadArchive|TestOpenLayout'`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement `ReadArchive` and `OpenLayout` in `archive.go`.** It is a single
  streaming pass over `archive/tar`. Collect the docs (index.json, manifests and configs are
  small blobs, read back from the written temp files), then resolve the platforms, then remove
  the unreachable blobs. All file I/O goes through `dst` (an `*os.Root`).
- [ ] **Step 4: Run the tests to see them pass.** Same command. Expected: PASS. Also run
  `go test -race ./internal/ociimage/`.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): read OCI image archives into a verified canonical layout"`

### Task 3: Storage agent: package kind `image`, upload finalize, catalog, delete, inventory, feature flag

**Files:**
- Modify: `server-agent/internal/pkgfmt/names.go` (`KindImage = "image"`, `FormatOCI = "oci"`)
  and its test vectors
- Modify: `server-agent/internal/storage/layout.go` (`packageDir` case `KindImage` →
  `(rootBinaries, ".images/<name>/<version>")`)
- Modify: `server-agent/internal/storage/upload.go`:
  - `validateUploadFiles` / `checkUploadArchive`: an image needs exactly one file with rel
    `image.tar` and `ArchiveFormat == "oci"`; no category, variant or platform;
  - `finalizeListing` / `finalize`: the image branch calls `finalizeImage`.
- Create: `server-agent/internal/storage/image.go` with `finalizeImage`
- Modify: `server-agent/internal/storage/install.go` (the intent carries `Image`; the
  installed manifest writes `catalogEntry.Image`; `JobResult.Image`)
- Modify: `server-agent/internal/storage/catalog.go` (`catalogEntry.Image *transfer.ImageResult`
  `json:"image,omitempty"`; `fileRels` passes `KindImage`)
- Modify: `server-agent/internal/storage/server.go` (`deletableFiles`, `inventoryOf` accept
  `KindImage`; rescan and adopt skip `.images` only where they walk names, and do catalogue
  layouts from their catalog entries)
- Modify: `server-agent/internal/transfer/document.go` (new types below)
- Modify: `server-agent/internal/agent/features.go` (`FeatureStorageImages = "storage_images"`,
  `sinceStorageImages = "0.43.0"`, declared unconditionally like `storage_github`) and
  `server-agent/internal/agent/agent.go` (`Version = "0.43.0"` with its changelog line)
- Test: `server-agent/internal/storage/image_test.go`

**Interfaces:**
- Consumes: Task 2 (`ociimage.ReadArchive`, `ociimage.DefaultLimits`, `*ociimage.ImageError`).
- Produces:
  ```go
  // transfer/document.go
  type ImageResult struct {
      IndexDigest string          `json:"index_digest"`
      IndexSize   int64           `json:"index_size"`
      Platforms   []ImagePlatform `json:"platforms"`
  }
  type ImagePlatform struct {
      Platform       string            `json:"platform"`        // "linux/amd64"
      ManifestDigest string            `json:"manifest_digest"`
      ConfigDigest   string            `json:"config_digest"`
      Bytes          int64             `json:"bytes"`
      Layers         int               `json:"layers"`
      Labels         map[string]string `json:"labels,omitempty"`
      Created        string            `json:"created,omitempty"`
  }
  // JobResult gains: Image *ImageResult `json:"image,omitempty"`
  ```
- **Behaviour of `finalizeImage(u *uploadSession) ([]installFile, *transfer.ImageResult, *jobFailure)`:**
  - It opens the staged `files/0` and calls `ociimage.ReadArchive` into
    `.staging/<job>/layout` of the binaries root.
  - It maps an `*ImageError` to a `jobFailure{code: e.Code, msg: "image refused: "+e.Code}` and
    any other error to `upload.io_failed`.
  - It returns the layout files as `installFile`s:
    - rel relative to the package dir: `oci-layout`, `index.json`, `blobs/sha256/<hex>`;
    - size;
    - the sum (a blob's hex; for `oci-layout` and `index.json` their sha256).
  - It removes the staged tar once the layout is written.
  - Then the existing `install(j, …)` path places the files through `blobs.PlaceVerified` (the
    content store dedups blobs across versions) under the intent, so crash recovery is
    unchanged.
  - `checkUploadArchive`'s space need for an image is twice the tar size (staging + layout).

- [ ] **Step 1: Write the failing tests** in `image_test.go`, using `newUploadEnv`,
  `applyUploads`, `put`, `waitPhase`, `readCatalogEntry` and `applyDelete` from
  `upload_test.go`:
  - `TestUploadImageInstallsCanonicalLayout`: build a two-platform tar with
    `ocitest.Image(t, "linux/amd64", "linux/arm64").BuildxTar()`, then upload it as kind
    `image`. Assert:
    - `PhaseDone`;
    - `j.Result.Image.IndexDigest` and two platforms;
    - `j.Result.Files` lists exactly the layout files with their sizes and sha256s;
    - the files exist under `<bin>/.images/<name>/<version>/`;
    - the catalog entry has `Kind == "image"` and the same `Image`;
    - the inventory lists the package.
  - `TestUploadImageRefusedArchiveCleansStaging`: a tar with a symlink → `PhaseFailed`,
    `ErrorCode == "image.unexpected_entry"`, the `.staging/<job>` dir gone, no `.images` dir.
  - `TestUploadImageSessionValidation`: two files, a rel other than `image.tar`, `zip` format,
    or a category set → refused at session validation with the existing `upload.invalid_session`
    code.
  - `TestUploadImageInterruptedInstallCompletesFromIntent`, modelled on
    `TestUploadInterruptedInstallIsCompletedFromIntent`: kill after the intent is written →
    on restart the package is catalogued with `Image` set, and no blob is orphaned
    (`blobStore.Sweep` keeps exactly the placed sums).
  - `TestUploadImageSharedBlobsDeduplicated`: two versions sharing a layer → one blob file in
    `.blobs`, two hard links.
  - `TestDeleteImagePackage`: `applyDelete` removes the layout and releases the blobs no other
    package uses.
  - In `agent/features_test.go`, the existing `TestFeatureRegistry` must pass with the new entry
    and the `0.43.0` version.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test
  ./internal/storage/ -run 'Image' && go test ./internal/agent/ -run TestFeatureRegistry`.
  Expected: FAIL.
- [ ] **Step 3: Implement the changes listed under Files.** Keep every image branch beside the
  existing `KindBinary`/`KindModel` branches; do not restructure the binary path.
- [ ] **Step 4: Run the tests to see them pass.** Commands: the same, then
  `cd server-agent && go test ./internal/storage/... ./internal/pkgfmt/... ./internal/transfer/...
  ./internal/agent/... ./internal/archtest/...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): storage package kind image as a verified OCI layout (agent 0.43.0)"`

### Task 4: Gateway: kind `image`, reference helpers, `image_json` column (migration 172)

**Files:**
- Modify: `gateway/backend/internal/routing/storage_catalog.go`:
  - `StorageKindImage = "image"`, `StorageArchiveOCI = "oci"`;
  - `StoragePackage.ImageJSON string`, `StoragePackageContent.ImageJSON string`;
  - `StorageImageMeta` and `ValidImageName`.
- Create: `gateway/backend/internal/routing/workload_images.go`, with the reference helpers,
  plus its test `workload_images_test.go`
- Modify: `gateway/backend/internal/store/migrate.go` (`{version: 172, name:
  "storage_packages_image_json", up: migration172Up}` = `addColumnIfMissing(…,
  "storage_packages", "image_json text not null default ''")`)
- Modify: `gateway/backend/internal/store/sqlite_storage_catalog.go` (`storagePackageColumns`,
  `scanStoragePackage`, `CreateStoragePackage`, `SetStoragePackageReady` write `image_json`)
- Modify: `gateway/backend/internal/routing/memory_storage_catalog.go` (`SetStoragePackageReady`
  copies `ImageJSON`)
- Create: `gateway/backend/internal/store/migration172_storage_packages_image_json_test.go`
- Modify: `gateway/backend/internal/store/storage_catalog_conformance_test.go`

**Interfaces:**
- Produces:
  ```go
  const ImageRegistryHost = "op-images.invalid"
  func ValidImageName(name string) bool                 // ^[a-z0-9][a-z0-9._-]{0,62}$ && ValidStorageSegment
  func ImageReference(name, indexDigest string) string  // ImageRegistryHost+"/"+name+"@"+indexDigest
  func ParseImageReference(ref string) (name, indexDigest string, ok bool) // exact host, valid name, sha256:<64 hex>
  type StorageImageMeta struct {
      IndexDigest string               `json:"index_digest"`
      IndexSize   int64                `json:"index_size"`
      Platforms   []StorageImagePlatform `json:"platforms"`
      VersionLabel string              `json:"version_label,omitempty"` // config label org.opencontainers.image.version of the first platform
      Origin      string               `json:"origin"`                  // "upload" | "reference_build"
      BuiltAt     *time.Time           `json:"built_at,omitempty"`      // reference build only (Phase 4)
      GitRevision string               `json:"git_revision,omitempty"`  // reference build only (Phase 4)
  }
  type StorageImagePlatform struct {
      Platform, ManifestDigest, ConfigDigest string; Bytes int64; Layers int; Created string
  } // JSON snake_case
  func ParseStorageImageMeta(raw string) (StorageImageMeta, bool)
  ```

- [ ] **Step 1: Write the failing tests.**
  - `TestParseImageReference` (table):
    - `op-images.invalid/agent-codex@sha256:<64 hex>` → ok;
    - refused: `OP-IMAGES.INVALID/…`, a tag instead of a digest, `docker.io/x@sha256:…`, an
      upper-case name, `op-images.invalid/a/b@…` (a nested name), a short digest.
  - `TestImageReferenceRoundTrip`.
  - `TestValidImageName`: `agent-codex`, `a`, `my.tool_1` ok; `-x`, `X`, a 64-character name,
    `a/b` refused.
  - `TestMigration172AddsImageJSON` (modelled on `migration171_…_test.go`): the column exists
    after migrate, and a pre-existing row reads `''`.
  - `TestConformanceStorageImagePackage` in `storage_catalog_conformance_test.go`: create an
    image package, call `SetStoragePackageReady` with `ImageJSON`, then read it back by
    `StoragePackage` and `StoragePackagesByServer` (memory and sqlite through
    `forEachRoutingStore`).
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test
  ./internal/routing/ -run 'ImageReference|ValidImageName' && go test ./internal/store/ -run
  'Migration172|StorageImagePackage'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Bump the data-model doc's migration count anchor only in Task 8.
- [ ] **Step 4: Run the tests to see them pass.** Same commands, plus the Postgres leg:
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN=<dsn> go test ./internal/store/ -run
  'Migration172|StorageImagePackage'`, provisioned as CI does. Expected: PASS, with no
  `SKIP`.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(storage): image packages carry their OCI metadata (migration 172)"`

### Task 5: Gateway: image upload and ingest

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_uploads.go`:
  - `normalizeStorageUpload` case `StorageKindImage` → new
    `normalizeImageUpload(req, out *CreateStorageUploadRequest) error`;
  - `CreateStorageUpload`: an image is refused unless the agent declares `storage_images`;
  - `settleIngestPackageLocked`: the image branch;
  - `judgeIngestRejection` / `ingestResultMismatch`: the image check.
- Modify: `gateway/backend/internal/portal/service_storage_document.go`:
  - `AgentTransferJobResult.Image *AgentImageResultDTO` (the same JSON as the agent's
    `ImageResult`);
  - `AgentFeatureStorageImages = "storage_images"`.
- Modify: `gateway/backend/internal/portal/service_storage_catalog.go` (`storagePackageDTO` adds
  `image *StorageImageDTO` when `ImageJSON` parses)
- Modify: `gateway/backend/internal/portal/service_storage_document.go` `StorageAgentStatusDTO`
  (adds `Images bool json:"images"`, true when the agent declares `storage_images`, so the
  portal can offer only those servers)
- Modify: `gateway/backend/internal/gateway/portal_storage_endpoints.go` (map the new errors to
  HTTP)
- Test: `gateway/backend/internal/portal/service_storage_images_test.go`

**Interfaces:**
- Consumes: Task 4 (`StorageKindImage`, `StorageArchiveOCI`, `ValidImageName`,
  `StorageImageMeta`), and the agent JSON from Task 3.
- Produces:
  - **Errors:**
    - `ErrStorageImageUnsupported = errors.New("storage.images_unsupported")` → 409;
    - `ErrStorageImageInvalid = errors.New("storage.image_invalid")` → 400, with fixed messages
      per cause.
  - **The `normalizeImageUpload` rules:**
    - `ValidImageName(name)`;
    - version a safe segment;
    - no category, variant or platform;
    - `archive_format == "oci"`;
    - exactly one file, whose rel is rewritten to `image.tar`.
  - **`ingestResultMismatch` for an image:**
    - `Result.Image` must be present;
    - every platform's manifest, config and every `blobs/sha256/<hex>` the metadata implies, plus
      the index blob, `index.json` and `oci-layout`, are in `Result.Files`;
    - each blob's `sha256` equals its name's hex;
    - otherwise the code `storage.result_mismatch` (the existing mismatch path).
  - **`settleIngestPackageLocked` for an image:**
    - It builds `StorageImageMeta` with `Origin: "upload"` and the `VersionLabel` from the first
      platform's `org.opencontainers.image.version` label.
    - When another `ready` image package with the same name on the same server has the same
      `IndexDigest`, it rejects the ingest through `removeRejectedIngestLocked` with the code
      `image.duplicate` and the message `identical to version <existing version>`. The version
      is a validated segment, so quoting it is allowed.
    - Otherwise it calls `SetStoragePackageReady` with `Files = Result.Files`, `ImageJSON`, and
      `SizeBytes` = the sum of the file sizes.
  - The DTO field:
    `StorageImageDTO{IndexDigest, Reference, Platforms []{Platform, ManifestDigest, ConfigDigest, Bytes, Layers, Created}, VersionLabel, Origin, BuiltAt, GitRevision}`,
    with `Reference = routing.ImageReference(name, IndexDigest)`.

- [ ] **Step 1: Write the failing tests** in `service_storage_images_test.go`, using the
  existing upload test fixtures in the package (look for the helpers that
  `service_storage_uploads_test.go` uses to create a storage server with features and to record
  a transfer report):
  - `TestCreateImageUploadNormalizes`: a request `{kind:image, name:"agent-codex",
    version:"2.16.1-a", archive_format:"oci", files:[{rel_path:"x.tar", size:10}]}` → the job
    snapshot's file rel is `image.tar`, and the package is `ingesting`.
  - `TestCreateImageUploadRefusals` (table):
    - `ErrStorageImageInvalid`: a bad name, a category set, `zip`, two files;
    - `ErrStorageImageUnsupported`: an agent without `storage_images`.
  - `TestImageIngestReadyCarriesMeta`: record a done report with `Result.Image` and the matching
    files → the package is `ready`, its DTO `image.reference ==
    "op-images.invalid/agent-codex@sha256:…"`, there are two platforms, and `version_label` is
    taken from the label.
  - `TestImageIngestMismatchRejected`: the result lacks a layer file → the package is removed
    and the job is failed `storage.result_mismatch`.
  - `TestImageIngestDuplicateRejected` (Review Focus 3): a second upload with the same index
    digest → the job is failed `image.duplicate` with the message naming the first version, the
    first package is untouched, and the second package is not listed in
    `StoragePackagesByServer` after the delete job is recorded done.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test
  ./internal/portal/ -run 'ImageUpload|ImageIngest'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators if any `portal.API` or
  `routing.Store` method changed: `cd gateway/backend && go generate ./internal/tracing/...`.
- [ ] **Step 4: Run the tests to see them pass.** Commands: the same, then
  `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(storage): upload and ingest OCI image packages"`

### Task 6: Gateway: the Workload images catalog service, API and retention

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_images.go`
- Create: `gateway/backend/internal/portal/service_workload_images_test.go`
- Create: `gateway/backend/internal/gateway/portal_workload_images_endpoints.go`, plus its test
- Modify: `gateway/backend/internal/gateway/server.go` (register `/api/portal/workload-images`
  and `/api/portal/workload-images/`)
- Modify: `gateway/backend/internal/portal/api.go` (the interface methods) and regenerate
  `api_tracing_gen.go`
- Modify: `gateway/backend/internal/portal/service_system_settings.go` (the setting
  `workload_images_retention`)
- Modify: `gateway/backend/internal/gateway/system_settings_endpoints.go` (error mapping)

**Interfaces:**
- Consumes: Task 4 (`ParseImageReference`, `ParseStorageImageMeta`), Task 5 (the image
  packages), `authorizeStorageCatalog`, `RequireWorkloadModule`, `RequireStorageModule`, and the
  workload container listing the caller manages (the function behind
  `GET /api/portal/workload-containers`).
- Produces:
  ```go
  type WorkloadImageDTO struct {
      Name string `json:"name"`; LatestVersion string `json:"latest_version"`; Versions int `json:"versions"`
      Platforms []string `json:"platforms"`; InUse int `json:"in_use"`
  }
  type WorkloadImageDetailDTO struct {
      Name string `json:"name"`; LatestVersion string `json:"latest_version"`
      Versions []WorkloadImageVersionDTO `json:"versions"`               // newest first
  }
  type WorkloadImageVersionDTO struct {
      Version string `json:"version"`; Reference string `json:"reference"`; IndexDigest string `json:"index_digest"`
      Image StorageImageDTO `json:"image"`; CreatedAt time.Time `json:"created_at"`
      Storage []WorkloadImageCopyDTO `json:"storage"`                     // {server_id, server_name, package_id, state}
      UsedBy  []WorkloadImageUserDTO `json:"used_by"`                     // {container_id, name, workload_type, server_id, server_name}
  }
  func (s *Service) WorkloadImages(ctx context.Context, principal auth.Token) ([]WorkloadImageDTO, error)
  func (s *Service) WorkloadImage(ctx context.Context, principal auth.Token, name string) (WorkloadImageDetailDTO, error)
  func (s *Service) retainWorkloadImages(ctx context.Context, serverID, name string) // after each image ingest
  const workloadImagesRetentionKey = "workload_images_retention"                   // default 3, min 1, max 100
  var ErrWorkloadImagesRetentionInvalid = errors.New("system.workload_images_retention_invalid")
  func WorkloadImagesRetention(values map[string]string) int
  ```
- **Rules:**
  - **Versions:** the `ready`, `ingesting` and `failed` image packages on the storage servers the
    caller may read (`authorizeStorageCatalog`), merged by `(name, IndexDigest)`.
  - **Latest:** the newest `ready` version by `BuiltAt` when it is set, else by the package's
    `CreatedAt`.
  - **Used by:** the definitions the caller manages whose `image` parses with
    `ParseImageReference` to this name and digest.
  - The gate is `gateway:use` + `RequireWorkloadModule` + `RequireStorageModule`. An unknown name
    is `404 workload_image.not_found`. A name the caller can see no version of is also `404`.
  - **Retention** (Review Focus 5) runs after an image ingest is settled, per
    `(storage server, name)`:
    - it keeps the newest `WorkloadImagesRetention` ready versions;
    - among the older ones it deletes only those that no definition, of any owner, references by
      digest, that have no active job, and that are not `ExcludeFromCleanup`;
    - it goes through `retentionDeleteLocked`'s pattern: `deleteStoragePackageLocked` with a
      scheduler principal and the reason `"retention"`;
    - a refusal is logged with its code, and the next ingest retries it.

- [ ] **Step 1: Write the failing tests.**
  - `TestWorkloadImagesListsMergedVersions`: the same digest on two storage servers → one
    version with two `storage` rows; `latest_version` is the newest by `CreatedAt`.
  - `TestWorkloadImagesLatestPrefersBuiltAt`: a version with an older `CreatedAt` but a newer
    `BuiltAt` is latest.
  - `TestWorkloadImageUsedByOnlyManagedDefinitions`: definitions on two servers, the caller
    manages one → `used_by` lists only that one, and `in_use` counts it.
  - `TestWorkloadImagesHidesUnreadableStorage`: a version only on a storage server the caller
    cannot read → not listed; the detail is a 404.
  - `TestWorkloadImagesModuleGuards`: workload module off → `ErrWorkloadModuleDisabled`;
    storage module off → the storage module error.
  - `TestRetainWorkloadImages` (table):
    - four ready versions with retention 3 → the oldest is deleted;
    - the oldest is referenced by a definition → the second oldest is deleted instead, and only
      if it is unreferenced;
    - an active job on the oldest → it is skipped and nothing else is deleted.
  - `TestWorkloadImagesRetentionSetting`: the default is 3; 0 and 101 are refused with
    `ErrWorkloadImagesRetentionInvalid`; 5 persists.
  - Endpoint test: `GET /api/portal/workload-images` with a session token → 200 and
    `{data:[…]}`; `GET /api/portal/workload-images/agent-codex` → the detail; an unknown name →
    404 `workload_image.not_found`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test
  ./internal/portal/ -run 'WorkloadImage|RetainWorkloadImages' && go test ./internal/gateway/
  -run WorkloadImages`. Expected: FAIL.
- [ ] **Step 3: Implement.** Call `retainWorkloadImages` from the image branch of
  `settleIngestPackageLocked` after a successful `SetStoragePackageReady`, outside `catalogMu`
  if `deleteStoragePackageLocked` takes it itself; follow how the GitHub retention calls it.
- [ ] **Step 4: Run the tests to see them pass.** Commands: the same, then
  `cd gateway/backend && go test ./...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): Workload images catalog API with retention"`

### Task 7: Portal: Workload images view, image upload, retention setting

**Files:**
- Create: `gateway/frontend/src/api/workloadImages.ts` (types for the DTOs of Task 6, plus
  `workloadImagesApi(fetcher)` with `listWorkloadImages()` and `getWorkloadImage(name)`)
- Modify: `gateway/frontend/src/api/storage.ts` (`StoragePackageKind` gains `'image'`,
  `StorageArchiveFormat` gains `'oci'`, `StoragePackage.image?`)
- Create: `gateway/frontend/src/components/WorkloadImagesView.tsx`, plus
  `WorkloadImagesView.test.tsx`
- Create: `gateway/frontend/src/components/WorkloadImageUploadDialog.tsx`, plus its test
- Modify: `gateway/frontend/src/components/shared/types.ts` (`View` gains `'workloadImages'`)
- Modify: `gateway/frontend/src/components/views.tsx` (the registry entry after
  `workloadContainers`: `href: '/workload-images'`, gate
  `ctx.workloadEnabled && ctx.storageEnabled`)
- Modify: `gateway/frontend/src/components/SystemSettings.tsx` (a retention field beside the
  container idle timeout) and `components/shared/format.ts` (the error-code mapping)
- Modify: `gateway/frontend/src/api/system.ts` (the setting in GET/PUT)
- Modify: `gateway/frontend/src/components/StorageCatalogSection.tsx`: image packages are listed
  with their kind label and short index digest, and the upload dialog there does not offer
  `image`. Images are uploaded from the Workload images view.
- Modify: `gateway/frontend/src/i18n.ts` (de and en for every new string)

**Interfaces:**
- Consumes: the Task 6 endpoints, `createStorageUpload` and `uploadStorageFiles`
  (`api/storageUpload.ts`).
- Produces:
  - **The list view:** a table with Image, Latest (version + short digest), Platforms, In use
    and Versions. A row opens the detail panel.
  - **The detail panel:** the versions, newest first, each with:
    - the version, its label and its origin;
    - the reference with a copy button;
    - the platforms with sizes;
    - storage servers with state;
    - the used-by definitions.
  - **The upload dialog:**
    - the fields: storage server (the servers the caller manages that declare
      `storage_images`), name, version (prefilled `YYYYMMDD-HHMM` from local time) and file
      (`.tar`);
    - it sends `{kind:'image', name, version, archive_format:'oci', files:[{rel_path:'image.tar', size}]}`;
    - it shows the upload progress, and the job's error code as a translated message
      (`image.*`, `storage.image_invalid`, `storage.images_unsupported`, `image.duplicate`).

- [ ] **Step 1: Write the failing tests.**
  - `WorkloadImagesView.test.tsx`:
    - "lists images with latest version and in-use count" (mocked `listWorkloadImages`);
    - "opens detail with versions, reference copy and used-by";
    - "shows an empty state when no image exists";
    - "hides the nav entry when the storage module is off" (through the `views.tsx` gate).
  - `WorkloadImageUploadDialog.test.tsx`:
    - "sends kind image with oci format and image.tar";
    - "prefills the version";
    - "shows the duplicate error translated";
    - "offers only storage servers with storage_images".
  - `SystemSettings` test: "saves workload images retention" and "shows the invalid-range
    error".
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/frontend && npx vitest run
  src/components/WorkloadImagesView.test.tsx src/components/WorkloadImageUploadDialog.test.tsx
  src/components/SystemSettings.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement.** Model the view on `WorkloadContainersView.tsx` and the upload on
  `StorageUploadDialog.tsx`. Assert sizes, types and bytes, not `toBeInstanceOf(Blob)`, in any
  upload test (the CI realm differs).
- [ ] **Step 4: Run the tests to see them pass.** Commands: the same, then
  `cd gateway/frontend && npm test && npm run build && npm run lint && npm run format:check`.
  Expected: all PASS. Also check that `findLast` and other ES2023 APIs are absent, since the TS
  lib predates them.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(portal): Workload images view and image upload"`

### Task 8: Architecture docs, ADR and the implementation status

**Files:**
- Create: `docs/architecture/cross-cutting/workload-images.md`. It covers:
  - intent, guarantees and the approaches table (from spec §1–§4);
  - §1 the reference form `op-images.invalid`;
  - §2 the storage kind `image` and the canonical layout;
  - §3 uploads and their codes;
  - §4 the catalog and latest;
  - §5 retention;
  - §6 API;
  - §7 portal;
  - §8 operator notes: building an archive with `docker buildx build --output
    type=oci,dest=image.tar` or `docker save` on Docker 25+, and the one-time allowlist entry;
  - §9 the error codes;
  - a "Later phases" note that says what Phases 2–5 add, without promising behaviour.
- Modify: `docs/architecture/README.md` (the index entry)
- Modify: `docs/architecture/09-architecture-decisions.md`:
  - **ADR-198:** "Workload images are storage packages kept as a canonical OCI layout and
    referenced under the reserved host op-images.invalid";
  - context, decision, the rejected options (a registry, the mirror serving the catalog, the
    original index digest), consequences.
- Modify: `docs/architecture/cross-cutting/storage-servers.md` (§7 the kind table gains `image`;
  a link to the new chapter)
- Modify: `docs/architecture/reference/data-model.md` (`storage_packages.image_json`; the
  migration history row 172; the anchor count changes to 171 migrations, so fix every link to
  `#4-migration-history-170-migrations` across `docs/`)
- Modify: `docs/architecture/reference/api-surface.md` and `docs/architecture/reference/openapi.yaml`
  (the two GET routes, the image upload body on the storage upload route, the settings key)
- Modify: `docs/architecture/reference/config-env.md` (the system setting
  `workload_images_retention`)
- Modify: the agent features documentation where `storage_github` is listed (grep the docs for
  `storage_github`) to add `storage_images` (0.43.0)
- Create: `docs/implementation-status.md` (branch-local: phase 1 done, the next phase, the
  hardware or live checks still pending)

- [ ] **Step 1: Write the docs.**
- [ ] **Step 2: Run the docs checks.** Command: `make lint-docs`. Expected: PASS (links,
  anchors, the index, openapi `$ref`s).
- [ ] **Step 3: Commit.**
  `git commit -m "docs: workload images chapter, ADR-198 and references"`

### Task 9: Phase 1 checkpoint

- [ ] **Step 1: Run the checks.** Run `make lint`, `make test-go`, the frontend suite (`npm test
  && npm run build && npm run lint && npm run format:check`), the archtest, and the Postgres
  store leg. Expected: all green.
- [ ] **Step 2: Update `docs/implementation-status.md`.** Phase 1 is done, and the next step is
  the Phase 2 task list. Commit.
- [ ] **Step 3: Write Phase 2's detailed tasks into this file** before Phase 2 starts.

---

## Phases 2–5: outline (detailed right before each phase starts)

Each phase ends with a checkpoint like Task 9, and its docs go into the same chapter and ADR
series.

**Phase 2: rollout (spec §5.6, §5.7)**

| Area | Tasks |
|---|---|
| Spike | Docker load identity on Docker 20.10 (classic store) and Docker 29 (containerd store). A containerd store that loses the digest stops the phase and goes back to the user |
| Agent | The copy target for `image`: the pre-checks (allowlist verdict `image.not_allowed` with the entry; space on the image root and Docker's data root; the platform; the backends) and the staging under `workload_image_dir`. Image ledger records are hidden from the installed-package inventory and from deletion. `Options.OnInstalled(Record)` |
| Agent | `wlrt/images`: the Docker import for both stores with the identity check and `server-agent-images.json`; the VM disk source behind `vm.ImageSource` with the rootfs prepared ahead; reserved-host handling in `createOrPull` (`image_not_delivered`, never a pull); collection of imported images; the VM collector and the startup sweep honouring `held_images`. Feature `workload_images` |
| Agent | The image store state in the sample: per image digest `present`, `importing`, `preparing`, `missing` or `failed` with a code, plus the allowlist verdict per name asked |
| Gateway | Image copy targets gated by `authorizeWorkloadServer`; the copy document with the platform subset; `held_images` in the workload document; the rollout preview with predicted refusals; the matrix in the detail DTO; the copy states per server |
| Portal | The Roll out dialog with the preview; the matrix |

**Phase 3: switching (spec §5.5 "Moving onto the catalog", §5.8)**

| Area | Tasks |
|---|---|
| Gateway | `workload_image_switches` (a migration); switch preview and apply through the existing definition update; queued switches that wait for `ready`; rollback to the held version; `image_auto_update` (a migration, with defaults per definition kind). Retention (Task 6) additionally keeps every version that is a definition's rollback target |
| Gateway | The auto-switch scheduler for agent definitions under the per-definition lock shared with session start; auto-rollback with the version marked `failed on <server>` |
| Agent | `"apply": "when_idle"` on document entries with `switch_pending` (a feature flag); keeping the old spec until no in-flight request, WebSocket, relay or waiter |
| Portal | The catalog picker in the template and container editors; "move to the catalog image"; the "new version" badges; the switch preview dialog; rollback; the auto-update toggle; the new-template default |

**Phase 4: the reference build (spec §5.3, §5.4 image storage servers, §5.9)**

| Area | Tasks |
|---|---|
| Build | The `server-agent/cmd/op-image-pack` packer: rootfs in, a deterministic layer, the config from `images/agent-codex/image.json`, the index via `ociimage.CanonicalIndex`, volatile paths stripped |
| Build | The `Dockerfile.agent-builder` stages; `build-agents.sh` writes `/agents/images/<name>/` and `manifest.json`, with the error recorded per image |
| CI | The drift test (descriptor against `docker inspect`, the file listing); the reproducibility test (two builds without cache); the `agent-image` job against the packed image |
| Gateway | The manifest poller (new, 60 s, mtime); the per-storage-server "workload images" toggle (`ai_servers` column, parity test row) with the only-one default and the "choose a server" state; automatic import as an upload job with `Origin: reference_build`, `BuiltAt` and `GitRevision`; backoff; the pre-copy to servers whose definitions use older versions; the "import now" button; the system setting `workload_images_auto_import` |

**Phase 5: monitoring (spec §5.10)**

| Area | Tasks |
|---|---|
| Gateway | Drift: the desired images (definitions + `held_images`) against the reported image state, `missing` → a re-copy bounded at 3 per 24 h per (image, server); stall detection (10 min without copy progress → `stalled`, one retry; import and preparation bounds); the 24 h idle-wait warning |
| Gateway | `GET /api/portal/workload-images/problems` (build error, import failure, no image storage server, copy or import failure, stall, drift beyond retries, auto-rollback, long waits, predicted refusals) |
| Portal | The attention badge on the nav entry; the problems panel with remedy and actions; the docs table of codes and remedies |
| All | A review that every state change logs one structured line with stable fields and that each rollout step has a span |

## Final task: verification and the one pull request

- [ ] **Step 1: Review the whole branch.** A whole-branch review runs on the most capable
  reviewer.
- [ ] **Step 2: Run the full checks** of the Global Constraints "Before the PR". Run the Sonar
  gate in the background and act on the branch-attributed findings.
- [ ] **Step 3: Run the live checks on the Mac with Docker Desktop and the local VM if
  available.**
  - A tiny `docker buildx --output type=oci` upload.
  - The reference build from `agent-builder`.
  - Automatic import, pre-copy, load into Docker Desktop, a one-click switch, rollback and
    auto-switch when idle.
  - Drift by `docker image rm`, then self-heal.
  - Record what ran and what did not (real Linux Docker 20.10/29 hosts, KVM VM hosts) in the PR
    body and as follow-up hardware checks.
- [ ] **Step 4: Merge `origin/main` and re-check the numbers.** Re-check the ADR numbers, the
  migration numbers and `Version` against it.
- [ ] **Step 5: Fold the durable content into `docs/architecture/`.** Then `git rm -r
  docs/superpowers docs/implementation-status.md`, and verify with `git diff --name-only
  origin/main...HEAD`.
- [ ] **Step 6: Push and open the PR.** Push over SSH and open the PR. The squash-merge
  description needs a substantive commit body. Turn on Auto-fix.
