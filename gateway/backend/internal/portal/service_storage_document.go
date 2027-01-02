// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// AgentFeatureStorageRole is the feature an agent declares when it can run the
// storage-server role (a storage directory configured, the listener built in).
// Nothing is delivered to or accepted from an agent without it.
const AgentFeatureStorageRole = "storage_role"

// AgentFeatureStorageTarget is the feature an agent declares when it can act
// as a copy target (pull packages into its install directories). It unlocks
// the transfer document push like AgentFeatureStorageRole does.
const AgentFeatureStorageTarget = "storage_target"

// AgentFeatureInstalledBinaries is the feature an agent declares when it
// reports its installed packages (the sample's installed_packages) and deletes
// one on request (the target section's deletes). The gateway shows the
// inventory, answers copy.already_present / copy.collision and offers the
// delete only for an agent that declares it; an agent whose declaration is not
// known yet counts as not declaring it.
const AgentFeatureInstalledBinaries = "runtime_installed_binaries"

// AgentFeatureInstalledVerify is the feature an agent declares (since agent
// 0.34.0) when it answers the target section's verifies: it re-hashes every
// file of one installed package against its install ledger and reports done
// or install.verify_mismatch. A verify is created (and so delivered) only for
// an agent that declares it, besides runtime_installed_binaries and
// storage_target (ErrInstalledVerifyUnsupported otherwise).
const AgentFeatureInstalledVerify = "installed_verify"

// AgentFeatureInstallScripts is the feature an agent declares when it runs a
// binary package's install script (op-package.json install_script). A script
// package is offered to and copied onto only such an agent: an older one
// would install it as a plain archive and never run the script.
const AgentFeatureInstallScripts = "install_scripts"

// AgentFeatureInstallWSLTargets is the feature an agent declares when it
// installs copies into its WSL distros. The WSL rows of its install block
// count only for such an agent, and a copy entry names a non-native target
// only to it.
const AgentFeatureInstallWSLTargets = "install_wsl_targets"

// AgentFeatureMirrorServe is the feature a storage agent declares when it can
// serve the storage mirror (mirror_dir configured); its reported source-type
// descriptors count only while it declares it.
const AgentFeatureMirrorServe = "mirror_serve"

// AgentFeatureMirrorClient is the feature an agent declares when it can run
// the mirror forwarder (mirror_client on).
const AgentFeatureMirrorClient = "mirror_client"

// AgentFeatureMirrorCacheList is the feature a storage agent declares when it
// answers cache list requests (since agent 0.31.0); an older one is never
// handed a list.
const AgentFeatureMirrorCacheList = "mirror_cache_list"

// AgentFeatureMirrorOCIPorts is the feature a client agent declares (since
// agent 0.32.0) when it serves each oci source of its profile on a listener of its own (its OCI
// base port plus the source's port offset) and reads the client config of
// the route sources (base_url of an apt source, library_prefix of the Docker
// Hub source). Only an agent declaring it gets a route source's port_offset
// and config in its client section.
const AgentFeatureMirrorOCIPorts = "mirror_oci_ports"

// AgentFeatureMirrorSync is the feature a storage agent declares (since agent
// 0.33.0) when it pulls the sources that sync from its peers. Only an agent
// declaring it gets sync and sync_peers in its source specs, and only a peer
// declaring it is listed as a sync peer.
const AgentFeatureMirrorSync = "mirror_sync"

// AgentFeatureStorageVersions is the feature an agent declares (since agent
// 0.34.0) when it stores and installs packages with a version, a variant or a
// platform at paths of their own. A package with a variant, a model with a
// version or a binary whose platform did not come from a descriptor is
// delivered only to an agent that declares it (copy.agent_too_old otherwise);
// a legacy package stays deliverable to every agent.
const AgentFeatureStorageVersions = "storage_versions"

// AgentFeatureSharedPackages is the feature an agent declares (since agent
// 0.34.0) when it installs shared packages below its shared directory and
// admits a package only once the shared packages it depends on are installed.
// A copy of a shared package or of a package with dependencies goes only to an
// agent that declares it (copy.agent_too_old otherwise).
const AgentFeatureSharedPackages = "storage_shared_packages"

// AgentFeatureStorageContentStore is the feature an agent declares (since
// agent 0.34.0) when its storage directories keep every package file as a
// link into a content store. An extract job (ExtractToSharedPackage) is
// created and delivered only for a storage server whose agent declares it
// (storage.agent_too_old otherwise).
const AgentFeatureStorageContentStore = "storage_content_store"

// AgentFeatureStorageGitHub is the feature an agent declares (since agent
// 0.34.0) when it lists GitHub releases and downloads release assets
// (storage.github_lists, storage.github_imports). Listings and imports are
// created and delivered only for a storage server whose agent declares it
// (storage.agent_too_old otherwise).
const AgentFeatureStorageGitHub = "storage_github"

// AgentFeatureStorageImages is the feature an agent declares (since agent
// 0.43.0) when it stores packages of the kind image: one OCI archive it
// validates and installs as a canonical OCI image layout, reporting the image
// in the job result (AgentTransferJobResult.Image). An image upload is
// created only for a storage server whose agent declares it
// (storage.images_unsupported otherwise).
const AgentFeatureStorageImages = "storage_images"

// Timeouts of the storage job sweeper (SweepStorageJobs).
const (
	// StorageJobSilentTimeout fails a running agent-driven job whose agent
	// neither reported nor was started within it.
	StorageJobSilentTimeout = 10 * time.Minute
	// StorageUploadIdleTimeout expires a running upload that received no chunk
	// within it.
	StorageUploadIdleTimeout = 24 * time.Hour
	// CopyDerivationGrace is how long a running copy survives a derivation
	// that fails on a reported value that may heal (no network path, an
	// unopenable secret): the last good derivation keeps being delivered, and
	// the sweeper fails the job only once the failure outlasted it. It equals
	// the agent's RetryBudget.
	CopyDerivationGrace = 5 * time.Minute
	// CopyGrantTTL is how long a released copy job's grant and copy entry
	// stay valid (job.expires_at = release time + CopyGrantTTL).
	CopyGrantTTL = 24 * time.Hour
)

// Error codes the gateway records on a job it fails itself.
const (
	StorageErrAgentSilent   = "job.agent_silent"
	StorageErrUploadExpired = "upload.expired"
	storageErrJobFailed     = "job.failed"
	// StorageErrSnapshotInvalid fails a job whose package snapshot cannot be read.
	StorageErrSnapshotInvalid = "job.snapshot_invalid"
	// StorageErrServerDeleted fails an active job whose source or target
	// server no longer exists.
	StorageErrServerDeleted = "job.server_deleted"
	// Codes of copy jobs the gateway fails or cancels itself.
	CopyErrPackageDeleted    = "copy.package_deleted"
	CopyErrGrantExpired      = "copy.grant_expired"
	CopyErrSecretUnavailable = "copy.secret_unavailable"
	CopyErrNoNetworkPath     = CopyReasonNoNetworkPath
	// CopyErrResultInvalid fails a copy whose done report does not match the
	// job's snapshot.
	CopyErrResultInvalid = "copy.result_invalid"
)

// maxStorageScriptLogBytes bounds the script log a copy outcome stores: the
// agent's own tail size (16 KiB of UTF-8). A longer log is cut from the front,
// keeping its last bytes, as the agent's tail does.
const maxStorageScriptLogBytes = 16 << 10

// Bounds of what an agent-reported outcome may store on a job.
const (
	maxStorageErrorCodeLen    = 128
	maxStorageErrorMessageLen = 512
	maxStorageResultBytes     = 1 << 20
)

// The DTOs below mirror server-agent/internal/transfer/document.go byte for
// byte (the modules share no code): JSON names, omitempty and field order are
// a contract.

// AgentTransferDocumentDTO is the whole desired state of one agent
// (GET /api/agent/v1/transfers and the transfer_config frame).
type AgentTransferDocumentDTO struct {
	ETag    string                  `json:"etag"`
	Storage *AgentStorageSectionDTO `json:"storage,omitempty"`
	Target  *AgentTargetSectionDTO  `json:"target,omitempty"`
	// Mirror is the mirror client's section (mirrorClientSection): present
	// only for an AI server that declared mirror_client and has a profile.
	Mirror *AgentMirrorClientSectionDTO `json:"mirror,omitempty"`

	// AwaitsAgentFeatures marks a document derived while the agent's feature
	// declaration is not known (after a gateway start, until its first
	// telemetry sample): whether it carries a target section depends on
	// storage_target, and an agent handed a document without one drops every
	// copy and deletes its staging. The handler answers 503 and never serves
	// or pushes it; the agent keeps the document it applied. Not serialized.
	AwaitsAgentFeatures bool `json:"-"`
	// AwaitsCopyDerivation marks a document held because a running copy
	// could not be derived and no earlier derivation exists to fall back on
	// (a gateway restart), until CopyDerivationGrace has passed. Not
	// serialized.
	AwaitsCopyDerivation bool `json:"-"`
}

// AgentStorageSectionDTO is what a storage server has to serve or do.
type AgentStorageSectionDTO struct {
	Uploads   []AgentUploadSessionDTO `json:"uploads"`
	HFLists   []AgentHFListRequestDTO `json:"hf_lists"`
	HFImports []AgentHFImportDTO      `json:"hf_imports"`
	Deletes   []AgentPackageDeleteDTO `json:"deletes"`
	Grants    []AgentCopyGrantDTO     `json:"grants"`
	// Mirror is what this server's mirror serves and does
	// (mirrorServeSection); absent while it serves no source and has no
	// mirror work.
	Mirror *AgentMirrorServeSectionDTO `json:"mirror,omitempty"`
	// Areas are the file areas this server holds, soft-deleted ones included;
	// only for an agent declaring area_store and only while the files module is
	// on (areaGrants). Absent otherwise.
	Areas []AgentAreaGrantDTO `json:"areas,omitempty"`
	// Extracts move files common to several packages into a shared package;
	// absent when there are none (an agent before 0.34.0 never gets one).
	Extracts []AgentExtractDTO `json:"extracts,omitempty"`
	// ExtractAcks are the extract jobs whose outcome the gateway settled,
	// sorted: the agent stops reporting them (it reports a finished
	// extract's outcome until then, also after the job left Extracts).
	ExtractAcks []string `json:"extract_acks,omitempty"`
	// GitHubLists ask for a repository's releases and GitHubImports download
	// release assets as binary packages; absent when there are none, and
	// only ever sent to an agent declaring storage_github.
	GitHubLists   []AgentGitHubListDTO   `json:"github_lists,omitempty"`
	GitHubImports []AgentGitHubImportDTO `json:"github_imports,omitempty"`
}

