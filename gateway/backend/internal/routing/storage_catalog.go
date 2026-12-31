// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
)

// Package kinds, archive formats, sources and states of the storage catalog.
const (
	StorageKindBinary = "binary"
	StorageKindModel  = "model"
	// StorageKindImage is a workload container image stored as a verified
	// OCI layout (see StorageImageMeta).
	StorageKindImage = "image"

	StorageArchiveZip   = "zip"
	StorageArchiveTarGz = "tar.gz"
	// StorageArchiveOCI is the archive format of an image package.
	StorageArchiveOCI = "oci"

	StorageSourceUpload      = "upload"
	StorageSourceHuggingFace = "huggingface"
	// StorageSourceExtract is a shared package an extract job created from
	// files common to other packages.
	StorageSourceExtract = "extract"
	// StorageSourceGitHub is a binary package downloaded from a GitHub
	// release asset (GHRepo, GHTag and GHPublishedAt name the release).
	StorageSourceGitHub = "github"

	StoragePackageIngesting = "ingesting"
	StoragePackageReady     = "ready"
	StoragePackageFailed    = "failed"
	StoragePackageDeleting  = "deleting"
	StoragePackageMissing   = "missing"
)

// Job kinds and states of a persisted storage job. StorageJobCopy and
// StorageJobInstalledDelete (value "delete_installed") are used from the later copy/install phases.
// StorageJobInstalledVerify re-hashes one installed package on its AI server
// against the agent's install ledger (no source, the server as target).
// StorageJobExtract moves files common to several packages of a storage
// server into a shared package (its PackageID is the shared package).
const (
	StorageJobUpload          = "upload"
	StorageJobHFImport        = "hf_import"
	StorageJobStorageDelete   = "storage_delete"
	StorageJobCopy            = "copy"
	StorageJobInstalledDelete = "delete_installed"
	StorageJobInstalledVerify = "installed_verify"
	StorageJobExtract         = "storage_extract"
	// StorageJobGitHubImport downloads one GitHub release asset into a
	// binary package (its PackageID).
	StorageJobGitHubImport = "github_import"

	StorageJobQueued    = "queued"
	StorageJobRunning   = "running"
	StorageJobDone      = "done"
	StorageJobFailed    = "failed"
	StorageJobCancelled = "cancelled"
)

// StorageModelCategories are the model categories of the catalog; they mirror
// ModelRole (model_role.go) one to one.
var StorageModelCategories = []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"}

const (
	storageSegmentMaxLen  = 128
	storageRelPathMaxSegs = 8
	storageRelPathMaxLen  = 512
)

// ValidStorageSegment reports whether s is a safe name, version or path
// segment: [A-Za-z0-9._-]{1,128}, no leading dot (which also refuses "." and
// ".."), no trailing dot, and not a Windows reserved device name (CON, PRN,
// AUX, NUL, COM1-COM9, LPT1-LPT9, any case, with or without an extension).
// The server agent validates with the identical test vectors.
func ValidStorageSegment(s string) bool {
	if s == "" || len(s) > storageSegmentMaxLen || s[0] == '.' || s[len(s)-1] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	base, _, _ := strings.Cut(s, ".")
	return !storageReservedDeviceName(strings.ToUpper(base))
}

func storageReservedDeviceName(base string) bool {
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}

// ValidStorageRelPath reports whether p is a safe relative file path: 1 to 8
// safe segments joined by "/", at most 512 bytes.
func ValidStorageRelPath(p string) bool {
	if p == "" || len(p) > storageRelPathMaxLen {
		return false
	}
	segs := strings.Split(p, "/")
	if len(segs) > storageRelPathMaxSegs {
		return false
	}
	for _, seg := range segs {
		if !ValidStorageSegment(seg) {
			return false
		}
	}
	return true
}

// storagePlatforms are the platforms a binary package may carry, the storage
// agent's pkgfmt platforms.
var storagePlatforms = []string{"linux-x86_64", "linux-aarch64", "darwin-arm64", "windows-x86_64"}

// StoragePlatforms returns the platforms a binary package may carry, in
// their fixed order (a copy the caller may keep).
func StoragePlatforms() []string {
	return slices.Clone(storagePlatforms)
}

// ValidStoragePlatform reports whether s is one of the four known platforms
// (the same set as the storage agent's pkgfmt.ValidPlatform). The empty
// string is not a platform; callers allow it where a platform is optional.
func ValidStoragePlatform(s string) bool {
	return slices.Contains(storagePlatforms, s)
}

// ValidStorageCategory reports whether c is one of StorageModelCategories.
func ValidStorageCategory(c string) bool {
	return slices.Contains(StorageModelCategories, c)
}

