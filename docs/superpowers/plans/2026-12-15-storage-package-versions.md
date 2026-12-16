# Storage Package Versions, Variants, Shared Packages and GitHub Releases — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give storage-catalog packages a version, variant and platform, add explicit shared packages with dependencies, store identical bytes once (always on storage servers, opt-in via hardlinks on AI servers), and let a storage server fetch GitHub releases manually, with notices or automatically with retention.

**Architecture:** The gateway owns the catalog, the GitHub sources, the scheduler and retention; agents only execute desired-state entries of the existing per-agent transfer document (ADR-133). The storage agent gets a per-volume content store (`.blobs/`) with hard links from package paths; the AI-server agent gets dependency-aware installs, library-path injection with dependency re-verification at start, and an opt-in hardlink store. Everything new on the wire sits behind agent feature flags.

**Tech Stack:** Go (gateway backend: routing/store/portal/gateway; server-agent: storage/install/pkgfmt/runtime/config/agent), SQLite + Postgres migrations, React/TypeScript portal (vitest), Markdown architecture docs.

**Spec:** `docs/superpowers/specs/2026-12-15-storage-package-versions-design.md` (cited as "spec C1…C14", "spec G1…G7" for its goals). Read it before any task. Architecture doc cited as SS§n = `docs/architecture/cross-cutting/storage-servers.md`.

## Global Constraints

- One branch `feat/storage-package-versions`, one PR, phases as commit series. Never commit to `main`.
- Commit messages, code comments and docs in English; no `Co-Authored-By` trailer and no mention of Claude or AI anywhere.
- Never cite `docs/superpowers` from a tracked file outside `docs/superpowers/` (scripts/check-docs.sh check 6). Remove `docs/superpowers/` before opening the PR.
- New migrations are appended to `var migrations` in `gateway/backend/internal/store/migrate.go` (latest shipped: 138). Never edit a shipped migration. This plan uses 139–142.
- New ADRs start at **ADR-152** in `docs/architecture/09-architecture-decisions.md`; amend ADR-133/137/139 with "Amended by" blocks where they change.
- Agent `Version` becomes `"0.34.0"` (`server-agent/internal/agent/agent.go:618`, doc comment explains the bump); every new feature flag has `Since: "0.34.0"` (const `sinceStorageVersions`).
- New agent feature names (declared by the agent): `storage_versions`, `storage_content_store`, `storage_shared_packages`, `storage_github`, `install_dedup_hardlinks`, `installed_verify`. The gateway delivers an entry that needs one only to an agent declaring it; the portal hides what a server cannot do.
- Platform vocabulary is exactly `linux-x86_64`, `linux-aarch64`, `darwin-arm64`, `windows-x86_64`, `''` = unknown (pkgfmt consts). Reserved empty path segment is `_` (not a valid variant or platform value).
- Every new error code: a row in `portalStorageErrRows` (gateway, when HTTP-facing) or `codeMessages` (agent), a row in SS§23 and in `docs/architecture/reference/api-surface.md`, an `errorLabelByCode` entry and de+en i18n keys (`i18n.test.ts` checks parity).
- New agent config keys are **no flag form**, file + env only, documented in `docs/architecture/reference/config-env.md` with "no flag form" in cell 3.
- Archtest allowlists (`server-agent/internal/archtest/arch_test.go` `allowedDeps`, `gateway/backend/internal/archtest/arch_test.go` `allowedDeps`) are updated with every new package or import edge; `TestAllowlistFrozen` fails both ways. `internal/runtime` must not import `internal/install` (use interfaces).
- After adding a `routing.Store` or `portal.API` method, run `go generate ./internal/tracing/...` in `gateway/backend`.
- Gates per task: the touched Go packages' tests; for store changes also the Postgres leg (`OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@127.0.0.1:55432/op_test?sslmode=disable`, container `op-test-pg` already running — never start or stop Docker); frontend: `npx vitest run <files>`, `npm run lint`, `npm run format:check`, `npm run build` (no ES2023 lib methods like `findLast`/`toSorted`); Go: `golangci-lint fmt --diff` and `golangci-lint run` per module; Sonar cognitive complexity ≤ 15 per function.
- Docs are updated in the task that changes the behavior; `./scripts/check-docs.sh` passes after every docs-touching task.
- Spec C13/C14: every new portal route goes through `requireStorageServerItemModule` (storage module switch) and authorizes inside `portal.Service` — reads with `authorizeStorageCatalog`, writes with `authorizeStorageManage`; the GitHub scheduler skips storage servers while the storage module is off.

## Review Focus

1. **Upgrade with existing data:** a gateway and agents carrying pre-feature packages (models without version, binaries without variant/platform, installed copies at legacy paths) keep listing, copying, starting and deleting them unchanged. Pinned in Task 2 (migration test), Task 4 (legacy layout test), Task 5 (legacy final path test), Task 6 (copy of a legacy package).
2. **Crash or power loss in the middle of linking** (storage content-store migration, ingest linking, AI-side adoption): no package file ever disappears or changes bytes; a re-run converges. Pinned in Task 9 and Task 10 (injected failure between steps), Task 26.
3. **Filesystems or layouts without hardlinks** (models and binaries on different volumes, exFAT, `os.Link` returning an error): the operation falls back to a plain file and succeeds; nothing is refused because of the store. Pinned in Task 9 and Task 26 (injected link error).
4. **A dependency changed or removed on the AI server after install:** the dependant's start is refused with `runtime.dependency_mismatch` instead of loading other DLLs from `PATH`. Pinned in Task 14.
5. **Retention with incomplete knowledge:** an AI server whose installed-packages inventory is unknown or stale (agent offline, too old to report it) makes every package potentially in use there; retention removes nothing it cannot prove unused, and GitHub being unreachable or rate-limited marks the source, not a pile of failed jobs. Pinned in Task 22 and Task 23.

---

## Phase 1 — Version, variant, platform

### Task 1: Segment and platform validation (pkgfmt)

**Files:**
- Modify: `server-agent/internal/pkgfmt/names.go`
- Test: `server-agent/internal/pkgfmt/names_test.go`

**Interfaces:**
- Produces: `const EmptySegment = "_"`; `func ValidVariant(s string) bool` (`ValidSegment(s) && s != EmptySegment`); `func ValidPlatform(s string) bool` (one of the four platform consts; `''` is **not** valid here — callers treat `''` as "unset" before calling).

- [ ] **Step 1: Write the failing tests** `TestValidVariant` (true: `cuda-12.4`, `vulkan`, `Q8_0`, `rocm-10.0`; false: `_`, `""`, `.x`, `a/b`) and `TestValidPlatform` (true: the four consts; false: `windows-x64`, `linux-x64`, `_`, `""`).
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/pkgfmt/ -run 'TestValid(Variant|Platform)'` — expect FAIL (undefined).
- [ ] **Step 3: Implement** the const and two functions in `names.go`.
- [ ] **Step 4: Run** the same command — expect PASS.
- [ ] **Step 5: Commit** `feat(agent): validate package variants and platforms`.

### Task 2: Catalog key with variant (gateway store, migration 139)

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (append `{version: 139, name: "storage_package_variant", ...}`), `gateway/backend/internal/store/sqlite_storage_catalog.go` (`storagePackageColumns`, `scanStoragePackage`, `CreateStoragePackage`), `gateway/backend/internal/routing/storage_catalog.go` (`StoragePackage.Variant`), `gateway/backend/internal/routing/memory_storage_catalog.go` (hand-made key check in `CreateStoragePackage`)
- Create: `gateway/backend/internal/store/migration139_storage_package_variant_test.go`
- Test: `gateway/backend/internal/store/storage_catalog_conformance_test.go`, `gateway/backend/internal/store/sqlite_migration_test.go`
- Docs: `docs/architecture/reference/data-model.md` (storage_packages row, key text, migration history heading "139 migrations" and every `#4-migration-history-138-migrations` anchor)

**Interfaces:**
- Produces: `routing.StoragePackage.Variant string` (`''` = unset); uniqueness over `(server_id, kind, category, name, version, variant, platform)`; `ErrStoragePackageExists` unchanged.

