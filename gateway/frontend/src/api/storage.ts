// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The storage-server catalog, upload, Hugging Face and GitHub import and job
// routes. Mirrors the Go DTOs in portal/service_storage_catalog.go, _jobs.go,
// _uploads.go, _hf.go, _github.go and _document.go (StorageAgentStatusDTO).

import {
  type Fetcher,
  buildQueryString,
  request,
  requestNoContent,
  requestRawBody,
} from './transport';

// The seven model categories (they mirror the routing model roles).
export const STORAGE_MODEL_CATEGORIES = [
  'chat',
  'embedding',
  'reranker',
  'image',
  'asr',
  'tts',
  'other',
] as const;
export type StorageModelCategory = (typeof STORAGE_MODEL_CATEGORIES)[number];

export type StoragePackageKind = 'binary' | 'model' | 'image';
export type StorageArchiveFormat = 'zip' | 'tar.gz' | 'oci';

export interface StoragePackageFile {
  rel_path: string;
  size_bytes: number;
  sha256?: string;
}

export interface StoragePackage {
  id: string;
  kind: string;
  category: string;
  name: string;
  // A model's version is optional; a binary's is required.
  version: string;
  // The build flavour or quantisation; empty when unset.
  variant: string;
  archive_format: string;
  // 'upload', 'hf', 'github' or another source a newer gateway adds.
  source: string;
  hf_repo: string;
  hf_revision: string;
  // A GitHub import's repository, release tag and its publication time.
  gh_repo: string;
  gh_tag: string;
  gh_published_at: string | null;
  // Kept out of the automatic retention of the server's GitHub sources in
  // mode auto (any package may carry it; an operator can still delete it).
  exclude_from_cleanup: boolean;
  // ingesting, ready, failed, deleting ... typed wide on purpose.
  state: string;
  error: string;
  size_bytes: number;
  unpacked_bytes: number;
  files: StoragePackageFile[];
  entry_count: number;
  // Descriptor platform; empty for a legacy package without op-package.json.
  platform: string;
  install_script: boolean;
  entrypoints: string[];
  network: boolean;
  created_at: string;
  // A shared package other packages can depend on. Dependencies are the ids of
  // the shared packages this package depends on, dependants the ids of the
  // packages depending on this shared one.
  shared: boolean;
  dependencies: string[];
  dependants: string[];
  // Shared packages that already hold some of this package's contents (the
  // sha256 of those) and that it does not depend on yet.
  shared_suggestions: StorageSharedSuggestion[];
  // An image package's metadata; absent or null for other kinds and while an
  // image has none yet.
  image?: StorageImage | null;
}

export interface StorageImagePlatform {
  platform: string;
  manifest_digest: string;
  config_digest: string;
  bytes: number;
  layers: number;
  created: string;
}

// The pinned reference is op-images.invalid/<name>@<index digest>.
export interface StorageImage {
  index_digest: string;
  reference: string;
  platforms: StorageImagePlatform[];
  version_label: string;
  // upload or reference_build; built_at and git_revision are a reference build's.
  origin: string;
  built_at: string | null;
  git_revision: string;
}

export interface StorageSharedSuggestion {
  shared_id: string;
  files: string[];
}

export interface StorageAgentStatus {
  effective: boolean;
  declared: boolean;
  binaries_dir: boolean;
  models_dir: boolean;
  listening: boolean;
  tls: boolean;
  hf_token_configured: boolean;
  listen_port: number;
  max_concurrent_transfers: number;
  max_transfer_mbps: number;
  // The storage server's agent can hold a model version, a variant and a
  // platform; false hides those fields in the dialogs.
  versions: boolean;
  // The agent can hold shared packages and dependencies; false hides the
  // shared option and the dependency editor.
  shared_packages: boolean;
  // The agent can list and download GitHub releases; false hides the GitHub
  // sources and their download dialog.
  github: boolean;
  // The agent can hold container image packages (storage_images); false
  // refuses an image upload. Optional so older fixtures compile.
  images?: boolean;
}

// One content (by SHA-256) every compared package holds; paths maps each
// package id to the path of that content in it.
export interface StorageCommonFile {
  sha256: string;
  size: number;
  paths: Record<string, string>;
}

export interface StorageCompare {
  common: StorageCommonFile[];
}

