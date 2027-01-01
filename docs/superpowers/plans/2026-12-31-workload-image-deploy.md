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
  (the user's decision). The phases are worked in order: Phase 1 is Tasks 1–9, Phase 2 Tasks
  10–20, Phase 3 Tasks 21–26, Phase 4 Tasks 27–33, Phase 5 Tasks 34–38, then the final task.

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
6. **A Docker prune or an image-store change on a workload server:** the agent re-verifies and
   reports the image `missing`; a start fails `image_not_delivered` and never pulls from the
   reserved host; the gateway re-copies at most 3 times per 24 h per (image, server). Pinned in
   Task 13 (`TestReverifyMarksPrunedMissing`), Task 14 (`TestReservedHostNeverPulls`) and
   Task 34 (`TestDriftMissingStartsSelfHeal`, `TestDriftBoundedPerDay`).
7. **A session start racing the auto-switch of an agent definition:** either the session starts
   on the old image and the switch waits, or the switch holds the start until the new spec is
   in place; never a session on a container being replaced. Pinned in Task 24
   (`TestSwitchWhenIdleHoldsSessionStart`, `TestSwitchWhenIdleRefusesLiveSession`).
8. **The agent restarted between the install commit and the end of the import:** the next start
   re-runs the import from the committed record, and the gateway never sees `done` for an image
   Docker does not hold. Pinned in Task 12 (`TestImageCopyResumesImportAfterRestart`).
9. **A multi-platform image copied to an arm64 server:** only the index, the arm64 manifest, its
   config and its layers move; the gateway accepts that subset result but rejects one missing
   the config. Pinned in Task 12 (`TestImageCopyPullsOnlyThePlatform`) and Task 18
   (`TestImageCopyResultSubsetAccepted`, `TestImageCopyResultMissingConfigRejected`).
10. **The agent's startup sweep before the first gateway document:** the VM collector and the
    Docker collection keep every image in the cached document's `held_images`. Pinned in
    Task 14 (`TestStartupSweepKeepsCachedHeldImages`, `TestVMGCKeepsHeldImages`).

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

### Interfaces later phases rely on (produced in Phase 2)

- Agent wire types (Task 11):
  - `transfer.ImageCopy{IndexDigest, Platform, ManifestDigest, ConfigDigest, Bytes}` and
    `transfer.CopyJob.Image *ImageCopy`;
  - `wlrt.Document.HeldImages []HeldImage` and `wlrt.Document.ImageNames []string`;
  - `sample.WorkloadCaps.Images *sample.WorkloadImages`,
    `sample.WorkloadContainerStatus.RunningImage`.
- Agent `install.Options{ImagesDir, ImageCheck, OnInstalled}` (Task 12) and the
  `wlrt/images.Store` with `Import`, `DockerImage`, `Collect` (Task 13);
  `Runtime.ImageStatus()` (Task 14); `agent.FeatureWorkloadImages` (Task 16).
- Gateway (Tasks 17 and 18):
  - `portal.AgentFeatureWorkloadImages`, `heldImagesFor`, `catalogImageNames`;
  - `imageRolloutPrincipal`, the `ImageCopyReason*` constants, `queueImageCopy`,
    `imageCopyVerdict`;
  - `imageServerStates` with `WorkloadImageServerState` and the `WorkloadImageState*`
    constants;
  - `Service.SetStorageJobProgressLookup`.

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

---

## Phase 2 tasks: copy and local import (spec §5.6, §5.7, §5.10 predicted refusals)

### Task 10: Spike: Docker load identity in the classic and the containerd image store

**Files:**
- Create: `server-agent/internal/wlrt/images/doc.go` (the package comment only)
- Create: `server-agent/internal/wlrt/images/spike_live_test.go` (skips unless `OP_TEST_DOCKER_ADDR` is set)
- Modify: `server-agent/internal/archtest/arch_test.go` (an entry for `internal/wlrt/images`)
- Modify: `docs/implementation-status.md` (the spike record)

**Interfaces:**
- Consumes: `ocitest.Image(t, "linux/<host arch>")` (Task 2) for a one-layer image; the Engine API at
  `OP_TEST_DOCKER_ADDR` (`unix:///var/run/docker.sock` or `tcp://127.0.0.1:<port>`), API 1.41.
- Produces: a decision record that Task 13 implements. No production code.

- [ ] **Step 1: Write the live tests.** Use plain `net/http` with a dialer for the address.
  - `TestSpikeClassicStoreKeepsConfigDigest`: skip unless `GET /info` has no `DriverStatus` value
    `io.containerd.snapshotter.v1`.
    - Load a docker-archive tar: `manifest.json` =
      `[{"Config":"blobs/sha256/<config hex>","RepoTags":["op-images.invalid/spike:t1"],"Layers":["blobs/sha256/<layer hex>"]}]`
      plus the blobs, the layer as stored (gzip), through `POST /images/load?quiet=1`.
    - Assert a 200, `GET /images/sha256:<config hex>/json` answers 200 with `Id == <config digest>`,
      and `RepoTags` holds the tag.
    - Load again with the layer uncompressed and record whether both forms load.
    - Clean up with `DELETE /images/sha256:<config hex>?force=1`.
  - `TestSpikeContainerdStoreKeepsManifestDigest`: skip unless `DriverStatus` names
    `io.containerd.snapshotter.v1`.
    - Load the OCI layout tar: `oci-layout`, an `index.json` narrowed to the host platform's
      manifest descriptor with the annotation `io.containerd.image.name=op-images.invalid/spike:t1`,
      and the blobs.
    - Assert `GET /images/op-images.invalid/spike:t1/json` answers 200. Record whether its `Id`
      equals the manifest digest or the narrowed index digest. Assert that the inspected config
      digest equals the fixture's.
    - Remove the image afterwards.
- [ ] **Step 2: Run them against the local Docker Desktop.** Command: `cd server-agent &&
  OP_TEST_DOCKER_ADDR=unix:///var/run/docker.sock go test ./internal/wlrt/images/ -run TestSpike -v`.
  Use `$HOME/.docker/run/docker.sock` if that path is absent. Expected: the classic test PASSES
  and the containerd test SKIPS. This machine's Docker Desktop 29 runs overlay2 (the classic
  store).
- [ ] **Step 3: The containerd leg.** Run it only when `docker image inspect docker:29-dind` succeeds
  locally. Do not pull the image: a download needs the user's OK.
  - Start it with `--privileged`, a mounted `/etc/docker/daemon.json` of
    `{"features":{"containerd-snapshotter":true}}`, `-e DOCKER_TLS_CERTDIR=` and
    `-p 127.0.0.1:23750:2375`.
  - Run Step 2 with `OP_TEST_DOCKER_ADDR=tcp://127.0.0.1:23750`, then remove the container.
  - If the image is absent, record the hardware follow-up "containerd-store load identity on a real
    Docker 29 host".
- [ ] **Step 4: Decide by this rule, and write the result into `docs/implementation-status.md`.**
  Record the stores that ran, the ID each store reports, and whether compressed layers load.
  - Classic store: the load fails, or `Id` differs from the config digest → stop and go back to the
    user. Task 11 does not start.
  - Containerd store verified, and the loaded image's identity is neither the manifest digest nor
    the index digest → stop and go back to the user (spec §7: that store would be refused with
    `image.docker_store_unsupported`).
  - Containerd leg not verifiable → proceed and implement both stores per spec §5.6. The live test
    stays for the follow-up.
- [ ] **Step 5: Commit.**
  `git commit -m "test(agent): live spike for Docker image load identity in both image stores"`

### Task 11: Wire types for image copies, held images and image status; `ociimage` platform helpers

**Files:**
- Modify: `server-agent/internal/transfer/document.go` (+ `document_test.go`)
- Modify: `server-agent/internal/sample/sample.go` (+ `sample_test.go`)
- Modify: `server-agent/internal/wlrt/document.go`
- Create: `server-agent/internal/wlrt/images_test.go` (the document tests here; Task 14 adds more)
- Create: `server-agent/internal/ociimage/platform.go`, `server-agent/internal/ociimage/platform_test.go`

**Interfaces:**
- Consumes: Task 1 (`Descriptor`, `PlatformImage`, `Limits`, the error codes) and Task 2 (the
  manifest checks of `ReadArchive`; reuse their function).
- Produces:
  ```go
  // transfer
  const PhaseImporting = "importing"; const PhasePreparing = "preparing"
  type ImageCopy struct {
      IndexDigest    string `json:"index_digest"`
      Platform       string `json:"platform"`        // "linux/amd64" | "linux/arm64"
      ManifestDigest string `json:"manifest_digest"`
      ConfigDigest   string `json:"config_digest"`
      Bytes          int64  `json:"bytes"`           // the platform's manifest + config + layer bytes
  }
  // CopyJob gains: Image *ImageCopy `json:"image,omitempty"` (set exactly for Package.Kind "image")

  // sample
  type WorkloadImages struct {
      Entries  []WorkloadImageEntry   `json:"entries"`
      Verdicts []WorkloadImageVerdict `json:"verdicts"`
      Store    string                 `json:"store,omitempty"` // "classic" | "containerd" | "" (no Docker)
  }
  type WorkloadImageEntry struct {
      Image string `json:"image"`; State string `json:"state"`; Code string `json:"code,omitempty"`
  } // State: present | importing | preparing | missing | failed
  type WorkloadImageVerdict struct{ Name string `json:"name"`; Allowed bool `json:"allowed"` }
  // WorkloadCaps gains Images *WorkloadImages `json:"images,omitempty"`
  // WorkloadContainerStatus gains RunningImage string `json:"running_image,omitempty"`
  //   and SwitchPending bool `json:"switch_pending,omitempty"` (filled by Task 23)
  // InstallCaps gains ImagesDir bool `json:"images_dir,omitempty"`
  const DiskKindWorkloadImages = "workload_images"; const DiskKindDockerRoot = "docker_root"

  // wlrt
  type HeldImage struct{ Image string `json:"image"`; Reason string `json:"reason"` } // "next" | "rollback"
  // Document gains HeldImages []HeldImage `json:"held_images,omitempty"`
  //   and ImageNames []string `json:"image_names,omitempty"`

  // ociimage
  const RegistryHost = "op-images.invalid"
  func ImageRef(name, indexDigest string) string
  func ParseImageRef(ref string) (name, indexDigest string, ok bool) // the gateway's ParseImageReference rules
  func ParseManifestBlobs(raw []byte, lim Limits) (config Descriptor, layers []Descriptor, err error)
  func OpenPlatform(ctx context.Context, src *os.Root, dir, platform string, lim Limits) (PlatformImage, error)
  ```
  `OpenPlatform` re-hashes the index blob named by `dir/index.json`, finds `platform` in it, and
  re-hashes that platform's manifest, config and layers only. Blobs of other platforms may be
  absent.

- [ ] **Step 1: Write the failing tests.**
  - `TestCopyJobImageRoundTrip` (transfer): a `CopyJob` with `Image` marshals to
    `"image":{"index_digest":…,"platform":"linux/arm64",…,"bytes":…}`; one without `Image` has no
    `image` key.
  - `TestWorkloadImagesJSON` (sample): the field names above; `WorkloadCaps` without `Images` has no
    `images` key.
  - `TestDocumentImageFieldsOmittedWhenEmpty` (wlrt `images_test.go`): `parseDocument` of a body
    without the keys gives nil slices, and `marshalDocument` of such a document writes neither
    `held_images` nor `image_names`.
  - `TestParseImageRef`: the table of Task 4's `TestParseImageReference`.
  - `TestParseManifestBlobs`: a valid manifest gives its config and its layers in order; a layer with
    `urls` → `image.foreign_layer`; an unknown layer media type → `image.media_type`.
  - `TestOpenPlatformPartialLayout`:
    - build a two-platform layout with `ReadArchive`, then delete the arm64 manifest, config and
      layers;
    - `OpenPlatform(…, "linux/amd64", …)` succeeds, and `linux/arm64` gives `image.blob_missing`;
    - a flipped byte in the amd64 layer gives `image.digest_mismatch`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/transfer/
  ./internal/sample/ ./internal/ociimage/ ./internal/wlrt/ -run
  'CopyJobImage|WorkloadImagesJSON|DocumentImageFields|ParseImageRef|ParseManifestBlobs|OpenPlatform'`.
  Expected: FAIL (undefined).
- [ ] **Step 3: Implement the types and the three `ociimage` functions.**
- [ ] **Step 4: Run them to see them pass.** Same command. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): wire types for image copies, held images and image status"`

### Task 12: Agent: the copy target for kind `image`

**Files:**
- Modify: `server-agent/internal/config/config.go` (+ `config_test.go`):
  - `WorkloadImageDir` (file `workload_image_dir`, env `OP_AGENT_WORKLOAD_IMAGE_DIR`). It defaults
    to `<dir of RuntimeCachePath>/images` when `WorkloadAllowDocker` or `WorkloadAllowQEMU` is set,
    and stays empty otherwise.
  - `ImagesConfigured() bool`;
  - `WorkloadImageIndexPath()` = `<dir of RuntimeCachePath>/server-agent-images.json`;
  - an entry in `validateDirOverlap` and `validateLedgerPath`;
  - a `DiskDirs` entry `{sample.DiskKindWorkloadImages, WorkloadImageDir}`.
- Modify: `server-agent/internal/install/installer.go`, `lifecycle.go`, `fetch.go`, `finalize.go`,
  `inventory.go`, `delete.go`, `ledger.go` (`LedgerDirs.Images`)
- Modify: `server-agent/main.go`:
  - the ledger opens, and `install.New` runs, when `InstallConfigured() || ImagesConfigured()`;
  - `ledgerDirs` sets `Images`.
- Modify: `server-agent/internal/agent/agent.go`: the Install block condition
  `a.cfg.InstallConfigured()` also accepts `ImagesConfigured()`.
- Create: `server-agent/internal/install/image_test.go`
- Modify: `server-agent/internal/storage/serve_test.go` (`TestServeImagePackageBlob`)

**Interfaces:**
- Consumes: Task 11 (`transfer.ImageCopy`, `ociimage.ParseManifestBlobs`).
- Produces:
  ```go
  // install
  type ImageCheck func(spec transfer.CopyJob) error // nil admits; else *Error{image.not_allowed | image.no_platform | copy.kind_not_configured}
  type OnInstalledFunc func(ctx context.Context, rec Record, img transfer.ImageCopy, phase func(string)) error
  // Options gains: ImagesDir string; ImageCheck ImageCheck; OnInstalled OnInstalledFunc
  const CodeImageNotAllowed = "image.not_allowed"; const CodeImageNoPlatform = "image.no_platform"
  const CodeImageNotDeletable = "install.image_not_deletable"; const CodeImageImportFailed = "image.import_failed"
  func (in *Installer) RemoveImage(jobID string) error // removes the committed image record's files and the record (deleteLocked), under installMu
  ```