Migration 139: add `variant text not null default ''`; replace the inline `unique(server_id, kind, category, name, version)` by a unique index `storage_packages_key` on `(server_id, kind, category, name, version, variant, platform)` — SQLite via a `rawUp` table rebuild following `migration119RawUp` (foreign_keys pragma, `recordRawMigration`), Postgres via dropping the old constraint and creating the index. Existing rows keep `variant=''`, `version` and `platform` as they are.

- [ ] **Step 1: Write the failing tests**
  - `TestStorageCatalogVariantKey` in the conformance file (via `forEachRoutingStore`): two binaries `llama`/`b13335` with variants `cuda-12.4` and `vulkan` both create; a second `cuda-12.4` with the same platform returns `ErrStoragePackageExists`; same variant with platform `linux-x86_64` vs `windows-x86_64` both create; a model `qwen`/version `abc123def456`/variant `Q8_0` and `qwen`/`abc123def456`/`BF16` both create.
  - `TestMigration139KeepsExistingPackages`: migrate to 138, insert a binary (`name=llama, version=b1`) and a model (`version=''`) plus a file row, migrate, assert both rows, their files and `variant=''`; then insert a second binary `llama/b1` with `variant=vulkan` successfully.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/store/ -run 'TestStorageCatalogVariantKey|TestMigration139'` — expect FAIL.
- [ ] **Step 3: Implement** migration 139, the `Variant` field, SQL column list/scan/insert, memory-store key.
- [ ] **Step 4: Run** the same tests, then `go test ./internal/store/... ./internal/routing/...` and the Postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set — expect PASS.
- [ ] **Step 5: Update** data-model.md; run `./scripts/check-docs.sh`.
- [ ] **Step 6: Commit** `feat(gateway): storage package key gains variant and platform (migration 139)`.

### Task 3: Portal requests, DTOs and document carry version, variant, platform

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_uploads.go` (`CreateStorageUploadRequest`, `normalizeStorageUpload`, `normalizeBinaryUpload`, `normalizeModelUpload`, `replaceableFailedPackage`; delete `ErrStorageVersionNotAllowed`), `service_storage_hf.go` (`CreateHFImportRequest` gains `Version`, `Variant`; `validateHFImportNaming`, `hfImportRecords`), `service_storage_catalog.go` (`StoragePackageDTO` gains `variant`; `platform` now from the package row, not only the descriptor), `service_storage_document.go` (`StorageJobSnapshot`, `AgentPackageSpecDTO` gain `variant`, `platform` — additive), `gateway/backend/internal/gateway/portal_storage_endpoints.go` (`portalStorageErrRows`: remove `storage.version_not_allowed`, add `storage.variant_requires_version` 400 and `storage.invalid_platform` 400)
- Test: `service_storage_uploads_test.go`, `service_storage_hf_test.go`, `service_storage_catalog_test.go`, `service_storage_document_test.go`, `gateway/portal_storage_endpoints_test.go`
- Docs: SS§7 key table and routes, SS§10, SS§11, SS§23; api-surface.md storage section; `reference/openapi.yaml` (`storage.version_not_allowed` mention)

**Interfaces:**
- Consumes: `routing.StoragePackage.Variant` (Task 2).
- Produces: `portal.ErrStorageVariantRequiresVersion` (`storage.variant_requires_version`), `portal.ErrStorageInvalidPlatform` (`storage.invalid_platform`); request fields `Variant string`, `Platform string` on upload, `Version string`, `Variant string` on HF import; `StoragePackageDTO.Variant`, `.Platform`; `AgentPackageSpecDTO.Variant`, `.Platform`.

Rules: model version optional (free text, `ValidStorageSegment`); model variant requires version; binary platform must be `''` or valid (`ValidPlatform` mirror in routing — add `routing.ValidStoragePlatform(s string) bool` with the same four values); a descriptor's platform overrides the requested one; HF import version defaults to the first 12 hex characters of the resolved commit when the request leaves it empty (spec G1).

- [ ] **Step 1: Write the failing tests**
  - `TestUploadModelWithVersionAndVariant` (category chat, name `qwen`, version `v2`, variant `Q8_0` → created, DTO shows both).
  - `TestUploadModelVariantRequiresVersion` → `ErrStorageVariantRequiresVersion`.
  - `TestUploadBinaryVariantAndPlatform` (version `b13335`, variant `cuda-12.4`, platform `windows-x86_64`) and `TestUploadBinaryInvalidPlatform` (`windows-x64` → `ErrStorageInvalidPlatform`).
  - `TestReplaceableFailedPackageMatchesFullKey` (a failed `llama/b1/vulkan` does not replace or block `llama/b1/cuda-12.4`).
  - `TestHFImportDefaultsVersionToShortCommit` (commit `0123456789abcdef…` → version `0123456789ab`) and `TestHFImportExplicitVersionAndVariant`.
  - `TestAgentDocumentCarriesVariantAndPlatform` (snapshot and package spec JSON contain `"variant"` and `"platform"`).
  - Endpoint table test: `storage.variant_requires_version` maps to 400.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'Upload|HFImport|ReplaceableFailed|AgentDocument|StorageErr'` — expect FAIL.
- [ ] **Step 3: Implement** the request/DTO/snapshot fields and rules above.
- [ ] **Step 4: Run** `go test ./internal/portal/... ./internal/gateway/...`, `go generate ./internal/tracing/...` if an API method changed — expect PASS.
- [ ] **Step 5: Update** docs; `./scripts/check-docs.sh`.
- [ ] **Step 6: Commit** `feat(portal): versions and variants for models, variants and platforms for binaries`.

### Task 4: Storage-agent layout per spec C1

**Files:**
- Modify: `server-agent/internal/storage/layout.go` (`packageDir`, `archiveFileName`), `catalog.go` (`catalogEntry` gains `Variant`, `Platform`), every `packageDir` caller (`catalog.go`, `install.go`, `hfimport.go`, `serve.go`, `server.go`, `upload.go`), `server-agent/internal/transfer/document.go` (`PackageSpec`, `UploadSession`, `HFImport` gain `Variant`, `Platform`)
- Test: `layout_test.go`, `upload_test.go`, `server_test.go`, `serve_test.go`

**Interfaces:**
- Consumes: `pkgfmt.EmptySegment`, `ValidVariant`, `ValidPlatform` (Task 1).
- Produces: `func packageDir(kind, category, name, version, variant string) (string, error)` (model: `<category>/<name>[/<version>[/<variant>]]`; binary: `binaries/<name>` as today); `func archiveRel(name, version, variant, platform, ext string) (string, error)` (both empty → `binaries/<name>/<version><ext>`; otherwise `binaries/<name>/<version>/<platform|_>/<variant|_><ext>`); `const CodeTargetNested = "storage.target_nested"`.

Nesting rule: before finalizing an ingest, refuse (`storage.target_nested`) when the new package's directory (models) lies inside or contains another catalogued package's directory (use the catalog's entries; a model `qwen` without version and `qwen/v2` nest).

- [ ] **Step 1: Write the failing tests** `TestPackageDirVersionedModel` (table: `''/''` → `chat/qwen`, `v2/''` → `chat/qwen/v2`, `v2/Q8_0` → `chat/qwen/v2/Q8_0`, `''/Q8_0` → error), `TestArchiveRelLegacyAndVariant` (legacy → `binaries/llama/b1.zip`; `cuda-12.4`+`windows-x86_64` → `binaries/llama/b1/windows-x86_64/cuda-12.4.zip`; variant only → `binaries/llama/b1/_/vulkan.tar.gz`), `TestUploadRefusesNestedModel` (existing `chat/qwen` legacy model, upload `qwen` version `v2` → job failed `storage.target_nested`), `TestServeLegacyBinaryUnchanged` (a pre-existing `binaries/llama/b1.zip` package is still served and deleted).
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/storage/ -run 'PackageDir|ArchiveRel|Nested|LegacyBinary'` — expect FAIL.
- [ ] **Step 3: Implement** the layout functions, nesting check and document fields; update all callers.
- [ ] **Step 4: Run** `go test ./internal/storage/... ./internal/transfer/...` — expect PASS.
- [ ] **Step 5: Commit** `feat(agent): storage layout for versioned models and binary variants`.

### Task 5: AI-server final paths, nesting refusal and ledger shape