// The coordinates of the shared package an extract creates. Category is a
// model's, platform a binary's ('' inherits the packages' common one).
export interface NewSharedPackage {
  name: string;
  version: string;
  variant: string;
  platform: string;
  category: string;
}

// Exactly one of existing_shared_id and new is sent.
export interface ExtractRequest {
  package_ids: string[];
  files: string[];
  existing_shared_id?: string;
  new?: NewSharedPackage;
}

export interface StorageCatalog {
  packages: StoragePackage[];
  can_manage: boolean;
  status: StorageAgentStatus;
}

export interface StorageJobProgress {
  phase: string;
  bytes_done: number;
  bytes_total: number;
  rate_bps: number;
  eta_seconds: number | null;
  current_file?: string;
  // Why a queued job waits (install.dependency_pending, github.rate_limited);
  // absent otherwise.
  reason?: string;
  // When a GitHub import waiting for the rate limit continues (GitHub's
  // reset); absent otherwise.
  reset_at?: string;
  updated_at: string;
}

export interface StorageJob {
  id: string;
  // upload, hf_import, delete ... typed wide on purpose.
  kind: string;
  // queued, running, done, failed, cancelled ...
  state: string;
  initiated_by: string;
  initiated_by_name: string;
  source_server_id: string;
  target_server_id: string;
  package_id: string;
  error_code: string;
  error_message: string;
  // The job's package snapshot (opaque JSON). Its optional string reason
  // says why the gateway created the job by itself: auto_download for a
  // scheduled GitHub download, retention for a delete of a source's
  // retention (read with jobReason in StorageJobsSection).
  package: unknown;
  bytes_total: number;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
  progress?: StorageJobProgress;
  // A copy's install target: native or wsl:<distro> (absent for other kinds
  // and for an older gateway).
  install_target?: string;
  // The tail of the install script's output; sent only to callers who can
  // manage the server. Free text from the script: render as plain text only.
  script_log?: string;
}

export interface UploadFileRequest {
  rel_path: string;
  size: number;
  // Optional: 64 lowercase hex digits; the agent fails the upload on a mismatch.
  expected_sha256: string;
}

export interface StorageUploadRequest {
  kind: StoragePackageKind;
  // A model's category; '' for a binary.
  category: string;
  name: string;
  // A binary's version (required); a model's is optional.
  version: string;
  // Optional, a safe segment; a model's variant needs a version.
  variant: string;
  // A binary's platform (linux-x86_64 ...); '' when unknown and for a model.
  platform: string;
  // A binary's archive format; '' for a model.
  archive_format: StorageArchiveFormat | '';
  // Makes the package a shared package other packages can depend on.
  shared?: boolean;
  files: UploadFileRequest[];
}

// An image upload: the one archive, image.tar, of an OCI image. The image has
// no category, variant or platform of its own.
export interface StorageImageUploadRequest {
  kind: 'image';
  name: string;
  version: string;
  archive_format: 'oci';
  files: { rel_path: string; size: number }[];
}

export interface StorageUpload {
  job_id: string;
  package_id: string;
  chunk_bytes: number;
  files: UploadFileRequest[];
}

export interface StorageUploadFileStatus {
  rel_path: string;
  received_bytes: number;
  complete: boolean;
}

export interface StorageUploadStatus {
  files: StorageUploadFileStatus[];
  state: string;
  error_code?: string;
}

export interface StorageChunkResult {
  received_bytes: number;
  complete: boolean;
}

export interface HFFile {
  path: string;
  size: number;
  lfs: boolean;
  // False for a path the storage layout cannot hold (e.g. .gitattributes).
  importable: boolean;
}

export interface HFListing {
  request_id: string;
  // pending, ready or failed.
  state: string;
  repo: string;
  revision: string;
  commit: string;
  error_code: string;
  files: HFFile[];
  truncated: boolean;
}

export interface HFListingRequest {
  repo: string;
  revision: string;
}

export interface HFImportRequest {
  request_id: string;
  category: string;
  name: string;
  // The model version ('' to import unversioned) and optional variant.
  version: string;
  variant: string;
  paths: string[];
  // Makes the imported model a shared package.
  shared?: boolean;
}

// One tracked asset of a GitHub source (routing.GitHubTrack).
export interface GitHubTrack {
  pattern: string;
  name: string;
  variant: string;
  platform: string;
  shared: boolean;
}

