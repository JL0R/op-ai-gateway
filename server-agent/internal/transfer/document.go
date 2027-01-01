// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package transfer carries the gateway's per-agent transfer document: the
// desired state of upload sessions, Hugging Face and GitHub list requests,
// Hugging Face and GitHub imports and package deletes, copy grants, a copy
// target's copies and installed-package deletes, and the mirror (what a
// storage server serves, and what an AI server's forwarder routes). It is
// delivered like the runtime-config document -- a WebSocket push, an HTTP
// poll backstop and an on-disk cache -- and the agent reports progress and
// results upward in a Report. This package only moves the document and the
// report; the consumers that act on it (the storage server first) implement
// Consumer.
//
// The JSON names below are a contract with the gateway, which mirrors them
// byte for byte. Error messages that travel in a report are short English
// diagnostics and never contain a path, URL or token.
package transfer

import (
	"encoding/json"
	"math"
	"op-ai-server-agent/internal/pkgfmt"
	"time"
)

// GatewayFeature is the gateway-declared feature that says the gateway derives
// and serves the transfer document and ingests transfer reports. Nothing is
// fetched or applied while it is not declared.
const GatewayFeature = "storage_transfers"

// MirrorGatewayFeature is the gateway-declared feature that says the gateway
// derives the document's mirror sections (storage.mirror, mirror) and
// ingests the report's mirror part.
const MirrorGatewayFeature = "storage_mirror"

// Job phases, as reported in JobReport.Phase.
const (
	PhaseQueued       = "queued"
	PhaseTransferring = "transferring"
	PhaseVerifying    = "verifying"
	PhaseExtracting   = "extracting"
	PhaseInstalling   = "installing"
	// PhaseScripting: a binary package's install script runs at its final
	// path (after installing, before done).
	PhaseScripting = "scripting"
	// PhaseImporting and PhasePreparing are the phases of an image copy after
	// its bytes arrived: the image is loaded into the local Docker store
	// (importing) and its layers are made ready to run (preparing).
	PhaseImporting = "importing"
	PhasePreparing = "preparing"
	PhaseDone      = "done"
	PhaseFailed    = "failed"
	PhaseCancelled = "cancelled"
)

// Document is the whole desired state for one agent. Storage is present for a
// storage server; Target is reserved for the copy-target role; Mirror is the
// mirror client's section (an agent that runs the forwarder).
type Document struct {
	ETag    string               `json:"etag"`
	Storage *StorageSection      `json:"storage,omitempty"`
	Target  *TargetSection       `json:"target,omitempty"`
	Mirror  *MirrorClientSection `json:"mirror,omitempty"`
}

// StorageSection is what a storage server has to serve or do.
type StorageSection struct {
	Uploads   []UploadSession `json:"uploads"`
	HFLists   []HFListRequest `json:"hf_lists"`
	HFImports []HFImport      `json:"hf_imports"`
	Deletes   []PackageDelete `json:"deletes"`
	// Grants authorise target agents to pull package files from this server.
	Grants []CopyGrant `json:"grants"`
	// Mirror is what this server's mirror serves and does; absent while the
	// server serves no mirror source.
	Mirror *MirrorServeSection `json:"mirror,omitempty"`
	// Extracts move files common to several packages into a shared package
	// (sent only to an agent declaring storage_content_store).
	Extracts []Extract `json:"extracts,omitempty"`
	// ExtractAcks are the extract jobs whose outcome the gateway settled:
	// the agent stops reporting them (it keeps reporting a finished
	// extract's outcome after its job left the document until then).
	ExtractAcks []string `json:"extract_acks,omitempty"`
	// GitHubLists ask for a repository's releases and GitHubImports download
	// release assets as binary packages (both sent only to an agent
	// declaring storage_github).
	GitHubLists   []GitHubList   `json:"github_lists,omitempty"`
	GitHubImports []GitHubImport `json:"github_imports,omitempty"`
	// Areas are the file areas this server holds and who may use them (sent
	// only to an agent declaring area_store).
	Areas []AreaGrant `json:"areas,omitempty"`
}

// AreaGrant is one file area of a storage server: its id, its quota and the
// keys that authorise access to it. The gateway keeps the secrets; the
// document carries only their SHA-256. An exclusive area allows one writer
// at a time: every append must carry the fencing epoch of its current lease.
type AreaGrant struct {
	AreaID     string    `json:"area_id"`
	QuotaBytes int64     `json:"quota_bytes"`
	Keys       []AreaKey `json:"keys"`
	Exclusive  bool      `json:"exclusive,omitempty"`
}

// AreaKey is one access key of an area: the SHA-256 of its secret (64
// lowercase hex) and the access it grants: admin, rw or ro.
type AreaKey struct {
	SecretSHA256 string `json:"secret_sha256"`
	Access       string `json:"access"`
}