// AgentGitHubListDTO asks the storage server to list the releases of the
// GitHub repository Repo ("owner/name"); ID keys the request and its result.
type AgentGitHubListDTO struct {
	ID   string `json:"id"`
	Repo string `json:"repo"`
}

// AgentGitHubImportDTO is one GitHub release asset download: the asset (by
// id, with its name, size and GitHub's SHA-256 digest from the listing)
// becomes the binary package PackageID at name/version/variant/platform.
type AgentGitHubImportDTO struct {
	JobID     string `json:"job_id"`
	PackageID string `json:"package_id"`
	Repo      string `json:"repo"`
	Tag       string `json:"tag"`
	AssetID   int64  `json:"asset_id"`
	AssetName string `json:"asset_name"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	Variant   string `json:"variant,omitempty"`
	Platform  string `json:"platform,omitempty"`
	Shared    bool   `json:"shared,omitempty"`
}

// AgentExtractDTO asks the storage server to move the contents with the
// SHA-256 in Files out of every package in Packages and into the shared
// package Shared. Existing marks a shared package that already holds every
// file; otherwise Shared is created (a model's files name each content's
// rel_path, size and SHA-256; a binary's single file its archive's rel_path).
type AgentExtractDTO struct {
	JobID       string              `json:"job_id"`
	Shared      AgentPackageSpecDTO `json:"shared"`
	Existing    bool                `json:"existing,omitempty"`
	Packages    []string            `json:"packages"`
	Files       []string            `json:"files"`
	LibraryDirs []string            `json:"library_dirs,omitempty"`
}

// AgentCopyGrantDTO lets one copy job read a package's files from a storage
// server. Only the hash of the copy secret travels.
type AgentCopyGrantDTO struct {
	JobID          string             `json:"job_id"`
	PackageID      string             `json:"package_id"`
	Files          []AgentFileSpecDTO `json:"files"`
	RequesterAddrs []string           `json:"requester_addrs"`
	SecretSHA256   string             `json:"secret_sha256"`
	ExpiresAt      time.Time          `json:"expires_at"`
}

// AgentTargetSectionDTO is what a copy target has to pull and install, which
// installed packages it deletes and which it verifies.
type AgentTargetSectionDTO struct {
	Copies   []AgentCopyJobDTO         `json:"copies"`
	Deletes  []AgentInstalledDeleteDTO `json:"deletes"`
	Verifies []AgentInstalledVerifyDTO `json:"verifies"`
}

// AgentInstalledVerifyDTO asks a target agent to re-hash every file of one
// package it installed against its install ledger: InstallJobID names the
// copy job that installed it (the ledger key), JobID is the installed_verify
// job whose outcome the agent reports.
type AgentInstalledVerifyDTO struct {
	JobID        string `json:"job_id"`
	InstallJobID string `json:"install_job_id"`
}

// AgentInstalledDeleteDTO asks a target agent to remove one package it
// installed: InstallJobID names the copy job that installed it (the ledger
// key), JobID is the delete_installed job whose outcome the agent reports.
type AgentInstalledDeleteDTO struct {
	JobID        string `json:"job_id"`
	InstallJobID string `json:"install_job_id"`
}

// AgentCopyJobDTO is one package copy a target agent performs. Package.Files
// is the gateway manifest every file is verified against.
type AgentCopyJobDTO struct {
	JobID         string                 `json:"job_id"`
	Package       AgentPackageSpecDTO    `json:"package"`
	Entries       json.RawMessage        `json:"entries,omitempty"`
	UnpackedBytes int64                  `json:"unpacked_bytes,omitempty"`
	Source        AgentSourceEndpointDTO `json:"source"`
	Secret        string                 `json:"secret"`
	ExpiresAt     time.Time              `json:"expires_at"`
	// Target is where the package is installed: omitted for the agent's own
	// host, "wsl:<distro>" for one of its WSL install roots (only for an
	// agent that declares AgentFeatureInstallWSLTargets).
	Target string `json:"target,omitempty"`
	// Dependencies are the shared packages the package depends on, by key and
	// digest (package ids are per storage server and mean nothing to the
	// agent): it admits the copy only once a committed shared record with
	// equal coordinates and digest exists for each.
	Dependencies []AgentDependencyRef `json:"dependencies,omitempty"`
	// AsDependency marks the copy of a shared package the gateway created
	// only because a dependant needs it (dependencyJobs): the agent removes
	// such a package again once its last dependant is deleted.
	AsDependency bool `json:"as_dependency,omitempty"`
	// Image is the one platform of an image package the copy delivers (the
	// agent's transfer.ImageCopy); set exactly for a copy of kind image, for
	// an agent declaring AgentFeatureWorkloadImages. The target fetches only
	// that platform's manifest, config and layers, plus the index.
	Image *AgentImageCopyDTO `json:"image,omitempty"`
}

// AgentImageCopyDTO names the platform variant of an image package a copy
// delivers: the image's index digest, the platform ("linux/amd64" or
// "linux/arm64"), that platform's manifest and config digests, and Bytes,
// the platform's manifest, config and layer bytes. The agent's JSON
// (transfer.ImageCopy) is the contract.
type AgentImageCopyDTO struct {
	IndexDigest    string `json:"index_digest"`
	Platform       string `json:"platform"`
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
}

// AgentDependencyRef names a shared package an agent must have installed: the
// package key and its digest (catalogPackageDigest, equal to the agent's
// package digest and install record digest).
type AgentDependencyRef struct {
	Kind     string `json:"kind"`
	Category string `json:"category"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Variant  string `json:"variant"`
	Digest   string `json:"digest"`
}

// AgentSourceEndpointDTO is where the storage server's listener is reached.
type AgentSourceEndpointDTO struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	TLS        bool   `json:"tls"`
	ServerName string `json:"server_name,omitempty"`
}

// AgentPackageSpecDTO describes one package.
type AgentPackageSpecDTO struct {
	ID            string             `json:"id"`
	Kind          string             `json:"kind"`
	Category      string             `json:"category"`
	Name          string             `json:"name"`
	Version       string             `json:"version"`
	Variant       string             `json:"variant"`
	Platform      string             `json:"platform"`
	ArchiveFormat string             `json:"archive_format"`
	Files         []AgentFileSpecDTO `json:"files"`
	// Shared marks a shared package: an agent installs it below its shared
	// directory.
	Shared bool `json:"shared,omitempty"`
}

// AgentFileSpecDTO is one file of a package.
type AgentFileSpecDTO struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
}

// AgentUploadSessionDTO is one browser upload the storage server accepts.
type AgentUploadSessionDTO struct {
	JobID          string              `json:"job_id"`
	SecretSHA256   string              `json:"secret_sha256"`
	Package        AgentPackageSpecDTO `json:"package"`
	ExpectedSHA256 map[string]string   `json:"expected_sha256,omitempty"`
}

// AgentHFListRequestDTO asks the storage server to list a repository.
type AgentHFListRequestDTO struct {
	RequestID string `json:"request_id"`
	Repo      string `json:"repo"`
	Revision  string `json:"revision"`
}

// AgentHFImportDTO is one Hugging Face import job.
type AgentHFImportDTO struct {
	JobID   string               `json:"job_id"`
	Package AgentPackageSpecDTO  `json:"package"`
	Repo    string               `json:"repo"`
	Commit  string               `json:"commit"`
	Files   []AgentHFFileSpecDTO `json:"files"`
}

// AgentHFFileSpecDTO is one repository file of an import.
type AgentHFFileSpecDTO struct {
	Path      string `json:"path"`
	RelPath   string `json:"rel_path"`
	Size      int64  `json:"size"`
	LFSSHA256 string `json:"lfs_sha256,omitempty"`
	BlobID    string `json:"blob_id,omitempty"`
}

// AgentPackageDeleteDTO asks the storage server to remove a package.
type AgentPackageDeleteDTO struct {
	JobID     string `json:"job_id"`
	PackageID string `json:"package_id"`
}

// AgentTransferReport is the agent's upward state: one entry per job still in
// its document, the results of Hugging Face list requests and the mirror's
// state.
type AgentTransferReport struct {
	Jobs        []AgentTransferJobReport `json:"jobs"`
	HFLists     []AgentHFListResult      `json:"hf_lists,omitempty"`
	GitHubLists []AgentGitHubListResult  `json:"github_lists,omitempty"`
	Mirror      *AgentMirrorReport       `json:"mirror,omitempty"`
	// Areas is the usage of each file area the agent stores; absent is empty.
	Areas []AgentAreaReportDTO `json:"areas,omitempty"`
}

// AgentTransferJobReport is one job's progress or outcome.
type AgentTransferJobReport struct {
	JobID        string                  `json:"job_id"`
	Phase        string                  `json:"phase"`
	BytesDone    int64                   `json:"bytes_done"`
	BytesTotal   int64                   `json:"bytes_total"`
	RateBPS      int64                   `json:"rate_bps"`
	CurrentFile  string                  `json:"current_file,omitempty"`
	ErrorCode    string                  `json:"error_code,omitempty"`
	ErrorMessage string                  `json:"error_message,omitempty"`
	Result       *AgentTransferJobResult `json:"result,omitempty"`
	// ScriptLog is the tail of a scripted install's output, the one
	// free-text field of a report: stored bounded with a copy's outcome and
	// shown only to those who manage the target server.
	ScriptLog string `json:"script_log,omitempty"`
}

// AgentTransferJobResult is what a finished job produced.
type AgentTransferJobResult struct {
	Files         []AgentFileSpecDTO `json:"files,omitempty"`
	Entries       json.RawMessage    `json:"entries,omitempty"`
	UnpackedBytes int64              `json:"unpacked_bytes,omitempty"`
	Path          string             `json:"path,omitempty"`
	// Descriptor is the archive's op-package.json as the agent reports it. It
	// is re-validated before it is stored; see settleIngestPackageLocked.
	Descriptor json.RawMessage `json:"descriptor,omitempty"`
	// SnapshotDigest is the digest over the sealed tree of a scripted
	// install; a copy's done result keeps it (recordCopyOutcome).
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	// Packages are the packages an extract job changed or created, as they
	// are now.
	Packages []AgentPackageResultDTO `json:"packages,omitempty"`
	// Image is the image a done image upload installed (the agent's
	// transfer.ImageResult); its layout files are Files.
	Image *AgentImageResultDTO `json:"image,omitempty"`
}