// A GitHub release source of a storage server (GitHubSourceDTO). Error is a
// code; last_checked_at is null before the first check.
export interface GitHubSource {
  id: string;
  repo: string;
  // manual, notify or auto.
  mode: string;
  check_interval_seconds: number;
  keep_versions: number;
  tracked: GitHubTrack[];
  state: string;
  error: string;
  available_tag: string;
  last_checked_at: string | null;
  created_at: string;
}

// Creates a source: the repository only, the gateway sets the defaults.
export interface GitHubSourceRequest {
  repo: string;
}

// Changes a source (everything but the repository, which never changes).
export interface GitHubSourceUpdate {
  mode: string;
  check_interval_seconds: number;
  keep_versions: number;
  tracked: GitHubTrack[];
}

// What a release asset's name says about its package (portal.AssetGuess): an
// empty field is one the operator fills in; complete when all four resolved.
export interface GitHubAssetGuess {
  name: string;
  version: string;
  variant: string;
  platform: string;
  shared: boolean;
  complete: boolean;
}

// A suggested dependency: an asset of the same release or an existing
// shared package (exactly one is set).
export interface GitHubDependency {
  asset_id?: number;
  shared_id?: string;
}

export interface GitHubAsset {
  id: number;
  name: string;
  size: number;
  sha256: string;
  // False for an asset without a digest or that is no .zip or .tar.gz.
  importable: boolean;
  guess: GitHubAssetGuess;
  suggested_dependencies: GitHubDependency[];
}

export interface GitHubRelease {
  tag: string;
  published_at: string;
  prerelease: boolean;
  assets_truncated: boolean;
  assets: GitHubAsset[];
}

export interface GitHubListing {
  request_id: string;
  // pending, ready or failed.
  state: string;
  repo: string;
  error_code: string;
  // A github.rate_limited listing's reset time, when GitHub said.
  rate_limit_reset: string | null;
  truncated: boolean;
  releases: GitHubRelease[];
}

export interface GitHubListingRequest {
  repo: string;
}

// One asset of an import with its package coordinates. A package depends on
// the existing shared packages depends_on_shared_ids and on the packages the
// shared assets depends_on_asset_ids of the same request become.
export interface GitHubAssetChoice {
  asset_id: number;
  name: string;
  version: string;
  variant: string;
  platform: string;
  shared: boolean;
  depends_on_asset_ids: number[];
  depends_on_shared_ids: string[];
}

export interface GitHubImportRequest {
  request_id: string;
  tag: string;
  assets: GitHubAssetChoice[];
}

// The install target of an AI server's native install directories.
export const COPY_TARGET_NATIVE = 'native';

// One copy target of a package (CopyTargetDTO): an AI server and native or
// one of its WSL distros.
export interface CopyTarget {
  server_id: string;
  name: string;
  // native or wsl:<distro>.
  target: string;
  // native, or the distro of a WSL target.
  target_label: string;
  // The target's package platform; empty when it reports none.
  platform: string;
  // A package without a matching platform is offered natively anyway.
  platform_warning: boolean;
  // A stopped WSL distro whose helper was ok at its last run: the copy starts it.
  distro_stopped?: boolean;
  eligible: boolean;
  // copy.target_not_configured, copy.space_insufficient ... typed wide.
  reason?: string;
  fits?: boolean;
  free_bytes?: number;
  required_bytes?: number;
  // Eligible because the target holds the package only as a shared
  // dependency (or a dependency job of it runs): the copy keeps it installed.
  keep?: boolean;
}

// One requested copy target (CopyTargetRef).
export interface CopyTargetRef {
  server_id: string;
  target: string;
}

// The outcome for one requested target (CopyJobResultDTO): the queued job or
// the code it was refused with.
export interface CopyJobResult {
  target_server_id: string;
  target: string;
  job?: StorageJob;
  error_code?: string;
}