var (
	ErrStoragePackageNotFound = errors.New("routing: storage package not found")
	ErrStoragePackageExists   = errors.New("routing: storage package already exists")
	// ErrStoragePackageHasDependants is DeleteStoragePackage on a shared
	// package that other packages still depend on.
	ErrStoragePackageHasDependants = errors.New("routing: storage package still has dependants")
	// ErrStoragePackageDepSelf, ErrStoragePackageDepNotShared and
	// ErrStoragePackageDepOtherServer are SetStoragePackageDeps refusing a
	// dependency on the package itself, on a package that is not marked shared,
	// or on a package of another server.
	ErrStoragePackageDepSelf        = errors.New("routing: storage package cannot depend on itself")
	ErrStoragePackageDepNotShared   = errors.New("routing: storage package dependency is not shared")
	ErrStoragePackageDepOtherServer = errors.New("routing: storage package dependency belongs to another server")
	ErrStorageJobNotFound           = errors.New("routing: storage job not found")
	ErrStorageJobFinished           = errors.New("routing: storage job already finished")
	// ErrStorageJobNotQueued is StartStorageJob on a job that is not queued.
	ErrStorageJobNotQueued = errors.New("routing: storage job is not queued")
)

// StoragePackage is one catalog entry: a binary archive or a model on one
// storage server. The unique key is (ServerID, Kind, Category, Name, Version,
// Variant, Platform); Category is empty for a binary. Variant is the build
// flavour of a binary or the quantisation of a model (empty = unset). Source
// is upload, huggingface, extract or github.
type StoragePackage struct {
	ID, ServerID, Kind, Category, Name, Version, ArchiveFormat string
	Source, HFRepo, HFRevision, State, Error, EntriesJSON      string
	// DescriptorJSON is the validated op-package.json of a binary; Platform is
	// its platform key. Both are empty for a legacy package.
	DescriptorJSON, Platform string
	Variant                  string
	// ImageJSON is the StorageImageMeta of an image package as JSON; empty for
	// every other kind.
	ImageJSON string
	// Shared marks an explicit shared package (a runtime library or a model's
	// projector) other packages depend on. Deps are the ids of the shared
	// packages this one depends on, sorted; only SetStoragePackageDeps writes them.
	Shared bool
	Deps   []string
	// GHRepo, GHTag and GHPublishedAt name the GitHub release a github
	// package came from (empty and nil for every other source).
	GHRepo, GHTag string
	GHPublishedAt *time.Time
	// ExcludeFromCleanup keeps the package out of the automatic retention
	// of GitHub sources.
	ExcludeFromCleanup       bool
	CreatedBy                string
	SizeBytes, UnpackedBytes int64
	Files                    []StoragePackageFile
	CreatedAt, UpdatedAt     time.Time
}

// StoragePackageFile is one file of a ready package, ordered by RelPath.
// UpstreamSHA256 is set on a binary archive an extract repacked: the SHA-256
// the archive had as it came from its source (kept across later repacks);
// empty for every other file.
type StoragePackageFile struct {
	RelPath        string
	Size           int64
	SHA256, HFPath string
	UpstreamSHA256 string
}

// StorageInstallTargetNative is the install target of a copy onto the target
// agent's own host (StorageJob.InstallTarget); a copy into one of its WSL
// distros has "wsl:<distro>".
const StorageInstallTargetNative = "native"