// Extract asks the storage server to move the contents with the SHA-256 in
// Files out of every package in Packages and into the shared package Shared:
// model files are re-linked to their content-store blobs, archive entries are
// repacked into new archives. Existing marks a shared package that already
// holds every file (the originals only lose them); otherwise Shared is
// created: a model's Files name each content's rel_path, size and SHA-256 in
// it, a binary's single file names its archive's rel_path (its entries are
// those of the first package's archive). LibraryDirs are the library
// directories the gateway planned for a new binary shared package's
// descriptor: every directory below the root that holds an extracted entry
// of the first package (sorted, none for a model); the agent refuses the
// extract before changing anything when its own differ. The job's result
// lists every package it changed or created (JobResult.Packages).
type Extract struct {
	JobID       string      `json:"job_id"`
	Shared      PackageSpec `json:"shared"`
	Existing    bool        `json:"existing,omitempty"`
	Packages    []string    `json:"packages"`
	Files       []string    `json:"files"`
	LibraryDirs []string    `json:"library_dirs,omitempty"`
}

// MirrorServeSection is a storage server's mirror: whether it may reach the
// internet (the effective switch is this AND the local
// mirror_allow_internet), its retention, the sources it serves, the read keys
// that open them, this server's own peer key (the bearer it presents to other
// mirror servers; sealed in the on-disk cache, never logged), and the prefill
// runs, fills, cache deletes, cache entry deletes and cache lists it has to
// perform.
type MirrorServeSection struct {
	Internet     bool                `json:"internet"`
	Retention    MirrorRetention     `json:"retention"`
	Sources      []MirrorSourceSpec  `json:"sources"`
	Keys         []MirrorKeyGrant    `json:"keys"`
	PeerKey      string              `json:"peer_key"`
	Prefill      []MirrorPrefillRun  `json:"prefill"`
	Fills        []MirrorFill        `json:"fills"`
	CacheDeletes []MirrorCacheDelete `json:"cache_deletes"`
	// CacheEntryDeletes are deletes of one exact entry. They travel apart
	// from CacheDeletes so an agent before 0.31.0, which knows only
	// cache_deletes, ignores them instead of reading the key as a prefix;
	// their results are reported in the report's cache_deletes by id.
	CacheEntryDeletes []MirrorCacheEntryDelete `json:"cache_entry_deletes"`
	CacheLists        []MirrorCacheList        `json:"cache_lists"`
}

// MirrorRetention is the store's retention: Mode "keep" or "lru", MaxBytes
// the gateway's cap (0 = none; the local mirror_max_bytes caps it further).
type MirrorRetention struct {
	Mode     string `json:"mode"`
	MaxBytes int64  `json:"max_bytes"`
}

// MirrorSourceSpec is one source this server serves: its name, type, the
// type's config values, the extra hosts redirects and file links may lead
// to, and the NAME of the environment variable holding the upstream
// credential (never the credential).
type MirrorSourceSpec struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Config        map[string]string `json:"config"`
	RedirectHosts []string          `json:"redirect_hosts"`
	CredentialEnv string            `json:"credential_env,omitempty"`
	// Sync: the source syncs between storage servers. Sent only to an agent
	// declaring mirror_sync.
	Sync bool `json:"sync,omitempty"`
	// SyncPeers are the other servers serving the source that declare
	// mirror_sync, as this server reaches their listeners (reachable ones
	// only, at most 16, failover order).
	SyncPeers []MirrorEndpoint `json:"sync_peers,omitempty"`
}

// MirrorKeyGrant authorises one read key: only its SHA-256 travels. Kind is
// "ai" (an AI server's forwarder) or "storage" (another mirror server's peer
// key); Sources lists the sources the key opens.
type MirrorKeyGrant struct {
	KeySHA256 string   `json:"key_sha256"`
	Kind      string   `json:"kind"`
	ServerID  string   `json:"server_id"`
	Sources   []string `json:"sources"`
}