**Files:**
- Modify: `server-agent/internal/install/lifecycle.go` (`finalPath`, `admit`, `codeMessages`), `finalize.go` (`moveLocked` re-check), `installer.go` (`Record.Variant`), `ledger.go` (`validInstallShape` accepts the new depths, `validateV2Fields`), `inventory.go`, `server-agent/internal/sample/sample.go` (`InstalledPackage.Variant`)
- Test: `installer_test.go`, `ledger_test.go`, `inventory_test.go`

**Interfaces:**
- Consumes: Task 4 document fields.
- Produces: `type placeSpec struct{ Kind, Category, Name, Version, Variant string; Shared bool }` (Shared used from Task 13); `func finalPath(t *WSLTarget, p placeSpec) (string, error)` (binary `<name>/<version>[/<variant>]`, model `<category>/<name>[/<version>[/<variant>]]`); `const CodeTargetNested = "install.target_nested"`; `Record.Variant string`; `sample.InstalledPackage.Variant string`.

Nesting: admission and the final rename refuse a final path inside, or containing, any ledger record's directory (reuse `nestsWithAny`), code `install.target_nested`. Legacy records and paths are untouched.

- [ ] **Step 1: Write the failing tests** `TestFinalPathVariants` (table incl. legacy), `TestAdmitRefusesNestedInstall` (record `chat/qwen` exists → copy of `qwen/v2` fails `install.target_nested`; and reverse: record `chat/qwen/v2` exists → legacy `qwen` fails), `TestLedgerAcceptsVariantRecord` (record at `binaries/llama/b1/vulkan` round-trips through save/open), `TestLegacyRecordStillVerifies`, `TestInventoryReportsVariant`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/install/ -run 'FinalPath|Nested|VariantRecord|LegacyRecord|InventoryReportsVariant'` — expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/install/... ./internal/sample/...` — expect PASS.
- [ ] **Step 5: Docs:** SS§16.4 (final paths, nesting), SS§17 (record field), SS§23 code. Commit `feat(agent): install versioned and variant packages side by side`.

### Task 6: Copy verdicts, feature flag `storage_versions`, agent 0.34.0

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_copies.go` (`copyPackageVerdict`: platform check also for a non-descriptor platform), `service_installed_packages.go` (`installedCopyVerdict` key includes `Variant`), `gateway/backend/internal/routing/installed_packages.go` (`InstalledPackage.Variant`), `gateway/backend/internal/gateway/agent_ingest_installed.go`, `service_storage_document.go` (`AgentFeatureStorageVersions = "storage_versions"`; a package with non-empty variant, a versioned model or a non-descriptor platform is delivered only to agents declaring it, else copy verdict `copy.agent_too_old` — reuse the existing too-old reason), `server-agent/internal/agent/features.go` (`FeatureStorageVersions`, `sinceStorageVersions = "0.34.0"`; the existing reason for an agent lacking a feature is reused — look it up next to `CopyReasonCollision`), `server-agent/internal/agent/agent.go` (`Version = "0.34.0"`)
- Test: `service_storage_copies_test.go`, `service_installed_packages_test.go`, `service_storage_document_test.go`, `server-agent/internal/agent/features_test.go`
- Docs: SS§16.1 verdict table, SS intro feature-flag paragraph, ADR-152 "Packages carry version, variant and platform; set fields add path segments that never nest" (new)

**Interfaces:**
- Consumes: Tasks 2–5.
- Produces: `portal.AgentFeatureStorageVersions`; agent `FeatureStorageVersions`.

- [ ] **Step 1: Write the failing tests** `TestPlatformWithoutDescriptorStaysNativeOnly` (binary with platform `linux-x86_64` and no descriptor → a WSL target verdict refuses it exactly as a legacy package today, spec C3), `TestCopyRefusesPlatformMismatchWithoutDescriptor` (binary platform `windows-x86_64`, target reports linux → `copy.platform_mismatch`), `TestCopyLegacyPackageUnchanged` (no variant/platform → eligible as before), `TestInstalledVerdictDistinguishesVariant` (target holds `llama/b1/vulkan`; copying `llama/b1/cuda-12.4` is eligible, not a collision), `TestVariantPackageNeedsStorageVersionsFeature`, `TestFeatureRegistry` stays green with Version 0.34.0.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ -run 'Copy|InstalledVerdict|StorageVersionsFeature'` and `cd server-agent && go test ./internal/agent/` — expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./...` in both modules (gateway/backend, server-agent) — expect PASS; run both archtests.
- [ ] **Step 5: Commit** `feat: copy verdicts and agent feature for versioned packages`.

### Task 7: Portal UI for version, variant and platform

**Files:**
- Modify: `gateway/frontend/src/api/storage.ts` (types `StoragePackage.variant`, `.platform`; `StorageUploadRequest.variant/platform`; `HFImportRequest.version/variant`; `InstalledPackage.variant`), `components/StorageUploadDialog.tsx`, `components/storagePackageName.ts`, `components/HFImportDialog.tsx`, `components/StorageCatalogSection.tsx`, `components/InstalledPackagesSection.tsx`, `components/CopyPackageDialog.tsx`, `components/shared/format.ts` (`errorLabelByCode`: drop `storage.version_not_allowed`, add `storage.variant_requires_version`, `storage.invalid_platform`, `storage.target_nested`, `install.target_nested`), `src/i18n.ts` (de+en)
- Test: matching `*.test.tsx` / `storagePackageName.test.ts`, `api/storage.test.ts`

**Interfaces:**
- Consumes: DTO/request fields from Task 3.
- Produces: `parseArchiveName(file: string): {name: string; version: string; variant: string; platform: string}` in `storagePackageName.ts` (replaces `packageNameFromArchive` uses; llama.cpp pattern `llama-<build>-bin-<os>-<variant…>-<arch>` → name `llama`, version `<build>`, variant e.g. `cuda-12.4`, platform via the mapping of spec C3; otherwise the old name/version split with empty variant/platform).

UI rules: upload dialog shows version (optional for models), variant (optional; for models disabled until a version is typed), platform select (`unknown` + the four values) for binaries; HF dialog shows version pre-filled with the 12-char commit and an optional variant; the catalog groups rows by name, then version, then variant (one row per package, grouped visually with indented sub-rows or a group header — implementer's choice, consistent with `ListTable`).

- [ ] **Step 1: Write the failing tests** `parseArchiveName` table (`llama-b13335-bin-win-cuda-12.4-x64.zip` → `llama`/`b13335`/`cuda-12.4`/`windows-x86_64`; `llama-b13335-bin-ubuntu-vulkan-x64.tar.gz` → `…/vulkan/linux-x86_64`; `llama-b13335-bin-macos-arm64.tar.gz` → variant `''`, `darwin-arm64`; `llama-b6100-bin-ubuntu-x64.zip` → variant `''`, `linux-x86_64`; `whisper-1.7.1.zip` → `whisper`/`1.7.1`/`''`/`''`); dialog tests: model variant disabled without version; HF version prefilled with 12 chars; catalog shows two variants of one version grouped; error labels for the new codes.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/storagePackageName.test.ts src/components/StorageUploadDialog.test.tsx src/components/HFImportDialog.test.tsx src/components/StorageCatalogSection.test.tsx` — expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** those tests plus `npx vitest run`, `npm run lint`, `npm run format:check`, `npm run build` — expect PASS.
- [ ] **Step 5: Commit** `feat(portal-ui): version, variant and platform in the storage catalog`.

## Phase 2 — Storage-side content store

### Task 8: Link-count helper package `fsx`

**Files:**
- Create: `server-agent/internal/fsx/linkcount.go`, `linkcount_unix.go` (`//go:build !windows`, `syscall.Stat_t.Nlink`), `linkcount_windows.go` (`GetFileInformationByHandle` → `NumberOfLinks`), `linkcount_test.go`
- Modify: `server-agent/internal/archtest/arch_test.go` (`allowedDeps["internal/fsx"]`)

**Interfaces:**
- Produces: `func LinkCount(f *os.File) (uint64, error)`; `func IsLinkUnsupported(err error) bool` (true for cross-device and "not supported" link errors on all platforms, so callers fall back to copying).