- **Rules:**
  - **`newCopyJob`:** an image job needs `spec.Image != nil`, with
    `Package.Platform == spec.Image.Platform` and valid name and version segments.
    - Every file rel is `oci-layout`, `index.json` or `blobs/sha256/<64 hex>`.
    - The files include `oci-layout`, `index.json` and the blobs of `IndexDigest`, `ManifestDigest`
      and `ConfigDigest`.
    - Otherwise `copy.invalid_job`.
  - **Admission**, before any byte moves, in this order:
    1. `ImageCheck`;
    2. `finalPath`: `<ImagesDir>/<name>/<version>`, with `copy.kind_not_configured` when
       `ImagesDir` is empty;
    3. `existingFinal`;
    4. `reserveCopy` with the need `spec.Image.Bytes` plus the small files, and the unpacked
       estimate `2 × spec.Image.Bytes`, so too little space is `install.no_space`.
  - **The pull** takes `oci-layout`, `index.json`, the index blob and the manifest blob first.
    - It parses the manifest with `ParseManifestBlobs`. A config other than
      `spec.Image.ConfigDigest` is `image.manifest_invalid`.
    - Then it pulls the config and every layer. A layer that is not in `Package.Files` is
      `image.blob_missing`. Every other listed file is skipped, and `BytesTotal` becomes the sum of
      the pulled files.
  - **Install:** the pulled files are assembled like a model's (`AssembleStaged`). They are
    installed through `moveLocked` and `commit` as a ledger `Record` of kind `image`, whose `Files`
    are the pulled files. `DedupHardlinks` never applies.
  - **The hand-over:** after the commit, the job sets phase `importing` and calls `OnInstalled`.
    - Nil → the job is done. `Result.Files` lists the pulled files.
    - An error → `RemoveImage(jobID)`, and the job fails with the error's `ErrorCode()` (else
      `image.import_failed`).
  - **A committed image record of this job at admission** (a restart between the commit and the
    end of the hand-over): the worker skips the pull and runs `OnInstalled` again. It never reports
    `done` from the ledger alone.
  - **Inventory and delete:** records of kind `image` are left out of the installed inventory. An
    `InstalledDelete` naming one fails `install.image_not_deletable`.
  - `Caps().ImagesDir` is true when the images root is open.

- [ ] **Step 1: Write the failing tests** in `image_test.go`, with `newFakeSource` and
  `newLifecycle` from `installer_test.go`:
  - `TestImageCopyPullsOnlyThePlatform` (Review Focus 9):
    - the fake source serves a two-platform layout, and the copy asks for `linux/arm64`;
    - the job is `done`, and `Result.Files` is exactly `oci-layout`, `index.json`, the index blob
      and the arm64 manifest, config and layers;
    - the fake recorded no request for an amd64 blob;
    - the files are under `<images>/<name>/<version>/`;
    - `OnInstalled` ran once, with `Record.Kind == "image"` and the `ImageCopy`.
  - `TestImageCopyPreChecks` (table). Each case fails before the fake sees a request, with
    `ErrorCode`:
    - `ImageCheck` answers `image.not_allowed` → `image.not_allowed`;
    - `ImageCheck` answers `image.no_platform` → `image.no_platform`;
    - `ImagesDir` is empty → `copy.kind_not_configured`;
    - `Free` reports less than the need → `install.no_space`.
  - `TestImageCopyConfigMismatch`: the manifest's config differs from `ConfigDigest` →
    `image.manifest_invalid`, and the staging dir is gone.
  - `TestImageCopyHookFailureRemovesInstall`: `OnInstalled` returns an error with code
    `image.import_mismatch` → the job fails with that code, the final dir is gone, and the ledger
    holds no record.
  - `TestImageCopyResumesImportAfterRestart` (Review Focus 8):
    - `OnInstalled` blocks; close the installer;
    - reopen with the same ledger and document → `OnInstalled` runs again;
    - the job reports `done` only after it returns.
  - `TestImageRecordsHiddenFromInventoryAndDelete`: the inventory does not list the record; an
    `InstalledDelete` fails `install.image_not_deletable`; `RemoveImage` removes the files and the
    record.
  - `config_test.go`:
    - `TestWorkloadImageDirDefault`: with `workload_allow_docker` the dir is
      `<dir of runtime cache>/images`; without an opt-in it is empty;
    - an install dir nested in it is refused, naming `workload_image_dir`;
    - `DiskDirs` lists `workload_images`.
  - `TestServeImagePackageBlob` (storage): a grant for `blobs/sha256/<hex>` of an image package
    serves that blob's bytes.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/install/
  -run 'ImageCopy|ImageRecords' && go test ./internal/config/ -run WorkloadImageDir && go test
  ./internal/storage/ -run ServeImagePackage`. Expected: FAIL.
- [ ] **Step 3: Implement the rules above.** Keep each image branch beside the model branch, and
  leave the binary path unchanged.
- [ ] **Step 4: Run the tests to see them pass.** The same commands, then `cd server-agent && go test
  ./internal/install/... ./internal/config/... ./internal/storage/... ./internal/agent/...`.
  Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): workload servers take image copies into a verified local layout"`

### Task 13: `wlrt/images`: the image store and the Docker import

**Files:**
- Create: `server-agent/internal/wlrt/images/store.go`, `docker.go`, `index.go`, `store_test.go`
- Rename: `spike_live_test.go` → `live_test.go`. It now drives `Store.Import` against the real
  client.
- Modify: `server-agent/internal/wlrt/docker/client.go` (+ `client_test.go`)
- Modify: `server-agent/internal/archtest/arch_test.go`: `"internal/wlrt/images":
  {"internal/ociimage", "internal/ocipull", "internal/sample", "internal/transfer",
  "internal/wlrt/docker"}`

**Interfaces:**
- Consumes: Task 11 (`OpenPlatform`, `ImageRef`, `transfer.ImageCopy`, `sample.WorkloadImageEntry`),
  Task 10's decision record (the containerd identity rule).
- Produces:
  ```go
  // docker
  type DaemonInfo struct{ ContainerdStore bool; DockerRootDir string }
  func (c *Client) Info(ctx context.Context) (DaemonInfo, error)                   // GET /info; ContainerdStore iff a DriverStatus value is io.containerd.snapshotter.v1
  func (c *Client) LoadImage(ctx context.Context, tar io.Reader) error              // POST /images/load?quiet=1, streamed; daemon text never surfaces
  type ImageInfo struct{ ID, ConfigDigest string }
  func (c *Client) InspectImage(ctx context.Context, ref string) (ImageInfo, error) // GET /images/{ref}/json; absent → ReasonOf(err) == ReasonNotFound

  // images
  const (StatePresent = "present"; StateImporting = "importing"; StatePreparing = "preparing"
         StateMissing = "missing"; StateFailed = "failed")
  const (CodeImportMismatch = "image.import_mismatch"; CodeImportTimeout = "image.import_timeout"
         CodeImportFailed = "image.import_failed"; CodeStoreUnsupported = "image.docker_store_unsupported"
         CodePrepareFailed = "image.prepare_failed"; CodePrepareTimeout = "image.prepare_timeout")
  type Docker interface {
      Info(ctx context.Context) (docker.DaemonInfo, error)
      LoadImage(ctx context.Context, tar io.Reader) error
      InspectImage(ctx context.Context, ref string) (docker.ImageInfo, error)
      RemoveImage(ctx context.Context, ref string) error
  }
  type VM interface {
      Prepare(ctx context.Context, image, auth string) error
      RemoveImage(ctx context.Context, ref string) error
  }
  type Options struct {
      Docker Docker; VM VM                       // nil = that backend is absent
      Dir string                                 // the images root (install.Options.ImagesDir)
      IndexPath string                           // server-agent-images.json, written 0600 via temp file + rename
      Remove func(jobID string) error            // install.Installer.RemoveImage (bound after install.New)
      LoadTimeout, PrepareTimeout time.Duration  // defaults: 15 min and 6 min
      Now func() time.Time
  }
  type Request struct{ JobID, Name, Version, Path string; Image transfer.ImageCopy }
  type Entry struct {
      Ref, Name, Version, JobID, Platform, ManifestDigest, ConfigDigest string
      Docker *DockerEntry; VMPrepared bool; ImportedAt time.Time
      State, Code string                         // in memory; persisted entries load as present
  }
  type DockerEntry struct{ Store, ImageID string } // Store: "classic" | "containerd"
  func New(o Options) (*Store, error)             // an unreadable index is an empty one, logged
  func (s *Store) Import(ctx context.Context, r Request, phase func(string)) error // idempotent; the error carries ErrorCode()
  func (s *Store) DockerImage(ref string) (imageID string, ok bool)
  func (s *Store) Collect(ctx context.Context, keep []string)
  func (s *Store) Reverify(ctx context.Context)   // at New and before each Status: a Docker entry whose ImageID is gone reads missing
  func (s *Store) Status(refs []string) []sample.WorkloadImageEntry // one per ref, sorted; unknown → missing
  func (s *Store) StoreKind() string              // the last Info's store, "" without Docker
  ```
- **Import:**
  - `OpenPlatform` re-verifies the layout at `r.Path`.
  - **Docker (classic):** the store streams a docker-archive tar through `io.Pipe`, with
    `manifest.json` `[{Config, Layers, RepoTags: ["op-images.invalid/<name>:<version>"]}]` and the
    staged blobs. The identity check is `InspectImage("sha256:<config hex>").ID == ConfigDigest`.
  - **Docker (containerd):** the store streams the layout narrowed to the platform manifest, with
    the annotation `io.containerd.image.name`. The identity check is the rule Task 10 recorded.
  - A failed identity check runs `RemoveImage(<ID>)` and fails `image.import_mismatch`.
  - If Task 10 found that the containerd store loses the digest, a containerd daemon fails
    `image.docker_store_unsupported`.
  - Past `LoadTimeout`, the import fails `image.import_timeout`.
  - **VM:** phase `preparing`, then `VM.Prepare(ctx, ref, "")` bounded by `PrepareTimeout`.
  - Every state change writes one `slog` line with `image`, `version`, `job` and `code`, and no
    path.
- **Collect:** for each entry whose ref is not in `keep` and that is not importing:
  1. `Docker.RemoveImage(ImageID)`, where in use keeps the entry for the next run;
  2. `VM.RemoveImage(ref)`, where `image_in_use` keeps it;
  3. then `Remove(JobID)`, and the entry is dropped.
  Images the store did not import are never touched.