// AgentImageResultDTO is the image of an image package as the storage agent
// read it: the digest and size of its image index and its platform variants.
type AgentImageResultDTO struct {
	IndexDigest string                  `json:"index_digest"`
	IndexSize   int64                   `json:"index_size"`
	Platforms   []AgentImagePlatformDTO `json:"platforms"`
}

// AgentImagePlatformDTO is one platform variant of a reported image: its
// manifest and config digests, the summed size of manifest, config and
// layers, the number of layers, and the config's labels and creation time.
type AgentImagePlatformDTO struct {
	Platform       string            `json:"platform"`
	ManifestDigest string            `json:"manifest_digest"`
	ConfigDigest   string            `json:"config_digest"`
	Bytes          int64             `json:"bytes"`
	Layers         int               `json:"layers"`
	Labels         map[string]string `json:"labels,omitempty"`
	Created        string            `json:"created,omitempty"`
}

// AgentPackageResultDTO is one package of an extract job's result: its files
// and, for a binary, its archive manifest and unpacked size.
type AgentPackageResultDTO struct {
	ID            string             `json:"id"`
	Files         []AgentFileSpecDTO `json:"files"`
	Entries       json.RawMessage    `json:"entries,omitempty"`
	UnpackedBytes int64              `json:"unpacked_bytes,omitempty"`
	// Descriptor is a binary package's op-package.json after the extract.
	Descriptor json.RawMessage `json:"descriptor,omitempty"`
}

// AgentHFListResult is the outcome of one Hugging Face list request.
type AgentHFListResult struct {
	RequestID    string               `json:"request_id"`
	Commit       string               `json:"commit,omitempty"`
	Files        []AgentHFFileSpecDTO `json:"files,omitempty"`
	Truncated    bool                 `json:"truncated,omitempty"`
	ErrorCode    string               `json:"error_code,omitempty"`
	ErrorMessage string               `json:"error_message,omitempty"`
}

// AgentGitHubListResult is the outcome of one GitHub list request: the
// releases newest first, or an error; RateLimitReset is when GitHub's rate
// limit resets, on a github.rate_limited result when GitHub said.
type AgentGitHubListResult struct {
	ID             string                  `json:"id"`
	Releases       []AgentGitHubReleaseDTO `json:"releases,omitempty"`
	Truncated      bool                    `json:"truncated,omitempty"`
	ErrorCode      string                  `json:"error_code,omitempty"`
	ErrorMessage   string                  `json:"error_message,omitempty"`
	RateLimitReset *time.Time              `json:"rate_limit_reset,omitempty"`
}

// AgentGitHubReleaseDTO is one release of a listing.
type AgentGitHubReleaseDTO struct {
	Tag             string                `json:"tag"`
	PublishedAt     time.Time             `json:"published_at"`
	Prerelease      bool                  `json:"prerelease,omitempty"`
	Assets          []AgentGitHubAssetDTO `json:"assets"`
	AssetsTruncated bool                  `json:"assets_truncated,omitempty"`
}

// AgentGitHubAssetDTO is one release asset; SHA256 is GitHub's digest of it,
// empty when GitHub has none.
type AgentGitHubAssetDTO struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Job phases an agent reports (server-agent/internal/transfer PhaseDone ...).
const (
	// transferPhaseImporting and transferPhasePreparing follow an image
	// copy's verified bytes: the load into the local Docker image store and
	// the VM rootfs prepared ahead.
	transferPhaseImporting = "importing"
	transferPhasePreparing = "preparing"
	transferPhaseDone      = "done"
	transferPhaseFailed    = "failed"
	transferPhaseCancelled = "cancelled"
)

// StorageJobSnapshot is the JSON a storage job keeps in
// routing.StorageJob.PackageSnapshot: the package as it was when the job was
// created, so the document can be derived from the job alone and the history
// survives the package's deletion. Files carry the expected SHA-256 of an
// upload (empty when unknown); an import also carries the repository's commit
// and file list.
type StorageJobSnapshot struct {
	ID            string                `json:"id"`
	Kind          string                `json:"kind"`
	Category      string                `json:"category,omitempty"`
	Name          string                `json:"name"`
	Version       string                `json:"version,omitempty"`
	Variant       string                `json:"variant,omitempty"`
	Platform      string                `json:"platform,omitempty"`
	ArchiveFormat string                `json:"archive_format,omitempty"`
	Files         []StorageSnapshotFile `json:"files"`
	HFRepo        string                `json:"hf_repo,omitempty"`
	HFCommit      string                `json:"hf_commit,omitempty"`
	HFFiles       []AgentHFFileSpecDTO  `json:"hf_files,omitempty"`
	// Entries and UnpackedBytes are a binary package's archive manifest and
	// unpacked size, copied from the package row when a copy job is created:
	// the target's copy entry is built from the snapshot, never from the live
	// row. Additive (the snapshot schema only ever grows, so a running job's
	// stored snapshot keeps parsing); absent on every other job.
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	// InstallScript marks a copy of a binary whose descriptor names an
	// install script: delivery checks that the target agent still declares
	// install_scripts. Additive; absent on every other job.
	InstallScript bool `json:"install_script,omitempty"`
	// NeedsStorageVersions marks a copy of a package that needs an agent
	// declaring storage_versions (needsStorageVersions): delivery checks that
	// the target agent still declares it. Additive; absent on every other
	// job.
	NeedsStorageVersions bool `json:"needs_storage_versions,omitempty"`
	// Shared marks the package as a shared package (also on its upload or
	// import). NeedsSharedPackages marks a copy of a shared package or of one
	// with dependencies (needsSharedPackages): delivery checks that the target
	// agent still declares storage_shared_packages. Dependencies are the ids of
	// the shared packages a copy's package depends on, DependencyJobs the copy
	// jobs onto the same target that install the missing ones: the copy starts
	// only once they are done and fails with copy.dependency_failed when one
	// is not. A retention delete lists in Dependencies the shared packages
	// the deleted package depended on (retentionReleasedShared). Additive;
	// absent on every other job.
	Shared              bool     `json:"shared,omitempty"`
	NeedsSharedPackages bool     `json:"needs_shared_packages,omitempty"`
	Dependencies        []string `json:"dependencies,omitempty"`
	DependencyJobs      []string `json:"dependency_jobs,omitempty"`
	// DependencyRefs are the same dependencies by key and digest as the agent
	// entry lists them.
	DependencyRefs []AgentDependencyRef `json:"dependency_refs,omitempty"`
	// AsDependency marks a copy of a shared package created only for a
	// dependant (the agent entry's as_dependency). Additive; absent on every
	// other job.
	AsDependency bool `json:"as_dependency,omitempty"`
	// Image is, on a copy of an image package, the platform variant it
	// delivers (the copy entry's image): the job's own record of the version
	// it sends, which heldImagesFor reads. Additive; absent on every other
	// job.
	Image *AgentImageCopyDTO `json:"image,omitempty"`
	// ImageLayers is, on a copy of an image package, the layer count of the
	// platform Image names (the catalog's), which the done report is checked
	// against (imageCopyResultMismatch). Additive; absent on every other job.
	ImageLayers int `json:"image_layers,omitempty"`
	// ImageOtherBlobs are, on a copy of an image package, the manifest and
	// config digests of the image's other platforms: a done report naming
	// one is refused (imageCopyResultMismatch). Additive; absent on every
	// other job.
	ImageOtherBlobs []string `json:"image_other_blobs,omitempty"`
	// PreviousState is the package state a delete job replaced (deleting is
	// restored to it when the job fails or is cancelled).
	PreviousState string `json:"previous_state,omitempty"`
	// InstallJobID is the copy job a delete_installed job removes the
	// installed package of (the agent's ledger key). Additive; absent on every
	// other job.
	InstallJobID string `json:"install_job_id,omitempty"`
	// ExtractPackages are the packages an extract job takes files out of,
	// ExtractFiles the SHA-256 of those files, and ExtractExisting marks a
	// shared package that existed before (the snapshot is the shared package
	// either way). Additive; absent on every other job.
	ExtractPackages []string `json:"extract_packages,omitempty"`
	ExtractFiles    []string `json:"extract_files,omitempty"`
	ExtractExisting bool     `json:"extract_existing,omitempty"`
	// ExtractLibraryDirs are the library_dirs a new binary shared package's
	// descriptor must list (the directories of the extracted files below
	// the archive root); the descriptor is expected exactly when the
	// snapshot names a platform.
	ExtractLibraryDirs []string `json:"extract_library_dirs,omitempty"`
	// GHRepo, GHTag, GHAssetID and GHAssetName are the release asset a
	// github_import job downloads (its single file carries the asset's size
	// and GitHub's SHA-256). Such a job reuses Dependencies (every shared
	// package the imported package will depend on) and DependencyJobs (the
	// imports of the same request that create some of them): it starts only
	// once those are done and then records the dependencies
	// (githubImportDependenciesReady). Additive; absent on every other job.
	GHRepo      string `json:"gh_repo,omitempty"`
	GHTag       string `json:"gh_tag,omitempty"`
	GHAssetID   int64  `json:"gh_asset_id,omitempty"`
	GHAssetName string `json:"gh_asset_name,omitempty"`
	// Reference is, on the upload of a reference build, the build's time and
	// git revision, which the image settle records. Additive; absent on
	// every other job.
	Reference *StorageImageReference `json:"reference,omitempty"`
	// Reason is why the gateway created the job by itself: auto_download
	// for a GitHub import of a source in mode auto, retention for a package
	// delete of its retention. Additive; absent on a job an operator
	// created.
	Reason string `json:"reason,omitempty"`
	// RetryOf is, on the retry of a stalled image copy, the job id of the
	// copy it replaces (DetectWorkloadImageStalls). Additive; absent on
	// every other job.
	RetryOf string `json:"retry_of,omitempty"`
}

// StorageSnapshotFile is one file of a StorageJobSnapshot.
type StorageSnapshotFile struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
}