- [ ] **Step 1: Write the failing test** `TestLinkCount` (a fresh file → 1; after `os.Link` → 2 on both names; after removing one → 1) and `TestIsLinkUnsupported` (wraps `syscall.EXDEV` → true; `os.ErrNotExist` → false).
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/fsx/` — FAIL. Also cross-compile `GOOS=windows go vet ./internal/fsx/`.
- [ ] **Step 3: Implement.** **Step 4:** tests PASS, `go test ./internal/archtest/` PASS.
- [ ] **Step 5: Commit** `feat(agent): file link counts and link-support detection`.

### Task 9: Content store on the storage agent

**Files:**
- Create: `server-agent/internal/storage/blobs.go`, `blobs_test.go`
- Modify: `server-agent/internal/storage/install.go` (`moveStagedIntoPlace` uses the store), `server.go` (`deletePackage`/`removePackageDirs` release links; sweep after delete), `catalog.go` (manifest mtime refreshed after linking), `upload.go`/`hfimport.go` only if they bypass `moveStagedIntoPlace`
- Modify: archtest (`internal/storage` → `internal/fsx`)

**Interfaces:**
- Consumes: `fsx.LinkCount`, `fsx.IsLinkUnsupported` (Task 8).
- Produces: `type blobStore struct` with `func newBlobStore(root *os.Root) *blobStore`; `func (b *blobStore) Place(stagedRel, finalRel, sha256 string) error` (blob absent → rename staged to `.blobs/sha256/<aa>/<sha256>`; present → drop staged; then `root.Link(blob, finalRel)`; on `IsLinkUnsupported` → rename staged to finalRel as today); `func (b *blobStore) Release(finalRel string) error` (unlink only); `func (b *blobStore) Sweep() (removed int, err error)` (removes blobs whose link count is 1). One store per storage root (`binaries_dir`, `models_dir`).

Blobs are written once, never opened for writing again; a placed final file is never truncated.

- [ ] **Step 1: Write the failing tests** `TestBlobStorePlaceDeduplicates` (two packages with an identical file → same inode, link count 3 incl. blob), `TestBlobStoreReleaseKeepsOtherPackage`, `TestBlobStoreSweepRemovesOrphans`, `TestBlobStoreFallsBackWithoutLinks` (inject a link func returning `syscall.EXDEV` → final file exists as a regular file with the right bytes, no error), `TestBlobStoreCrashBetweenBlobAndLink` (inject failure after the blob rename and before the link → staged gone, blob present, re-running `Place` with the job's recovery path links the final file; no bytes lost), `TestIdenticalCudartArchivesStoredOnce` (two binary uploads with byte-identical archives under different versions share one inode).
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/storage/ -run 'BlobStore|IdenticalCudart'` — FAIL.
- [ ] **Step 3: Implement** `blobs.go` and wire it into finalize and delete (sweep after each delete).
- [ ] **Step 4: Run** `go test ./internal/storage/... ./internal/archtest/` — PASS.
- [ ] **Step 5: Commit** `feat(agent): storage servers keep identical files once`.

### Task 10: Migrating existing packages into the content store, feature `storage_content_store`

**Files:**
- Modify: `server-agent/internal/storage/server.go` (start-up pass after `openStorageRoot`), `blobs.go` (`func (b *blobStore) Adopt(finalRel, sha256 string) error`: blob absent → `root.Link(finalRel, blob)`; blob present and a different inode → link blob to `finalRel + ".op-adopt"` then rename over `finalRel`), `server-agent/internal/agent/features.go` (`FeatureStorageContentStore`)
- Test: `blobs_test.go`, `server_test.go`
- Docs: SS§7 (`.blobs/`), SS§4 directories, SS§13 drift note (mtime refresh), ADR-153 "Storage servers keep a per-volume content store of hard links" 

**Interfaces:**
- Consumes: Task 9.
- Produces: `blobStore.Adopt`; the start-up pass `func (s *Server) adoptCatalog(ctx context.Context) error` — idempotent, removes leftover `*.op-adopt` files first, verifies the file's SHA-256 against the manifest before adopting (a mismatch is left alone and reported by drift as today).

- [ ] **Step 1: Write the failing tests** `TestAdoptCatalogLinksIdenticalFiles` (two pre-existing packages with an identical file become one inode; manifests still verify), `TestAdoptCatalogIsIdempotent`, `TestAdoptCatalogCleansLeftoverTempAfterCrash` (pre-create `x.op-adopt` → removed, `x` intact), `TestAdoptCatalogSkipsHashMismatch`.
- [ ] **Step 2: Run** `go test ./internal/storage/ -run AdoptCatalog` — FAIL.
- [ ] **Step 3: Implement** and declare the feature.
- [ ] **Step 4: Run** `go test ./internal/storage/... ./internal/agent/...` — PASS.
- [ ] **Step 5: Docs** + `./scripts/check-docs.sh`. Commit `feat(agent): adopt existing storage packages into the content store`.

## Phase 3 — Shared packages

### Task 11: Shared marker and dependencies in the catalog (migration 140)

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (140 `storage_shared_packages`: `storage_packages.shared boolean not null default false`; table `storage_package_deps(package_id text not null references storage_packages(id) on delete cascade, shared_package_id text not null references storage_packages(id), primary key(package_id, shared_package_id))`), `routing/storage_catalog.go` (`StoragePackage.Shared bool`, `StoragePackage.Deps []string` sorted; methods below), `routing/memory_storage_catalog.go`, `store/sqlite_storage_catalog.go`
- Create: `store/migration140_storage_shared_packages_test.go`
- Test: conformance file
- Docs: data-model.md

**Interfaces:**
- Produces: `StorageCatalogStore.SetStoragePackageDeps(ctx context.Context, packageID string, sharedIDs []string) error` (replaces the set); `StorageCatalogStore.StoragePackageDependants(ctx context.Context, sharedID string) ([]string, error)`; `StoragePackage`/`StoragePackagesByServer` return `Shared` and `Deps`.

- [ ] **Step 1: Failing tests** `TestStoragePackageDepsRoundTrip`, `TestStoragePackageDependants`, `TestDeletingDependantCascadesDeps`, `TestMigration140DefaultsNotShared`.
- [ ] **Step 2–4:** run `go test ./internal/store/ -run 'Deps|Dependants|Migration140'` (FAIL → implement → PASS incl. Postgres leg); `go generate ./internal/tracing/...`.
- [ ] **Step 5: Commit** `feat(gateway): shared storage packages and dependencies (migration 140)`.

### Task 12: Portal rules for shared packages and dependency-aware copies

**Files:**
- Modify: `portal/service_storage_uploads.go` + `service_storage_hf.go` (request field `Shared bool`), `service_storage_catalog.go` (DTO `shared`, `dependencies`, `dependants`; delete rule), new file `portal/service_storage_deps.go` (`SetStoragePackageDependencies`), `service_storage_copies.go` (`CreateCopyJobs` adds missing dependencies first; WSL refusal), `service_storage_document.go` (`AgentPackageSpecDTO.Shared`, `AgentCopyJobDTO.Dependencies []string` = dependency package ids; `AgentFeatureSharedPackages = "storage_shared_packages"`), `gateway/portal_storage_endpoints.go` (route `PUT /api/portal/storage-servers/{id}/packages/{pkg}/dependencies`, error rows)
- Test: new `service_storage_deps_test.go`, `service_storage_copies_test.go`, `service_storage_catalog_test.go`, endpoints test
- Docs: SS new §7.1 "Shared packages", SS§16.1, SS§23, api-surface.md

**Interfaces:**
- Consumes: Task 11.
- Produces: `func (s *Service) SetStoragePackageDependencies(ctx context.Context, actor Actor, serverID, packageID string, sharedIDs []string) (StoragePackageDTO, error)`; errors `storage.package_in_use` (409, deleting a shared package with dependants), `storage.invalid_dependency` (400: not shared, not ready, other server, kind differs, platform differs when both set, a shared package depending on anything); copy reasons `copy.dependencies_unsupported` (WSL target) and `copy.dependency_failed` (a dependency's job failed → the dependant's job fails with it).

Copy semantics: for each dependency not installed on the target (installed inventory, matching key and digest), create a copy job for it before the dependant's; the dependant's agent entry lists the dependency package ids; the agent admits it only after those records exist (Task 13).