// One package the AI server's agent reports as installed (InstalledPackageDTO).
export interface InstalledPackage {
  install_job_id: string;
  package_id: string;
  // binary | model
  kind: string;
  category: string;
  name: string;
  version: string;
  variant: string;
  digest: string;
  // Absolute path on the AI server (what a runtime spec's binary points at).
  path: string;
  files: number;
  bytes: number;
  installed_at: string;
  // The running delete, else the newest failed/cancelled one.
  delete_job?: StorageJob;
  // The running on-demand verify, else the newest one whatever its outcome
  // (done, or failed install.verify_mismatch with the first mismatching path,
  // relative to the package root, as error_message).
  verify_job?: StorageJob;
  // native or wsl:<distro> (path is then a POSIX path inside the distro).
  target: string;
  // Display-only witness: the digest recomputed from the tree on disk and the
  // install job's (both empty when unknown), and whether the state differs
  // from the install (digests differ, or the verification failed).
  snapshot_digest: string;
  install_snapshot_digest: string;
  state_changed: boolean;
  // Installed from an earlier content of its catalog package (the record's
  // digest is in the package's content history, not its current one).
  installed_earlier?: boolean;
  verification?: InstalledVerification;
  // Installed below .shared; held only as a dependency (removed with its last
  // dependant); the key-and-digest references a dependant needs.
  shared?: boolean;
  as_dependency?: boolean;
  dependencies?: InstalledDependency[];
}

// A dependency reference of an installed package (routing.InstalledDependency).
export interface InstalledDependency {
  kind: string;
  category: string;
  name: string;
  version: string;
  variant: string;
  digest: string;
}

// The agent's last verification result of an installed snapshot package.
export interface InstalledVerification {
  // ok | failed
  state: string;
  // The failure class (failed only): file missing, file changed ...
  class?: string;
  // Since when this result holds; not the time of the last check.
  at: string;
}

export interface InstalledPackages {
  // False: the agent is too old to report installed packages.
  supported: boolean;
  // The agent also declares installed_verify (the Verify action).
  verify_supported?: boolean;
  // The agent's runtime_allow_installed_binaries opt-in.
  allow_installed_binaries: boolean;
  packages: InstalledPackage[];
}

const base = (serverId: string) => `/api/portal/storage-servers/${encodeURIComponent(serverId)}`;