// MirrorEndpoint is a mirror server's storage listener. ServerName is the
// certificate name TLS is verified against.
type MirrorEndpoint struct {
	ServerID   string `json:"server_id"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	TLS        bool   `json:"tls"`
	ServerName string `json:"server_name,omitempty"`
}

// MirrorRouteSource is one source as a client routes it: Primary marks a
// profile's default index of its type, and Endpoints are the servers serving
// it in failover order (empty = no server serving it is reachable). Config
// is the source's decoded config, sent in prefill runs only (a resolver
// matches a files URL to a source it does not serve by its base_url).
type MirrorRouteSource struct {
	Name      string            `json:"name"`
	Type      string            `json:"type"`
	Primary   bool              `json:"primary"`
	Endpoints []MirrorEndpoint  `json:"endpoints"`
	Config    map[string]string `json:"config,omitempty"`
	// PortOffset, set on an oci source, is its listener's offset from the
	// client's mirror_client_oci_base_port (nil: the source routes on the
	// main port only).
	PortOffset *int `json:"port_offset,omitempty"`
}

// MirrorPrefillRun is one prefill run this server resolves: the profile's
// target fields, its sources and the prefill entries.
type MirrorPrefillRun struct {
	RunID   string               `json:"run_id"`
	Target  map[string]string    `json:"target"`
	Sources []MirrorRouteSource  `json:"sources"`
	Entries []MirrorPrefillEntry `json:"entries"`
}

// MirrorPrefillEntry is one prefill list entry: its position, its source
// type and the type's spec (for pypi a requirements text).
type MirrorPrefillEntry struct {
	Index int    `json:"index"`
	Type  string `json:"type"`
	Spec  string `json:"spec"`
}

// MirrorFill asks this server to take a prefill run's artifacts of one
// source from the holder (and else from upstream when online).
type MirrorFill struct {
	RunID  string         `json:"run_id"`
	Source string         `json:"source"`
	Paths  []string       `json:"paths"`
	Holder MirrorEndpoint `json:"holder"`
}

// MirrorCacheDelete asks this server to delete a source's store entries
// below Prefix ("" = all of the source).
type MirrorCacheDelete struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Prefix string `json:"prefix"`
}

// MirrorCacheEntryDelete asks this server to delete the one store entry of a
// source whose key is Key (nothing when no entry has that very key).
type MirrorCacheEntryDelete struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Key    string `json:"key"`
}

// MirrorCacheList asks this server to list a source's store entries whose key
// starts with Prefix and sorts after After, at most Limit (1..200, 0 = 100).
type MirrorCacheList struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Prefix string `json:"prefix"`
	After  string `json:"after"`
	Limit  int    `json:"limit"`
}

// MirrorClientSection is what an AI server's forwarder routes: the read key
// it presents (sealed in the on-disk cache, never logged), whether
// containers may reach it, and the profile's sources.
type MirrorClientSection struct {
	ReadKey         string              `json:"read_key"`
	ContainerAccess bool                `json:"container_access"`
	Sources         []MirrorRouteSource `json:"sources"`
}

// CopyGrant lets one copy job read a package's files from a storage server.
// Only the hash of the copy secret travels; the file list (with the gateway
// manifest's size and SHA-256) is what the storage listener re-checks.
type CopyGrant struct {
	JobID          string     `json:"job_id"`
	PackageID      string     `json:"package_id"`
	Files          []FileSpec `json:"files"`
	RequesterAddrs []string   `json:"requester_addrs"`
	SecretSHA256   string     `json:"secret_sha256"`
	ExpiresAt      time.Time  `json:"expires_at"`
}

// TargetSection is what a copy target has to pull and install, which of
// its installed packages it has to delete, and which it has to verify.
type TargetSection struct {
	Copies  []CopyJob         `json:"copies"`
	Deletes []InstalledDelete `json:"deletes"`
	// Verifies are on-demand content checks of installed packages (only
	// for an agent declaring installed_verify).
	Verifies []InstalledVerify `json:"verifies"`
}

// InstalledDelete asks a copy target to delete the package it installed
// through the copy job InstallJobID: exactly the files and (then empty)
// directories its install ledger lists for that job, never while a runtime
// instance runs one of its binaries.
type InstalledDelete struct {
	JobID        string `json:"job_id"`
	InstallJobID string `json:"install_job_id"`
}

// InstalledVerify asks a copy target to re-hash every file of the package it
// installed through the copy job InstallJobID against its install ledger and
// report done, or failed install.verify_mismatch naming the first
// mismatching path relative to the package root.
type InstalledVerify struct {
	JobID        string `json:"job_id"`
	InstallJobID string `json:"install_job_id"`
}

// CopyJob is one package copy a target agent performs. Package.Files is the
// gateway manifest every file is verified against. Entries is the marshalled
// []pkgfmt.Entry of an archive (binary packages only). Secret is the bearer
// the storage listener checks against the grant's secret_sha256; it is sealed
// in the on-disk cache and never logged.
type CopyJob struct {
	JobID         string          `json:"job_id"`
	Package       PackageSpec     `json:"package"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	Source        SourceEndpoint  `json:"source"`
	Secret        string          `json:"secret"`
	ExpiresAt     time.Time       `json:"expires_at"`
	// Target is where the package is installed: "" or "native" on this
	// host, "wsl:<distro>" in one of its WSL install roots.
	Target string `json:"target,omitempty"`
	// Dependencies are the shared packages the package depends on, by key
	// and digest (package ids are per storage server): the target admits
	// the copy only once it holds a committed shared install with equal
	// coordinates and digest for each.
	Dependencies []DependencyRef `json:"dependencies,omitempty"`
	// AsDependency marks the copy of a shared package the gateway created
	// only because a dependant needs it: the target removes such a package
	// again once its last dependant is deleted.
	AsDependency bool `json:"as_dependency,omitempty"`
	// Image is the platform of an image package this copy delivers; set
	// exactly for Package.Kind "image". The copy fetches only that
	// platform's manifest, config and layer blobs.
	Image *ImageCopy `json:"image,omitempty"`
}