- [ ] **Step 1: Failing tests** `TestSetDependenciesValidates` (table of the refusals above), `TestDeleteSharedPackageWithDependantsRefused`, `TestCopyAddsMissingDependencyJobs` (shared cudart not on target → two jobs, dependant lists it), `TestCopySkipsInstalledDependency`, `TestCopyWithDependenciesToWSLRefused`, `TestDependencyFailureFailsDependant`, `TestSharedNeedsFeature`.
- [ ] **Step 2–4:** `go test ./internal/portal/ ./internal/gateway/ -run 'Dependenc|SharedPackage|Copy'` FAIL → implement → PASS; tracing regenerate.
- [ ] **Step 5: Commit** `feat(portal): shared packages, dependencies and dependency-aware copies`.

### Task 13: Agent installs shared packages and dependants

**Files:**
- Modify: `server-agent/internal/transfer/document.go` (`PackageSpec.Shared`, `CopyJob.Dependencies []string`), `install/lifecycle.go` (`finalPath` puts `Shared` below `.shared/`; `admit` waits: report `queued` with reason `install.dependency_pending` until every dependency id has a committed record), `install/installer.go` (`Record.Shared bool`, `Record.Dependencies []string`, `Record.AsDependency bool` = installed only because a dependant needed it), `install/delete.go` (`packageInUse`: a shared record with installed dependants is refused `install.package_in_use`; after removing a dependant, remove shared records with `AsDependency` and no remaining dependants), `install/inventory.go` + `sample.InstalledPackage` (`Shared`, `Dependencies`), `server-agent/internal/agent/features.go` (`FeatureSharedPackages`)
- Test: `installer_test.go`, `delete_test.go`, `inventory_test.go`, `ledger_test.go`

**Interfaces:**
- Consumes: Task 5 `placeSpec.Shared`.
- Produces: `Record.Shared`, `Record.Dependencies`, `Record.AsDependency`; codes `install.dependency_pending` (queued reason), `install.package_in_use`.

- [ ] **Step 1: Failing tests** `TestSharedPackageInstallsBelowShared` (`.shared/cudart/b1/cuda-12.4`), `TestDependantWaitsForDependency`, `TestDeleteSharedWithDependantRefused`, `TestLastDependantRemovesAutoInstalledShared`, `TestExplicitlyInstalledSharedSurvivesDependantDelete`, `TestInventoryReportsSharedAndDeps`.
- [ ] **Step 2–4:** `cd server-agent && go test ./internal/install/ -run 'Shared|Dependan'` FAIL → implement → PASS; `go test ./internal/install/... ./internal/transfer/...`.
- [ ] **Step 5: Docs** SS§16.4, SS§17, SS§19. Commit `feat(agent): install shared packages once and keep them while needed`.

### Task 14: Library-path injection and dependency re-verification at start

**Files:**
- Modify: `server-agent/internal/pkgfmt/descriptor.go` (`Descriptor.LibraryDirs []string` json `library_dirs`, each a `ValidRelPath`), `install/ledger.go` (`func (l *Ledger) LibraryDirs(binary string) ([]string, error)`), `runtime/policy_local.go` (new interface + use in the start path), `runtime/manager.go` (apply before `cmd.Env = env`), `server-agent/main.go` (wire the ledger as `DependencyResolver` whenever it opened, independent of `runtime_allow_installed_binaries`)
- Create: `server-agent/internal/runtime/libpath.go`, `libpath_test.go`
- Test: `install/ledger_test.go`, `runtime/policy_local_test.go`
- Docs: SS§18 (scope: any start of a ledger file), SS§20.1 (`library_dirs`), security chapter (C5/C6), ADR-154 "Dependants start with their shared libraries on the library path, re-verified like the binary", amend ADR-137

**Interfaces:**
- Consumes: Task 13 records.
- Produces: in `runtime`: `type DependencyResolver interface { LibraryDirs(binary string) ([]string, error) }` (returns `nil, nil` when `binary` is no ledger file); `func injectLibraryDirs(env []string, goos string, dirs []string) []string` (prepends to `PATH` with `;` on windows, `LD_LIBRARY_PATH` with `:` on linux, `DYLD_LIBRARY_PATH` on darwin; keeps the existing value after the new dirs; case-insensitive `PATH` lookup on windows). Ledger `LibraryDirs` re-hashes each dependency record (same check as `VerifyInstalledBinary` for a package) and returns `runtime.dependency_mismatch` (as `*install.Error` with that code) on a missing or changed dependency; dirs = shared package root + its descriptor's `library_dirs`, absolute, all under the install directories.

- [ ] **Step 1: Failing tests** `TestInjectLibraryDirs` (table for the three GOOS values, existing value kept, empty dirs → env unchanged), `TestLedgerLibraryDirsReturnsSharedRoots`, `TestLedgerLibraryDirsRefusesChangedDependency` (modify one byte of a cudart DLL → `runtime.dependency_mismatch`), `TestLedgerLibraryDirsRefusesMissingDependency`, `TestLibraryDirsIgnoresNonLedgerBinary`, `TestStartInjectsDependencyDirsWithoutOptIn` (allowlisted binary under the install dir, opt-in off → env contains the shared dir), `TestStartRefusedOnDependencyMismatch`.
- [ ] **Step 2–4:** `go test ./internal/runtime/ ./internal/install/ ./internal/pkgfmt/ -run 'LibraryDirs|InjectLibrary|Dependency'` FAIL → implement → PASS; `go test ./internal/archtest/` (no runtime→install edge).
- [ ] **Step 5: Commit** `feat(agent): start dependants with verified shared libraries on the library path`.

### Task 15: Portal UI for shared packages

**Files:**
- Modify: `api/storage.ts` (`shared`, `dependencies`, `dependants`; `setStoragePackageDependencies`), `StorageUploadDialog.tsx` + `HFImportDialog.tsx` (shared checkbox), `StorageCatalogSection.tsx` (shared badge, dependency editor action listing ready shared packages of the same kind and compatible platform, dependants count, delete error label), `InstalledPackagesSection.tsx` (shared badge, dependencies, shared model file path shown with a copy button), `CopyPackageDialog.tsx` (lists dependencies that will be installed too; WSL refusal label), `format.ts`, `i18n.ts`
- Test: matching test files

- [ ] **Step 1: Failing tests** shared checkbox sends `shared: true`; dependency editor saves selected ids; deleting a shared package with dependants shows the `storage.package_in_use` label; copy dialog lists the dependency; installed view shows the shared model path.
- [ ] **Step 2–4:** vitest FAIL → implement → PASS; lint, format:check, build.
- [ ] **Step 5: Commit** `feat(portal-ui): shared packages and dependencies`.

## Phase 4 — Compare, extract, check on new

### Task 16: Content history, compare and suggestions (migration 141)