// storageRuntime is the volatile storage state of a Service: usable at its
// zero value, guarded by mu (a leaf lock).
//
// Deployment assumption: one gateway process serves the storage servers.
// catalogMu serializes catalog changes and the import queue (so the import
// cap holds) only within the process, and the Hugging Face listing cache,
// upload chunk times and last inventories live in its memory (a listing's
// result landing on another process would be dropped there). Several
// replicas would need these moved into the store.
type storageRuntime struct {
	mu         sync.Mutex
	capsDigest map[string][capsBlocks]*[sha256.Size]byte // last capability blocks written, per server (capsBlock*)
	chunkAt    map[string]time.Time                      // last relayed upload chunk, per job

	// processStart is when this process began watching jobs. Silence is never
	// measured from before it: a gateway restart is not agent silence.
	processStart time.Time

	// catalogMu serializes the read-modify-write of package states (delete,
	// cancel, drift) so a drift verdict cannot overwrite a deleting package.
	// Lock order: catalogMu, then mu (never the other way round).
	catalogMu sync.Mutex
	// lastInventory is the newest on-disk inventory each server reported:
	// package id -> rel path -> size. Guarded by mu.
	lastInventory map[string]map[string]map[string]int64
	// policyPort is the storage listener port the op-gw-access policy of
	// each server was last reconciled for from a capabilities report (0: no
	// effective storage role). Guarded by mu.
	policyPort map[string]int
	// copyGood is the last successful derivation of each running copy and
	// copyFailSince when its current run of failures began (deriveCopyGraced).
	// Guarded
	// by mu.
	copyGood      map[string]copyGoodEntry
	copyFailSince map[string]time.Time
	// copyPhase is the newest phase the target reported for each running
	// copy (a copy past its pull keeps its entry without a source,
	// copyPastPull). Guarded by mu.
	copyPhase map[string]string
	// ghListings are the GitHub list requests and their results by id, kept
	// for githubListingTTL (service_storage_github.go), and ghRateLimited
	// the running GitHub imports whose newest report is a rate-limit wait
	// (they hold no import slot on the agent). Guarded by mu.
	ghListings    map[string]*ghListing
	ghRateLimited map[string]struct{}
	// ghChecks are, per GitHub source, this process's newest finished
	// scheduled check (ghCheckMark), and ghApplying the sources whose answer
	// is being applied right now: both keep a pass from asking again before
	// the outcome is written (memory only: after a restart the persisted
	// last_checked_at decides). Guarded by mu.
	ghChecks   map[string]ghCheckMark
	ghApplying map[string]struct{}
	// ghRetention is, per auto source, this process's newest retention run
	// (ghRetentionMark), and ghRetentionDirty the storage servers a job of
	// which finished since their sources' last run: both decide when the
	// next run is due (githubRetentionDue). Memory only: after a restart
	// every auto source is retained at the first pass. Guarded by mu.
	ghRetention      map[string]ghRetentionMark
	ghRetentionDirty map[string]struct{}
	// ghRetentionGen is, per GitHub source, how often it changed in this
	// process: a retention run writes its mark only if the generation it
	// started with is still current (markGitHubRetention). Guarded by mu.
	ghRetentionGen map[string]uint64
	// installedMarks are, per AI server, when this process last stored its
	// installed-package inventory and the copies onto it reported done that
	// no stored inventory settled yet (installedMark); retention trusts only
	// a fresh inventory that settles them. installedEpoch counts the copies
	// reported done: a retention run deletes only while it is unchanged
	// since the run read the inventories. Memory only: after a restart no
	// inventory counts until the server reports it again. Guarded by mu.
	installedMarks map[string]installedMark
	installedEpoch uint64
	// ghSourceMu serializes the read-modify-write of GitHub source rows (an
	// operator's change, a delete and the scheduler's outcome with its
	// mark). Lock order: ghSourceMu, then mu; never taken with mu or
	// catalogMu held.
	ghSourceMu sync.Mutex
	// hfListings are the Hugging Face list requests and their results by
	// request id, kept for hfListingTTL (service_storage_hf.go). Guarded by mu.
	hfListings map[string]*hfListing
	// cacheListings are the mirror cache list requests and their answers by
	// id, kept for mirrorCacheListTTL (service_mirror_cache_list.go).
	// Guarded by mu.
	cacheListings map[string]*mirrorCacheListing
	// extractAcks are, per server, the finished extract jobs whose outcome
	// the agent still reports and the gateway has settled: the document
	// lists them (extract_acks) until the agent's report drops them.
	// Memory only: after a restart the agent's repeated report is
	// acknowledged again. Guarded by mu.
	extractAcks map[string]map[string]struct{}
	// lateExtracts are, per server, the extracts this process failed itself
	// (lateExtractRepairable) by job id, with the time they were noted, and
	// transferReports the newest transfer report of each server ingested
	// without error: a delete of a late extract's packages waits until a
	// report settles it (lateExtractHolds). Memory only: after a restart
	// every late extract counts until the server's first report. Guarded by
	// mu.
	lateExtracts    map[string]map[string]time.Time
	transferReports map[string]transferReportMark
	// lateExtractHistory is, per server, the ids of the extracts in its job
	// history a late result could still repair, read once per process
	// (lateExtractHistoryIDs) for the deletes before the server's first
	// report. Guarded by mu.
	lateExtractHistory map[string][]string
}

// transferReportMark is a transfer report ingested without error: when its
// ingest began and the jobs it reported in a phase that is not terminal.
type transferReportMark struct {
	at      time.Time
	running map[string]struct{}
}