// ImageCopy names the one platform variant of an image package a copy
// delivers. Bytes is the platform's manifest, config and layer bytes.
type ImageCopy struct {
	IndexDigest    string `json:"index_digest"`
	Platform       string `json:"platform"` // "linux/amd64" | "linux/arm64"
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
}

// DependencyRef names a shared package by its key and its package digest
// (pkgfmt.PackageDigest over the package's manifest files).
type DependencyRef struct {
	Kind     string `json:"kind"`
	Category string `json:"category"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Variant  string `json:"variant"`
	Digest   string `json:"digest"`
}

// SourceEndpoint is where the storage server's listener is reached.
// ServerName is the certificate name TLS is verified against.
type SourceEndpoint struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	TLS        bool   `json:"tls"`
	ServerName string `json:"server_name,omitempty"`
}

// PackageSpec describes one package: a binary archive or a model directory.
type PackageSpec struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	Category      string     `json:"category"`
	Name          string     `json:"name"`
	Version       string     `json:"version"`
	Variant       string     `json:"variant"`
	Platform      string     `json:"platform"`
	ArchiveFormat string     `json:"archive_format"`
	Files         []FileSpec `json:"files"`
	// Shared marks a shared package: a copy target installs it below the
	// .shared directory of its install directory.
	Shared bool `json:"shared,omitempty"`
}

// FileSpec is one file of a package. SHA256 is empty until it is known.
type FileSpec struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"`
}

// UploadSession is one browser upload the storage server accepts. Only the
// hash of the session secret travels; ExpectedSHA256 is keyed by rel_path.
type UploadSession struct {
	JobID          string            `json:"job_id"`
	SecretSHA256   string            `json:"secret_sha256"`
	Package        PackageSpec       `json:"package"`
	ExpectedSHA256 map[string]string `json:"expected_sha256,omitempty"`
}

// HFListRequest asks the storage server to list a Hugging Face repository.
type HFListRequest struct {
	RequestID string `json:"request_id"`
	Repo      string `json:"repo"`
	Revision  string `json:"revision"`
}

// HFImport is one Hugging Face import job.
type HFImport struct {
	JobID   string       `json:"job_id"`
	Package PackageSpec  `json:"package"`
	Repo    string       `json:"repo"`
	Commit  string       `json:"commit"`
	Files   []HFFileSpec `json:"files"`
}

// HFFileSpec is one repository file of an import.
type HFFileSpec struct {
	Path      string `json:"path"`
	RelPath   string `json:"rel_path"`
	Size      int64  `json:"size"`
	LFSSHA256 string `json:"lfs_sha256,omitempty"`
	BlobID    string `json:"blob_id,omitempty"`
}

// GitHubList asks the storage server to list the releases of the GitHub
// repository Repo ("owner/name"); ID keys the request and its result.
type GitHubList struct {
	ID   string `json:"id"`
	Repo string `json:"repo"`
}