**Files:**
- Modify: `store/migrate.go` (141 `storage_package_contents`: table `storage_package_contents(package_id text not null references storage_packages(id) on delete cascade, digest text not null, created_at, primary key(package_id, digest))`, backfilled with each ready package's current digest; `storage_package_files.upstream_sha256 text not null default ''`), routing + store (`AddStoragePackageContent`, `StoragePackageContentDigests(ctx, packageID) ([]string, error)`), `portal/service_installed_packages.go` (`installedCopyVerdict`: same package id and a digest from the history → state `installed_earlier`, not `copy.collision`), new `portal/service_storage_compare.go`, endpoints (`POST /api/portal/storage-servers/{id}/compare`)
- Create: `store/migration141_storage_package_contents_test.go`, `portal/service_storage_compare_test.go`
- Docs: data-model.md, SS§16.1 verdict, SS new §7.2 "Compare and extract", api-surface.md

**Interfaces:**
- Produces: `func (s *Service) CompareStoragePackages(ctx context.Context, actor Actor, serverID string, packageIDs []string) (StorageCompareDTO, error)` with `StorageCompareDTO{Common []StorageCommonFileDTO}` and `StorageCommonFileDTO{SHA256 string; Size int64; Paths map[string]string /* package id → rel path (model file or archive entry) */}`; at least 2 ids, same server and kind, else 400 `storage.compare_invalid`. Binaries compare archive entries (`entries_json` per-entry SHA-256), models compare files. `StoragePackageDTO.SharedSuggestions []StorageSharedSuggestionDTO{SharedID string; Files []string /* sha256 */}`: shared packages (same server and kind, not already a dependency) holding at least one of this package's file/entry hashes.

- [ ] **Step 1: Failing tests** `TestCompareModelsFindsCommonMmproj` (BF16 and Q8 packages share `mmproj-BF16.gguf` → one common entry with both paths), `TestCompareBinariesUsesArchiveEntries`, `TestCompareRefusesMixedKinds`, `TestSharedSuggestionsListsMatchingSharedPackage`, `TestInstalledEarlierContentIsNotCollision`, `TestMigration141BackfillsCurrentDigest`.
- [ ] **Step 2–4:** FAIL → implement → PASS (incl. Postgres leg); tracing regenerate.
- [ ] **Step 5: Commit** `feat(portal): compare packages, suggest shared packages, accept earlier installed content`.

### Task 17: Extract job (models re-link, binaries repack)

**Files:**
- Create: `portal/service_storage_extract.go` (+ test), `server-agent/internal/storage/extract.go` (+ test)
- Modify: `routing/storage_catalog.go` (job kind `StorageJobExtract = "storage_extract"`), `portal/service_storage_document.go` (`AgentStorageSectionDTO.Extracts []AgentExtractDTO`), `server-agent/internal/transfer/document.go` (`StorageSection.Extracts []Extract`), `server-agent/internal/storage/server.go` (`Apply` runs extracts), `server-agent/internal/pkgfmt/` (a `Repack(src, dst, drop map[string]bool) (Listing, error)` helper for zip and tar.gz), endpoints (`POST /api/portal/storage-servers/{id}/extract`)
- Docs: SS §7.2, SS§12 job kinds, SS§23, api-surface.md, ADR-155 "Extraction creates shared packages; shared packages never change content" 

**Interfaces:**
- Consumes: Tasks 9, 11, 16.
- Produces: `func (s *Service) ExtractToSharedPackage(ctx context.Context, actor Actor, serverID string, req ExtractRequest) (StorageJobDTO, error)` with `ExtractRequest{PackageIDs []string; Files []string /* sha256 */; ExistingSharedID string; New *NewSharedPackage /* name, version, variant, platform, category */}`. Exactly one of `ExistingSharedID`/`New`; an existing target must already hold every file (spec C9) else 400 `storage.extract_invalid`; the files must be common to all listed packages. While the job runs the packages are busy (`storage.package_busy`). Requires the storage agent to declare `storage_content_store` (gateway const `AgentFeatureStorageContentStore = "storage_content_store"`), else 409 `storage.agent_too_old`-style refusal using the existing feature-missing error. Outcome: new shared package row `ready` (when `New`), originals' files/digests updated, `AddStoragePackageContent` for each original's new digest, dependencies added, archive files keep `upstream_sha256`.
- Agent: models — the shared package's files are placed by linking the existing blobs (no copy), the originals' paths are released and their manifests rewritten; binaries — `Repack` writes new archives without the extracted entries plus one shared archive with them, all through staging and the content store, then manifests and report.

- [ ] **Step 1: Failing tests** gateway: `TestExtractCreatesSharedAndDependencies`, `TestExtractIntoExistingRequiresAllFiles`, `TestExtractFilesMustBeCommon`, `TestExtractRecordsNewDigestsInHistory`; agent: `TestExtractModelRelinksWithoutCopy` (same inode before/after), `TestExtractBinaryRepacksArchives` (new archives lack the entries, shared archive holds them, listings verify), `TestExtractFailureLeavesPackagesIntact`.
- [ ] **Step 2–4:** FAIL → implement → PASS in both modules; archtests.
- [ ] **Step 5: Commit** `feat: extract common files into a shared package`.

### Task 18: Portal UI for compare, extract and suggestions

**Files:** `api/storage.ts` (`compareStoragePackages`, `extractToSharedPackage`), `StorageCatalogSection.tsx` (multi-select + "Compare"), new `components/StorageCompareDialog.tsx` (+ test; lists common files, choose existing shared package (only those holding all selected files) or new name/version/variant/platform, starts the extract job), suggestion banner on a package row ("3 files already in shared package X — use it" → extract into existing), `StorageJobsSection.tsx` (extract job label), `format.ts`, `i18n.ts`.

- [ ] **Step 1: Failing tests** compare dialog renders the common mmproj; existing-target list filters packages missing a file; suggestion action posts `ExistingSharedID`; job list labels `storage_extract`.
- [ ] **Step 2–4:** vitest FAIL → implement → PASS; lint, format:check, build.
- [ ] **Step 5: Commit** `feat(portal-ui): compare packages and extract shared files`.

## Phase 5 — GitHub source, manual

### Task 19: Agent GitHub client, listings and verified downloads

**Files:**
- Create: `server-agent/internal/storage/github.go`, `githubimport.go`, tests
- Modify: `server-agent/internal/transfer/document.go` (`StorageSection.GitHubLists []GitHubList{ID, Repo string}`, `StorageSection.GitHubImports []GitHubImport{JobID, PackageID, Repo, Tag string; AssetID int64; AssetName string; Size int64; SHA256, Name, Version, Variant, Platform string; Shared bool}`; reports carry listings), `server-agent/internal/config/config.go` (`StorageGitHubTokenEnv`, file `storage_github_token_env`, env `OP_AGENT_STORAGE_GITHUB_TOKEN_ENV`, validated like `storageHFTokenEnvRE`), `server-agent/internal/agent/features.go` (`FeatureStorageGitHub`)
- Docs: config-env.md row (no flag form), SS new §11.1 "GitHub releases", SS§23, ADR-156 "Storage servers fetch GitHub release assets, verified by GitHub's per-asset SHA-256"

**Interfaces:**
- Produces: `func newGitHubClient(apiBase, tokenEnv string) *githubClient` (apiBase fixed `https://api.github.com` in production, overridable in tests); `func (c *githubClient) ListReleases(ctx context.Context, repo string, limit int) ([]ghRelease, error)` (`/repos/{owner}/{repo}/releases?per_page=…`, pre-releases included, newest first by `published_at`); `ghRelease{Tag string; PublishedAt time.Time; Prerelease bool; Assets []ghAsset}`, `ghAsset{ID int64; Name string; Size int64; SHA256 string /* from "digest": "sha256:…", '' if absent */}`; downloads with Range resume like `downloadHFFile`. Codes: `github.host_not_allowed`, `github.asset_no_digest` (import of an asset without digest), `github.digest_mismatch`, `github.rate_limited` (403/429 with `x-ratelimit-remaining: 0`; carries the reset time), `github.not_found`.
- Outbound per spec C10: https only, TLS 1.2+, no proxy, hosts `api.github.com`, `github.com`, `release-assets.githubusercontent.com`, `objects.githubusercontent.com`, ≤ 5 redirects, `Authorization` only to `api.github.com`/`github.com` and dropped on any other host; token from the env var named by `storage_github_token_env`, never logged or reported.

- [ ] **Step 1: Failing tests** (httptest TLS server + host mapping): `TestListReleasesParsesDigest`, `TestDownloadVerifiesDigest`, `TestDownloadRefusesDigestMismatch`, `TestImportRefusesAssetWithoutDigest`, `TestRedirectToUnlistedHostRefused`, `TestTokenNotSentToAssetHost`, `TestRateLimitReported`, `TestGitHubImportPlacesThroughContentStore`, config tests for the env name validation.
- [ ] **Step 2–4:** FAIL → implement → PASS; archtests; `./scripts/check-docs.sh`.
- [ ] **Step 5: Commit** `feat(agent): list and download GitHub release assets with digest verification`.

### Task 20: Gateway GitHub sources, listings, parser and imports (migration 142)

**Files:**
- Modify: `store/migrate.go` (142 `storage_github`: table `storage_github_sources(id text primary key /* gsr_ + 32 hex */, server_id text not null, repo text not null, mode text not null /* manual|notify|auto */, check_interval_seconds integer not null default 21600, keep_versions integer not null default 3, tracked_json text not null default '[]', state text not null default '', error text not null default '', last_checked_at, available_tag text not null default '', created_at, unique(server_id, repo))`; `storage_packages` gains `gh_repo`, `gh_tag`, `gh_published_at`, `exclude_from_cleanup boolean not null default false`; source value `github`), routing + store (source CRUD: `CreateGitHubSource`, `GitHubSources(ctx, serverID)`, `UpdateGitHubSource`, `DeleteGitHubSource`), new `portal/service_storage_github.go`, new `portal/github_assets.go`, `service_storage_document.go` (lists and imports into the document; `AgentFeatureStorageGitHub`), endpoints: `GET|POST /api/portal/storage-servers/{id}/github/sources`, `PUT|DELETE …/github/sources/{sid}`, `POST …/github/listings` `{repo}`, `GET …/github/listings/{rid}`, `POST …/github/imports`
- Create: migration test, `service_storage_github_test.go`, `github_assets_test.go`
- Docs: data-model.md, SS §11.1, api-surface.md, SS§23

**Interfaces:**
- Produces: `func ParseReleaseAsset(repo, tag, assetName string) AssetGuess` with `AssetGuess{Name, Version, Variant, Platform string; Shared bool; Complete bool}` — llama.cpp rules for `llama-<build>-bin-<os>-<variant…>-<arch>.<ext>` (version = build) and `cudart-llama-bin-<os>-<variant>-<arch>.zip` (name `cudart-llama`, `Shared: true`, version = the CUDA version e.g. `12.4`, variant `cuda-12.4`); OS/arch mapping of spec C3; `Complete` false when name, variant or platform could not be derived (`ui`, `xcframework`, `android`); any other repo: name = repo name, version = tag, rest empty, `Complete` false.
- `func (s *Service) CreateGitHubImport(ctx context.Context, actor Actor, serverID string, req GitHubImportRequest) ([]StorageJobDTO, error)` with `GitHubImportRequest{RequestID, Tag string; Assets []GitHubAssetChoice}` and `GitHubAssetChoice{AssetID int64; Name, Version, Variant, Platform string; Shared bool; DependsOnAssetIDs []int64; DependsOnSharedIDs []string}`; dependencies on assets in the same request are created after those assets are `ready` (job ordering), then `SetStoragePackageDeps`. Produces also `routing.GitHubSource{ID, ServerID, Repo, Mode string; CheckIntervalSeconds, KeepVersions int; Tracked []GitHubTrack; State, Error, AvailableTag string; LastCheckedAt time.Time}` and `routing.GitHubTrack{Pattern, Name, Variant, Platform string; Shared bool}`. Listing DTO assets include `guess AssetGuess` and `suggested_dependencies` (cudart of same platform+variant in the release, or an existing shared package with that name/variant/platform).
- Errors: `storage.github_source_invalid` (400: repo not `owner/repo` of safe segments, interval outside 900…604800 s, keep_versions outside 1…50, mode unknown).

- [ ] **Step 1: Failing tests** parser table (the 37 asset names of llama.cpp b13335 listed in spec research: e.g. `llama-b13335-bin-win-cuda-12.4-x64.zip` → `llama/b13335/cuda-12.4/windows-x86_64`, `llama-b13335-bin-ubuntu-rocm-10.0-x64.tar.gz` → `…/rocm-10.0/linux-x86_64`, `llama-b13335-bin-ubuntu-vulkan-arm64.tar.gz` → `…/vulkan/linux-aarch64`, `cudart-llama-bin-win-cuda-12.4-x64.zip` → shared `cudart-llama/12.4/cuda-12.4/windows-x86_64`, `llama-b13335-ui.tar.gz` → incomplete); `TestGitHubSourceValidation`; `TestGitHubImportCreatesPackagesAndDependencies`; `TestGitHubListingSuggestsCudartDependency`; `TestMigration142`.
- [ ] **Step 2–4:** FAIL → implement → PASS (incl. Postgres); tracing regenerate; gateway archtest.
- [ ] **Step 5: Commit** `feat(portal): GitHub release sources, asset parsing and imports (migration 142)`.

### Task 21: Portal UI for GitHub sources and manual download

**Files:** `api/storage.ts` (sources CRUD, listings, imports), new `components/GitHubSourcesSection.tsx` (+ test) inside the storage server view, new `components/GitHubImportDialog.tsx` (+ test: release list, asset table with pre-filled editable name/version/variant/platform/shared, pre-ticked dependency suggestions, incomplete assets require input), `StorageJobsSection.tsx` (job labels `github_import`), `format.ts`, `i18n.ts`.

- [ ] **Step 1: Failing tests** dialog lists releases and assets with guesses; cudart suggestion pre-ticked; an incomplete asset cannot be submitted until name/variant are typed; submit posts the expected request.
- [ ] **Step 2–4:** vitest FAIL → implement → PASS; lint, format:check, build.
- [ ] **Step 5: Commit** `feat(portal-ui): download GitHub release assets into the storage catalog`.

## Phase 6 — Notify, auto, retention

### Task 22: Scheduler, notices and automatic downloads

**Files:**
- Create: `gateway/backend/internal/portal/service_storage_github_schedule.go` (+ test), `gateway/backend/cmd/gateway/github_sources.go` (a `runLoop` with a 60 s tick calling `Portal.RunGitHubSourceChecks`)
- Modify: `cmd/gateway/main.go` (start the loop), `portal/service_storage_github.go` (listing outcome handling), `api_tracing_gen.go` (regenerate)
- Docs: SS §11.1 modes/interval/notices, operator notes SS§21

**Interfaces:**
- Produces: `func (s *Service) RunGitHubSourceChecks(ctx context.Context, now time.Time) error` — for every source with mode `notify` or `auto` whose `last_checked_at + check_interval` ≤ now and whose storage server declares `storage_github`: create a listing request (at most one outstanding per source). On a listing result: per tracked pattern (`tracked_json`: `[{pattern, name, variant, platform, shared}]`, pattern = asset name with the build/tag replaced by `{build}`), the newest release (by `published_at`, ties by tag) newer than the newest catalogued package for that track → `notify`: set `available_tag`; `auto`: `CreateGitHubImport` with the parser's guess and suggested dependencies, each job snapshot carrying `reason: "auto_download"`. A rate-limited or failed listing sets `state='rate_limited'|'error'` and `error` on the source and creates **no** job; the next due check retries. Turning on `auto` never backfills: the first check only considers the newest release.
- Tracked patterns are set by `UpdateGitHubSource` from a ticked asset list of one release; only `Complete` guesses can be tracked (400 `storage.github_source_invalid` otherwise).

- [ ] **Step 1: Failing tests** `TestDueSourceGetsOneListing`, `TestNotifySetsAvailableTag`, `TestAutoImportsNewestOnly` (three newer releases → imports only the newest), `TestAutoAttachesCudartDependency`, `TestRateLimitedListingMarksSourceWithoutJobs`, `TestUnchangedReleaseDoesNothing`, `TestTrackingRequiresCompleteGuess`.
- [ ] **Step 2–4:** FAIL → implement → PASS.
- [ ] **Step 5: Commit** `feat(gateway): scheduled GitHub checks, notices and automatic downloads`.

### Task 23: Retention with exclusions, in-use and dependency protection

**Files:**
- Modify: `portal/service_storage_github_schedule.go` (`applyRetention` after an auto import finishes), `portal/service_storage_catalog.go` (`SetStoragePackageExcluded`; DTO `exclude_from_cleanup`), `service_storage_jobs.go` (delete job snapshot `reason`: `retention`, `auto_download`), endpoints (`PUT /api/portal/storage-servers/{id}/packages/{pkg}/exclude-from-cleanup` `{excluded}`)
- Docs: SS §11.1 retention, SS§12 job reasons

**Interfaces:**
- Produces: `func (s *Service) applyRetention(ctx context.Context, source GitHubSource) error`: per track `(name, variant, platform)` of the source's packages (`gh_repo` = source repo), sorted by `gh_published_at` desc, keep the newest `keep_versions`; of the rest delete (normal delete job, reason `retention`) those that are **not** installed on any AI server, **not** excluded, and not a dependency of a kept package. "Installed" uses the installed-packages inventory; an AI server managed by this gateway whose inventory is unknown, stale (older than 2 × the agent's report interval) or unsupported counts as "maybe installed" for every package → nothing is deleted while any such server exists, and the source shows `state='retention_blocked'` naming that it waits for inventories. Afterwards a shared package is deleted (reason `retention`) when it has no dependants, is not installed anywhere, not excluded, and was created from this source.
- `func (s *Service) SetStoragePackageExcluded(ctx context.Context, actor Actor, serverID, packageID string, excluded bool) (StoragePackageDTO, error)`.