// CleanStorageDepIDs sorts and deduplicates a dependency id list; empty
// becomes nil.
func CleanStorageDepIDs(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// CheckStorageDep validates one dependency of pkg: dep must not be pkg, must
// belong to the same server and must be shared.
func CheckStorageDep(pkg, dep StoragePackage) error {
	switch {
	case dep.ID == pkg.ID:
		return ErrStoragePackageDepSelf
	case dep.ServerID != pkg.ServerID:
		return ErrStoragePackageDepOtherServer
	case !dep.Shared:
		return ErrStoragePackageDepNotShared
	}
	return nil
}

// StoragePackageDigest is the digest of a package's file list, identical to
// the agent's pkgfmt.PackageDigest: hex SHA-256 over rel_path + NUL + sha256 +
// LF for every file, sorted by rel_path (ties by SHA-256). The agent records it
// for an installed package, and the content history of a catalog package keeps
// one per content it had.
func StoragePackageDigest(files []StoragePackageFile) string {
	sorted := slices.Clone(files)
	slices.SortStableFunc(sorted, func(a, b StoragePackageFile) int {
		if c := strings.Compare(a.RelPath, b.RelPath); c != 0 {
			return c
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.RelPath + "\x00" + f.SHA256 + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// StorageJob is a persisted storage job. PackageSnapshot is the package's JSON
// at job creation so the history survives package deletion (PackageID has no
// foreign key). SecretSealed is cleared when the job finishes.
//
// InstallTarget is where a copy installs (StorageInstallTargetNative or
// "wsl:<distro>"); every store reads an empty one back as native, and every
// other job kind keeps native. ScriptLog (the bounded tail of a scripted
// install's output) and SnapshotDigest (the digest over its sealed tree) are
// written by FinishStorageCopyJob only.
type StorageJob struct {
	ID, Kind, State, InitiatedBy, SourceServerID, TargetServerID string
	PackageID, PackageSnapshot, SecretSealed                     string
	ErrorCode, ErrorMessage, ResultJSON                          string
	InstallTarget, ScriptLog, SnapshotDigest                     string
	BytesTotal                                                   int64
	CreatedAt                                                    time.Time
	StartedAt, FinishedAt, ExpiresAt                             *time.Time
}

// StoragePackageContent is what SetStoragePackageReady stores on a package
// that became ready: its files (replacing the old set), the entries and
// descriptor documents, its platform and its sizes.
type StoragePackageContent struct {
	Files                    []StoragePackageFile
	EntriesJSON              string
	DescriptorJSON, Platform string
	// ImageJSON is the StorageImageMeta of an image package (empty otherwise).
	ImageJSON                string
	SizeBytes, UnpackedBytes int64
}

// StorageJobOutcome is the terminal result FinishStorageCopyJob writes to a
// job: its terminal State, when it finished, the error code and message, the
// result document, and a copy's script log and snapshot digest.
type StorageJobOutcome struct {
	State                   string
	At                      time.Time
	ErrorCode, ErrorMessage string
	ResultJSON              string
	ScriptLog               string
	SnapshotDigest          string
}

// StorageJobInstallTarget is the install target a job is stored with: its
// InstallTarget, native when empty.
func StorageJobInstallTarget(target string) string {
	if target == "" {
		return StorageInstallTargetNative
	}
	return target
}

// TransferCapabilities is the agent-reported storage, install, mirror and
// mirror_client capability documents of one server, kept verbatim as JSON.
// A document the agent never reported reads back empty.
type TransferCapabilities struct {
	ServerID, StorageJSON, InstallJSON string
	MirrorJSON, MirrorClientJSON       string
	UpdatedAt                          time.Time
}

// StorageCatalogStore persists the storage catalog, storage jobs and the
// transfer capabilities of servers.
type StorageCatalogStore interface {
	GitHubSourceStore

	// CreateStoragePackage inserts a package (and any Files it carries). A
	// duplicate unique key is ErrStoragePackageExists.
	CreateStoragePackage(ctx context.Context, pkg StoragePackage) error
	// StoragePackage returns the package with its files ordered by rel_path.
	StoragePackage(ctx context.Context, id string) (StoragePackage, error)
	// StoragePackagesByServer lists a server's packages with their files.
	StoragePackagesByServer(ctx context.Context, serverID string) ([]StoragePackage, error)
	// SetStoragePackageReady marks the package ready, REPLACING its files, and
	// records the digest of the new file list in the package's content history
	// in the same write.
	SetStoragePackageReady(ctx context.Context, id string, content StoragePackageContent) error
	// SetStoragePackageState writes state and error only.
	SetStoragePackageState(ctx context.Context, id, state, errMsg string) error
	// SetStoragePackageExcluded writes exclude_from_cleanup only (the
	// automatic retention of a GitHub source leaves an excluded package
	// alone). An unknown package is ErrStoragePackageNotFound.
	SetStoragePackageExcluded(ctx context.Context, id string, excluded bool) error
	// DeleteStoragePackage removes the package, its files and its own
	// dependencies. A shared package that other packages still depend on is
	// ErrStoragePackageHasDependants.
	DeleteStoragePackage(ctx context.Context, id string) error
	// SetStoragePackageDeps replaces the set of shared packages packageID
	// depends on (duplicates collapse). An unknown package or dependency is
	// ErrStoragePackageNotFound; a dependency on the package itself, on a
	// package that is not shared and on a package of another server are
	// ErrStoragePackageDepSelf, ErrStoragePackageDepNotShared and
	// ErrStoragePackageDepOtherServer. A refused call changes nothing.
	SetStoragePackageDeps(ctx context.Context, packageID string, sharedIDs []string) error
	// StoragePackageDependants lists, sorted, the ids of the packages that
	// depend on sharedID.
	StoragePackageDependants(ctx context.Context, sharedID string) ([]string, error)
	// StoragePackageContentDigests lists, sorted, every content digest the
	// package ever had (the current one included once recorded); empty for a
	// package without any.
	StoragePackageContentDigests(ctx context.Context, packageID string) ([]string, error)

	CreateStorageJob(ctx context.Context, job StorageJob) error
	StorageJob(ctx context.Context, id string) (StorageJob, error)
	// StartStorageJob moves queued to running; any other state is
	// ErrStorageJobNotQueued.
	StartStorageJob(ctx context.Context, id string, at time.Time, expiresAt *time.Time) error
	// FinishStorageJob moves a non-terminal job to a terminal state and clears
	// secret_sealed; a job already terminal is ErrStorageJobFinished.
	FinishStorageJob(ctx context.Context, id, state string, at time.Time, errCode, errMsg, resultJSON string) error
	// FinishStorageCopyJob is FinishStorageJob that also stores a copy's
	// script log and snapshot digest in the same write.
	FinishStorageCopyJob(ctx context.Context, id string, out StorageJobOutcome) error
	SetStorageJobSecret(ctx context.Context, id, sealed string) error
	// StorageJobsByServer lists jobs whose source or target is serverID, newest
	// first; active restricts to queued and running.
	StorageJobsByServer(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageJobsBySource lists the jobs whose source is serverID, newest
	// first; active restricts to queued and running. A non-positive limit
	// means no limit; an empty serverID lists nothing.
	StorageJobsBySource(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageCopyJobsByTarget lists the copy jobs whose target is serverID,
	// newest first; active restricts to queued and running. A non-positive
	// limit means no limit.
	StorageCopyJobsByTarget(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageJobsByTargetKind is StorageCopyJobsByTarget for any job kind
	// (the installed-package delete history reads delete_installed jobs).
	StorageJobsByTargetKind(ctx context.Context, serverID, kind string, active bool, limit int) ([]StorageJob, error)
	// ActiveStorageJobs lists every queued or running job, oldest first.
	ActiveStorageJobs(ctx context.Context) ([]StorageJob, error)
	// StorageCopyJobsFinishedSince lists the copy jobs that ran (started_at
	// set) and finished at or after since, oldest finish first. Only the
	// routing fields are filled (ID, Kind, State, SourceServerID,
	// TargetServerID, CreatedAt, StartedAt, FinishedAt); a copy cancelled
	// while queued never started and is not listed.
	StorageCopyJobsFinishedSince(ctx context.Context, since time.Time) ([]StorageJob, error)

	// UpsertTransferCapabilities writes the non-nil documents; a nil one leaves
	// its column untouched. An unknown server is store.ErrNotFound.
	UpsertTransferCapabilities(ctx context.Context, serverID string, storageJSON, installJSON, mirrorJSON, mirrorClientJSON *string, at time.Time) error
	TransferCapabilities(ctx context.Context, serverID string) (TransferCapabilities, bool, error)
}

// IsTerminalStorageJobState reports done, failed or cancelled.
func IsTerminalStorageJobState(state string) bool {
	return state == StorageJobDone || state == StorageJobFailed || state == StorageJobCancelled
}

// SortStorageFiles orders files by rel_path in byte order. Every driver sorts
// with it after reading so a database collation cannot reorder them.
func SortStorageFiles(files []StoragePackageFile) {
	slices.SortFunc(files, func(a, b StoragePackageFile) int { return strings.Compare(a.RelPath, b.RelPath) })
}

// StoragePackageSortKey is the byte-order listing key of a package: kind,
// category, name, version, id.
func StoragePackageSortKey(p StoragePackage) string {
	return strings.Join([]string{p.Kind, p.Category, p.Name, p.Version, p.ID}, "\x00")
}

// SortStoragePackages orders packages by StoragePackageSortKey.
func SortStoragePackages(pkgs []StoragePackage) {
	slices.SortFunc(pkgs, func(a, b StoragePackage) int {
		return strings.Compare(StoragePackageSortKey(a), StoragePackageSortKey(b))
	})
}

// SortStorageJobsNewestFirst orders jobs by created_at descending, then id
// descending in byte order.
func SortStorageJobsNewestFirst(jobs []StorageJob) {
	slices.SortFunc(jobs, func(a, b StorageJob) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
}

// SortStorageJobsOldestFirst orders jobs by created_at ascending, then id
// ascending in byte order.
func SortStorageJobsOldestFirst(jobs []StorageJob) {
	slices.SortFunc(jobs, func(a, b StorageJob) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}