export function storageApi(fetcher: Fetcher) {
  return {
    getStorageCatalog: (serverId: string) =>
      request<StorageCatalog>(fetcher, `${base(serverId)}/packages`),
    deleteStoragePackage: (serverId: string, packageId: string) =>
      request<StorageJob>(fetcher, `${base(serverId)}/packages/${encodeURIComponent(packageId)}`, {
        method: 'DELETE',
      }),
    setStoragePackageDependencies: (serverId: string, packageId: string, dependencies: string[]) =>
      request<StoragePackage>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/dependencies`,
        { method: 'PUT', body: { dependencies } },
      ),
    setStoragePackageExcluded: (serverId: string, packageId: string, excluded: boolean) =>
      request<StoragePackage>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/exclude-from-cleanup`,
        { method: 'PUT', body: { excluded } },
      ),
    compareStoragePackages: (serverId: string, packageIds: string[]) =>
      request<StorageCompare>(fetcher, `${base(serverId)}/compare`, {
        method: 'POST',
        body: { package_ids: packageIds },
      }),
    extractToSharedPackage: (serverId: string, body: ExtractRequest) =>
      request<StorageJob>(fetcher, `${base(serverId)}/extract`, { method: 'POST', body }),
    createStorageUpload: (
      serverId: string,
      body: StorageUploadRequest | StorageImageUploadRequest,
    ) => request<StorageUpload>(fetcher, `${base(serverId)}/uploads`, { method: 'POST', body }),
    getStorageUploadStatus: (serverId: string, jobId: string, signal?: AbortSignal) =>
      request<StorageUploadStatus>(
        fetcher,
        `${base(serverId)}/uploads/${encodeURIComponent(jobId)}`,
        signal ? { signal } : {},
      ),
    putStorageUploadChunk: (
      serverId: string,
      jobId: string,
      index: number,
      offset: number,
      chunk: Blob,
      signal?: AbortSignal,
    ) =>
      requestRawBody<StorageChunkResult>(
        fetcher,
        `${base(serverId)}/uploads/${encodeURIComponent(jobId)}/files/${index}${buildQueryString({ offset })}`,
        { method: 'PUT', body: chunk, ...(signal ? { signal } : {}) },
      ),
    requestHFListing: (serverId: string, body: HFListingRequest) =>
      request<HFListing>(fetcher, `${base(serverId)}/hf/listings`, { method: 'POST', body }),
    getHFListing: (serverId: string, requestId: string) =>
      request<HFListing>(fetcher, `${base(serverId)}/hf/listings/${encodeURIComponent(requestId)}`),
    createHFImport: (serverId: string, body: HFImportRequest) =>
      request<StorageJob>(fetcher, `${base(serverId)}/hf/imports`, { method: 'POST', body }),
    listGitHubSources: async (serverId: string): Promise<GitHubSource[]> => {
      const res = await request<{ data: GitHubSource[] }>(
        fetcher,
        `${base(serverId)}/github/sources`,
      );
      return res.data;
    },
    createGitHubSource: (serverId: string, body: GitHubSourceRequest) =>
      request<GitHubSource>(fetcher, `${base(serverId)}/github/sources`, { method: 'POST', body }),
    updateGitHubSource: (serverId: string, sourceId: string, body: GitHubSourceUpdate) =>
      request<GitHubSource>(
        fetcher,
        `${base(serverId)}/github/sources/${encodeURIComponent(sourceId)}`,
        { method: 'PUT', body },
      ),
    deleteGitHubSource: (serverId: string, sourceId: string) =>
      requestNoContent(
        fetcher,
        `${base(serverId)}/github/sources/${encodeURIComponent(sourceId)}`,
        { method: 'DELETE' },
      ),
    requestGitHubListing: (serverId: string, body: GitHubListingRequest) =>
      request<GitHubListing>(fetcher, `${base(serverId)}/github/listings`, {
        method: 'POST',
        body,
      }),
    getGitHubListing: (serverId: string, requestId: string) =>
      request<GitHubListing>(
        fetcher,
        `${base(serverId)}/github/listings/${encodeURIComponent(requestId)}`,
      ),
    // One job per chosen asset.
    createGitHubImport: async (
      serverId: string,
      body: GitHubImportRequest,
    ): Promise<StorageJob[]> => {
      const res = await request<{ data: StorageJob[] }>(
        fetcher,
        `${base(serverId)}/github/imports`,
        { method: 'POST', body },
      );
      return res.data;
    },
    listStorageJobs: async (
      serverId: string,
      opts: { active?: boolean; limit?: number } = {},
    ): Promise<StorageJob[]> => {
      const res = await request<{ data: StorageJob[] }>(
        fetcher,
        `${base(serverId)}/jobs${buildQueryString({ active: opts.active ? '1' : undefined, limit: opts.limit })}`,
      );
      return res.data;
    },
    listServerStorageJobs: async (
      serverId: string,
      opts: { active?: boolean; limit?: number } = {},
    ): Promise<StorageJob[]> => {
      const res = await request<{ data: StorageJob[] }>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/storage-jobs${buildQueryString({ active: opts.active ? '1' : undefined, limit: opts.limit })}`,
      );
      return res.data;
    },
    listCopyTargets: async (serverId: string, packageId: string): Promise<CopyTarget[]> => {
      const res = await request<{ data: CopyTarget[] }>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/copy-targets`,
      );
      return res.data;
    },
    createCopyJobs: async (
      serverId: string,
      packageId: string,
      targets: CopyTargetRef[],
    ): Promise<CopyJobResult[]> => {
      const res = await request<{ data: CopyJobResult[] }>(
        fetcher,
        `${base(serverId)}/packages/${encodeURIComponent(packageId)}/copies`,
        { method: 'POST', body: { targets } },
      );
      return res.data;
    },
    listInstalledPackages: (serverId: string) =>
      request<InstalledPackages>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/installed-packages`,
      ),
    deleteInstalledPackage: (serverId: string, installJobId: string) =>
      request<StorageJob>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/installed-packages/${encodeURIComponent(installJobId)}`,
        { method: 'DELETE' },
      ),
    verifyInstalledPackage: (serverId: string, installJobId: string) =>
      request<StorageJob>(
        fetcher,
        `/api/portal/servers/${encodeURIComponent(serverId)}/installed-packages/${encodeURIComponent(installJobId)}/verify`,
        { method: 'POST' },
      ),
    cancelStorageJob: (jobId: string) =>
      requestNoContent(fetcher, `/api/portal/storage-jobs/${encodeURIComponent(jobId)}/cancel`, {
        method: 'POST',
      }),
  };
}