- [ ] **Step 1: Failing tests** `TestRetentionKeepsNewestPerTrack` (vulkan builds do not displace cuda builds), `TestRetentionSkipsInstalledPackage`, `TestRetentionSkipsExcludedPackage`, `TestRetentionKeepsDependencyOfKeptPackage`, `TestRetentionBlockedByUnknownInventory`, `TestRetentionRemovesOrphanedSharedFromSource`, `TestRetentionJobsCarryReason`.
- [ ] **Step 2–4:** FAIL → implement → PASS; tracing regenerate.
- [ ] **Step 5: Commit** `feat(portal): retention for automatically downloaded builds`.

### Task 24: Portal UI for modes, interval, retention and notices

**Files:** `GitHubSourcesSection.tsx` (mode select, interval input in hours with min/max from the API rules, keep-versions input for `auto`, tracked-assets picker reusing `GitHubImportDialog` in a "track" mode, source state incl. `rate_limited`/`retention_blocked`, notice "b13340 available" with a download action), `StorageCatalogSection.tsx` ("exclude from clean-up" checkbox per package, shown for GitHub packages), `StorageJobsSection.tsx` (reason labels), `format.ts`, `i18n.ts`.

- [ ] **Step 1: Failing tests** mode change saves; interval below 0.25 h is rejected client-side with the server's message; notice shows the tag and opens the import dialog preselected; exclude checkbox calls the endpoint; job rows show "removed by retention".
- [ ] **Step 2–4:** vitest FAIL → implement → PASS; lint, format:check, build.
- [ ] **Step 5: Commit** `feat(portal-ui): GitHub source modes, retention and notices`.