- [ ] **Step 1: Write the failing tests** in `store_test.go`. Use a fake `Docker` and `VM` that
  record calls, and a layout from `ocitest` plus `ReadArchive`:
  - `TestImportClassicStreamsDockerArchive`:
    - the tar `LoadImage` receives has a `manifest.json` with `Config` `blobs/sha256/<config hex>`,
      the layers in manifest order, and `RepoTags` `["op-images.invalid/agent-codex:<version>"]`;
    - `DockerImage(ref)` is the config digest;
    - the index file has mode `0600` and loads again in a fresh `New`.
  - `TestImportContainerdStreamsNarrowedLayout`: `index.json` in the tar has exactly one manifest
    (the platform's) with the annotation, and the entry's `Store` is `containerd`.
  - `TestImportIdentityMismatchRemoves`: the inspected ID differs → `RemoveImage(<that ID>)`, the
    code `image.import_mismatch`, and no entry.
  - `TestImportIsIdempotent`: a second `Import` for an entry whose `InspectImage` succeeds makes no
    `LoadImage` call.
  - `TestImportTimeout`: `LoadImage` blocks, and with `LoadTimeout` 50 ms the code is
    `image.import_timeout`.
  - `TestImportPreparesVMAhead`:
    - with a `VM` fake, the phases run `importing`, then `preparing`, and `Prepare` gets the ref
      once;
    - a `Prepare` error gives `image.prepare_failed`.
  - `TestCollectKeepsHeldAndUsed`:
    - with three entries and two kept, only the third is removed (`RemoveImage`, then
      `Remove(jobID)`);
    - an in-use `RemoveImage` error keeps the entry.
  - `TestReverifyMarksPrunedMissing` (Review Focus 6): `InspectImage` answers not found →
    `Status` reads `missing`, and `DockerImage(ref)` is false.
  - `client_test.go`:
    - `TestInfoDetectsContainerdStore`;
    - `TestLoadImageStreamsBody`;
    - `TestInspectImageNotFound`.
  - `live_test.go`: `TestLiveImportClassic` and `TestLiveImportContainerd`, each skipping unless
    `OP_TEST_DOCKER_ADDR` points at a daemon with that store.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test
  ./internal/wlrt/images/ ./internal/wlrt/docker/ -run
  'Import|Collect|Reverify|Info|LoadImage|InspectImage'`. Expected: FAIL.
- [ ] **Step 3: Implement `store.go`, `docker.go` (the two tar writers), `index.go` and the three
  client methods.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, plus `go test -race
  ./internal/wlrt/images/`, the archtest, and the live test against Docker Desktop
  (`OP_TEST_DOCKER_ADDR=…`). Expected: PASS, and the containerd live test SKIPS unless Task 10 had
  a containerd daemon.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): image store imports delivered images into Docker with an identity check"`

### Task 14: wlrt runtime: the reserved host at start, held images, collection, image status

**Files:**
- Modify: `server-agent/internal/wlrt/runtime.go` (`Options.Images`, `Apply` keeps `HeldImages` and
  `ImageNames`)
- Modify: `server-agent/internal/wlrt/lifecycle.go`:
  - the start pipeline: `createOrPull` for the reserved host;
  - `gcVMImages`: the keep set;
  - the store's collection beside each `gcVMImages` and `maybeRemoveImage` call.
- Modify: `server-agent/internal/wlrt/policy.go` (`ReasonImageNotDelivered = "image_not_delivered"`),
  `status.go` (`RunningImage`)
- Create: `server-agent/internal/wlrt/images.go`
- Test: `server-agent/internal/wlrt/images_test.go`

**Interfaces:**
- Consumes: Task 11 (`HeldImage`, `ociimage.ParseImageRef`), Task 13 (the store's method set).
- Produces:
  ```go
  type ImageStore interface {
      DockerImage(ref string) (imageID string, ok bool)
      Collect(ctx context.Context, keep []string)
      Status(refs []string) []sample.WorkloadImageEntry
      StoreKind() string
  }
  // Options gains Images ImageStore (nil: a reserved-host container entry reads image_not_delivered)
  func (r *Runtime) ImageStatus() *sample.WorkloadImages // nil when Options.Images is nil
  func (r *Runtime) imageKeep() []string                  // current specs + running images + held images, sorted and unique
  ```
- **Rules:**
  - `ImagePermitted` still runs first, on the reference as named (`blockReason`, unchanged).
  - **A container entry whose image host is `op-images.invalid`:**
    - `DockerImage(ref)` found → `cfg.Image = <image ID>`, then `Create`;
    - not found → state `backoff` with reason `image_not_delivered`;
    - `Pull` is never called for that host.
  - **The VM keep set:** `gcVMImages` adds every `HeldImages` image.
  - **Store collection** runs through `goDocker`, one at a time (like `vmGC`). It runs after each
    `apply` and after `forget`, with `imageKeep()`. The runtime applies the cached document before
    the first gateway document, so the startup collection already sees its `held_images`.
  - **Verdicts:** each name in `ImageNames`, plus the names of the refs in the keep set, gets
    `Allowed = ImagePermitted(ociimage.ImageRef(name, "sha256:"+64 zeros), AllowedImages,
    AllowGatewayImages)`. The runtime never reports the allowlist itself.
  - `Status` sets `RunningImage = c.runningImage`.

- [ ] **Step 1: Write the failing tests** in `images_test.go`, with the runtime test fakes of
  `runtime_test.go`:
  - `TestReservedHostNeverPulls`: `Create` answers not found and the store has no entry → `backoff`
    with `image_not_delivered`, and the fake's `Pull` count is 0.
  - `TestReservedHostCreatesByImageID`: the store answers `sha256:cfg` → the `CreateConfig.Image`
    is `sha256:cfg`, and the status has `RunningImage == ref`.
  - `TestReservedHostStillChecksAllowlist`: no allowlist entry → `not_permitted` with
    `image_not_allowed`, before any store lookup.
  - `TestVMGCKeepsHeldImages`: a document with `held_images` `next` and `rollback` that no entry
    uses → the `GCImages` keep list holds both.
  - `TestStartupSweepKeepsCachedHeldImages` (Review Focus 10): the first `Apply` is the cached
    document with held images; after the vm sweep, both `GCImages` and the store's `Collect` keep
    them.
  - `TestImageVerdicts`:
    - with `AllowedImages` `["op-images.invalid/agent-codex"]` and names `[agent-codex, my-tool]`,
      the verdicts are `[{agent-codex true} {my-tool false}]`;
    - with `AllowGatewayImages`, both are true.
  - `TestImageStatusListsUsedAndHeld`: `ImageStatus().Entries` has one entry per spec and held ref.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/wlrt/
  -run 'ReservedHost|VMGCKeepsHeld|StartupSweepKeepsCached|ImageVerdicts|ImageStatus'`. Expected:
  FAIL.
- [ ] **Step 3: Implement the rules above.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, then `go test ./internal/wlrt/...`
  (see the memory note on the stop-race flake before re-running). Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): delivered images start by ID, are never pulled, and are collected"`

### Task 15: VM: the disk source and the rootfs prepared ahead

**Files:**
- Modify: `server-agent/internal/wlrt/vm/source.go` (`diskSource`), `vm/backend.go`
  (`Options.LocalImages`), `vm/errors.go` (`ReasonImageNotDelivered`)
- Modify: `server-agent/internal/ocipull/pull.go` (export `parseConfig` as `ParseConfig`)
- Modify: `server-agent/internal/wlrt/images/store.go` (`LocalImage`)
- Test: `server-agent/internal/wlrt/vm/source_test.go` (new), `images/store_test.go`

**Interfaces:**
- Consumes: Task 13 (the store's entries), the existing `rootfsCache.ensure` and `linkOrCopy`.
- Produces:
  ```go
  // vm
  type LocalImages interface {
      // LocalImage returns the platform image of a storage-delivered ref (Digest = the index digest)
      // and, by layer digest, the absolute path of each verified layer blob.
      LocalImage(ref string) (img ocipull.Image, layers map[string]string, ok bool)
  }
  // Options gains LocalImages LocalImages
  const ReasonImageNotDelivered = "image_not_delivered"
  // images
  func (s *Store) LocalImage(ref string) (ocipull.Image, map[string]string, bool)
  ```
- **The `diskSource`:**
  - It wraps `ociSource`. For the host `op-images.invalid`, `Resolve` asks `LocalImage`. Missing
    → `&Error{Reason: ReasonImageNotDelivered}`, and no registry request is made.
  - Found: each layer is linked into `Puller.BlobPath(digest)` (hard link, or a copy across file
    systems), then `cache.ensure` runs as for a pull.
  - `Lookup` is `ociSource.Lookup`. Every other host goes to `ociSource` unchanged.
  - `Prepare(ctx, ref, "")` (the store's "prepared ahead") thus goes through the disk source.

- [ ] **Step 1: Write the failing tests.**
  - `TestDiskSourceResolvesLocalImage`:
    - a fake `LocalImages` with one layer file, and the preparation fakes of `rootfs_test.go`;
    - the layer is present at the puller's `BlobPath`;
    - `Rootfs.Digest` is the index digest.
  - `TestDiskSourceMissingIsNotDelivered`: the reason is `image_not_delivered`, and the puller's
    HTTP transport fails the test if it is called.
  - `TestDiskSourceRegistryRefsUnchanged`: a registry ref still goes through the puller.
  - `TestStoreLocalImage` (images): it gives the config and layers from the layout, and a
    `layers` map with paths under the images root.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/wlrt/vm/
  ./internal/wlrt/images/ -run 'DiskSource|StoreLocalImage'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, plus `go test ./internal/wlrt/vm/...
  ./internal/ocipull/...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): VMs start delivered images from a local disk source, prepared ahead"`

### Task 16: Agent wiring, the `workload_images` feature and the sample

**Files:**
- Modify: `server-agent/main.go`, `server-agent/workload_wiring.go` (+ `workload_wiring_test.go`)
- Modify: `server-agent/internal/agent/features.go` (+ `features_test.go`), `internal/agent/agent.go`
  (the sample merge and the Version changelog line, which stays `0.43.0`)
- Test: `server-agent/internal/agent/agent_workload_test.go`

**Interfaces:**
- Consumes: Tasks 12–15.
- Produces:
  ```go
  const FeatureWorkloadImages = "workload_images" // {Name: FeatureWorkloadImages, Since: sinceStorageImages}, declared unconditionally
  func imageCheck(cfg config.Config, hostPlatform string) install.ImageCheck // workload_wiring.go
  ```
- **The wiring** (main.go, in this order):
  1. `images.New(Options{Docker: <the docker client when usable>, VM: <the vm backend when built>,
     Dir: cfg.WorkloadImageDir, IndexPath: cfg.WorkloadImageIndexPath(), Remove: <bound later>})`;
  2. `install.Options{ImagesDir: cfg.WorkloadImageDir, ImageCheck: imageCheck(cfg, …), OnInstalled:
     <an adapter to store.Import>}`;
  3. bind `Remove` to `inst.RemoveImage`;
  4. set `wlrt.Options.Images = store` and `vm.Options.LocalImages = store`.
- **`imageCheck`:**
  - `ImagePermitted(ImageRef(name, IndexDigest), …)` refused → `image.not_allowed`;
  - `spec.Image.Platform` is not the host's (`linux/amd64` or `linux/arm64`) →
    `image.no_platform`;
  - neither `workload_allow_docker` nor `workload_allow_qemu` is set → `copy.kind_not_configured`.
- **The sample:**
  - the workload block gets `Images` through an optional interface on `a.workloadRuntime`
    (`ImageStatus()`), like `workloadHostCPU`;
  - the disk telemetry adds Docker's data root as `docker_root` when `Info` gave a readable
    `DockerRootDir`.
- **The startup reconcile** (after step 3 of the wiring): every ledger record of kind `image`
  whose job ID no store entry holds, and whose job is not in the current document, is removed
  through `inst.RemoveImage`. This is the record a restart between commit and hand-over leaves
  behind once the gateway drops the job. It runs on the startup goroutine, never on one that
  `BinariesInUse` waits on.
- **Re-verification:** the sample wiring calls `store.Reverify(ctx)`, bounded by the sample
  interval, before `ImageStatus()`, so an image pruned by hand reads `missing` in the next sample
  (Review Focus 6). Add `TestSampleReverifiesImages`.
- **The shared space tracker** in `main.go` also covers the image root, so storage, install and
  image copies reserve from one tracker.
- **The VM adapter** maps the VM backend's `not_found` on `RemoveImage` to nil, so a VM image that
  was never prepared does not block collection.

- [ ] **Step 1: Write the failing tests.**
  - `TestFeatureRegistry` passes with the new entry (Since `0.43.0`, Version unchanged).
  - `TestImageCheck` (table): the three refusals above, and an allowed `linux/<host>` image → nil.
  - `TestWorkloadRuntimeOptionsWiresImageStore`: with `workload_allow_docker`, `Options.Images` is
    non-nil.
  - `TestSampleCarriesWorkloadImages`: a fake runtime with `ImageStatus` → `s.Workload.Images` is
    set; a runtime without it leaves no `images` key.
  - `TestStartupReconcileRemovesOrphanImageRecords`: a ledger image record whose job no store entry
    holds and that is absent from the document is removed at startup; one the document still
    names is kept.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test . ./internal/agent/
  -run 'FeatureRegistry|ImageCheck|WiresImageStore|SampleCarriesWorkloadImages'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** Command: `cd server-agent && go test ./... && go test
  ./internal/archtest/...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): workload_images feature wires the image store into copies and starts"`

### Task 17: Gateway: wire types, sample parsing and `held_images`

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_document.go`:
  - `AgentCopyJobDTO.Image`;
  - `ValidTransferPhase` accepts `importing` and `preparing`;
  - `InstallCaps.ImagesDir`.
- Modify: `gateway/backend/internal/portal/service_storage_copies.go` (`copyPastPull` accepts
  `importing` and `preparing`)
- Modify: `gateway/backend/internal/portal/service_workload_servers.go` (`ParseWorkloadCaps` reads
  `images` and `running_image`)
- Modify: `gateway/backend/internal/gateway/agent_ingest.go` (`diskDirKinds` adds `workload_images` and
  `docker_root`)
- Modify: `gateway/backend/internal/portal/service_workload_document.go` (`held_images` and
  `image_names`)
- Create: `gateway/backend/internal/portal/service_workload_image_rollout.go` (`heldImagesFor`; Task 18
  adds the rollout)
- Test: `service_workload_document_test.go`, `service_workload_servers_test.go`,
  `gateway/backend/internal/gateway/agent_ingest_test.go`

**Interfaces:**
- Consumes: Task 4 (`ParseImageReference`), Task 6 (the latest rule of `WorkloadImages`), the agent
  JSON of Task 11.
- Produces:
  ```go
  const AgentFeatureWorkloadImages = "workload_images"
  type AgentImageCopyDTO struct{ IndexDigest, Platform, ManifestDigest, ConfigDigest string; Bytes int64 } // the agent's JSON
  type AgentHeldImageDTO struct{ Image string `json:"image"`; Reason string `json:"reason"` }
  const HeldReasonNext = "next"; const HeldReasonRollback = "rollback"
  // AgentWorkloadDocumentDTO gains HeldImages []AgentHeldImageDTO `json:"held_images,omitempty"`
  //   and ImageNames []string `json:"image_names,omitempty"`
  type WorkloadImageReport struct{ Entries []WorkloadImageEntry; Verdicts map[string]bool; Store string }
  type WorkloadImageEntry struct{ Image, State, Code string }
  // WorkloadCaps gains Images *WorkloadImageReport `json:"-"`; WorkloadContainerStatus gains RunningImage string
  func (s *Service) heldImagesFor(ctx context.Context, serverID string) ([]AgentHeldImageDTO, error) // sorted by image, then reason
  func (s *Service) catalogImageNames(ctx context.Context) ([]string, error)                           // every catalogued image name, sorted, at most 64
  ```
- **The document:** only an agent declaring `workload_images` gets `held_images` and
  `image_names`. Neither enters any `spec_hash`.
- **Phase 2 rule of `heldImagesFor`:** for each image name that a definition on the server pins
  through `ParseImageReference`, `next` is the latest catalogued version when it is newer than
  that definition's version. Task 22 adds switch targets and rollback versions.
  - **Every image copy the gateway has sent to the server** and not yet given up on is also held
    as `next`: an image copy job of that server that is queued or running, whose target
    version is not the pinned version of a definition on that server. A `done` copy is held only
    when it is, per image name, the single newest-ranked done copy (the retention ranking of
    Task 6; a version no longer catalogued is not held) and it ranks newer than every version of
    that name a definition on the server pins. `failed` and `cancelled` copies are never held.
    This bounds the holds, so the agent collects superseded deliveries and storage retention
    is not blocked once Task 22 skips held versions. The agent collects every
    store entry the document does not name (Task 14). Without this rule, a freshly delivered image
    would be removed before anything uses it, for example a rollout of a version that no
    definition pins yet, or a Phase 4 pre-copy.
- **Parsing the sample** drops an invalid entry on its own, as the containers do:
  - at most 256 entries;
  - `image` must parse with `ParseImageReference`;
  - `state` must be in the agent's set;
  - verdict names must pass `ValidImageName`.

- [ ] **Step 1: Write the failing tests.**
  - `TestWorkloadDocumentImageKeysOnlyForFeature`:
    - for an agent without `workload_images`, the marshalled document equals the one derived with
      the image code disabled, byte for byte, with no `held_images` and no `image_names` key;
    - with the feature, both keys are present;
    - every entry's `spec_hash` is equal in both.
  - `TestHeldImagesNextIsLatestNewerThanPin`: a definition on v1 with v2 latest → `[{ref v2, next}]`;
    a definition on v2 → none.
  - `TestHeldImagesCoverInFlightAndDeliveredCopies`: a done image copy of v3 to the server, which
    no definition pins, → `{ref v3, next}` is held; a failed copy of v4 → not held.
  - `TestParseWorkloadCapsImages`: valid entries and verdicts are kept; an invalid ref, an unknown
    state and a bad verdict name are dropped, each alone.
  - `TestValidTransferPhaseImage`: `importing` and `preparing` are valid.
  - `TestKnownDiskDirsWorkloadImages` (gateway): `workload_images` and `docker_root` are kept.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run 'WorkloadDocumentImageKeys|HeldImagesNext|ParseWorkloadCapsImages|ValidTransferPhaseImage'
  && go test ./internal/gateway/ -run KnownDiskDirsWorkloadImages`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same commands, then `cd gateway/backend && go test
  ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): held images in the workload document and image status from the sample"`

### Task 18: Gateway: rollout to workload servers, per-server states, the matrix

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_image_rollout.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/portal/service_storage_copies.go`:
  - `copyLinks` gains `imagePlatform` and `reason`;
  - `insertCopyJob` and `copyEntry` carry the image;
  - `copyResultMismatch` gets an image branch;
  - `CreateCopyJobs` refuses kind `image`.
- Modify: `gateway/backend/internal/portal/service_storage_document.go` (`StorageJobSnapshot.Image`)
- Modify: `gateway/backend/internal/portal/service_workload_images.go` (Task 6: the matrix in the
  detail DTO)
- Modify: `gateway/backend/internal/portal/api.go`, then regenerate `api_tracing_gen.go`
- Modify: `gateway/backend/internal/gateway/portal_workload_images_endpoints.go` (+ its test)
- Modify: `gateway/backend/internal/gateway/server.go` (wire the progress lookup)

**Interfaces:**
- Consumes: Task 17, `authorizeWorkloadServer`, `copyNetworkPath`, `newestDiskFree`,
  `storageTargetStatus`, `releaseCopyJobs`, `StorageJobsByTargetKind`.
- Produces:
  ```go
  var imageRolloutPrincipal = auth.Token{UserID: "system:image-rollout", Scopes: []string{"system"}} // automatic steps only; never from a request
  const (ImageCopyReasonRollout = "rollout"; ImageCopyReasonSwitch = "switch"
         ImageCopyReasonPreCopy = "pre_copy"; ImageCopyReasonSelfHeal = "self_heal")
  // StorageJobSnapshot gains Image *AgentImageCopyDTO `json:"image,omitempty"`
  func (s *Service) queueImageCopy(ctx context.Context, principal auth.Token, name, indexDigest, serverID, reason string) (jobID, code string, err error)
  func (s *Service) imageCopyVerdict(ctx context.Context, name, indexDigest string, dst routing.AIServer) (code, remedy string, err error)
  type ImageRolloutRequest struct{ ServerIDs []string `json:"server_ids"` } // 1..32
  type ImageRolloutTargetDTO struct {
      ServerID string `json:"server_id"`; ServerName string `json:"server_name"`; Platform string `json:"platform"`
      Bytes int64 `json:"bytes"`; Eligible bool `json:"eligible"`; Reason string `json:"reason,omitempty"`
      Remedy string `json:"remedy,omitempty"`; JobID string `json:"job_id,omitempty"`
  }
  func (s *Service) WorkloadImageRollout(ctx context.Context, principal auth.Token, name, version string, req ImageRolloutRequest, confirm bool) ([]ImageRolloutTargetDTO, error)
  const (WorkloadImageStateQueued = "queued"; WorkloadImageStateCopying = "copying"; WorkloadImageStateVerifying = "verifying"
         WorkloadImageStateImporting = "importing"; WorkloadImageStatePreparing = "preparing"
         WorkloadImageStateReady = "ready"; WorkloadImageStateFailed = "failed")
  type imageServerKey struct{ IndexDigest, ServerID string }
  type WorkloadImageServerState struct{ State, Code, JobID string; BytesDone, BytesTotal int64; Since time.Time }
  func (s *Service) imageServerStates(ctx context.Context) (map[imageServerKey]WorkloadImageServerState, error)
  func (s *Service) SetStorageJobProgressLookup(fn func(jobID string) (StorageJobProgressDTO, bool)) // wired to storageProgress.Get
  // WorkloadImageVersionDTO gains Servers []WorkloadImageServerDTO `json:"servers"`:
  //   {server_id, server_name, state, code, job_id, bytes_done, bytes_total, since}
  ```
- **The verdict order** (`imageCopyVerdict`; the first that applies wins):
  1. agent offline → `image.server_offline`;
  2. no `workload_images` → `copy.agent_too_old`;
  3. not `InstallCaps.ImagesDir` → `copy.kind_not_configured`;
  4. the host platform (`linux-x86_64` → `linux/amd64`, `linux-aarch64` → `linux/arm64`) is not in
     the meta → `image.no_platform`;
  5. the verdict is `false` → `image.not_allowed`, with the remedy
     `add op-images.invalid/<name> to workload_docker_allowed_images` (an unknown verdict is no
     refusal);
  6. the known free space of `workload_images` is below 3 × the platform's bytes → `install.no_space`;
  7. no ready source with a network path → `image.no_source`;
  8. the state is ready → `copy.already_present`; an active copy → `copy.already_running`.
- **The rest of the rules:**
  - **Rollout gate:** the target check is `authorizeWorkloadServer`, never `authorizeServer`. The
    source is the first ready package of `(name, digest)`, by server id, on a storage server the
    caller may read (`authorizeStorageCatalog`) and with a network path.
  - **`queueImageCopy`:**
    - the snapshot is `copySnapshot(pkg)` plus `Image`, the platform row of the meta;
    - `Reason = reason`;
    - `BytesTotal` is the platform bytes plus `oci-layout`, `index.json` and the index blob;
    - `InitiatedBy = principal.UserID`;
    - then the job is released.
  - **`copyResultMismatch` for an image:**
    - every result file is a snapshot file with an equal size and sha256;
    - `oci-layout`, `index.json`, the index blob and the platform's manifest and config blobs are
      present;
    - the count of the other blobs is at least 1 and at most the platform's `Layers` (a repeated layer is pulled once), and no reported blob is another platform's manifest or config;
    - otherwise the existing copy mismatch code.
  - **The states:**
    - the newest copy job per `(digest, target)` maps as follows: queued → `queued`; the agent
      phases `transferring` → `copying`, `verifying` → `verifying`, `importing` → `importing`,
      `preparing` → `preparing`; failed → `failed` with the job's code;
    - a done job plus the agent reporting `present` → `ready`;
    - the matrix lists only the workload servers the caller has the workload right on.
  - `CreateCopyJobs` for a package of kind `image` → `ErrStorageCopyInvalid` ("images are rolled out
    from the Workload images view").

- [ ] **Step 1: Write the failing tests.**
  - `TestImageRolloutPreviewPredictsRefusals` (table): one case per verdict above, each with its
    code. The `image.not_allowed` case has the remedy with `op-images.invalid/agent-codex`.
  - `TestImageRolloutConfirmQueuesCopy`:
    - the job is a copy onto the target, with `InitiatedBy` the caller;
    - `snapshot.Image.Platform` is `linux/arm64` for an arm64 target;
    - `BytesTotal` is that platform's bytes plus the three small files;
    - the target's transfer document carries `image` on the copy entry.
  - `TestImageRolloutNeedsWorkloadRightNotAI`: a workload-only server the caller manages is
    eligible; an unmanaged one is `server.not_found`.
  - `TestStorageCatalogCopyRefusesImage`.
  - `TestImageCopyResultSubsetAccepted` and `TestImageCopyResultMissingConfigRejected` (Review
    Focus 9).
  - `TestImageServerStates`: each phase maps as above; done plus `present` → `ready`; failed →
    `failed` with its code; the detail DTO carries the matrix.
  - Endpoint tests:
    - `POST /api/portal/workload-images/agent-codex/versions/<v>/rollouts` → 200 with the preview;
    - the same with `?confirm=1` → the job ids;
    - an unknown version → 404 `workload_image.not_found`;
    - 33 server ids → 400.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run 'ImageRollout|StorageCatalogCopyRefusesImage|ImageCopyResult|ImageServerStates' && go test
  ./internal/gateway/ -run WorkloadImages`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then run `cd gateway/backend && go generate ./internal/tracing/...`.
- [ ] **Step 4: Run the tests to see them pass.** The same commands, then `cd gateway/backend && go test
  ./...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): roll out images to workload servers with predicted refusals"`

### Task 19: Portal: the Roll out dialog and the matrix

**Files:**
- Modify: `gateway/frontend/src/api/workloadImages.ts` (the rollout call and the server state types)
- Create: `gateway/frontend/src/components/WorkloadImageRolloutDialog.tsx` + `.test.tsx`
- Modify: `gateway/frontend/src/components/WorkloadImagesView.tsx` (+ test): the matrix, and a
  "Roll out" button per version
- Modify: `gateway/frontend/src/components/StorageJobsSection.tsx`: it highlights the row whose id is
  the `job` query parameter.
- Modify: `gateway/frontend/src/i18n.ts`, `gateway/frontend/src/components/shared/format.ts` (the new
  codes)

**Interfaces:**
- Consumes: Task 18's endpoint and DTOs.
- Produces:
  - `rolloutWorkloadImage(name, version, serverIds, confirm): Promise<ImageRolloutTarget[]>`.
  - **The dialog:** the workload servers to choose from, then the preview table (server, platform,
    size, verdict with its remedy, a copy button for the allowlist entry), then "Roll out".
  - **The matrix:** versions × servers. A cell shows the state, its code text and the bytes. A cell
    with a job links to `/storage-servers?server=<source id>&job=<job id>`.

- [ ] **Step 1: Write the failing tests.**
  - `WorkloadImageRolloutDialog.test.tsx`:
    - "previews targets with refusals and remedies";
    - "copies the allowlist entry";
    - "confirms and lists the queued jobs".
  - `WorkloadImagesView.test.tsx`:
    - "shows the matrix with a state per version and server";
    - "links a cell to its storage job".
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/frontend && npx vitest run
  src/components/WorkloadImageRolloutDialog.test.tsx src/components/WorkloadImagesView.test.tsx`.
  Expected: FAIL.
- [ ] **Step 3: Implement.** Every new string goes into German and English.
- [ ] **Step 4: Run the tests to see them pass.** Commands: the same, then `cd gateway/frontend && npm
  test && npm run build && npm run lint && npm run format:check`. Expected: PASS.
- [ ] **Step 5: Commit.** `git commit -m "feat(portal): roll out workload images and show the matrix"`

### Task 20: Phase 2 docs and checkpoint

**Files:**
- Modify: `docs/architecture/cross-cutting/workload-images.md`: the copy and the local import, the
  image store, the reserved host at start, `held_images`, the states, and the codes
  (`image.not_allowed`, `image.no_platform`, `image.import_mismatch`, `image.import_timeout`,
  `image.prepare_*`, `image_not_delivered`, `install.image_not_deletable`, `image.no_source`,
  `image.server_offline`).
- Modify: `docs/architecture/09-architecture-decisions.md`:
  - **ADR-199:** "Images reach workload servers as storage copies with a local import, never by a
    pull of the reserved host". Its rejected option: the mirror serving the catalog as a registry.
- Modify: `docs/architecture/cross-cutting/workload-containers.md`:
  - §3.2: the reserved host is never pulled;
  - §14.3: the VM collector keeps the `held_images`.
- Modify: `docs/architecture/reference/config-env.md` (`workload_image_dir`) and the agent features
  list (`workload_images`, 0.43.0)
- Modify: `docs/architecture/reference/api-surface.md`, `openapi.yaml` (the rollouts route)

- [ ] **Step 1: Write the docs.** Then run `make lint-docs`. Expected: PASS.
- [ ] **Step 2: Run the checks:**
  - `make lint`;
  - `make test-go`;
  - the frontend suite;
  - the archtest;
  - the Postgres store leg.
  Expected: all green. Spot-check `TestAllowlistFrozen` yourself.
- [ ] **Step 3: Update `docs/implementation-status.md`.** Phase 2 is done, with the hardware
  follow-ups: the containerd store if Task 10 could not run it, a real KVM host, and Docker 20.10.
  Then commit: `git commit -m "docs: workload image rollout chapter and ADR-199"`

## Phase 3 tasks: switching (spec §5.5 "Moving onto the catalog", §5.8)

### Task 21: Store: `workload_image_switches` and `image_auto_update` (migrations 173, 174)

**Files:**
- Create: `gateway/backend/internal/routing/workload_image_switches.go` (the types and the store
  interface, embedded in `routing.Store`)
- Create: `gateway/backend/internal/routing/memory_store_workload_image_switches.go`
- Create: `gateway/backend/internal/store/sqlite_workload_image_switches.go`
- Modify: `gateway/backend/internal/store/migrate.go`:
  - `{version: 173, name: "workload_image_switches", up: migration173Up}`;
  - `{version: 174, name: "workload_containers_image_auto_update", up: migration174Up}`.
- Modify: `gateway/backend/internal/routing/workload_containers.go`
  (`WorkloadContainer.ImageAutoUpdate bool`), `internal/store/sqlite_workload_containers.go`,
  `internal/routing/memory_store_workload_containers.go`
- Create: `gateway/backend/internal/store/workload_image_switches_conformance_test.go`,
  `migration173_workload_image_switches_test.go`, `migration174_workload_containers_image_auto_update_test.go`
- Modify: `gateway/backend/internal/store/schema_column_coverage_test.go`
  (`TestWorkloadDockerSchemaColumnsAllCovered` gains the new column and the new table)
- Regenerate: `cd gateway/backend && go generate ./internal/tracing/...`

**Interfaces:**
- Produces:
  ```go
  type WorkloadImageSwitch struct {
      ID, ContainerID, ServerID, ImageName, FromImage, ToImage string
      Mode, State, InitiatedBy, ErrorCode                      string
      CreatedAt, UpdatedAt                                     time.Time
      AppliedAt                                                *time.Time
  }
  const (WorkloadImageSwitchManual = "manual"; WorkloadImageSwitchAuto = "auto"
         WorkloadImageSwitchRollback = "rollback"; WorkloadImageSwitchMove = "move")
  const (WorkloadImageSwitchQueued = "queued"; WorkloadImageSwitchWaitingIdle = "waiting_idle"
         WorkloadImageSwitchApplied = "applied"; WorkloadImageSwitchFailed = "failed"
         WorkloadImageSwitchRolledBack = "rolled_back"; WorkloadImageSwitchSuperseded = "superseded"
         WorkloadImageSwitchCancelled = "cancelled")
  var ErrWorkloadImageSwitchNotFound = errors.New("workload image switch not found")
  type WorkloadImageSwitchStore interface {
      CreateWorkloadImageSwitch(ctx context.Context, sw WorkloadImageSwitch) error
      UpdateWorkloadImageSwitch(ctx context.Context, sw WorkloadImageSwitch) error                  // ErrWorkloadImageSwitchNotFound
      WorkloadImageSwitch(ctx context.Context, id string) (WorkloadImageSwitch, error)
      WorkloadImageSwitchesByContainer(ctx context.Context, containerID string) ([]WorkloadImageSwitch, error) // newest first
      OpenWorkloadImageSwitches(ctx context.Context) ([]WorkloadImageSwitch, error)                 // queued|waiting_idle, oldest first
  }
  ```
  - **Migration 173:** the table `workload_image_switches`:
    - the columns: `id` (text primary key), `container_id`, `server_id`, `image_name`, `from_image`,
      `to_image`, `mode`, `state`, `initiated_by`, `error_code` (all text not null default `''`),
      `created_at`, `updated_at`, and `applied_at` (nullable), with the dialect's time type;
    - the index `(container_id, created_at)`;
    - no foreign key: a deleted definition keeps its history; the delete cancels its open switches
      (Task 22).
  - **Migration 174:** `addColumnIfMissing(…, "workload_containers", "image_auto_update boolean not
    null default false")`.

- [ ] **Step 1: Write the failing tests.**
  - `TestMigration173CreatesWorkloadImageSwitches` and `TestMigration174AddsImageAutoUpdate`
    (modelled on the migration 172 test): the table and column exist, and a pre-existing container
    reads `false`.
  - `TestConformanceWorkloadImageSwitches` (through `forEachRoutingStore`):
    - create, update, get;
    - `ByContainer` is newest first;
    - `Open` lists only queued and waiting_idle, oldest first;
    - updating an unknown id gives `ErrWorkloadImageSwitchNotFound`.
  - `TestConformanceWorkloadContainerImageAutoUpdate`: it round-trips through create, update and
    `WorkloadContainersByServer`.
  - The schema column coverage test names the new column and table.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/store/
  -run 'Migration17[34]|WorkloadImageSwitches|ImageAutoUpdate|SchemaColumnsAllCovered'`. Expected:
  FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same command, plus the Postgres leg with the DSN
  as CI provisions it. Expected: PASS, with no SKIP.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(store): workload image switches and image auto-update (migrations 173, 174)"`

### Task 22: Gateway: switch preview and apply, queued switches, rollback, hints, picker, move

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_image_switches.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/portal/service_workload_image_rollout.go`: `heldImagesFor` adds
  the switch targets and rollback versions.
- Modify: `gateway/backend/internal/portal/service_workload_images.go` (`retainWorkloadImages` also
  keeps every held image; `WorkloadImageChoices`)
- Modify: `gateway/backend/internal/portal/service_workload_containers.go`:
  - `WorkloadContainerRequest.ImageAutoUpdate *bool`;
  - `WorkloadContainerDTO.ImageAutoUpdate`, `.ImageUpdate` and `.ImageMove`;
  - create and update run the first copy;
  - the delete cancels the definition's open switches.
- Modify: `gateway/backend/internal/portal/service_agent_templates.go` (`AgentTemplateInput.ImageAutoUpdate
  *bool`, the DTO fields, and the defaults on create)
- Modify: `gateway/backend/internal/portal/api.go` (+ regenerate), `internal/gateway/portal_workload_images_endpoints.go`
  (+ test)

**Interfaces:**
- Consumes: Task 21, Task 18 (`queueImageCopy`, `imageServerStates`), `dropIfChanged`,
  `workloadDocumentChanged`, `authorizeContainer`, `authorizeAgentTemplate`.
- Produces:
  ```go
  type ImageSwitchRequest struct{ DefinitionIDs []string `json:"definition_ids"`; Name string `json:"name"`; ToVersion string `json:"to_version"` } // 1..64 ids; an empty ToVersion means latest
  type ImageSwitchPreviewDTO struct {
      DefinitionID, DefinitionName, ServerID, ServerName string
      FromImage, FromVersion, ToImage, ToVersion         string
      ReadyOnServer bool; WaitReason string; LiveSessions, LiveInstances int; Refusal string
  } // snake_case JSON
  type WorkloadImageSwitchDTO struct{ routing.WorkloadImageSwitch fields, snake_case; FromVersion, ToVersion string }
  func (s *Service) PreviewWorkloadImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) ([]ImageSwitchPreviewDTO, error)
  func (s *Service) ApplyWorkloadImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) ([]WorkloadImageSwitchDTO, error)
  func (s *Service) RollbackWorkloadImageSwitch(ctx context.Context, principal auth.Token, switchID string) (WorkloadImageSwitchDTO, error)
  func (s *Service) ForceWorkloadImageSwitch(ctx context.Context, principal auth.Token, switchID string) (WorkloadImageSwitchDTO, error) // "switch now"
  func (s *Service) WorkloadImageChoices(ctx context.Context, principal auth.Token) ([]WorkloadImageChoiceDTO, error) // {name, versions:[{version, reference, built_at, latest}]}; gateway:use + workload module, no storage right
  func (s *Service) authorizeImageDefinition(ctx context.Context, principal auth.Token, containerID string) (routing.WorkloadContainer, error) // agent → template management; else the workload right
  func (s *Service) applyImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error // rewrites c.Image: the store update, dropIfChanged, the push
  func (s *Service) ApplyQueuedImageSwitches(ctx context.Context, now time.Time) error          // applies manual, rollback and move switches whose target became ready
  type WorkloadImageHintDTO struct{ Name, CurrentVersion, LatestVersion, LatestReference string; ReadyOnServer bool }
  type WorkloadImageMoveDTO struct{ Name, LatestVersion, LatestReference string }
  func imageMoveCandidate(image string, names []string) (string, bool) // the last path component, with an optional "op-" prefix dropped, equals a name
  // routes: GET /api/portal/workload-images/choices; POST …/switches (preview; ?confirm=1 applies);
  //   POST …/switches/{id}/rollback; POST …/switches/{id}/force
  ```
- **Switch rules:**
  - **The preview** (spec §5.8):
    - live sessions come from `ActiveAgentSessions` for an agent template's definition, live
      instances from the container status;
    - `Refusal` is `image.no_platform` or `image.not_allowed` from `imageCopyVerdict`;
    - `WaitReason` is `image.not_ready_on_server` when the target is not ready.
  - **The apply:**
    - it records a `manual` switch (a `move` when the from-image is not catalogued), initiated by
      the caller;
    - target ready → `applyImageSwitch` at once, state `applied`, `AppliedAt` set;
    - otherwise state `queued`, and `queueImageCopy(imageRolloutPrincipal, …, reason "switch")`.
      It never applies early.
  - **Earlier switches:** an open switch of the same definition becomes `superseded`.
  - **Rollback:** only on the definition's latest applied switch. It records a `rollback` switch
    from `ToImage` to `FromImage` and applies it at once, with no copy. A registry `FromImage` is
    rewritten as is.
  - **Force:** on a `waiting_idle` switch, `applyImageSwitch` now (this ends live work, as the
    preview said).
  - **The editors:** a create or update whose image is a catalog ref that is not ready on the server
    queues the copy (reason `switch`).
    - On create, the definition is stored with that image.
    - On update, a changed catalog ref that is not ready keeps the stored image and records a
      `queued` `manual` switch.
- **`heldImagesFor` now also holds:**
  - `next`: the `ToImage` of every open switch on the server;
  - `rollback`: the `FromImage` of each definition's latest applied switch, when it parses as a
    catalog ref.
- **Retention (Task 6)** also skips every version that `heldImagesFor` of any server names.
- **`image_auto_update`:**
  - absent on create → true for an agent template whose image is a catalog ref, else false;
  - absent on update → kept.
  - `CreateAgentTemplate` with an empty image takes the latest `agent-codex` reference when the
    catalog has one.
- **Hints:** `ImageUpdate` is set when the definition's catalogued version is older than latest;
  `ImageMove` is set when `imageMoveCandidate` matches a non-catalogued image.

- [ ] **Step 1: Write the failing tests** in `service_workload_image_switches_test.go`:
  - `TestImageSwitchPreview`: the from and to versions, `ready_on_server`, one live session on an
    agent definition, and the `image.not_allowed` refusal.
  - `TestImageSwitchAppliesWhenReady`: the container's image is rewritten, the push hook fired, and
    `dropIfChanged` ended the sessions of an agent definition.
  - `TestImageSwitchQueuedUntilReady`:
    - the target is not ready → state `queued`, a copy job with reason `switch`, and the image is
      unchanged;
    - the copy is marked done and the agent reports `present` → `ApplyQueuedImageSwitches` applies
      it.
  - `TestImageSwitchRollback`: it goes back to `FromImage` at once; rolling back a non-latest
    switch is refused.
  - `TestImageSwitchSupersedes`.
  - `TestHeldImagesFromSwitches`: `next` holds the open target, `rollback` the previous version; a
    registry from-image is not held.
  - `TestRetentionKeepsHeldImages` (extends `TestRetainWorkloadImages`): the oldest version is a
    rollback target, so it is kept.
  - `TestImageAutoUpdateDefaults`:
    - a new agent template from the catalog → true;
    - a registry image → false;
    - a generic or MCP definition → false;
    - an update without the field keeps it.
  - `TestNewAgentTemplateDefaultsToLatestAgentCodex`.
  - `TestImageMoveCandidate` (table): `ghcr.io/x/op-agent-codex@sha256:…` and
    `reg/agent-codex@sha256:…` → `agent-codex`; `reg/other@…` → none.
  - `TestImageChoicesNeedNoStorageRight`.
  - Rights: a caller without the workload right on the server (generic) or without template
    management (agent) gets `ErrContainerNotFound` from preview and apply.
  - Endpoint tests for the four routes, including 404 `workload_image.switch_not_found`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run 'ImageSwitch|HeldImagesFromSwitches|RetentionKeepsHeld|ImageAutoUpdateDefaults|NewAgentTemplateDefaults|ImageMoveCandidate|ImageChoices'
  && go test ./internal/gateway/ -run WorkloadImageSwitch`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same commands, then `cd gateway/backend && go test
  ./...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): switch definitions to catalog image versions with preview and rollback"`

### Task 23: Agent: `apply: when_idle` and `switch_pending`

**Files:**
- Modify: `server-agent/internal/wlrt/policy.go` (`ContainerSpec.Apply string json:"apply,omitempty"`)
- Modify: `server-agent/internal/wlrt/runtime.go` (`apply`, `respec`), `instances.go`
  (`dropStaleInstances`), `lifecycle.go` (`scanIdle`), `status.go`
- Modify: `server-agent/internal/agent/features.go` (`FeatureWorkloadImageApplyWhenIdle =
  "workload_image_apply_when_idle"`, Since `sinceStorageImages`, declared unconditionally)
- Test: `server-agent/internal/wlrt/apply_when_idle_test.go` (new), `internal/agent/features_test.go`

**Interfaces:**
- Produces: `const ApplyWhenIdle = "when_idle"`; `ctr.pending *ContainerSpec`; status
  `SwitchPending`.
- **Rules:**
  - A new spec hash on an entry with `Apply == "when_idle"` applies at once when the container is
    not running, starting or pulling.
  - Otherwise the running container keeps its old spec, `pending` is set, and the status reports
    `switch_pending: true`.
  - **Quiet** is `!c.busy && c.pins == 0 && len(c.waiters) == 0`, the `idleInstance` predicate.
    The check runs on every pin release, waiter end and call end, and in `scanIdle`. When quiet,
    `respec` with the pending spec restarts it.
  - A newer document replaces `pending`.
  - An entry without `apply` behaves as today.
  - **Per-user definitions:** `dropStaleInstances` removes a stale-hash instance only once it is
    quiet. New instances take the new spec. `SwitchPending` stays true while any instance runs the
    old one.
  - The `apply` field does not enter the agent's spec handling beyond this; the gateway keeps it
    out of `spec_hash`.

- [ ] **Step 1: Write the failing tests.**
  - `TestWhenIdleKeepsBusyContainer`: a pin is open and a new spec hash arrives with `when_idle` →
    no restart, `SwitchPending` is true; the pin is released → a restart on the new spec, and
    `SwitchPending` is false.
  - `TestWhenIdleStoppedTakesSpecAtOnce`.
  - `TestWhenIdleWaitsForWaiters`: a waiter blocks the switch until it ends.
  - `TestWhenIdlePinnedModeSwitchesWhenQuiet`: a `pinned` container restarts in its first quiet
    moment.
  - `TestWhenIdlePerUserInstances`: a busy instance keeps the old spec, and a new instance gets the
    new spec.
  - `TestWithoutApplyRestartsAsBefore`.
  - `TestFeatureRegistry` passes.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/wlrt/
  -run 'WhenIdle|WithoutApply' && go test ./internal/agent/ -run TestFeatureRegistry`. Expected:
  FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same commands, then `go test ./internal/wlrt/...`.
  Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(agent): apply a new image spec only when the container is idle (when_idle)"`

### Task 24: Gateway: auto-switch, the idle lock shared with session start, auto-rollback, the rollout loop

**Files:**
- Modify: `gateway/backend/internal/acphub/hub.go`: `SwitchWhenIdle`, and `reserve` waits while a
  switch of its container is applied (+ `hub_test.go`).
- Modify: `gateway/backend/internal/portal/service_workload_image_switches.go`:
  - `AutoSwitchWorkloadImages`;
  - `ConfirmIdleImageSwitches`;
  - `RollBackFailedImageSwitches`;
  - `SetAgentIdleSwitchGate`.
- Modify: `gateway/backend/internal/portal/service_workload_document.go`
  (`AgentWorkloadContainerDTO.Apply string json:"apply,omitempty"`, not in the hash struct)
- Modify: `gateway/backend/internal/gateway/server.go`: the `Deps.SetAgentIdleSwitchGate` conduit and
  `(s *Server) AgentSwitchWhenIdle`.
- Create: `gateway/backend/internal/gateway/workload_image_rollout.go` (+ `_test.go`):
  `RunWorkloadImageRollout`.
- Modify: `gateway/backend/cmd/gateway/main.go`: it wires the gate and starts the loop
  (`startCancellable(srv.RunWorkloadImageRollout)`, beside `StartStorageSweeper`).
- Modify: `api.go` (+ regenerate)

**Interfaces:**
- Consumes: Task 22 (`applyImageSwitch`, the switch store), Task 23 (the agent feature and the
  `SwitchPending` status), `WorkloadImages` latest.
- Produces:
  ```go
  // acphub
  func (h *Hub) SwitchWhenIdle(containerID string, apply func() error) (applied bool, err error)
  // portal
  const AgentFeatureWorkloadImageApplyWhenIdle = "workload_image_apply_when_idle"
  func (s *Service) SetAgentIdleSwitchGate(fn func(containerID string, apply func() error) (bool, error))
  func (s *Service) AutoSwitchWorkloadImages(ctx context.Context, now time.Time) error
  func (s *Service) ConfirmIdleImageSwitches(ctx context.Context, now time.Time) error
  func (s *Service) RollBackFailedImageSwitches(ctx context.Context, now time.Time) error
  const autoRollbackGrace = 5 * time.Minute
  // gateway
  const workloadImageRolloutInterval = time.Minute
  func (s *Server) RunWorkloadImageRollout(ctx context.Context)
  // Each pass calls, in order: ApplyQueuedImageSwitches, AutoSwitchWorkloadImages,
  // ConfirmIdleImageSwitches, RollBackFailedImageSwitches. Phases 4 and 5 add passes. Each pass
  // is a portal.API method, so it gets its span from the tracing decorator.
  ```
- **`SwitchWhenIdle`:**
  - Under `h.mu`: a live session whose `containerID` matches → `(false, nil)`. Otherwise it marks
    the container switching, releases `h.mu`, runs `apply`, and clears the mark.
  - `reserve` waits while its container is marked, so a session that starts in between lands on the
    new instance.
- **`AutoSwitchWorkloadImages`:** for each definition with `ImageAutoUpdate` and a catalog image,
  it acts when the latest version is newer (by build time; never a downgrade), there is no open
  switch, and that version is not failed on the server.
  - Failed on the server means a `rolled_back` auto switch to that ref on the server, with no later
    applied manual switch to it.
  - It then creates an `auto` switch with `queued`, and `queueImageCopy` with reason `switch` when
    the version is not ready.
  - **Once ready, an agent definition** goes through the gate with `applyImageSwitch` → `applied`,
    or `waiting_idle` when a session is live (retried every pass).
  - **Once ready, a generic or MCP definition:**
    - with an agent declaring the feature: `applyImageSwitch`, then `waiting_idle`, with `Apply:
      "when_idle"` on its document entry while the switch is `waiting_idle`;
    - without the feature: nothing. The switch fails `copy.agent_too_old`, and the hint stays.
- **`ConfirmIdleImageSwitches`:** a `waiting_idle` switch of a generic or MCP definition becomes
  `applied` when the container status has `SwitchPending` false and either `RunningImage ==
  ToImage` or a state other than running, starting or pulling. The push then drops `apply` (an
  ETag-only change).
- **`RollBackFailedImageSwitches`:** an `auto` switch applied within `StartupTimeoutSeconds +
  autoRollbackGrace` whose definition reports `start_failed`, `crashed` or `backoff` is rolled back.
  - Reasons that do not count: `agent_offline`, `docker_not_usable`, `admission_wait`,
    `force_stopped`, `manual`, `idle`, `vm_not_usable`.
  - The rollback records a `rollback` switch to `FromImage` and applies it, and marks the auto
    switch `rolled_back` with `ErrorCode` = the reported reason.
- Every state change logs one line: `image`, `version`, `server`, `definition`, `switch`, `code`.

- [ ] **Step 1: Write the failing tests.**
  - `hub_test.go`:
    - `TestSwitchWhenIdleRefusesLiveSession`;
    - `TestSwitchWhenIdleHoldsSessionStart` (Review Focus 7): `apply` blocks on a channel; a
      concurrent `Launch` for the container does not reach `CreateAgentSession` until `apply`
      returns; afterwards it succeeds.
  - Portal:
    - `TestAutoSwitchAgentDefinitionWhenIdle`;
    - `TestAutoSwitchWaitsForLiveSession`: `waiting_idle`, then applied on the pass after the
      session ends;
    - `TestAutoSwitchGenericSendsApplyWhenIdle`: the document entry has `apply:"when_idle"`, and
      its `spec_hash` equals the hash of the same entry without it;
    - `TestAutoSwitchGenericNeedsFeature`;
    - `TestConfirmIdleImageSwitch`;
    - `TestAutoSwitchNeverDowngrades`;
    - `TestAutoSwitchSkipsFailedOnServer`;
    - `TestAutoRollbackOnStartFailed`: `rolled_back` with code `start_failed`, the rollback
      applied, and no auto switch to that version on the next pass;
    - `TestAutoRollbackIgnoresAgentOffline`.
  - `workload_image_rollout_test.go`: `TestRolloutLoopRunsPassesInOrder`, with a fake portal.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/acphub/
  -run SwitchWhenIdle && go test ./internal/portal/ -run 'AutoSwitch|ConfirmIdleImageSwitch|AutoRollback'
  && go test ./internal/gateway/ -run RolloutLoop`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same commands with `-race`, then `cd gateway/backend
  && go test ./...`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): idle-gated auto-switch with auto-rollback and the rollout loop"`

### Task 25: Portal: picker, move, hints, the switch dialog, rollback, auto-update

**Files:**
- Modify: `gateway/frontend/src/api/workloadImages.ts` (choices, switch preview/apply, rollback, force)
- Create: `gateway/frontend/src/components/WorkloadImagePicker.tsx` + test,
  `WorkloadImageSwitchDialog.tsx` + test
- Modify: `gateway/frontend/src/components/WorkloadContainerEditor.tsx`, `AgentTemplateEditor.tsx`
  (+ `AgentTemplateEditor.test.tsx`): "choose from catalog", the auto-update toggle, and "move to
  the catalog image"
- Modify: `gateway/frontend/src/components/WorkloadContainersView.tsx` (+ test), `AgentsView.tsx`
  (+ test): the "new version" badge with a switch button
- Modify: `gateway/frontend/src/components/WorkloadImagesView.tsx`: the used-by rows get a switch
  button, the auto-update state, and a rollback on the latest applied switch.
- Modify: `gateway/frontend/src/i18n.ts`, `components/shared/format.ts`

**Interfaces:**
- Consumes: Task 22's routes and DTO fields (`image_auto_update`, `image_update`, `image_move`).
- Produces:
  - **The picker:** the image, then the version (default latest); it writes the `reference`. Typing
    a registry reference stays possible.
  - **The switch dialog:** the preview rows (server, from → to, ready or "waits for the copy", live
    sessions or instances that end now, refusals), then confirm. It is used from the badge, the
    editor and the catalog, for one definition or many.
  - **A new agent template** prefills the latest `agent-codex` reference and auto-update on, when
    the catalog has one.

- [ ] **Step 1: Write the failing tests.**
  - The picker: "lists images and versions, latest first"; "writes the reference".
  - The switch dialog: "previews the switch with live sessions"; "confirms and shows queued when not
    ready"; "rolls back".
  - The container list: "shows the new version badge only when auto-update is off".
  - The editor: "saves image_auto_update"; "offers move to the catalog image for a matching
    registry image".
  - The agents view: "new template defaults to the latest agent-codex with auto-update on".
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/frontend && npx vitest run
  src/components/WorkloadImagePicker.test.tsx src/components/WorkloadImageSwitchDialog.test.tsx
  src/components/WorkloadContainersView.test.tsx src/components/AgentTemplateEditor.test.tsx
  src/components/AgentsView.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement.** Use no ES2023 APIs (`findLast`).
- [ ] **Step 4: Run the tests to see them pass.** The same command, then the full frontend suite with
  `format:check`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(portal): catalog image picker, version hints, switch preview and rollback"`

### Task 26: Phase 3 docs and checkpoint

**Files:**
- Modify: `docs/architecture/cross-cutting/workload-images.md`: switching, the switch states, the
  auto-update defaults, the idle rules per kind, auto-rollback, moving onto the catalog, and the
  codes `image.not_ready_on_server` and `copy.agent_too_old` for when_idle.
- Modify: `docs/architecture/09-architecture-decisions.md`:
  - **ADR-200:** "A definition switches image versions through recorded switches; agent
    definitions switch gateway-side when no session is live, generic and MCP definitions
    agent-side when idle".
- Modify: `docs/architecture/cross-cutting/workload-containers.md` §3.4 (`apply: when_idle`),
  `agent-workloads.md` (the session start waits for a switch)
- Modify: `docs/architecture/reference/data-model.md`:
  - `workload_image_switches` and `workload_containers.image_auto_update`;
  - the migration history rows 173 and 174, and the count anchor in every link.
- Modify: `api-surface.md`, `openapi.yaml`, and the agent features list
  (`workload_image_apply_when_idle`)

- [ ] **Step 1: Write the docs.** Then run `make lint-docs`. Expected: PASS.
- [ ] **Step 2: Run the checks:** the Task 20 list. Expected: all green.
- [ ] **Step 3: Update `docs/implementation-status.md`** (Phase 3 done). Then commit: `git commit
  -m "docs: workload image switching and ADR-200"`

## Phase 4 tasks: the reference build and the automatic import (spec §5.3, §5.4 image storage servers, §5.9)

### Task 27: The packer `op-image-pack` and the descriptor

**Files:**
- Create: `server-agent/internal/imagepack/pack.go`, `pack_test.go`
- Create: `server-agent/cmd/op-image-pack/main.go` (+ `main_test.go`)
- Create: `images/agent-codex/image.json`
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/imagepack": {"internal/ociimage",
  "internal/ocipull"}`, and the cmd)

**Interfaces:**
- Consumes: Task 1 (`CanonicalIndex`, `LayoutIndexJSON`, `OCILayoutJSON`, `Platform`), Task 2
  (`ReadArchive` in a test).
- Produces:
  ```go
  type Descriptor struct {
      Name   string            `json:"name"`
      Config ImageConfig       `json:"config"`
      Labels map[string]string `json:"labels"`
  }
  type ImageConfig struct {
      User string `json:"User"`; WorkingDir string `json:"WorkingDir"`
      Entrypoint []string `json:"Entrypoint"`; Cmd []string `json:"Cmd,omitempty"`; Env []string `json:"Env"`
  }
  type Input struct{ Platform, RootfsDir, RootfsTar string } // exactly one of RootfsDir, RootfsTar
  var VolatilePaths = []string{"var/log/*", "var/cache/apt", "var/lib/apt/lists", "var/cache/debconf/*-old",
      "root/.npm", "tmp/*", "**/__pycache__", "**/*.pyc"}
  const Epoch = 0 // every mtime, atime and ctime in the layer
  func Pack(ctx context.Context, d Descriptor, in []Input, outDir string) (ociimage.Image, error)
  type ManifestEntry struct {
      Name string `json:"name"`; VersionLabel string `json:"version_label,omitempty"`
      IndexDigest string `json:"index_digest,omitempty"`; IndexSize int64 `json:"index_size,omitempty"`
      Platforms []ManifestPlatform `json:"platforms,omitempty"`; Dir string `json:"dir,omitempty"`
      Error string `json:"error,omitempty"`
  }
  type ManifestPlatform struct{ Platform, ManifestDigest, ConfigDigest string; Bytes int64 } // snake_case JSON
  type Manifest struct{ Schema int `json:"schema"`; BuiltAt string `json:"built_at"`; GitRevision string `json:"git_revision"`; Images []ManifestEntry `json:"images"` } // schema 1
  // cmd: op-image-pack pack -descriptor <f> -rootfs <platform>=<dir> | -rootfs-tar <platform>=<tar> -out <dir> -entry <f>
  //      op-image-pack manifest -entries <dir> -built-at <t> -git-revision <r> -out <manifest.json> (temp file + rename, 0644)
  ```
- **The layer:**
  - a tar of the rootfs, with entries sorted by path and directories before their contents;
  - `tar.FormatPAX`, `Uname` and `Gname` empty, and uid, gid and mode from the source;
  - symlink targets raw; a repeated inode becomes a hard link to its first path; devices and sockets
    are skipped; xattrs are dropped;
  - the volatile paths are stripped;
  - gzip `BestCompression`, with an empty name, a zero mtime and OS 255.
- **The config:** the descriptor's fields and `os`, `architecture` and `variant`, plus
  `rootfs.diff_ids`. There is no `created` and no history, and no git revision or time anywhere.
  The manifest is an OCI manifest.
- **The output:** `outDir` is a canonical layout, so a tar of it read by `ReadArchive` gives the
  same `IndexDigest`.
- A pack failure writes the entry `{"name": "<name>", "error": "pack.failed"}`, or
  `pack.rootfs_missing` when an input is absent. The exit code is then 0, so the agent binaries
  still build.

- [ ] **Step 1: Write the failing tests** in `pack_test.go`, on a rootfs built in `t.TempDir()` (a file,
  a dir, a symlink, a hard link, `var/log/x`, `a/__pycache__/b.pyc`):
  - `TestPackIsDeterministic`:
    - two packs give equal index digests;
    - after touching every mtime, the digest is equal;
    - after adding `var/log/y` and `tmp/z`, the digest is equal;
    - after changing a file's content, the digest differs.
  - `TestPackLayerEntries`:
    - the layer lists the paths in order, the symlink with its raw target, and the second path of the
      inode as a `TypeLink`;
    - `var/log/x` and the `.pyc` are absent;
    - every `ModTime` is `Epoch`.
  - `TestPackOwnershipFromTar`: a tar input with uid 1000 entries keeps uid 1000.
  - `TestPackConfigHasNoVolatileMetadata`: the config JSON has no `created` and no `history`, and
    its `Labels` equal the descriptor's.
  - `TestPackOutputReadsBackCanonical`: the tar of `outDir` read by `ociimage.ReadArchive` gives
    the same `IndexDigest`.
  - `TestPackTwoPlatforms`: the amd64 and arm64 inputs give two platforms, sorted.
  - `main_test.go`: `TestManifestSubcommandWritesSchema1` (0644, atomic), and
    `TestPackFailureWritesErrorEntry`.
  - `TestDescriptorMatchesDockerfile`: `images/agent-codex/image.json` has the label
    `org.opencontainers.image.version` equal to `ARG CODEX_ACP_VERSION` in
    `images/agent-codex/Dockerfile`; its `Env` holds `PATH`, `NODE_VERSION` and `CODEX_PATH`; `User`
    is `node`; `WorkingDir` is `/workspace`; `Entrypoint` is `["/usr/local/bin/entrypoint.sh"]`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd server-agent && go test ./internal/imagepack/
  ./cmd/op-image-pack/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, plus the archtest. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(build): deterministic OCI image packer for the reference images"`

### Task 28: The `agent-builder` stages and `build-agents.sh`

**Files:**
- Modify: `gateway/deploy/Dockerfile.agent-builder`:
  - the block `# BEGIN agent-codex stages` … `# END agent-codex stages`, byte-identical to the same
    block in `images/agent-codex/Dockerfile`, which now names its stages `agent-codex-setup-build`
    and `agent-codex`;
  - a `gitrev` stage;
  - the other-architecture stage pattern;
  - the copies into the final stage.
- Modify: `images/agent-codex/Dockerfile` (the markers and the stage names; the build is otherwise
  unchanged)
- Create: `images/agent-codex/dockerfile_sync_test.sh` (the two blocks are equal)
- Modify: `gateway/deploy/build-agents.sh` (`build_images`), `gateway/deploy/build-agents.test.sh`
- Modify: `gateway/deploy/docker-compose.yml`, `docker-compose.no-netbird.yml` (the comment on the
  update flow only; no new command)

**Interfaces:**
- Consumes: Task 27's commands.
- Produces:
  - **The final builder stage:**
    - `COPY --from=agent-codex / /image-rootfs/agent-codex/${TARGETARCH}/` (it keeps ownership,
      modes and links);
    - `COPY --from=agent-codex-other / /image-rootfs/agent-codex/${AGENT_IMAGE_OTHER_ARCH}/`;
    - `COPY --from=gitrev /image-meta/ /image-meta/`;
    - `ENV IMAGE_ROOTFS_DIR=/image-rootfs IMAGE_META_DIR=/image-meta`.
  - **The other architecture:** `ARG AGENT_IMAGE_OTHER_ARCH=none`. A `FROM scratch AS
    agent-codex-other-none` stage, one `agent-codex-other-<arch>` stage per arch (the
    `agent-codex` stage with `--platform=linux/<arch>`), and `FROM
    agent-codex-other-${AGENT_IMAGE_OTHER_ARCH} AS agent-codex-other`. With `none`, nothing is
    built or copied. The arch needs QEMU binfmt on the host; the docs say so.
  - **`gitrev`:** `RUN --mount=type=bind,source=.git,target=/git git --git-dir=/git rev-parse HEAD >
    /image-meta/git_revision || true`. It is empty when not determinable, for example in a
    worktree whose `.git` is a file. The revision never enters the image.
  - **`build_images`** runs after `build_guest`. For each `<arch>` dir under
    `$IMAGE_ROOTFS_DIR/agent-codex/`, it runs `go run ./cmd/op-image-pack pack` into
    `$OUT/images/agent-codex/`, then `manifest` into `$OUT/images/manifest.json`, with
    `$BUILT_AT` and the git revision file.
    - No rootfs → no images manifest, and a log line.
    - A pack error → the error entry; the script goes on.

- [ ] **Step 1: Write the failing tests** in `build-agents.test.sh`:
  - "images: a fake rootfs gives images/manifest.json with agent-codex and an index_digest"
    (`IMAGE_ROOTFS_DIR` points at a dir built by the test);
  - "images: an unreadable rootfs gives an error entry and the agents are still built";
  - "images: no rootfs writes no images manifest".
  - `dockerfile_sync_test.sh` fails while the blocks differ.
- [ ] **Step 2: Run them to see them fail.** Command: `bash gateway/deploy/build-agents.test.sh && sh
  images/agent-codex/dockerfile_sync_test.sh`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command. Then check the builder with
  Docker Desktop: `docker compose -f gateway/deploy/docker-compose.yml build agent-builder`.
  Expected: the build succeeds, and `/image-rootfs/agent-codex/<arch>/workspace` is owned by 1000
  (`docker run --rm --entrypoint stat <image> -c %u /image-rootfs/agent-codex/arm64/workspace`).
  This rebuilds only the builder image and does not start the stack.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(build): agent-builder builds and packs the agent-codex reference image"`

### Task 29: CI: the drift test, reproducibility, and the `agent-image` job on the packed image

**Files:**
- Modify: `.github/workflows/ci.yml` (the `agent-image` job; a new `agent-image-repro` job)
- Create: `images/agent-codex/drift_check.sh`, `images/agent-codex/repro_diff.sh`

**Interfaces:**
- Consumes: Tasks 27–28.
- Produces:
  - **The path filter** of both jobs adds `gateway/deploy/Dockerfile.agent-builder`,
    `server-agent/cmd/op-image-pack/`, `server-agent/internal/imagepack/` and
    `server-agent/internal/ociimage/`.
  - **`agent-image` gains these steps:** `actions/setup-go`; `dockerfile_sync_test.sh`; then:
    1. `docker build -f gateway/deploy/Dockerfile.agent-builder --target agent-codex --output
       type=tar,dest=rootfs.tar .`;
    2. pack with `-rootfs-tar linux/amd64=rootfs.tar`;
    3. `drift_check.sh op-agent-codex:ci images/agent-codex/image.json packed/`: `docker inspect`
       against the descriptor (`Entrypoint`, `User`, `WorkingDir` and `Env` as sets; the
       descriptor's labels ⊆ the image's), and the `docker export` listing (path, type, mode, uid,
       gid, size, link) against the packed layer minus `VolatilePaths`;
    4. load the packed layout (`tar -C packed -cf packed.tar . && docker load -i packed.tar`) and
       tag the loaded ID `op-agent-codex:packed`;
    5. the existing entrypoint test, ACP smoke and live check, run again with `op-agent-codex:packed`.
  - **`agent-image-repro`:**
    - it does two `--no-cache` builds of the `agent-codex` target to tars, packs each, and compares
      the index digests;
    - on a difference, `repro_diff.sh a.tar b.tar` lists the differing files and exits 0 only when
      `var/lib/dpkg/status` or an npm `package.json` under `usr/local/lib/node_modules` differs;
      otherwise 1.

- [ ] **Step 1: Write the scripts,** with a `--self-test` mode each: `drift_check.sh --self-test`
  builds a two-file descriptor mismatch and expects exit 1; `repro_diff.sh --self-test` expects exit 0
  for a dpkg status change and exit 1 for a changed binary.
- [ ] **Step 2: Run the self-tests.** Command: `sh images/agent-codex/drift_check.sh --self-test && sh
  images/agent-codex/repro_diff.sh --self-test`. Expected: PASS after the implementation (FAIL
  before).
- [ ] **Step 3: Run the drift check locally** against Docker Desktop with the commands of the job.
  Expected: no drift.
- [ ] **Step 4: Check the workflow parses.** The repo has no workflow linter; run
  `python3 -c 'import sys,yaml; yaml.safe_load(open(sys.argv[1]))' .github/workflows/ci.yml`.
  Expected: no output, exit 0. The job itself is proven by its first CI run on the PR.
- [ ] **Step 5: Commit.**
  `git commit -m "ci: drift and reproducibility checks and the agent image job on the packed image"`

### Task 30: Gateway: image storage servers, the manifest poller, and the automatic import

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (`{version: 175, name:
  "ai_servers_storage_workload_images", up: migration175Up}` = `addColumnIfMissing(…, "ai_servers",
  "storage_workload_images boolean not null default false")`)
- Modify: `gateway/backend/internal/routing/store.go` (`AIServer.StorageWorkloadImages`,
  `SetServerStorageWorkloadImages`), `routing/memory_store.go` (kept on update, like
  `UserAgentsAllowed`), `internal/store/sqlite_*` (the ai_servers reader and writer)
- Modify: `gateway/backend/internal/store/ai_server_column_parity_test.go` (the new column row)
- Create: `gateway/backend/internal/store/migration175_ai_servers_storage_workload_images_test.go`
- Create: `gateway/backend/internal/portal/service_workload_image_import.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/portal/service_storage_uploads.go`:
  `CreateStorageUploadRequest.Reference *StorageImageReference json:"-"`, carried into the job
  snapshot, and the image settle uses it.
- Modify: `gateway/backend/internal/portal/service_system_settings.go`
  (`workload_images_auto_import`, default true)
- Create: `gateway/backend/internal/gateway/workload_image_import.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/gateway/workload_image_rollout.go` (the import pass),
  `portal_workload_images_endpoints.go`, `portal_storage_endpoints.go` (the toggle route), `api.go`
  (+ regenerate)

**Interfaces:**
- Consumes: Task 5 (`CreateStorageUpload`, the image settle), Task 27 (`Manifest` JSON), Task 18
  (`imageRolloutPrincipal`), `StorageUploadTarget`, `storageListenerClient().PutChunk`,
  `portal.StorageUploadChunkBytes`.
- Produces:
  ```go
  // portal
  type StorageImageReference struct{ BuiltAt time.Time; GitRevision string } // Origin becomes reference_build
  type ReferenceImageManifest struct{ BuiltAt, GitRevision string; Images []ReferenceImage }           // decoded schema 1
  type ReferenceImage struct{ Name, VersionLabel, IndexDigest, Dir, Error string; IndexSize int64; Platforms []…; TarSize int64 }
  type ReferenceImageImport struct{ JobID, ServerID, Name, Dir string; TarSize int64 }
  func (s *Service) PlanReferenceImageImports(ctx context.Context, m ReferenceImageManifest, now time.Time, manual bool) ([]ReferenceImageImport, error)
  func (s *Service) NoteReferenceImageImport(jobID string, err error, now time.Time) // backoff bookkeeping
  func (s *Service) imageStorageServers(ctx context.Context) (servers []routing.AIServer, problem string, err error) // problem "image.no_storage_server"
  func (s *Service) SetStorageServerWorkloadImages(ctx context.Context, principal auth.Token, serverID string, enabled bool) error // authorizeStorageManage
  func (s *Service) WorkloadImageImports(ctx context.Context, principal auth.Token) (WorkloadImageImportsDTO, error)
  func (s *Service) RequestReferenceImageImport(ctx context.Context, principal auth.Token) error // "import now"; manage right on an image storage server
  const workloadImagesAutoImportKey = "workload_images_auto_import"
  func referenceVersion(label, indexDigest string) string // label + "-" + first 12 hex; "ref-" + 12 hex without a label
  // gateway
  func loadReferenceImageManifest(dir string) (portal.ReferenceImageManifest, time.Time, error) // <AgentBinaryDir>/images/manifest.json and its mtime
  func tarLayout(dir string) (io.ReadCloser, int64, error)  // a deterministic tar of oci-layout, index.json, blobs/sha256/* (sorted)
  func (s *Server) importReferenceImages(ctx context.Context, now time.Time, manual bool)
  // routes: PUT /api/portal/storage-servers/{id}/workload-images {enabled};
  //   GET /api/portal/workload-images/imports; POST /api/portal/workload-images/imports
  ```
- **Image storage servers:**
  - the storage-role servers with `StorageWorkloadImages` whose agent declares `storage_images`;
  - none marked and exactly one storage server present → that one;
  - none marked and several present → empty, with the problem `image.no_storage_server`, and
    nothing is imported.
- **The poller** reads the manifest at start and then whenever its mtime changes, on the 60 s
  rollout pass.
- **The plan:**
  - Each image without an `Error`, on each image storage server with no `ready` or `ingesting`
    package of that name and `IndexDigest`, and not in backoff, gets an upload:
    `CreateStorageUpload(imageRolloutPrincipal, server, {kind image, name, version
    referenceVersion(…), archive_format oci, files [{image.tar, TarSize}], Reference})`.
  - With auto import off, only `manual` plans.
  - An entry already imported or being imported starts nothing.
- **The stream:** `importReferenceImages` streams `tarLayout` in chunks of
  `StorageUploadChunkBytes` through `PutChunk`, with the target from `StorageUploadTarget`.
- **Backoff:** per `(name, digest, server)`, 1 min doubling to 1 h after a failed job or stream. It
  is visible in `WorkloadImageImports`.
- **The settle** of an upload with `Reference` stores `Origin reference_build`, `BuiltAt` and
  `GitRevision`.
- Each step logs one line.

- [ ] **Step 1: Write the failing tests.**
  - `TestMigration175AddsStorageWorkloadImages`; the ai_servers parity test with the column.
  - `TestImageStorageServersDefault`:
    - one storage server and none marked → it;
    - two and none marked → the problem;
    - a marked server without `storage_images` → skipped.
  - `TestPlanReferenceImportIdempotent` (the spec §2 anti-goal of a rebuild without a change):
    - the same manifest twice gives one upload job;
    - an existing ready digest gives none;
    - a new `built_at` with the same digest gives none.
  - `TestPlanReferenceImportBackoff`: after a failure, nothing for 1 min, then a retry; the waits
    double up to 1 h.
  - `TestPlanReferenceImportSkipsBuildErrors`: an error entry is listed in `WorkloadImageImports`
    with its code and is not imported.
  - `TestAutoImportOff`: nothing without `manual`; `RequestReferenceImageImport` plans.
  - `TestReferenceSettleStoresBuildMeta`: the package's `ImageJSON` has origin `reference_build`,
    `built_at` and `git_revision`; latest follows `built_at`.
  - `TestReferenceVersion`: `2.16.1` plus a digest → `2.16.1-<12 hex>`.
  - Gateway:
    - `TestTarLayoutIsDeterministic`;
    - `TestImportReferenceImagesStreamsChunks`: a fake listener gets the tar in chunks, and the
      agent-side `ReadArchive` of the reassembled body gives the manifest's `IndexDigest`;
    - `TestReferenceManifestPollerReadsOnMtimeChange`.
  - Endpoint tests for the toggle (manage right) and the two import routes.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/store/
  -run 'Migration175|AIServer' && go test ./internal/portal/ -run
  'ImageStorageServers|PlanReferenceImport|AutoImportOff|ReferenceSettle|ReferenceVersion' && go test
  ./internal/gateway/ -run 'TarLayout|ImportReferenceImages|ReferenceManifestPoller|WorkloadImageImports'`.
  Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same commands, plus the Postgres leg. Expected:
  PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): import reference images automatically onto the image storage servers"`

### Task 31: Gateway: the pre-copy after a new version is ready

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_image_rollout.go` (+ test):
  `PreCopyWorkloadImages`
- Modify: `gateway/backend/internal/gateway/workload_image_rollout.go` (the pass after the import)
- Modify: `api.go` (+ regenerate)

**Interfaces:**
- Consumes: Task 18 (`queueImageCopy`, `imageCopyVerdict`, `imageServerStates`), Task 17
  (`heldImagesFor` holds latest as `next`).
- Produces: `func (s *Service) PreCopyWorkloadImages(ctx context.Context, now time.Time) error`.
- **Rule:** for each image name, L is the latest version ready on an image storage server. For each
  workload server with a definition on an older version of that name, it queues
  `queueImageCopy(imageRolloutPrincipal, name, L, server, "pre_copy")`, with three exceptions:
  - L's state there is ready or in flight;
  - the verdict refuses (the refusal shows as a problem in Task 35);
  - a `pre_copy` job for `(L, server)` failed in the last hour.
  Uploaded images take the same path (spec §5.1).

- [ ] **Step 1: Write the failing tests.**
  - `TestPreCopyQueuesForOlderDefinitions`:
    - two servers on v1 and one on v2, with v2 latest and ready → two jobs with reason `pre_copy`,
      initiated by `system:image-rollout`;
    - a second pass queues nothing.
  - `TestPreCopySkipsRefusedAndRecentFailure`.
  - `TestPreCopyIgnoresRegistryDefinitions`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run PreCopy`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, then `go test ./internal/portal/
  ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): pre-copy a new image version to servers on an older one"`

### Task 32: Portal: image storage servers, the import state, "import now", auto import

**Files:**
- Modify: `gateway/frontend/src/api/workloadImages.ts`, `gateway/frontend/src/api/system.ts`
- Create: `gateway/frontend/src/components/WorkloadImageStoragePanel.tsx` + test
- Modify: `gateway/frontend/src/components/WorkloadImagesView.tsx` (+ test),
  `SystemSettings.tsx` (+ test), `i18n.ts`, `shared/format.ts`

**Interfaces:**
- Consumes: Task 30's routes and the setting.
- Produces:
  - **The panel in the Workload images view:** the storage servers the caller manages, each with a
    "workload images" toggle; the default server marked "used by default"; and the "choose a
    storage server for workload images" notice.
  - **The import section:** each manifest image with its version label, digest, build time, git
    revision and state per image storage server (importing, ready, failed with code, or the next
    attempt), plus "Import now".
  - **System settings:** "Import reference images automatically" (default on), beside the retention
    field.

- [ ] **Step 1: Write the failing tests:**
  - "toggles workload images on a storage server";
  - "marks the only storage server as default";
  - "shows the choose-a-server notice with two servers";
  - "lists reference builds with their state and next attempt";
  - "import now calls the endpoint";
  - "saves auto import".
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/frontend && npx vitest run
  src/components/WorkloadImageStoragePanel.test.tsx src/components/WorkloadImagesView.test.tsx
  src/components/SystemSettings.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, then the full frontend suite.
  Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(portal): image storage servers, reference imports and auto import"`

### Task 33: Phase 4 docs and checkpoint

**Files:**
- Modify: `docs/architecture/cross-cutting/workload-images.md`: the reference build, the packer
  rules, the manifest, the image storage servers, the automatic import and its backoff, the
  pre-copy, and the operator notes (the update commands, `AGENT_IMAGE_OTHER_ARCH` with QEMU binfmt,
  and that a Go toolchain bump in the builder may change a digest).
- Modify: `docs/architecture/09-architecture-decisions.md`:
  - **ADR-201:** "The reference images are built as stages of the agent-builder and packed
    deterministically, with volatile metadata kept out of the image". Its rejected options: the
    Docker socket service and a separate make target.
- Modify: `docs/architecture/reference/data-model.md` (`ai_servers.storage_workload_images`; row 175
  and the anchor), `config-env.md` (`workload_images_auto_import`), `api-surface.md`, `openapi.yaml`
- Modify: `docs/architecture/cross-cutting/development-and-quality.md` (the two CI jobs)
- Modify: `gateway/deploy/README.md` (the builder now also packs the reference image)

- [ ] **Step 1: Write the docs.** Then run `make lint-docs`. Expected: PASS.
- [ ] **Step 2: Run the checks:** the Task 20 list, plus `bash gateway/deploy/build-agents.test.sh`.
  Expected: all green.
- [ ] **Step 3: Update `docs/implementation-status.md`** (Phase 4 done; the reproducibility job's first
  CI result). Then commit: `git commit -m "docs: reference image build and import, ADR-201"`

## Phase 5 tasks: monitoring completion (spec §5.10)

### Task 34: Gateway: drift with self-heal, and stall detection

**Files:**
- Create: `gateway/backend/internal/portal/service_workload_image_health.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/portal/service_workload_image_rollout.go` (the states gain
  `missing` and `stalled`)
- Modify: `gateway/backend/internal/gateway/workload_image_rollout.go` (the two passes), `api.go`
  (+ regenerate)

**Interfaces:**
- Consumes: Task 17 (the reported entries), Task 18 (`queueImageCopy`, `imageServerStates`, the
  progress lookup), `StorageJobsByTargetKind`, the copy cancel path (`cancelPackageCopiesLocked` or
  the job cancel the portal uses).
- Produces:
  ```go
  const (WorkloadImageStateMissing = "missing"; WorkloadImageStateStalled = "stalled")
  const (imageSelfHealLimit = 3; imageSelfHealWindow = 24 * time.Hour; imageCopyStallAfter = 10 * time.Minute)
  const (CodeImageCopyStalled = "image.copy_stalled"; CodeImageDriftExhausted = "image.drift_retries_exhausted")
  func (s *Service) HealWorkloadImageDrift(ctx context.Context, now time.Time) error
  func (s *Service) DetectWorkloadImageStalls(ctx context.Context, now time.Time) error
  ```
- **Drift:** the desired set per server is the catalog refs its definitions use plus
  `heldImagesFor`.
  - An entry the agent reports as `missing`, with no active copy for `(digest, server)`, is `missing`.
  - When fewer than `imageSelfHealLimit` `self_heal` copies exist for `(digest, server)` in the last
    `imageSelfHealWindow`, it queues a `self_heal` copy.
  - Otherwise the state is `failed` with `image.drift_retries_exhausted`.
  - A reported `failed` keeps its code, and nothing retries except this rule.
- **Stall:** a running copy whose `BytesDone` has not changed for `imageCopyStallAfter` is
  `stalled`. The check uses an in-memory last-change map fed by the progress lookup, which restarts
  with the gateway.
  - The first stall of a job cancels it and queues one retry with the same reason.
  - A stall of that retry stays `failed` with `image.copy_stalled`.
- **Bounds:** the import and preparation bounds come from the agent (Task 13: 15 min, 6 min). The
  gateway only shows the codes.

- [ ] **Step 1: Write the failing tests.**
  - `TestDriftMissingStartsSelfHeal` (Review Focus 6): a definition's image is reported `missing` →
    one `self_heal` copy; a second pass with the copy active starts nothing.
  - `TestDriftBoundedPerDay`: three `self_heal` jobs in 24 h → no fourth, and the state is `failed`
    with `image.drift_retries_exhausted`; after the window, one more.
  - `TestDriftIgnoresUnreportedOldAgent`: no `images` block → nothing.
  - `TestStallCancelsAndRetriesOnce`: with a fake clock and progress frozen for 10 min → cancelled,
    plus one retry; frozen again → `failed` with `image.copy_stalled`.
  - `TestStallResetByProgress`.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run 'Drift|Stall'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same command, then `go test ./internal/portal/
  ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): heal missing images within bounds and detect stalled copies"`

### Task 35: Gateway: the problems list, its actions and dismissals (migration 176)

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (`{version: 176, name:
  "workload_image_problem_dismissals", up: migration176Up}`: the table `problem_key text primary
  key, dismissed_by text not null default '', dismissed_at <time> not null`)
- Modify: `gateway/backend/internal/routing/workload_image_switches.go` (the dismissal methods join
  `WorkloadImageSwitchStore`), the memory and SQL stores, and the conformance test; create
  `migration176_workload_image_problem_dismissals_test.go`; update the schema coverage test
- Create: `gateway/backend/internal/portal/service_workload_image_problems.go` (+ `_test.go`)
- Modify: `gateway/backend/internal/portal/service_workload_images.go` (`WorkloadImageDTO.Problems int`)
- Modify: `api.go` (+ regenerate), `internal/gateway/portal_workload_images_endpoints.go` (+ test)

**Interfaces:**
- Consumes: Tasks 18, 22, 24, 30 and 34 (the states, switches, imports, manifest errors and verdicts).
- Produces:
  ```go
  // routing (store)
  DismissWorkloadImageProblem(ctx context.Context, key, by string, at time.Time) error
  WorkloadImageProblemDismissals(ctx context.Context) (map[string]time.Time, error)
  // portal
  type WorkloadImageProblemDTO struct {
      Key, Kind, Severity, Code string                           // Severity "problem" | "info"
      ServerID, ServerName, Image, Version, DefinitionID string  // omitempty where absent
      JobID, SwitchID, Remedy string; Since time.Time; Actions []string // "retry" | "switch_now" | "dismiss"
  } // snake_case JSON
  func (s *Service) WorkloadImageProblems(ctx context.Context, principal auth.Token) ([]WorkloadImageProblemDTO, error)
  func (s *Service) RetryWorkloadImageProblem(ctx context.Context, principal auth.Token, key string) error
  func (s *Service) DismissWorkloadImageProblem(ctx context.Context, principal auth.Token, key string) error
  // routes: GET /api/portal/workload-image-problems; POST …/problems/{key}/retry; POST …/problems/{key}/dismiss
  ```
- **The kinds and codes** (key = `kind|server|digest|code|job-or-switch id`, so a recurrence after
  a dismissal shows again):

  | Kind | Code | Actions |
  |---|---|---|
  | `build_error` | the manifest entry's error | dismiss |
  | `import_failed` | the upload job's code | retry (import now) |
  | `no_image_storage` | `image.no_storage_server` | none |
  | `copy_failed` | the newest image copy's code per `(digest, server)` | retry |
  | `stalled` | `image.copy_stalled` | retry |
  | `drift_exhausted` | `image.drift_retries_exhausted` | retry (resets the count) |
  | `auto_rollback` | `rolled_back` with its cause | dismiss |
  | `waiting_idle` | `image.switch_waiting_idle`, a `waiting_idle` switch older than 24 h | switch_now |
  | `predicted_refusal` | `imageCopyVerdict` for a server whose definitions use an older version | dismiss |
  | `old_version` (info) | `image.newer_version_available`, a definition with auto-update off on an older version | dismiss |

- **Visibility:** a server-scoped problem shows only with the workload right on its server or the
  catalog read right on its storage server. Build and import problems need the catalog read right
  on an image storage server. The `Problems` count on each image uses the same filter, and the info
  rows do not count.
- **The remedies are fixed texts.** `not_allowed` names `op-images.invalid/<name>`.

- [ ] **Step 1: Write the failing tests.**
  - `TestProblemsListsEveryKind`: fixtures for the ten kinds above; each appears once with its
    code, remedy and actions.
  - `TestProblemsDismissHidesUntilRecurrence`.
  - `TestProblemsRetry`: a `copy_failed` retry queues a copy; `drift_exhausted` resets the bound.
  - `TestProblemsVisibility`.
  - `TestProblemsInfoNotCounted`.
  - The migration 176 test, the conformance test for dismissals, and the endpoint tests.
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/store/
  -run 'Migration176|Dismissal' && go test ./internal/portal/ -run Problems && go test
  ./internal/gateway/ -run WorkloadImageProblems`. Expected: FAIL.
- [ ] **Step 3: Implement.** Then regenerate the tracing decorators.
- [ ] **Step 4: Run the tests to see them pass.** The same commands, plus the Postgres leg. Expected:
  PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): one problems list for workload images, with actions (migration 176)"`

### Task 36: Portal: the attention badge and the problems panel

**Files:**
- Modify: `gateway/frontend/src/api/workloadImages.ts` (problems, retry, dismiss)
- Create: `gateway/frontend/src/components/WorkloadImageProblemsPanel.tsx` + test
- Modify: `gateway/frontend/src/components/NavSidebar.tsx` (+ test): an optional count badge per
  view; `views.tsx` (the Workload images entry takes the problem count)
- Modify: `gateway/frontend/src/App.tsx` or the component that owns the nav data: it polls the
  problems every 60 s while the workload and storage modules are on. Find it by grepping for
  `NavSidebar`.
- Modify: `gateway/frontend/src/components/WorkloadImagesView.tsx` (the panel at the top; a
  "Status" column with the problem count), `i18n.ts`, `shared/format.ts`

**Interfaces:**
- Consumes: Task 35's routes.
- Produces:
  - the panel lists the problem rows first, then the info rows, folded;
  - each row shows the server, image, version, code text and remedy, a copy button for the
    allowlist entry, and its action buttons;
  - "switch now" calls Task 22's force route.

- [ ] **Step 1: Write the failing tests:**
  - "shows the badge count from problems";
  - "hides the badge at zero";
  - "lists problems with remedy and actions";
  - "retry calls the endpoint and refreshes";
  - "switch now forces the switch";
  - "dismiss removes the row";
  - "info rows are folded and not counted".
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/frontend && npx vitest run
  src/components/WorkloadImageProblemsPanel.test.tsx src/components/NavSidebar.test.tsx
  src/components/WorkloadImagesView.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the tests to see them pass.** The same command, then the full frontend suite.
  Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(portal): workload image problems panel and attention badge"`

### Task 37: Logs and spans across every step

**Files:**
- Create: `gateway/backend/internal/portal/workload_image_log.go`:
  `logImageStep(ctx, step, fields imageLogFields)`, used by every image state change of Tasks 18,
  22, 24, 30, 31 and 34.
- Create: `server-agent/internal/wlrt/images/log.go`: the same for the agent (Tasks 12 and 13).
- Test: `gateway/backend/internal/portal/workload_image_log_test.go` (new),
  `server-agent/internal/wlrt/images/log_test.go` (new), `gateway/backend/internal/gateway/workload_image_rollout_test.go`

**Interfaces:**
- Produces:
  ```go
  type imageLogFields struct{ Image, Version, Server, Job, Switch, Definition, State, Code string }
  // one slog line per state change: msg "workload image: <step>", attributes image, version, server, job, switch, definition, state, code (empty ones left out)
  ```
- **Rule:** no attribute holds a path, a registry URL, daemon text or a request value. `image` is
  the name and `version` the catalog version.

- [ ] **Step 1: Write the failing tests.**
  - `TestImageLogLinesCarryStableFields`: drive a switch, a copy queue, a self-heal and an import
    plan with a capturing `slog` handler; each emits exactly one line with the fields set, and no
    value contains `/` except the image reference host `op-images.invalid`.
  - `TestAgentImageLogNoPaths`: an import failure line has no attribute value containing the
    images root.
  - `TestRolloutPassesHaveSpans`: with an in-memory span recorder installed through
    `tracing.Setup`, one loop pass yields one span per pass method
    (`ApplyQueuedImageSwitches` … `DetectWorkloadImageStalls`).
- [ ] **Step 2: Run them to see them fail.** Command: `cd gateway/backend && go test ./internal/portal/
  -run ImageLogLines && go test ./internal/gateway/ -run RolloutPassesHaveSpans && cd ../../server-agent
  && go test ./internal/wlrt/images/ -run AgentImageLogNoPaths`. Expected: FAIL.
- [ ] **Step 3: Implement.** Route the existing ad-hoc log lines of the earlier tasks through the
  helpers.
- [ ] **Step 4: Run the tests to see them pass.** The same commands. Expected: PASS.
- [ ] **Step 5: Commit.**
  `git commit -m "feat(workload): one structured log line and a span per workload image step"`

### Task 38: Phase 5 docs and checkpoint

**Files:**
- Modify: `docs/architecture/cross-cutting/workload-images.md`:
  - the one state model, drift and its bounds, stalls, the problems list, the badge, logs and spans;
  - **the codes table:** every `image.*` code of all phases, plus the `copy.*`, `install.*` and
    `storage.*` codes the chapter uses, each with a fixed operator text and remedy, in the style of
    Workload Containers §10;
  - the failure and restart summary of spec §5.14.
- Modify: `docs/architecture/09-architecture-decisions.md`:
  - **ADR-202:** "Workload images keep one state model with stable codes; drift heals itself at most
    three times a day, and every problem is listed in the portal". Its rejected option: push
    notifications, per spec §8.
- Modify: `docs/architecture/reference/data-model.md` (row 176 and its anchor), `api-surface.md`,
  `openapi.yaml`, `docs/architecture/cross-cutting/telemetry-usage-observability.md` (the log fields
  and spans)
- Remove: the "Later phases" note of Task 8 from the chapter.

- [ ] **Step 1: Write the docs.** Then run `make lint-docs`. Expected: PASS.
- [ ] **Step 2: Run the checks:** the Task 20 list, plus `make sonar-gate` in the background with
  the branch findings. Expected: green, with every branch-attributed finding handled.
- [ ] **Step 3: Update `docs/implementation-status.md`:** all phases done, and the live and
  hardware checks for the Final task. Then commit: `git commit -m "docs: workload image monitoring,
  codes table and ADR-202"`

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