// GitHubImport is one GitHub release asset download: the asset (by id, with
// its name, size and GitHub's SHA-256 digest from the listing) becomes the
// binary package PackageID at name/version/variant/platform; its archive
// format follows from the asset name (.zip or .tar.gz). Shared marks a
// shared package. An asset without a digest is refused. Tag is
// informational (the asset is fetched by id and verified by digest).
type GitHubImport struct {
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

// PackageDelete asks the storage server to remove an installed package.
type PackageDelete struct {
	JobID     string `json:"job_id"`
	PackageID string `json:"package_id"`
}

// Report is the agent's upward state: one entry per job still in the document
// (a terminal outcome is repeated until the job leaves it) and the results of
// Hugging Face list requests.
type Report struct {
	Jobs        []JobReport        `json:"jobs"`
	HFLists     []HFListResult     `json:"hf_lists,omitempty"`
	GitHubLists []GitHubListResult `json:"github_lists,omitempty"`
	Mirror      *MirrorReport      `json:"mirror,omitempty"`
	// Areas is the usage and journal position of each held area.
	Areas []AreaReport `json:"areas,omitempty"`
}

// AreaReport is one area's upward state: stored bytes, chunk count and the
// journal positions. Error is a stable code, never a path or a secret.
type AreaReport struct {
	AreaID                 string `json:"area_id"`
	StoredBytes            int64  `json:"stored_bytes"`
	ChunkCount             int64  `json:"chunk_count"`
	HeadSeq                uint64 `json:"head_seq"`
	OldestSeq              uint64 `json:"oldest_seq"`
	CheckpointSeq          uint64 `json:"checkpoint_seq"`
	EntriesSinceCheckpoint int64  `json:"entries_since_checkpoint"`
	Error                  string `json:"error,omitempty"`
}

// MirrorReport is the mirror's upward state: prefill runs, fills and cache
// deletes still in the document (a terminal result is repeated until the
// entry leaves it).
type MirrorReport struct {
	Prefill      []MirrorPrefillResult     `json:"prefill"`
	Fills        []MirrorFillResult        `json:"fills"`
	CacheDeletes []MirrorCacheDeleteResult `json:"cache_deletes"`
	CacheLists   []MirrorCacheListResult   `json:"cache_lists"`
	Sync         []MirrorSyncResult        `json:"sync,omitempty"`
}

// MaxSyncResults bounds the sync results of one report (the agent's cap on
// (source, peer) pairs).
const MaxSyncResults = 64

// MirrorSyncResult is one (source, peer) pass: State "running", "done",
// "partial" or "failed" (Code says why a pass failed), the agent-clock times,
// and its counts.
type MirrorSyncResult struct {
	Source       string    `json:"source"`
	PeerServerID string    `json:"peer_server_id"`
	State        string    `json:"state"`
	Code         string    `json:"code,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at,omitzero"`
	Listed       int       `json:"listed"`
	Pulled       int       `json:"pulled"`
	PulledBytes  int64     `json:"pulled_bytes"`
	Skipped      int       `json:"skipped"`
	Failed       int       `json:"failed"`
}

// MirrorPrefillResult is one prefill run's progress or outcome: State
// "running", "done" or "failed" (Code says why a whole run failed), the
// per-entry results and the artifacts it stored.
type MirrorPrefillResult struct {
	RunID     string                     `json:"run_id"`
	State     string                     `json:"state"`
	Code      string                     `json:"code,omitempty"`
	Entries   []MirrorPrefillEntryResult `json:"entries"`
	Artifacts []MirrorArtifacts          `json:"artifacts"`
}

// MirrorPrefillEntryResult is one prefill entry's outcome: State "ok" or
// "failed", with a fixed English Message per Code (never a path).
type MirrorPrefillEntryResult struct {
	Index   int    `json:"index"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// MirrorArtifacts are the paths (below the source) of one source a prefill
// run stored, grouped by the server whose store took them.
type MirrorArtifacts struct {
	Source string `json:"source"`
	// HolderServerID is the server whose store holds the paths; empty means
	// the resolver itself (the gateway maps it to the resolver's id).
	HolderServerID string   `json:"holder_server_id"`
	Paths          []string `json:"paths"`
}

// Bounds of the prefill results in a report. A report travels as ONE frame of
// at most gwapi.MaxWSFrameBytes (1 MiB), so a run's artifacts are capped at
// MaxPrefillArtifactBytes JSON-encoded (the gateway fails a run over the same
// bound, its maxMirrorPrefillPathBytes) and the prefill results of one report
// at MaxPrefillReportBytes, which leaves the rest of the frame to jobs, fills
// and deletes.
const (
	MaxPrefillArtifactBytes = 512 << 10
	MaxPrefillReportBytes   = 640 << 10
	// MaxCacheListResultBytes bounds one cache list result, JSON-encoded.
	MaxCacheListResultBytes = 64 << 10
	// CodePrefillTooLarge fails a run whose artifacts exceed
	// MaxPrefillArtifactBytes.
	CodePrefillTooLarge = "mirror.prefill_too_large"
)

// BoundPrefillResult returns r unchanged while its encoded artifacts stay
// within MaxPrefillArtifactBytes. Over the bound it returns r failed with
// CodePrefillTooLarge and without artifacts; its entry results are kept
// while they encode within the same bound, else dropped too. cut reports
// that r was over the bound.
func BoundPrefillResult(r MirrorPrefillResult) (bounded MirrorPrefillResult, cut bool) {
	if EncodedLen(r.Artifacts) <= MaxPrefillArtifactBytes {
		return r, false
	}
	r.State, r.Code, r.Artifacts = "failed", CodePrefillTooLarge, []MirrorArtifacts{}
	if EncodedLen(r.Entries) > MaxPrefillArtifactBytes {
		r.Entries = []MirrorPrefillEntryResult{}
	}
	return r, true
}

// BoundCacheListResult cuts r to the longest leading run of entries whose
// result encodes within MaxCacheListResultBytes and sets Next to the last
// kept key (to after when not even one entry fits, so the reader resumes
// where it was). A result within the bound is returned unchanged.
func BoundCacheListResult(r MirrorCacheListResult, after string) MirrorCacheListResult {
	return boundCacheListResult(r, after, MaxCacheListResultBytes)
}

func boundCacheListResult(r MirrorCacheListResult, after string, bound int) MirrorCacheListResult {
	if EncodedLen(r) <= bound {
		return r
	}
	full, origNext := r.Entries, r.Next
	cut := func(n int) MirrorCacheListResult {
		c := r
		c.Entries, c.Next = full[:n], origNext
		switch {
		case n > 0:
			c.Next = full[n-1].Key
		case len(full) > 0:
			c.Next = after
		}
		return c
	}
	lo, hi := 0, len(full)-1 // the largest count that fits lies in [lo, hi]
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EncodedLen(cut(mid)) <= bound {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return cut(lo)
}

// BoundPrefillReport keeps the prefill results of one report, in order,
// within budget encoded (MaxPrefillReportBytes less what the cache list
// results of the report take). A result that does not fit is
// deferred: it is reported as a bare "running" result of its run (no code,
// entries or artifacts, which the gateway reads as no change), and goes out
// whole in a later report once the results before it left the document. The
// first result always goes whole (BoundPrefillResult keeps it below the
// budget).
func BoundPrefillReport(list []MirrorPrefillResult, budget int) []MirrorPrefillResult {
	out := make([]MirrorPrefillResult, 0, len(list))
	left := budget
	for i, r := range list {
		n := EncodedLen(r)
		if i > 0 && n > left {
			r = MirrorPrefillResult{RunID: r.RunID, State: "running", Entries: []MirrorPrefillEntryResult{}, Artifacts: []MirrorArtifacts{}}
			n = EncodedLen(r)
		}
		left -= n
		out = append(out, r)
	}
	return out
}

// EncodedLen is v's JSON length (the largest int when it cannot be encoded).
func EncodedLen(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return math.MaxInt
	}
	return len(raw)
}

// MirrorFillResult is one fill's progress or outcome: paths done and failed
// so far.
type MirrorFillResult struct {
	RunID  string `json:"run_id"`
	Source string `json:"source"`
	State  string `json:"state"`
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
	Code   string `json:"code,omitempty"`
}

// MirrorCacheEntry is one listed store entry. Kind is "artifact" or "meta",
// Origin "on_demand", "prefill" or "sync".
type MirrorCacheEntry struct {
	Key        string    `json:"key"`
	Size       int64     `json:"size"`
	Kind       string    `json:"kind"`
	Origin     string    `json:"origin"`
	FetchedAt  time.Time `json:"fetched_at"`
	LastAccess time.Time `json:"last_access"`
	Unverified bool      `json:"unverified"`
}

// MirrorCacheListResult is one cache list's outcome: State "done" or
// "failed" (with Code), the entries of the page, Next (the last key when more
// match, else "") and Matched (all matching entries).
type MirrorCacheListResult struct {
	ID      string             `json:"id"`
	State   string             `json:"state"`
	Code    string             `json:"code,omitempty"`
	Entries []MirrorCacheEntry `json:"entries"`
	Next    string             `json:"next"`
	Matched int                `json:"matched"`
}

// MirrorCacheDeleteResult is one cache delete's outcome: the entries and
// bytes it removed.
type MirrorCacheDeleteResult struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Entries int    `json:"entries"`
	Bytes   int64  `json:"bytes"`
}

// JobReport is one job's progress or outcome.
type JobReport struct {
	JobID        string     `json:"job_id"`
	Phase        string     `json:"phase"`
	BytesDone    int64      `json:"bytes_done"`
	BytesTotal   int64      `json:"bytes_total"`
	RateBPS      int64      `json:"rate_bps"`
	CurrentFile  string     `json:"current_file,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	Result       *JobResult `json:"result,omitempty"`
	// ScriptLog is the tail (at most 16 KiB of UTF-8) of a scripted install's
	// stdout and stderr, sent with every report while the script runs and
	// with the job's outcome. It is the one free-text field of a report.
	ScriptLog string `json:"script_log,omitempty"`
}

// JobResult is what a finished job produced. Entries is the marshalled
// []pkgfmt.Entry of an archive, carried raw (this package passes it through
// and never reads it); Descriptor is typed, so this package imports pkgfmt
// for it.
type JobResult struct {
	Files         []FileSpec      `json:"files,omitempty"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	Path          string          `json:"path,omitempty"`
	// Descriptor is the op-package.json of a binary archive that has one.
	Descriptor *pkgfmt.Descriptor `json:"descriptor,omitempty"`
	// SnapshotDigest is the digest over the sealed tree of a scripted
	// install (the install ledger's snapshot of it).
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	// Packages are the packages an extract job changed or created, with
	// their files as they are now.
	Packages []PackageResult `json:"packages,omitempty"`
	// Image describes an installed image package (kind image): its
	// canonical index and its platforms. Files then lists the OCI layout.
	Image *ImageResult `json:"image,omitempty"`
}

// ImageResult is what a storage server read from an image package's OCI
// archive: the digest and size of the canonical image index it wrote, and
// each accepted platform, sorted by platform.
type ImageResult struct {
	IndexDigest string          `json:"index_digest"`
	IndexSize   int64           `json:"index_size"`
	Platforms   []ImagePlatform `json:"platforms"`
}

// ImagePlatform is one platform of an image package.
type ImagePlatform struct {
	Platform       string            `json:"platform"` // "linux/amd64"
	ManifestDigest string            `json:"manifest_digest"`
	ConfigDigest   string            `json:"config_digest"`
	Bytes          int64             `json:"bytes"`
	Layers         int               `json:"layers"`
	Labels         map[string]string `json:"labels,omitempty"`
	Created        string            `json:"created,omitempty"`
}

// PackageResult is one package of an extract job's result: its files and,
// for a binary, its archive manifest (the marshalled []pkgfmt.Entry, carried
// raw) and unpacked size.
type PackageResult struct {
	ID            string          `json:"id"`
	Files         []FileSpec      `json:"files"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
	// Descriptor is a binary package's op-package.json after the extract
	// (a new shared package's is the one the extract wrote).
	Descriptor json.RawMessage `json:"descriptor,omitempty"`
}

// HFListResult is the outcome of one HFListRequest.
type HFListResult struct {
	RequestID    string       `json:"request_id"`
	Commit       string       `json:"commit,omitempty"`
	Files        []HFFileSpec `json:"files,omitempty"`
	Truncated    bool         `json:"truncated,omitempty"`
	ErrorCode    string       `json:"error_code,omitempty"`
	ErrorMessage string       `json:"error_message,omitempty"`
}

// GitHubListResult is the outcome of one GitHubList: the releases, newest
// first by publication (drafts never appear), or an error. Truncated marks a
// result cut to MaxGitHubListResultBytes (its oldest releases dropped).
// RateLimitReset is when GitHub's rate limit resets, on a github.rate_limited
// result when GitHub said.
type GitHubListResult struct {
	ID             string          `json:"id"`
	Releases       []GitHubRelease `json:"releases,omitempty"`
	Truncated      bool            `json:"truncated,omitempty"`
	ErrorCode      string          `json:"error_code,omitempty"`
	ErrorMessage   string          `json:"error_message,omitempty"`
	RateLimitReset *time.Time      `json:"rate_limit_reset,omitempty"`
}

// GitHubRelease is one release of a listing; AssetsTruncated marks a release
// with more assets than the agent lists.
type GitHubRelease struct {
	Tag             string        `json:"tag"`
	PublishedAt     time.Time     `json:"published_at"`
	Prerelease      bool          `json:"prerelease,omitempty"`
	Assets          []GitHubAsset `json:"assets"`
	AssetsTruncated bool          `json:"assets_truncated,omitempty"`
}

// GitHubAsset is one release asset. SHA256 is GitHub's digest of it, empty
// when GitHub has none (such an asset cannot be imported).
type GitHubAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Bounds of GitHub listing results. A report travels as one frame of at
// most gwapi.MaxWSFrameBytes (1 MiB): one result encodes within
// MaxGitHubListResultBytes and the results of one report within
// MaxGitHubListReportBytes (a result that does not fit waits for a later
// report).
const (
	MaxGitHubListResultBytes = 128 << 10
	MaxGitHubListReportBytes = 256 << 10
)

// BoundGitHubListResult cuts r to the longest leading run of releases (the
// newest) whose result encodes within MaxGitHubListResultBytes, marking it
// truncated. A result within the bound is returned unchanged.
func BoundGitHubListResult(r GitHubListResult) GitHubListResult {
	if EncodedLen(r) <= MaxGitHubListResultBytes {
		return r
	}
	full := r.Releases
	cut := func(n int) GitHubListResult {
		c := r
		c.Releases, c.Truncated = full[:n], true
		return c
	}
	lo, hi := 0, len(full)-1 // the largest count that fits lies in [lo, hi]
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EncodedLen(cut(mid)) <= MaxGitHubListResultBytes {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return cut(lo)
}

// BoundGitHubListReport keeps the GitHub list results of one report, in
// order, within MaxGitHubListReportBytes encoded. A result that does not fit
// is left out of this report and goes in a later one, once the results
// before it left the document (a listing result is repeated until then);
// the first result always goes (BoundGitHubListResult keeps it below the
// bound).
func BoundGitHubListReport(list []GitHubListResult) []GitHubListResult {
	out := make([]GitHubListResult, 0, len(list))
	left := MaxGitHubListReportBytes
	for i, r := range list {
		n := EncodedLen(r)
		if i > 0 && n > left {
			continue
		}
		left -= n
		out = append(out, r)
	}
	return out
}

// Consumer acts on the document and reports what it did. Apply is called with
// every document the driver adopts (and again after a restart with the cached
// one); Report is polled for the current upward state.
type Consumer interface {
	Apply(doc Document)
	Report() Report
}

// parseDocument decodes raw as a Document, tolerating unknown fields and
// normalising every list to non-nil so a re-marshalled document keeps the
// contract's empty arrays.
func parseDocument(raw []byte) (Document, error) {
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Document{}, err
	}
	if s := doc.Storage; s != nil {
		s.Uploads = orEmpty(s.Uploads)
		s.HFLists = orEmpty(s.HFLists)
		s.HFImports = orEmpty(s.HFImports)
		s.Deletes = orEmpty(s.Deletes)
		s.Grants = orEmpty(s.Grants)
		s.Areas = orEmpty(s.Areas)
		for i := range s.Areas {
			s.Areas[i].Keys = orEmpty(s.Areas[i].Keys)
		}
		normalizeMirrorServe(s.Mirror)
	}
	if t := doc.Target; t != nil {
		t.Copies = orEmpty(t.Copies)
		t.Deletes = orEmpty(t.Deletes)
		t.Verifies = orEmpty(t.Verifies)
	}
	if c := doc.Mirror; c != nil {
		c.Sources = normalizeRouteSources(c.Sources)
	}
	return doc, nil
}

// normalizeMirrorServe sets every list and map of a storage mirror section
// (nil tolerated) to non-nil, so a re-marshal writes [] and {} rather than
// null.
func normalizeMirrorServe(m *MirrorServeSection) {
	if m == nil {
		return
	}
	m.Sources = orEmpty(m.Sources)
	for i := range m.Sources {
		if m.Sources[i].Config == nil {
			m.Sources[i].Config = map[string]string{}
		}
		m.Sources[i].RedirectHosts = orEmpty(m.Sources[i].RedirectHosts)
	}
	m.Keys = orEmpty(m.Keys)
	for i := range m.Keys {
		m.Keys[i].Sources = orEmpty(m.Keys[i].Sources)
	}
	m.Prefill = orEmpty(m.Prefill)
	for i := range m.Prefill {
		if m.Prefill[i].Target == nil {
			m.Prefill[i].Target = map[string]string{}
		}
		m.Prefill[i].Sources = normalizeRouteSources(m.Prefill[i].Sources)
		m.Prefill[i].Entries = orEmpty(m.Prefill[i].Entries)
	}
	m.Fills = orEmpty(m.Fills)
	for i := range m.Fills {
		m.Fills[i].Paths = orEmpty(m.Fills[i].Paths)
	}
	m.CacheDeletes = orEmpty(m.CacheDeletes)
	m.CacheEntryDeletes = orEmpty(m.CacheEntryDeletes)
	m.CacheLists = orEmpty(m.CacheLists)
}

// normalizeRouteSources returns l non-nil with every Endpoints list non-nil.
func normalizeRouteSources(l []MirrorRouteSource) []MirrorRouteSource {
	l = orEmpty(l)
	for i := range l {
		l[i].Endpoints = orEmpty(l[i].Endpoints)
	}
	return l
}

// normalizeMirrorReport sets every list of a mirror report (nil tolerated)
// to non-nil.
func normalizeMirrorReport(r *MirrorReport) {
	if r == nil {
		return
	}
	r.Prefill = orEmpty(r.Prefill)
	for i := range r.Prefill {
		r.Prefill[i].Entries = orEmpty(r.Prefill[i].Entries)
		r.Prefill[i].Artifacts = orEmpty(r.Prefill[i].Artifacts)
		for k := range r.Prefill[i].Artifacts {
			r.Prefill[i].Artifacts[k].Paths = orEmpty(r.Prefill[i].Artifacts[k].Paths)
		}
	}
	r.Fills = orEmpty(r.Fills)
	r.CacheDeletes = orEmpty(r.CacheDeletes)
	r.CacheLists = orEmpty(r.CacheLists)
	for i := range r.CacheLists {
		r.CacheLists[i].Entries = orEmpty(r.CacheLists[i].Entries)
	}
}

// orEmpty returns l, or an empty non-nil slice when l is nil, so it marshals
// as [] rather than null.
func orEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

func marshalDocument(doc Document) ([]byte, error) { return json.Marshal(doc) }