## Phase 7 — AI-side hardlink mode and on-demand verification

### Task 25: Opt-in `install_dedup_hardlinks`

**Files:** `server-agent/internal/config/config.go` (`InstallDedupHardlinks bool`, file `install_dedup_hardlinks`, env `OP_AGENT_INSTALL_DEDUP_HARDLINKS`, no flag), `server-agent/internal/agent/features.go` (`FeatureInstallDedupHardlinks` declared only when the setting is on), config tests, `docs/architecture/reference/config-env.md` (row, "no flag form"), `server-agent/main.go` (pass to `install.Options.DedupHardlinks`).

- [ ] **Step 1: Failing tests** config resolves file and env, default false; feature declared only when on.
- [ ] **Step 2–4:** FAIL → implement → PASS; `./scripts/check-docs.sh` (check 4 must accept the no-flag row).
- [ ] **Step 5: Commit** `feat(agent): local opt-in for hardlinked installs`.

### Task 26: Install-side content store and the ledger link rule

**Files:**
- Create: `server-agent/internal/install/blobs.go`, `blobs_test.go`
- Modify: `install/finalize.go` (after verification and before/at the final rename: adopt each file when `Options.DedupHardlinks` and the package has no install script and the target is not WSL), `install/installer.go` (`RecordFile.Linked bool`), `install/ledger.go` (`checkInstalled`: a file with link count > 1 is accepted only when `Linked` is set and its link count equals 1 + the number of recorded `Linked` paths across records with the same SHA-256 and mode; otherwise refused as today), `install/delete.go` (`removeRecordedFile` unlinks; sweep store entries with link count 1), archtest (`internal/install` → `internal/fsx`)
- Docs: SS§17, SS§18, security chapter (residual risk for models, spec C4), ADR-157 "AI servers may hardlink identical installed files under a local opt-in", amend ADR-137 and ADR-139

**Interfaces:**
- Consumes: `fsx` (Task 8), `Options.DedupHardlinks` (Task 25).
- Produces: `type installBlobs struct` with `func newInstallBlobs(root *os.Root) *installBlobs`; `func (b *installBlobs) Adopt(rel, sha256 string, executable bool) (linked bool, err error)` (store entry `.blobs/sha256/<aa>/<sha256>-x` or `-r`; entry absent → rename the verified file into the store, set read-only (0o555/0o444; Windows read-only attribute), link back; present → link the entry to a temp name next to `rel` and rename over it; `IsLinkUnsupported` → leave the file, `linked=false`); `func (b *installBlobs) Sweep() (int, error)`.

- [ ] **Step 1: Failing tests** `TestDedupLinksIdenticalFilesAcrossPackages` (two builds with an identical `ggml-cuda.dll` share an inode; both verify and start-check), `TestDedupKeepsExecAndNonExecApart`, `TestDedupSkipsScriptPackages`, `TestDedupFallsBackOnLinkError` (injected `EXDEV` → plain file, `Linked=false`, install succeeds), `TestDedupCrashBetweenStoreAndLink` (injected failure → re-run of reconciliation converges, file present and verified), `TestLedgerRefusesForeignHardlink` (an extra hard link created outside the ledger raises the count → verification refuses), `TestDeleteUnlinksAndSweeps` (the other package still verifies), `TestDedupOffBehavesAsBefore`.
- [ ] **Step 2–4:** `cd server-agent && go test ./internal/install/ -run 'Dedup|ForeignHardlink|DeleteUnlinks'` FAIL → implement → PASS; `go test ./internal/install/... ./internal/archtest/`; `GOOS=windows go vet ./internal/install/ ./internal/fsx/`.
- [ ] **Step 5: Commit** `feat(agent): hardlinked installs under the local opt-in`.

### Task 27: On-demand "verify installed package"

**Files:**
- Modify: `portal/service_installed_packages.go` (`VerifyInstalledPackage`), `service_storage_document.go` (`AgentTargetSectionDTO.Verifies []AgentVerifyDTO{JobID, PackageID string}`; feature `installed_verify`), `routing/storage_catalog.go` (job kind `StorageJobInstalledVerify = "installed_verify"`), endpoints (`POST /api/portal/servers/{id}/installed-packages/{pkg}/verify`), agent `transfer/document.go` (`TargetSection.Verifies`), `install/` (run `Reverify` for the record — models included, hashing every file — off the event loop; report `done` or `failed` with `install.verify_mismatch` naming the first mismatching relative path), `agent/features.go` (`FeatureInstalledVerify`), frontend `InstalledPackagesSection.tsx` (action + result), `api/storage.ts`, `format.ts`, `i18n.ts`
- Docs: SS§19, SS§23, api-surface.md

**Interfaces:**
- Produces: `func (s *Service) VerifyInstalledPackage(ctx context.Context, actor Actor, serverID, packageID string) (StorageJobDTO, error)` (same rights as deleting an installed package); code `install.verify_mismatch`.

- [ ] **Step 1: Failing tests** gateway `TestVerifyInstalledPackageCreatesJob`, `TestVerifyNeedsFeature`; agent `TestVerifyModelDetectsChangedByte`, `TestVerifyReportsDone`; frontend action posts and shows the result.
- [ ] **Step 2–4:** FAIL → implement → PASS in all three.
- [ ] **Step 5: Commit** `feat: verify an installed package on demand`.

## Finish

### Task 28: Whole-branch verification and pull request

- [ ] **Step 1:** `cd gateway/backend && go test ./...` with the Postgres DSN set; `cd server-agent && go test ./...`; `cd gateway-connect && go test ./...`; both archtests explicitly; `golangci-lint fmt --diff` and `golangci-lint run` in each Go module; Linux-tagged agent tests in the local `golang:1.26` image if any changed file is Linux-only.
- [ ] **Step 2:** `cd gateway/frontend && npx vitest run && npm run lint && npm run format:check && npm run build`.
- [ ] **Step 3:** `./scripts/check-docs.sh`; `make sonar-gate` (background) and judge branch-attributed findings only.
- [ ] **Step 4:** `git rm -r docs/superpowers` and commit `chore: drop branch-local planning files`; grep the branch for `Co-Authored-By`, `Claude` and `docs/superpowers` (must be empty outside deleted files).
- [ ] **Step 5:** push over SSH (`git push -u git@github.com:JL0R/op-ai-gateway.git feat/storage-package-versions`), open the PR against `main` in English with a substantive body, then `get_status` and enable Auto-fix.