// StorageCaps is the storage-role capability document an agent reports in its
// telemetry (mirrors the agent's sample.StorageCaps). The gateway stores the
// validated, re-marshalled value and storageStatus reads it back.
type StorageCaps struct {
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	ListenPort             int  `json:"listen_port"`
	Listening              bool `json:"listening"`
	TLS                    bool `json:"tls"`
	HFTokenConfigured      bool `json:"hf_token_configured"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
	MaxTransferMbps        int  `json:"max_transfer_mbps"`
}

// InstallCaps is the copy-target capability document an agent reports in its
// telemetry (mirrors the agent's sample.InstallCaps). The gateway stores the
// validated, re-marshalled value and storageTargetStatus reads it back.
type InstallCaps struct {
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
	// AllowInstalledBinaries mirrors the agent-local opt-in
	// runtime_allow_installed_binaries (ADR-024): informational only, the
	// gateway cannot change it.
	AllowInstalledBinaries bool `json:"allow_installed_binaries,omitempty"`
	// Platform is the host's package platform, empty when unknown.
	Platform string `json:"platform,omitempty"`
	// AllowScripts is the agent's effective native script opt-in.
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Targets lists the agent's copy targets: native, then one row per WSL
	// install root (they count only for an agent declaring
	// AgentFeatureInstallWSLTargets).
	Targets []InstallTarget `json:"targets,omitempty"`
	// ImagesDir is whether the agent has an image root configured, so it
	// can receive workload images.
	ImagesDir bool `json:"images_dir,omitempty"`
}

// InstallTarget is one copy target of an agent (mirrors the agent's
// sample.InstallTarget). For a WSL row Helper is the helper status of the
// last check (ok, missing, version_mismatch, unavailable or stopped),
// LastStatus the one of the last check that reached the running distro,
// AllowScripts whether a script package may be copied there, and the bytes
// come from the root's last ok statfs (absent before one).
type InstallTarget struct {
	Target       string  `json:"target"`
	Platform     string  `json:"platform"`
	Helper       string  `json:"helper,omitempty"`
	LastStatus   string  `json:"last_status,omitempty"`
	AllowScripts bool    `json:"allow_scripts,omitempty"`
	TotalBytes   *uint64 `json:"total_bytes,omitempty"`
	FreeBytes    *uint64 `json:"free_bytes,omitempty"`
}

// StorageTargetStatusDTO is the live state of a server's copy-target role.
// Declared means the agent declared storage_target; the rest comes from its
// reported install capabilities (zero until it reported any).
type StorageTargetStatusDTO struct {
	Declared               bool `json:"declared"`
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
}

// storageTargetStatus derives srv's copy-target status from the declared
// features and the stored install capabilities (copyTargetView). A read error
// or an unreadable document counts as "no capabilities".
func (s *Service) storageTargetStatus(ctx context.Context, srv routing.AIServer) StorageTargetStatusDTO {
	v := s.copyTargetView(ctx, srv)
	return StorageTargetStatusDTO{
		Declared: v.declared, BinariesDir: v.caps.BinariesDir, ModelsDir: v.caps.ModelsDir,
		MaxConcurrentTransfers: v.caps.MaxConcurrentTransfers,
	}
}

// ValidTransferPhase reports whether p is a job phase an agent may report.
func ValidTransferPhase(p string) bool {
	switch p {
	case "queued", "transferring", "verifying", "extracting", "installing", "scripting",
		transferPhaseImporting, transferPhasePreparing, transferPhaseDone, transferPhaseFailed, transferPhaseCancelled:
		return true
	}
	return false
}

// SetTransferDocumentChangedHook sets (or replaces) the best-effort callback
// run after a write that changes serverID's transfer document. The hook must
// be fast and non-blocking (the gateway's PushTransferDocument is). A setter
// for the same construction-order reason as SetRuntimeConfigChangedHook.
func (s *Service) SetTransferDocumentChangedHook(fn func(serverID string)) {
	s.transferChanged = fn
}

// transferDocumentChanged runs the hook; nil-safe.
func (s *Service) transferDocumentChanged(serverID string) {
	if s.transferChanged != nil && serverID != "" {
		s.transferChanged(serverID)
	}
}

// NoteUploadChunk records that a chunk of the upload job was relayed at the
// given time; the sweeper measures an upload's idleness from it.
func (s *Service) NoteUploadChunk(jobID string, at time.Time) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.chunkAt == nil {
		s.storage.chunkAt = map[string]time.Time{}
	}
	s.storage.chunkAt[jobID] = at
}

func (s *Service) lastUploadChunk(jobID string) (time.Time, bool) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	at, ok := s.storage.chunkAt[jobID]
	return at, ok
}

func (s *Service) forgetUploadChunk(jobID string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	delete(s.storage.chunkAt, jobID)
}

// AgentTransferDocument derives serverID's transfer document: the running
// uploads, imports and deletes whose source is the server, plus its pending
// Hugging Face list requests, in a storage section present only while the
// server holds the storage role; the target section of a copy target; and the
// mirror sections (addMirrorSections); none of these while the storage module
// is off. A store error is returned: the agent treats
// the first document it applies as authoritative, so a document derived from
// a failed read must never be served as an empty one.
func (s *Service) AgentTransferDocument(ctx context.Context, serverID string) (AgentTransferDocumentDTO, error) {
	var doc AgentTransferDocumentDTO
	if s.agentFeatures != nil && !s.agentFeatures.Known(serverID) {
		doc.AwaitsAgentFeatures = true
		return doc, nil
	}
	flags, err := s.storageModuleFlagsCached(ctx)
	if err != nil {
		return AgentTransferDocumentDTO{}, err
	}
	if !flags.Storage {
		// The module is off: no storage, target or mirror part. The document is still
		// served (empty), so an agent that applied one before drops the staging.
		doc.ETag = agentTransferDocumentETag(doc)
		return doc, nil
	}
	now := s.clock().UTC()
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return AgentTransferDocumentDTO{}, err
	}
	found := err == nil
	if err := s.addStorageAndTargetSections(ctx, &doc, serverID, srv, found, now); err != nil {
		return AgentTransferDocumentDTO{}, err
	}
	if err := s.addMirrorSections(ctx, &doc, srv, found, flags); err != nil {
		return AgentTransferDocumentDTO{}, err
	}
	doc.ETag = agentTransferDocumentETag(doc)
	return doc, nil
}

// addStorageAndTargetSections adds the storage section (srv holds the storage role;
// found: the server row exists) and the target section (the agent declares
// storage_target) to doc, and records whether a copy grant is held back.
func (s *Service) addStorageAndTargetSections(ctx context.Context, doc *AgentTransferDocumentDTO, serverID string, srv routing.AIServer, found bool, now time.Time) error {
	if found && srv.HasRole(routing.ServerRoleStorage) {
		section, held, err := s.storageSection(ctx, serverID, now)
		if err != nil {
			return err
		}
		doc.Storage = section
		doc.AwaitsCopyDerivation = held
	}
	if s.agentHas(serverID, AgentFeatureStorageTarget) {
		section, held, err := s.targetSection(ctx, serverID, now)
		if err != nil {
			return err
		}
		doc.Target = section
		doc.AwaitsCopyDerivation = doc.AwaitsCopyDerivation || held
	}
	return nil
}

// agentTransferDocumentETag hashes doc with its own ETag blanked, mirroring
// agentRuntimeConfigETag.
func agentTransferDocumentETag(doc AgentTransferDocumentDTO) string {
	doc.ETag = ""
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Service) storageSection(ctx context.Context, serverID string, now time.Time) (sec *AgentStorageSectionDTO, held bool, err error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, false, err
	}
	sec = &AgentStorageSectionDTO{
		Uploads:   []AgentUploadSessionDTO{},
		HFLists:   []AgentHFListRequestDTO{},
		HFImports: []AgentHFImportDTO{},
		Deletes:   []AgentPackageDeleteDTO{},
		Grants:    []AgentCopyGrantDTO{},
	}
	for _, job := range jobs {
		if job.State != routing.StorageJobRunning || job.SourceServerID != serverID {
			continue
		}
		jobHeld, err := s.addStorageSectionJob(ctx, sec, job, now)
		if err != nil {
			return nil, false, err
		}
		held = held || jobHeld
	}
	if reqs := s.pendingHFListRequests(serverID); len(reqs) > 0 {
		sec.HFLists = append(sec.HFLists, reqs...)
	}
	if s.agentHas(serverID, AgentFeatureStorageGitHub) {
		sec.GitHubLists = s.pendingGitHubListRequests(serverID)
	}
	sec.ExtractAcks = s.extractAcksOf(serverID)
	if sec.Areas, err = s.areaGrants(ctx, serverID); err != nil {
		return nil, false, err
	}
	return sec, held, nil
}

// addStorageSectionJob adds one running job of the source to its section and
// reports whether a copy grant is held back (deriveCopyGraced).
func (s *Service) addStorageSectionJob(ctx context.Context, sec *AgentStorageSectionDTO, job routing.StorageJob, now time.Time) (held bool, err error) {
	switch job.Kind {
	case routing.StorageJobUpload, routing.StorageJobHFImport:
		return false, s.addIngestSectionJob(ctx, sec, job)
	case routing.StorageJobStorageDelete:
		sec.Deletes = append(sec.Deletes, AgentPackageDeleteDTO{JobID: job.ID, PackageID: job.PackageID})
	case routing.StorageJobExtract:
		return false, s.addExtractSectionJob(ctx, sec, job)
	case routing.StorageJobGitHubImport:
		return false, s.addGitHubImportSectionJob(ctx, sec, job)
	case routing.StorageJobCopy:
		res, err := s.deriveCopyGraced(ctx, job, now)
		if err != nil {
			return false, err
		}
		switch {
		case res.held:
			return true, nil
		case res.code != "":
			// omitted; the sweeper fails it with the code
		case res.d.path.Host == "":
			// past its pull without a path (deriveCopyGraced): the target
			// reads nothing more, so it needs no grant
		default:
			sec.Grants = append(sec.Grants, res.d.grant(job))
		}
	}
	return false, nil
}

// addIngestSectionJob adds a running upload or import to the section. A job
// whose snapshot is unreadable is failed instead (it was never deliverable)
// and deriving continues.
func (s *Service) addIngestSectionJob(ctx context.Context, sec *AgentStorageSectionDTO, job routing.StorageJob) error {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		// Snapshots are immutable, so this job was never deliverable:
		// fail it rather than leave it running, and keep deriving.
		slog.Error("failing storage job with an unreadable snapshot", "job_id", job.ID, "code", StorageErrSnapshotInvalid)
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: msgSnapshotUnreadable}
		return s.dispatchStorageOutcome(ctx, job, out)
	}
	if job.Kind != routing.StorageJobUpload {
		sec.HFImports = append(sec.HFImports, hfImportEntry(job, snap))
		return nil
	}
	up, err := s.uploadSession(job, snap)
	if err != nil {
		return err
	}
	sec.Uploads = append(sec.Uploads, up)
	return nil
}

// parseStorageSnapshot decodes a job's package snapshot. The caller fails a job
// whose snapshot cannot be read (it can never run) so it cannot block every
// other job of the server.
func parseStorageSnapshot(job routing.StorageJob) (StorageJobSnapshot, bool) {
	var snap StorageJobSnapshot
	if err := json.Unmarshal([]byte(job.PackageSnapshot), &snap); err != nil {
		slog.Error("storage job has an unreadable package snapshot", "job_id", job.ID, "err", err)
		return StorageJobSnapshot{}, false
	}
	return snap, true
}

func packageSpecOf(job routing.StorageJob, snap StorageJobSnapshot) AgentPackageSpecDTO {
	id := snap.ID
	if id == "" {
		id = job.PackageID
	}
	files := make([]AgentFileSpecDTO, 0, len(snap.Files))
	for _, f := range snap.Files {
		files = append(files, AgentFileSpecDTO{RelPath: f.RelPath, Size: f.Size})
	}
	return AgentPackageSpecDTO{
		ID: id, Kind: snap.Kind, Category: snap.Category, Name: snap.Name,
		Version: snap.Version, Variant: snap.Variant, Platform: snap.Platform,
		ArchiveFormat: snap.ArchiveFormat, Files: files, Shared: snap.Shared,
	}
}

// uploadSession builds the upload entry; only the SHA-256 of the opened session
// secret travels. A secret that cannot be opened is an error (a configuration
// problem that heals), not a reason to drop a session the agent is serving.
func (s *Service) uploadSession(job routing.StorageJob, snap StorageJobSnapshot) (AgentUploadSessionDTO, error) {
	secret, err := s.openSecret(job.SecretSealed)
	if err != nil {
		return AgentUploadSessionDTO{}, fmt.Errorf("open upload secret of job %s: %w", job.ID, err)
	}
	sum := sha256.Sum256([]byte(secret))
	up := AgentUploadSessionDTO{
		JobID:        job.ID,
		SecretSHA256: hex.EncodeToString(sum[:]),
		Package:      packageSpecOf(job, snap),
	}
	for _, f := range snap.Files {
		if f.SHA256 != "" {
			if up.ExpectedSHA256 == nil {
				up.ExpectedSHA256 = map[string]string{}
			}
			up.ExpectedSHA256[f.RelPath] = f.SHA256
		}
	}
	return up, nil
}

func hfImportEntry(job routing.StorageJob, snap StorageJobSnapshot) AgentHFImportDTO {
	files := snap.HFFiles
	if files == nil {
		files = []AgentHFFileSpecDTO{}
	}
	return AgentHFImportDTO{
		JobID: job.ID, Package: packageSpecOf(job, snap),
		Repo: snap.HFRepo, Commit: snap.HFCommit, Files: files,
	}
}

// StorageJobReportedBy reports whether serverID is the server that reports
// the job's progress: its source for every Phase 2 job kind, the target for
// a copy.
func StorageJobReportedBy(job routing.StorageJob, serverID string) bool {
	switch job.Kind {
	case routing.StorageJobCopy, routing.StorageJobInstalledDelete, routing.StorageJobInstalledVerify:
		return job.TargetServerID == serverID
	case routing.StorageJobUpload, routing.StorageJobHFImport, routing.StorageJobGitHubImport, routing.StorageJobStorageDelete, routing.StorageJobExtract:
		return job.SourceServerID == serverID
	}
	return false
}

// storageOutcome is a job's terminal result, from an agent report or from the
// sweeper.
type storageOutcome struct {
	State        string
	ErrorCode    string
	ErrorMessage string
	Result       *AgentTransferJobResult
	// ScriptLog (bounded) and SnapshotDigest (validated) are a copy's only:
	// they are written with the job's outcome (FinishStorageCopyJob).
	ScriptLog      string
	SnapshotDigest string
	// gatewaySide marks an outcome the gateway decided itself (the sweeper)
	// rather than one an agent reported: a running
	// copy failed this way may still finish on its agent
	// (noteRetentionOutcome).
	gatewaySide bool
}

func (o storageOutcome) resultJSON() string {
	if o.Result == nil {
		return ""
	}
	raw, err := json.Marshal(o.Result)
	if err != nil || len(raw) > maxStorageResultBytes {
		return ""
	}
	return string(raw)
}

// clampScriptLog bounds a reported script log: NUL bytes are dropped
// (cleanText), then at most maxStorageScriptLogBytes are kept from the end,
// starting at a rune boundary.
func clampScriptLog(s string) string {
	s = cleanText(s)
	if len(s) <= maxStorageScriptLogBytes {
		return s
	}
	s = s[len(s)-maxStorageScriptLogBytes:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// cleanText makes agent-reported text storable in a text column: Postgres
// rejects a NUL byte (valid UTF-8, and what a JSON \u0000 decodes to) and
// invalid UTF-8, so NUL is dropped and invalid sequences become U+FFFD.
func cleanText(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
}

// clampText cleans s (cleanText) and cuts it to at most n bytes on a rune
// boundary (a split rune would be invalid UTF-8).
func clampText(s string, n int) string {
	s = cleanText(s)
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// RecordTransferReport ingests an agent's report. An entry is dropped when its
// job is unknown, not running, or does not name serverID as the reporting
// server -- except a done report for an upload or import the gateway already
// cancelled or the sweeper failed (lateIngestDone): the agent installed
// the files anyway, so removeLateIngest sends them to the agent for removal.
// (A cancel or sweep that lands after this read is caught by
// recordIngestOutcome under catalogMu.) It returns the entries it accepted
// (one store read each); a terminal phase finishes the job through the
// per-kind handler. The Hugging Face list results are recorded last. A store
// error other than "job not found" is returned so the agent, which keeps
// reporting a terminal outcome, retries.
func (s *Service) RecordTransferReport(ctx context.Context, serverID string, rep AgentTransferReport) ([]AgentTransferJobReport, error) {
	began := s.clock().UTC()
	var firstErr error
	var accepted []AgentTransferJobReport
	reported := make(map[string]struct{}, len(rep.Jobs))
	running := map[string]struct{}{}
	for _, jr := range rep.Jobs {
		reported[jr.JobID] = struct{}{}
		if _, terminal := reportedJobState(jr.Phase); !terminal {
			running[jr.JobID] = struct{}{}
		}
		ok, err := s.ingestReportedJob(ctx, serverID, jr)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if ok {
			accepted = append(accepted, jr)
		}
	}
	s.pruneExtractAcks(serverID, reported)
	s.recordHFListResults(ctx, serverID, rep.HFLists)
	s.recordGitHubListResults(ctx, serverID, rep.GitHubLists)
	// rep.Mirror (bounded by the gateway's ingest) reports the prefill
	// runs, fills and cache deletes of the server's document.
	if err := s.recordMirrorReport(ctx, serverID, rep.Mirror); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.recordAreaReports(ctx, serverID, rep.Areas); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr == nil {
		s.markTransferReport(serverID, began, running)
	}
	return accepted, firstErr
}

// ingestReportedJob handles one entry of an agent's transfer report: it
// reports whether the entry was accepted and the store error to return to the
// agent, if any (a job that is not found is no error).
func (s *Service) ingestReportedJob(ctx context.Context, serverID string, jr AgentTransferJobReport) (bool, error) {
	job, err := s.routes.StorageJob(ctx, jr.JobID)
	if err != nil {
		if errors.Is(err, routing.ErrStorageJobNotFound) {
			return false, nil
		}
		return false, err
	}
	if job.State != routing.StorageJobRunning || !StorageJobReportedBy(job, serverID) {
		return false, s.ingestFinishedJobReport(ctx, serverID, job, jr)
	}
	state, terminal := reportedJobState(jr.Phase)
	if !terminal {
		switch job.Kind {
		case routing.StorageJobCopy:
			s.noteCopyPhase(job.ID, jr.Phase)
		case routing.StorageJobGitHubImport:
			s.noteGitHubRateLimit(ctx, job, jr)
		}
		return true, nil
	}
	out := storageOutcome{
		State:        state,
		ErrorCode:    clampText(jr.ErrorCode, maxStorageErrorCodeLen),
		ErrorMessage: clampText(jr.ErrorMessage, maxStorageErrorMessageLen),
		Result:       jr.Result,
	}
	if job.Kind == routing.StorageJobCopy {
		out.ScriptLog = clampScriptLog(jr.ScriptLog)
	}
	if state == routing.StorageJobFailed && out.ErrorCode == "" {
		out.ErrorCode = storageErrJobFailed
	}
	if err := s.dispatchStorageOutcome(ctx, job, out); err != nil {
		return true, err
	}
	if job.Kind == routing.StorageJobExtract {
		s.ackExtract(serverID, job.ID)
	}
	return true, nil
}

// ingestFinishedJobReport handles a report entry for a job that is not
// running or not this server's to report: a late done of an upload or
// import starts its removal (lateIngestDone), a finished extract's outcome
// is settled late and acknowledged (settleLateExtract); anything else is
// dropped.
func (s *Service) ingestFinishedJobReport(ctx context.Context, serverID string, job routing.StorageJob, jr AgentTransferJobReport) error {
	if job.Kind == routing.StorageJobCopy && job.TargetServerID != serverID && !routing.IsTerminalStorageJobState(job.State) {
		slog.Debug("storage: ignoring a copy report from a server that is not its target", "job_id", job.ID, "server_id", serverID)
	}
	if job.Kind == routing.StorageJobCopy && job.TargetServerID == serverID {
		s.noteLateCopyReport(job, jr.Phase)
	}
	if lateIngestDone(job, serverID, jr) {
		return s.removeLateIngest(ctx, job)
	}
	if job.Kind == routing.StorageJobExtract && StorageJobReportedBy(job, serverID) && routing.IsTerminalStorageJobState(job.State) {
		return s.settleLateExtract(ctx, serverID, job, jr)
	}
	return nil
}

// noteLateCopyReport feeds retention a report of the target for a copy the
// gateway already finished. Done: a copy cancelled or failed by the gateway
// that the target finished anyway, whose inventory may not show the package
// yet. For a copy the gateway cancelled or failed, a phase that is not
// terminal means the agent still runs it, so its unsure note is kept fresh
// (noteGivenUpCopyRunning); a failed or cancelled means the agent undid it,
// so its unsure note goes (dropGivenUpCopyNote).
func (s *Service) noteLateCopyReport(job routing.StorageJob, phase string) {
	if phase == transferPhaseDone {
		s.noteInstalledCopy(job, false)
		return
	}
	if job.State != routing.StorageJobCancelled && job.State != routing.StorageJobFailed {
		return
	}
	if _, terminal := reportedJobState(phase); terminal {
		s.dropGivenUpCopyNote(job)
		return
	}
	s.noteGivenUpCopyRunning(job)
}

// reportedJobState maps a terminal report phase to its job state; any other
// phase is progress only.
func reportedJobState(phase string) (string, bool) {
	switch phase {
	case transferPhaseDone:
		return routing.StorageJobDone, true
	case transferPhaseFailed:
		return routing.StorageJobFailed, true
	case transferPhaseCancelled:
		return routing.StorageJobCancelled, true
	}
	return "", false
}

// dispatchStorageOutcome hands a terminal outcome to the handler of the job's
// kind (the upload and import handlers live in service_storage_uploads.go, the
// delete handler in service_storage_catalog.go, the copy handler in
// service_storage_copies.go), then releases the queued jobs of the job's
// source (and a copy's target): a finished job may have freed a slot. A failed
// release is logged; the sweeper retries it. Retention learns of every
// outcome first (noteRetentionOutcome).
func (s *Service) dispatchStorageOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	// Before the handler: a copy may have installed its package even when
	// recording the outcome fails.
	s.noteRetentionOutcome(job, out)
	var err error
	switch job.Kind {
	case routing.StorageJobUpload:
		err = s.recordUploadOutcome(ctx, job, out)
	case routing.StorageJobHFImport:
		err = s.recordHFImportOutcome(ctx, job, out)
	case routing.StorageJobGitHubImport:
		s.forgetGitHubRateLimit(job.ID)
		err = s.recordIngestOutcome(ctx, job, out, StorageErrGitHubResultMismatch)
	case routing.StorageJobStorageDelete:
		err = s.recordStorageDeleteOutcome(ctx, job, out)
	case routing.StorageJobCopy:
		err = s.recordCopyOutcome(ctx, job, out)
	case routing.StorageJobInstalledDelete, routing.StorageJobInstalledVerify:
		err = s.recordInstalledJobOutcome(ctx, job, out)
	case routing.StorageJobExtract:
		err = s.recordExtractOutcome(ctx, job, out)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	for _, id := range jobServerIDs(job) {
		if rerr := s.releaseQueuedStorageJobs(ctx, id); rerr != nil {
			slog.Warn("storage: releasing queued jobs after an outcome failed", "server_id", id, "err", rerr)
		}
	}
	return nil
}

// finishStorageJobStore moves the job to its terminal state (a job already
// finished is not an error: the agent repeats an outcome until the job leaves
// its document). It does not push the document: every caller finishes under
// catalogMu and pushes after releasing it.
func (s *Service) finishStorageJobStore(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	err := s.routes.FinishStorageCopyJob(ctx, job.ID, routing.StorageJobOutcome{
		State:          out.State,
		At:             s.clock().UTC(),
		ErrorCode:      out.ErrorCode,
		ErrorMessage:   out.ErrorMessage,
		ResultJSON:     out.resultJSON(),
		ScriptLog:      out.ScriptLog,
		SnapshotDigest: out.SnapshotDigest,
	})
	if err != nil && !errors.Is(err, routing.ErrStorageJobFinished) {
		return err
	}
	s.forgetUploadChunk(job.ID)
	return nil
}

// SweepStorageJobs fails the running agent-driven jobs that went silent: a job
// whose newest sign of life -- start, or the agent's last report -- is
// StorageJobSilentTimeout old (job.agent_silent), and an upload with no relayed
// chunk for StorageUploadIdleTimeout (upload.expired). lastReport answers the
// gateway's newest report time of a job. A failing job does not stop the sweep.
// It then releases the queued jobs of every server that has one and drops the
// expired Hugging Face listings. The same tick reconciles the mirror's prefill
// work (reconcileMirrorPrefill), so a run, fill or cache delete whose agent
// never reports again ends within a tick of its stall window, also when the
// job listing fails.
func (s *Service) SweepStorageJobs(ctx context.Context, now time.Time, lastReport func(jobID string) (time.Time, bool)) {
	defer s.reconcileMirrorPrefill(ctx)
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		slog.Error("storage sweep: listing active jobs failed", "err", err)
		return
	}
	running := make(map[string]struct{}, len(jobs))
	gone := newServerPresence(s.routes)
	s.pruneCopyDerivations(jobs)
	for _, job := range jobs {
		if job.State == routing.StorageJobRunning {
			running[job.ID] = struct{}{}
		}
		if out, ok := s.sweepVerdict(ctx, job, now, lastReport, gone); ok {
			out.gatewaySide = true
			if err := s.dispatchStorageOutcome(ctx, job, out); err != nil {
				slog.Error("storage sweep: failing job failed", "job_id", job.ID, "err", err)
			}
		}
	}
	s.pruneUploadChunks(running)
	s.releaseAllQueuedStorageJobs(ctx, jobs)
	s.pruneHFListings()
	s.pruneGitHubListings()
	s.pruneGitHubRateLimits(running)
	s.pruneMirrorCacheListings()
}

// sweepVerdict decides whether the sweeper fails an active job, and how. An
// active job whose source or target server no longer exists fails with
// job.server_deleted; a running copy also fails when its grant expired, its
// path or secret can no longer be derived (the document omits it); a running
// agent-driven job fails when it went silent. A store error skips the job
// until the next pass.
func (s *Service) sweepVerdict(ctx context.Context, job routing.StorageJob, now time.Time, lastReport func(string) (time.Time, bool), servers *serverPresence) (storageOutcome, bool) {
	pastPull := job.Kind == routing.StorageJobCopy && job.State == routing.StorageJobRunning && s.copyIsPastPull(job.ID)
	if out, ok, done := sweepServersVerdict(ctx, job, servers, pastPull); done {
		return out, ok
	}
	if job.State != routing.StorageJobRunning {
		return storageOutcome{}, false
	}
	if out, ok, done := s.sweepRunningVerdict(ctx, job, now); done {
		return out, ok
	}
	timeout, code, msg, last := s.sweepSilenceBasis(job, lastReport)
	if now.Sub(last) < timeout {
		return storageOutcome{}, false
	}
	return sweepFail(code, msg)
}

// sweepFail is the verdict that fails the job with code and message.
func sweepFail(code, msg string) (storageOutcome, bool) {
	return storageOutcome{State: routing.StorageJobFailed, ErrorCode: code, ErrorMessage: msg}, true
}

// sweepServersVerdict fails a job whose source or target server is gone, or a
// copy whose source lost the storage role or whose target lost the role the
// copy needs (copyTargetRole: workload for an image, else ai).
// A copy past its pull (pastPull) no longer needs its source: its source is
// not checked, like a lost network path (deriveCopyGraced keeps delivering
// it), so a running install script is not killed. done is false when the job
// passes; a store error skips the job (done, not ok).
func sweepServersVerdict(ctx context.Context, job routing.StorageJob, servers *serverPresence, pastPull bool) (out storageOutcome, ok, done bool) {
	rows := map[string]routing.AIServer{}
	for _, id := range jobServerIDs(job) {
		if pastPull && id == job.SourceServerID {
			continue
		}
		srv, exists, err := servers.get(ctx, id)
		if err != nil {
			slog.Error("storage sweep: server lookup failed", "job_id", job.ID, "err", err)
			return storageOutcome{}, false, true
		}
		if !exists {
			out, ok = sweepFail(StorageErrServerDeleted, "the source or target server of this job no longer exists")
			return out, ok, true
		}
		rows[id] = srv
	}
	if job.Kind == routing.StorageJobCopy &&
		((!pastPull && !rows[job.SourceServerID].HasRole(routing.ServerRoleStorage)) || !rows[job.TargetServerID].HasRole(copyTargetRole(job))) {
		// A role removed after the job was created (defence in depth: the
		// roles are checked at creation).
		out, ok = sweepFail(copyResultServerNotFound, "the source lost its storage role or the target the role this copy needs")
		return out, ok, true
	}
	return storageOutcome{}, false, false
}

// copyTargetRole is the role the target of the copy job needs: workload for
// an image package (rolled out onto workload servers, which need not hold
// the ai role), else ai. A snapshot that does not parse needs ai; such a job
// fails on its snapshot anyway (deriveCopy).
func copyTargetRole(job routing.StorageJob) string {
	if snap, ok := parseStorageSnapshot(job); ok && snap.Kind == routing.StorageKindImage {
		return routing.ServerRoleWorkload
	}
	return routing.ServerRoleAI
}

// sweepRunningVerdict applies the checks of a running job that do not depend
// on silence: an installed delete or verify without its id, and a copy whose grant
// expired or whose path or secret can no longer be derived. done is false when
// the job passes.
func (s *Service) sweepRunningVerdict(ctx context.Context, job routing.StorageJob, now time.Time) (out storageOutcome, ok, done bool) {
	if isInstalledJobKind(job.Kind) && installedJobIDOf(job) == "" {
		out, ok = sweepFail(StorageErrSnapshotInvalid, msgSnapshotUnreadable)
		return out, ok, true
	}
	if job.Kind != routing.StorageJobCopy {
		return storageOutcome{}, false, false
	}
	if job.ExpiresAt == nil || !now.Before(*job.ExpiresAt) {
		out, ok = sweepFail(CopyErrGrantExpired, "the copy was not finished before its grant expired")
		return out, ok, true
	}
	res, err := s.deriveCopyGraced(ctx, job, now)
	if err != nil {
		slog.Error("storage sweep: deriving a copy failed", "job_id", job.ID, "err", err)
		return storageOutcome{}, false, true
	}
	if res.code != "" {
		out, ok = sweepFail(res.code, res.msg)
		return out, ok, true
	}
	return storageOutcome{}, false, false
}

// sweepSilenceBasis is the silence timeout of a running job with its failure
// code and message, and the time of its newest sign of life: its start (or
// creation), the process start, an upload's last relayed chunk, or the agent's
// last report.
func (s *Service) sweepSilenceBasis(job routing.StorageJob, lastReport func(string) (time.Time, bool)) (timeout time.Duration, code, msg string, last time.Time) {
	last = job.CreatedAt
	if job.StartedAt != nil {
		last = *job.StartedAt
	}
	if s.storage.processStart.After(last) {
		last = s.storage.processStart
	}
	timeout, code, msg = StorageJobSilentTimeout, StorageErrAgentSilent, "the agent stopped reporting on this job"
	if job.Kind == routing.StorageJobUpload {
		timeout, code, msg = StorageUploadIdleTimeout, StorageErrUploadExpired, "the upload received no data for too long"
		if at, ok := s.lastUploadChunk(job.ID); ok && at.After(last) {
			last = at
		}
	} else if lastReport != nil {
		if at, ok := lastReport(job.ID); ok && at.After(last) {
			last = at
		}
	}
	return timeout, code, msg, last
}

// serverPresence memoizes server lookups for one sweep.
type serverPresence struct {
	routes routing.Store
	seen   map[string]*routing.AIServer // nil: the server does not exist
}

func newServerPresence(routes routing.Store) *serverPresence {
	return &serverPresence{routes: routes, seen: map[string]*routing.AIServer{}}
}

func (p *serverPresence) get(ctx context.Context, id string) (routing.AIServer, bool, error) {
	if v, ok := p.seen[id]; ok {
		if v == nil {
			return routing.AIServer{}, false, nil
		}
		return *v, true, nil
	}
	srv, err := p.routes.AIServerByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		p.seen[id] = nil
		return routing.AIServer{}, false, nil
	}
	if err != nil {
		return routing.AIServer{}, false, err
	}
	p.seen[id] = &srv
	return srv, true, nil
}

// pruneUploadChunks drops the chunk times of jobs that are no longer running.
func (s *Service) pruneUploadChunks(running map[string]struct{}) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	for id := range s.storage.chunkAt {
		if _, ok := running[id]; !ok {
			delete(s.storage.chunkAt, id)
		}
	}
}

// RecordTransferCapabilities stores the agent-reported capability documents
// of serverID -- storage, install, mirror (serve) and mirror_client -- each
// only when it differs from what this process last wrote for the server (a
// nil document leaves its column alone). The mirror blocks also go to the
// in-memory runtime (noteMirrorCaps, Ruling 11), which keeps them whole; the
// stored mirror block leaves out the per-source usage, which moves with every
// fetch and is live state only.
//
// A report that changes what the server's op-gw-access policy opens for its
// storage listener (the port, or whether the role is effective) reconciles
// that policy in the background, so an upload does not wait for the periodic
// fleet reconcile; the first report of a server in this process counts as a
// change. A changed storage block also publishes the documents of the AI
// servers that route to this server's mirror (its endpoint moves with the
// listener) and, like a changed mirror block, re-checks the active prefill
// runs (reconcileMirrorPrefill). The mirror blocks shape no document.
func (s *Service) RecordTransferCapabilities(ctx context.Context, serverID string, storageJSON, installJSON, mirrorJSON, mirrorClientJSON *string) error {
	if storageJSON == nil && installJSON == nil && mirrorJSON == nil && mirrorClientJSON == nil {
		return nil
	}
	storedMirror := s.noteReportedMirrorCaps(serverID, mirrorJSON, mirrorClientJSON)
	changed, err := s.recordTransferCapabilities(ctx, serverID, [capsBlocks]*string{storageJSON, installJSON, storedMirror, mirrorClientJSON})
	if err != nil {
		return err
	}
	if changed[capsBlockStorage] || changed[capsBlockInstall] {
		s.pushCapabilityDependents(ctx, serverID)
		if storageJSON != nil {
			// A listener or port change moves which copies take the mesh
			// path: the storage policy follows without waiting for the fleet
			// pass.
			s.reconcileStoragePoliciesAsync()
		}
	}
	switch {
	case changed[capsBlockStorage]:
		s.NotifyMirrorDependents(ctx, serverID)
	case changed[capsBlockMirror]:
		// Tools or the local internet switch moved: a prefill run may
		// have lost its resolver.
		s.reconcileMirrorPrefill(ctx)
	}
	if storageJSON != nil {
		s.reconcilePolicyOnStoragePortChange(serverID, *storageJSON)
	}
	return nil
}

// noteReportedMirrorCaps hands the reported mirror blocks to the in-memory
// runtime and returns the serve block to store: the same block without its
// usage (nil when there is none, or it cannot be read).
func (s *Service) noteReportedMirrorCaps(serverID string, mirrorJSON, mirrorClientJSON *string) *string {
	var serve *MirrorCaps
	var client *MirrorClientCaps
	var stored *string
	if mirrorJSON != nil {
		var v MirrorCaps
		if err := json.Unmarshal([]byte(*mirrorJSON), &v); err != nil {
			slog.Warn("mirror: reported mirror capabilities unreadable", "server_id", serverID)
		} else {
			serve = &v
			persisted := v
			persisted.Usage = []MirrorSourceUsage{}
			raw, err := json.Marshal(persisted)
			if err == nil {
				doc := string(raw)
				stored = &doc
			}
		}
	}
	if mirrorClientJSON != nil {
		var v MirrorClientCaps
		if err := json.Unmarshal([]byte(*mirrorClientJSON), &v); err != nil {
			slog.Warn("mirror: reported mirror client capabilities unreadable", "server_id", serverID)
		} else {
			client = &v
		}
	}
	if serve != nil || client != nil {
		s.noteMirrorCaps(serverID, serve, client)
	}
	return stored
}

// storagePolicyPort is the listener port the access policy opens by a
// capabilities document: its port while the role is effective (declared,
// with a storage directory), else 0.
func (s *Service) storagePolicyPort(serverID, storageJSON string) int {
	var caps StorageCaps
	if json.Unmarshal([]byte(storageJSON), &caps) != nil {
		return 0
	}
	declared := s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureStorageRole)
	if !declared || (!caps.BinariesDir && !caps.ModelsDir) {
		return 0
	}
	return caps.ListenPort
}

// reconcilePolicyOnStoragePortChange starts a background reconcile of the
// server's access policy when the port it opens for the storage listener
// differs from the last one seen in this process.
func (s *Service) reconcilePolicyOnStoragePortChange(serverID, storageJSON string) {
	port := s.storagePolicyPort(serverID, storageJSON)
	s.storage.mu.Lock()
	prev, seen := s.storage.policyPort[serverID]
	if s.storage.policyPort == nil {
		s.storage.policyPort = map[string]int{}
	}
	s.storage.policyPort[serverID] = port
	s.storage.mu.Unlock()
	if seen && prev == port {
		return
	}
	s.netbird.policySideEffectWG.Add(1)
	go func() {
		defer s.netbird.policySideEffectWG.Done()
		s.reconcileServerPolicy(context.Background(), serverID)
	}()
}

// pushCapabilityDependents publishes the documents a capability change can
// alter: the server's own and the counterpart of each of its active copies
// (the listener coming up, a port or TLS change moves a copy's source
// endpoint; a cap change moves the release). Best effort: a failed read is
// left to the agents' poll.
func (s *Service) pushCapabilityDependents(ctx context.Context, serverID string) {
	s.transferDocumentChanged(serverID)
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.Kind != routing.StorageJobCopy || (j.SourceServerID != serverID && j.TargetServerID != serverID) {
			continue
		}
		for _, id := range jobServerIDs(j) {
			if id != serverID {
				s.transferDocumentChanged(id)
			}
		}
	}
}

// The capability blocks of one server, in UpsertTransferCapabilities order.
const (
	capsBlockStorage = iota
	capsBlockInstall
	capsBlockMirror
	capsBlockMirrorClient
	capsBlocks
)

// recordTransferCapabilities writes the present blocks when at least one
// differs from the last one this process wrote, and reports which differed.
func (s *Service) recordTransferCapabilities(ctx context.Context, serverID string, blocks [capsBlocks]*string) ([capsBlocks]bool, error) {
	var changed [capsBlocks]bool
	var digests [capsBlocks]*[sha256.Size]byte
	for i, p := range blocks {
		if p != nil {
			d := sha256.Sum256([]byte(*p))
			digests[i] = &d
		}
	}
	// A nil block keeps its previous contribution: the digests are kept per
	// block, so only a block that is present and different forces a write.
	s.storage.mu.Lock()
	prev := s.storage.capsDigest[serverID]
	s.storage.mu.Unlock()
	anyChanged := false
	for i, d := range digests {
		if d != nil && (prev[i] == nil || *prev[i] != *d) {
			changed[i], anyChanged = true, true
		}
	}
	if !anyChanged {
		return changed, nil
	}
	if err := s.routes.UpsertTransferCapabilities(ctx, serverID, blocks[capsBlockStorage], blocks[capsBlockInstall], blocks[capsBlockMirror], blocks[capsBlockMirrorClient], s.clock().UTC()); err != nil {
		return [capsBlocks]bool{}, err
	}
	s.storage.mu.Lock()
	if s.storage.capsDigest == nil {
		s.storage.capsDigest = map[string][capsBlocks]*[sha256.Size]byte{}
	}
	cur := s.storage.capsDigest[serverID]
	for i, d := range digests {
		if d != nil {
			cur[i] = d
		}
	}
	s.storage.capsDigest[serverID] = cur
	s.storage.mu.Unlock()
	return changed, nil
}

// StorageInventoryEntry is one package of an agent-reported on-disk inventory.
type StorageInventoryEntry struct {
	PackageID string
	Files     []StorageInventoryFile
}

// StorageInventoryFile is one inventory file; Size -1 means missing.
type StorageInventoryFile struct {
	RelPath string
	Size    int64
}

// StorageAgentStatusDTO is the live state of a server's storage role.
// Effective means the role is carried, the agent declared storage_role, it
// reported capabilities and at least one storage directory is configured.
type StorageAgentStatusDTO struct {
	Effective              bool `json:"effective"`
	Declared               bool `json:"declared"`
	BinariesDir            bool `json:"binaries_dir"`
	ModelsDir              bool `json:"models_dir"`
	Listening              bool `json:"listening"`
	TLS                    bool `json:"tls"`
	HFTokenConfigured      bool `json:"hf_token_configured"`
	ListenPort             int  `json:"listen_port"`
	MaxConcurrentTransfers int  `json:"max_concurrent_transfers"`
	MaxTransferMbps        int  `json:"max_transfer_mbps"`
	// Versions: the agent declares storage_versions, so a package with a
	// model version, a variant or a platform can be stored on it. The portal
	// hides those fields when it is false.
	Versions bool `json:"versions"`
	// SharedPackages: the agent declares storage_shared_packages, so a shared
	// package and dependencies can be stored on it. The portal hides the
	// shared option and the dependency editor when it is false.
	SharedPackages bool `json:"shared_packages"`
	// GitHub: the agent declares storage_github, so releases can be listed
	// and assets imported. The portal hides the GitHub sources when false.
	GitHub bool `json:"github"`
	// Images: the agent declares storage_images, so image packages can be
	// uploaded to it. The portal offers image uploads only when it is true.
	Images bool `json:"images"`
}

// storageStatus derives srv's storage status from the declared features and
// the stored capabilities. A read error counts as "no capabilities".
func (s *Service) storageStatus(ctx context.Context, srv routing.AIServer) StorageAgentStatusDTO {
	st, err := s.storageStatusErr(ctx, srv)
	if err != nil {
		slog.Warn("storage status: capabilities read failed", "server_id", srv.ID, "err", err)
	}
	return st
}

// storageStatusErr is storageStatus with the capabilities read error
// returned (with the status known without the capabilities), for a caller
// that must not treat a transient failure as "no capabilities".
func (s *Service) storageStatusErr(ctx context.Context, srv routing.AIServer) (StorageAgentStatusDTO, error) {
	var st StorageAgentStatusDTO
	if !srv.HasRole(routing.ServerRoleStorage) {
		return st, nil
	}
	st.Declared = s.agentFeatures != nil && s.agentFeatures.Has(srv.ID, AgentFeatureStorageRole)
	st.Versions = s.storageAgentHasVersions(srv.ID)
	st.SharedPackages = s.agentFeatures != nil && s.agentFeatures.Has(srv.ID, AgentFeatureSharedPackages)
	st.GitHub = s.agentHas(srv.ID, AgentFeatureStorageGitHub)
	st.Images = s.agentHas(srv.ID, AgentFeatureStorageImages)
	caps, ok, err := s.routes.TransferCapabilities(ctx, srv.ID)
	if err != nil {
		return st, err
	}
	if !ok || caps.StorageJSON == "" {
		return st, nil
	}
	var raw StorageCaps
	if err := json.Unmarshal([]byte(caps.StorageJSON), &raw); err != nil {
		return st, nil
	}
	st.BinariesDir, st.ModelsDir = raw.BinariesDir, raw.ModelsDir
	st.Listening, st.TLS, st.HFTokenConfigured = raw.Listening, raw.TLS, raw.HFTokenConfigured
	st.ListenPort, st.MaxConcurrentTransfers, st.MaxTransferMbps = raw.ListenPort, raw.MaxConcurrentTransfers, raw.MaxTransferMbps
	st.Effective = st.Declared && (st.BinariesDir || st.ModelsDir)
	return st, nil
}

// StorageJobProgressDTO is the live progress of a running storage job, kept by
// the gateway from the agent's reports (gateway.storageProgressRegistry) and
// overlaid on the job by the portal endpoints.
type StorageJobProgressDTO struct {
	Phase       string    `json:"phase"`
	BytesDone   int64     `json:"bytes_done"`
	BytesTotal  int64     `json:"bytes_total"`
	RateBPS     int64     `json:"rate_bps"`
	ETASeconds  *int64    `json:"eta_seconds"`
	CurrentFile string    `json:"current_file,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Reason is why a queued job waits (install.dependency_pending: a copy
	// queued for a shared package it depends on); empty otherwise. It is not
	// an error: the job's error_code stays empty until it fails.
	Reason string `json:"reason,omitempty"`
	// ResetAt is when a GitHub import waiting with the reason
	// github.rate_limited continues (GitHub's rate-limit reset, parsed from
	// the agent's report); absent otherwise.
	ResetAt *time.Time `json:"reset_at,omitempty"`
}

// msgSnapshotUnreadable is the error message of a job whose package snapshot
// cannot be parsed (StorageErrSnapshotInvalid).
const msgSnapshotUnreadable = "the job's package snapshot is unreadable"
