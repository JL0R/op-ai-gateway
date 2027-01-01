// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// StorageUploadChunkBytes is the largest chunk the browser sends and the
// gateway relays to a storage listener in one request (the agent's
// UploadChunkBytes). The gateway holds at most one chunk in flight per
// request and never stores upload bytes.
const StorageUploadChunkBytes = 8 << 20

// Bounds of an upload, identical to the agent's (storage/upload.go).
const (
	maxStorageUploadFiles    = 64
	maxStorageUploadFileSize = int64(1) << 40
	// storageSpaceSampleMaxAge is how old the telemetry sample a space check
	// reads may be.
	storageSpaceSampleMaxAge = 10 * time.Minute
	// storageUploadSecretBytes is the size of an upload session secret.
	storageUploadSecretBytes = 32
)

// Error codes the gateway records on an upload it fails itself.
const (
	// StorageErrUploadResultMismatch fails an upload whose reported files are
	// not the files the job asked for.
	StorageErrUploadResultMismatch = "upload.result_mismatch"
	// StorageErrDescriptorInvalid fails a binary upload or import whose
	// reported op-package.json the gateway cannot validate (the storage
	// agent's pkgfmt code of the same name): fail closed, never legacy.
	StorageErrDescriptorInvalid = "archive.descriptor_invalid"
	// StorageErrPlatformConflict fails an ingest whose descriptor platform
	// makes the package's key equal to another package's: the new package is
	// removed from the storage server like any rejected ingest.
	StorageErrPlatformConflict = "archive.platform_conflict"
	// StorageErrImageDuplicate fails an image ingest whose image (its index
	// digest) another ready image package of the same name on the same
	// storage server already holds: the new package is removed from the
	// storage server like any rejected ingest.
	StorageErrImageDuplicate = "image.duplicate"
)

// Disk-telemetry directory kinds a storage package lands in.
const (
	storageDirBinaries = "storage_binaries"
	storageDirModels   = "storage_models"
)

var (
	// ErrStorageUploadInvalid is an upload request that fails validation; the
	// wrapped message names the field.
	ErrStorageUploadInvalid = errors.New("storage.upload_invalid")
	// ErrStorageVariantRequiresVersion is a model package with a variant but no
	// version: the variant (a quantisation) belongs to a version.
	ErrStorageVariantRequiresVersion = errors.New("storage.variant_requires_version")
	// ErrStorageAgentTooOld is an upload or import that needs storage_versions
	// (needsStorageVersions) onto a storage server whose agent does not
	// declare it: it would store the package at the legacy path.
	ErrStorageAgentTooOld = errors.New("storage.agent_too_old")
	// ErrStorageInvalidPlatform is a binary package whose platform is none of
	// the four known platforms.
	ErrStorageInvalidPlatform = errors.New("storage.invalid_platform")
	// ErrStorageDirNotConfigured is an upload of a kind the storage server has
	// no directory for (or a storage role that is not effective).
	ErrStorageDirNotConfigured = errors.New("storage.dir_not_configured")
	// ErrStorageSpaceUnknown is an upload while no recent disk sample names
	// the target directory.
	ErrStorageSpaceUnknown = errors.New("storage.space_unknown")
	// ErrStorageSpaceInsufficient is an upload that does not fit the volume
	// with the safety margin.
	ErrStorageSpaceInsufficient = errors.New("storage.space_insufficient")
	// ErrStorageNoSecurePath is a storage listener the gateway can reach
	// neither over TLS nor over the mesh or loopback.
	ErrStorageNoSecurePath = errors.New("storage.no_secure_path")
	// ErrStorageUploadNotFound is an upload job that does not exist, is not
	// an upload or belongs to another server.
	ErrStorageUploadNotFound = errors.New("storage.upload_not_found")
	// ErrStorageAgentUnreachable is a storage listener that is not
	// listening or whose port is unknown.
	ErrStorageAgentUnreachable = errors.New("storage.agent_unreachable")
	// ErrStorageImageUnsupported is an image upload onto a storage server
	// whose agent does not declare storage_images.
	ErrStorageImageUnsupported = errors.New("storage.images_unsupported")
	// ErrStorageImageInvalid is an image upload request that fails
	// validation; the wrapped message is a fixed text naming the cause.
	ErrStorageImageInvalid = errors.New("storage.image_invalid")
)

func storageUploadInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageUploadInvalid, fmt.Sprintf(format, args...))
}

// storageImageInvalid is an ErrStorageImageInvalid with its fixed reason.
func storageImageInvalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrStorageImageInvalid, reason)
}

// CreateStorageUploadRequest asks for a browser upload into a storage server.
// A binary carries exactly one file (its archive; the server names it), a
// model one to 64 files. Version is required for a binary and optional for a
// model; Variant (a build flavour or quantisation) is optional, and a model's
// needs a version. Platform is a binary's optional target platform; a
// descriptor's platform overrides it when the upload finishes.
type CreateStorageUploadRequest struct {
	Kind          string `json:"kind"`
	Category      string `json:"category"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Variant       string `json:"variant"`
	Platform      string `json:"platform"`
	ArchiveFormat string `json:"archive_format"`
	// Shared makes the package a shared package other packages can depend on.
	Shared bool                `json:"shared"`
	Files  []UploadFileRequest `json:"files"`
	// Reference marks an image upload of a reference build (the gateway's
	// own import, never a request): its settle records origin
	// reference_build with the build's time and revision. Only an image
	// keeps it.
	Reference *StorageImageReference `json:"-"`
}

// UploadFileRequest is one file of an upload. ExpectedSHA256 is optional (64
// lowercase hex digits); the storage agent fails the upload on a mismatch.
type UploadFileRequest struct {
	RelPath        string `json:"rel_path"`
	Size           int64  `json:"size"`
	ExpectedSHA256 string `json:"expected_sha256"`
}

// StorageUploadDTO is a created upload: the job to send chunks to, the chunk
// size, and the files in the order of their indexes.
type StorageUploadDTO struct {
	JobID      string              `json:"job_id"`
	PackageID  string              `json:"package_id"`
	ChunkBytes int64               `json:"chunk_bytes"`
	Files      []UploadFileRequest `json:"files"`
}

// StorageListenerTarget is where the gateway relays an upload's chunks: the
// listener's base URL (scheme, dial host and port), the name its certificate
// is verified against (TLS only) and the session secret, opened per request.
// It must never be logged.
type StorageListenerTarget struct {
	BaseURL    string
	ServerName string
	Secret     string
	TLS        bool
}

// storageSafetyMargin is the free space every space check keeps on top of the
// bytes it needs: max(1 GiB, n/50), the agent's diskspace.SafetyMargin.
func storageSafetyMargin(n int64) int64 {
	return max(int64(1)<<30, n/50)
}

// validStorageSHA256 reports whether h is 64 lowercase hex digits.
func validStorageSHA256(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// storageArchiveExt is the file suffix of an archive format ("" for an
// unknown one); it mirrors the agent's pkgfmt.ArchiveExt.
func storageArchiveExt(format string) string {
	switch format {
	case routing.StorageArchiveZip:
		return ".zip"
	case routing.StorageArchiveTarGz:
		return ".tar.gz"
	}
	return ""
}

// normalizeStorageUpload validates req and returns it in its stored form: a
// binary's single file named <version><ext> by the server, an image's
// image.tar. Kind, names, files, sizes and hashes follow the agent's own
// validation exactly.
func normalizeStorageUpload(req CreateStorageUploadRequest) (CreateStorageUploadRequest, error) {
	out := CreateStorageUploadRequest{Kind: req.Kind, Category: req.Category, Name: req.Name, Version: req.Version, Variant: req.Variant, Platform: req.Platform, ArchiveFormat: req.ArchiveFormat, Shared: req.Shared}
	var err error
	switch {
	case req.Kind == routing.StorageKindImage:
		// An image name has rules of its own (normalizeImageUpload).
		err = normalizeImageUpload(req, &out)
	case !routing.ValidStorageSegment(req.Name):
		err = storageUploadInvalid("name must be a safe segment")
	case req.Kind == routing.StorageKindBinary:
		err = normalizeBinaryUpload(req, &out)
	case req.Kind == routing.StorageKindModel:
		err = normalizeModelUpload(req, &out)
	default:
		err = storageUploadInvalid("kind must be binary, model or image")
	}
	if err != nil {
		return out, err
	}
	for _, f := range out.Files {
		if f.Size <= 0 || f.Size > maxStorageUploadFileSize {
			return out, storageUploadInvalid("file sizes must be 1 byte to 1 TiB")
		}
		if f.ExpectedSHA256 != "" && !validStorageSHA256(f.ExpectedSHA256) {
			return out, storageUploadInvalid("expected_sha256 must be 64 lowercase hex digits")
		}
	}
	return out, nil
}

// normalizeBinaryUpload validates a binary upload and sets out's single
// archive file, named <version><ext> by the server.
func normalizeBinaryUpload(req CreateStorageUploadRequest, out *CreateStorageUploadRequest) error {
	if req.Category != "" {
		return storageUploadInvalid("a binary has no category")
	}
	if !routing.ValidStorageSegment(req.Version) {
		return storageUploadInvalid("a binary needs a version that is a safe segment")
	}
	if err := validateStorageVariant(req.Variant); err != nil {
		return err
	}
	if req.Platform != "" && !routing.ValidStoragePlatform(req.Platform) {
		return ErrStorageInvalidPlatform
	}
	ext := storageArchiveExt(req.ArchiveFormat)
	if ext == "" {
		return storageUploadInvalid("archive_format must be zip or tar.gz")
	}
	if len(req.Files) != 1 {
		return storageUploadInvalid("a binary is exactly one archive file")
	}
	f := req.Files[0]
	f.RelPath = storageBinaryArchiveRel(req.Version, req.Variant, req.Platform, ext)
	if !routing.ValidStorageRelPath(f.RelPath) {
		// A 128-byte version or variant leaves no room for the suffix in one
		// segment; the agent checks the archive path as a rel path too.
		return storageUploadInvalid("the version or variant is too long for the archive file name")
	}
	out.Files = []UploadFileRequest{f}
	return nil
}

// storageImageArchiveRel is the rel_path of an image upload's one file, the
// OCI archive (the agent's imageArchiveRel).
const storageImageArchiveRel = "image.tar"

// maxStorageImageArchiveBytes is the largest image archive the storage agent
// reads (its ociimage.DefaultLimits.MaxTotalBytes).
const maxStorageImageArchiveBytes = int64(64) << 30

// Bounds of the agent-reported strings an image package's metadata keeps
// (imageMetaOversize): a result beyond them is a mismatch, never truncated.
const (
	maxStorageImageLabels       = 64
	maxStorageImageLabelKey     = 256
	maxStorageImageLabelValue   = 4 << 10
	maxStorageImageCreated      = 64
	maxStorageImageVersionLabel = 128
)

// storageImagePlatforms are the platforms an image package may carry.
var storageImagePlatforms = []string{"linux/amd64", "linux/arm64"}

// normalizeImageUpload validates an image upload and sets out's single file,
// the OCI archive named image.tar by the server: a valid image name, a
// version that is a safe segment, no category, variant or platform (an image
// carries its platforms), archive format oci and exactly one file. Each
// refusal is ErrStorageImageInvalid with a fixed reason.
func normalizeImageUpload(req CreateStorageUploadRequest, out *CreateStorageUploadRequest) error {
	switch {
	case !routing.ValidImageName(req.Name):
		return storageImageInvalid("the image name must be 1 to 63 lower-case letters, digits, '.', '_' or '-', starting with a letter or digit")
	case !routing.ValidStorageSegment(req.Version):
		return storageImageInvalid("an image needs a version that is a safe segment")
	case req.Category != "" || req.Variant != "" || req.Platform != "":
		return storageImageInvalid("an image has no category, variant or platform")
	case req.ArchiveFormat != routing.StorageArchiveOCI:
		return storageImageInvalid("the archive format of an image must be oci")
	case len(req.Files) != 1:
		return storageImageInvalid("an image is exactly one OCI archive file")
	case req.Files[0].Size > maxStorageImageArchiveBytes:
		return storageImageInvalid("an image archive is at most 64 GiB")
	}
	f := req.Files[0]
	f.RelPath = storageImageArchiveRel
	out.Files = []UploadFileRequest{f}
	out.Reference = req.Reference
	return nil
}

// storageBinaryArchiveRel is a binary archive's rel_path below the package's
// directory on the storage server, mirroring the agent's archiveFileName: the
// legacy <version><ext> when variant and platform are both empty, otherwise
// <version>/<platform|_>/<variant|_><ext> (the reserved "_" stands for an
// empty platform or variant).
func storageBinaryArchiveRel(version, variant, platform, ext string) string {
	if variant == "" && platform == "" {
		return version + ext
	}
	return version + "/" + orStorageEmptySegment(platform) + "/" + orStorageEmptySegment(variant) + ext
}

func orStorageEmptySegment(s string) string {
	if s == "" {
		return "_"
	}
	return s
}

// validateStorageVariant accepts an empty variant or a safe segment other than
// the reserved "_" (the agent's directory name for an unset variant).
func validateStorageVariant(v string) error {
	if v == "" {
		return nil
	}
	if v == "_" || !routing.ValidStorageSegment(v) {
		return storageUploadInvalid("variant must be a safe segment other than _")
	}
	return nil
}

// normalizeModelUpload validates a model upload and sets out's files.
func normalizeModelUpload(req CreateStorageUploadRequest, out *CreateStorageUploadRequest) error {
	if !routing.ValidStorageCategory(req.Category) {
		return storageUploadInvalid("category must be one of %s", strings.Join(routing.StorageModelCategories, ", "))
	}
	if req.Version != "" && !routing.ValidStorageSegment(req.Version) {
		return storageUploadInvalid("version must be a safe segment")
	}
	if req.Variant != "" && req.Version == "" {
		return ErrStorageVariantRequiresVersion
	}
	if err := validateStorageVariant(req.Variant); err != nil {
		return err
	}
	if req.Platform != "" {
		return storageUploadInvalid("a model has no platform")
	}
	if req.ArchiveFormat != "" {
		return storageUploadInvalid("a model has no archive format")
	}
	if len(req.Files) == 0 || len(req.Files) > maxStorageUploadFiles {
		return storageUploadInvalid("a model has 1 to %d files", maxStorageUploadFiles)
	}
	if msg := checkStorageRelPaths(req.Files); msg != "" {
		return storageUploadInvalid("%s", msg)
	}
	out.Files = slices.Clone(req.Files)
	return nil
}

// checkStorageRelPaths validates a model's file paths like the agent's
// checkRelPaths: each a safe relative path, none repeating and none also a
// directory of another, compared case-insensitively. It returns "" or the
// refusal.
func checkStorageRelPaths(files []UploadFileRequest) string {
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !routing.ValidStorageRelPath(f.RelPath) {
			return "rel_path must be 1 to 8 safe segments joined by /"
		}
		low := strings.ToLower(f.RelPath)
		if _, dup := seen[low]; dup {
			return "rel_path values must be unique (case-insensitively)"
		}
		seen[low] = struct{}{}
	}
	for low := range seen {
		for d := path.Dir(low); d != "."; d = path.Dir(d) {
			if _, clash := seen[d]; clash {
				return "a rel_path is also the directory of another"
			}
		}
	}
	return ""
}

// CreateStorageUpload starts a browser upload into a storage server (manage
// gate): the server's storage role must be effective with a directory for the
// kind, the volume must hold the files with the safety margin by a recent
// disk sample, and the gateway must have a secure path to the listener. A
// package of the same key that is not failed is ErrStoragePackageExists; a
// failed one is replaced. The upload job is created running, with a sealed
// session secret the browser never sees, and the server's document is pushed.
func (s *Service) CreateStorageUpload(ctx context.Context, principal auth.Token, serverID string, req CreateStorageUploadRequest) (StorageUploadDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageUploadDTO{}, err
	}
	up, err := normalizeStorageUpload(req)
	if err != nil {
		return StorageUploadDTO{}, err
	}
	if up.Kind == routing.StorageKindImage && !s.agentHas(srv.ID, AgentFeatureStorageImages) {
		return StorageUploadDTO{}, ErrStorageImageUnsupported
	}
	if err := s.checkStorageVersions(srv.ID, routing.StoragePackage{Kind: up.Kind, Version: up.Version, Variant: up.Variant, Platform: up.Platform}); err != nil {
		return StorageUploadDTO{}, err
	}
	st := s.storageStatus(ctx, srv)
	dirKind := storageDirModels
	hasDir := st.ModelsDir
	if up.Kind == routing.StorageKindBinary || up.Kind == routing.StorageKindImage {
		// An image's layout lives below the binaries directory.
		dirKind, hasDir = storageDirBinaries, st.BinariesDir
	}
	if !st.Effective || !hasDir {
		return StorageUploadDTO{}, ErrStorageDirNotConfigured
	}
	// A session whose listener is down would only block the package key until
	// a cancel or the idle expiry: refuse it like a chunk would be refused.
	if err := storageListenerReachable(st); err != nil {
		return StorageUploadDTO{}, err
	}
	var total int64
	for _, f := range up.Files {
		total += f.Size
	}
	need := total
	if up.Kind == routing.StorageKindImage {
		// The agent writes the image's layout in staging next to the
		// archive, so it reserves the archive's size twice.
		need = 2 * total
	}
	if err := s.checkStorageSpace(ctx, srv.ID, dirKind, need); err != nil {
		return StorageUploadDTO{}, err
	}
	if _, err := s.storageListenerEndpoint(ctx, srv, st); err != nil {
		return StorageUploadDTO{}, err
	}
	secret, err := compactRandomHexWithError(storageUploadSecretBytes)
	if err != nil {
		return StorageUploadDTO{}, err
	}
	sealed, err := s.sealSecret(secret)
	if err != nil {
		return StorageUploadDTO{}, err
	}

	now := s.clock().UTC()
	pkg := routing.StoragePackage{
		ID: "spk_" + compactRandomHex(16), ServerID: srv.ID, Kind: up.Kind, Category: up.Category,
		Name: up.Name, Version: up.Version, Variant: up.Variant, Platform: up.Platform, ArchiveFormat: up.ArchiveFormat,
		Source: routing.StorageSourceUpload, State: routing.StoragePackageIngesting, Shared: up.Shared,
		CreatedBy: principal.UserID, SizeBytes: total, CreatedAt: now, UpdatedAt: now,
	}
	snap := StorageJobSnapshot{
		ID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name, Version: pkg.Version,
		Variant: pkg.Variant, Platform: pkg.Platform, ArchiveFormat: pkg.ArchiveFormat, Files: make([]StorageSnapshotFile, 0, len(up.Files)), Shared: pkg.Shared,
		Reference: up.Reference,
	}
	for _, f := range up.Files {
		pkg.Files = append(pkg.Files, routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size})
		snap.Files = append(snap.Files, StorageSnapshotFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.ExpectedSHA256})
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return StorageUploadDTO{}, err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobUpload, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, SourceServerID: srv.ID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), SecretSealed: sealed, BytesTotal: total, CreatedAt: now, StartedAt: &now,
	}
	if err := s.insertStorageIngest(ctx, pkg, job); err != nil {
		return StorageUploadDTO{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return StorageUploadDTO{JobID: job.ID, PackageID: pkg.ID, ChunkBytes: StorageUploadChunkBytes, Files: up.Files}, nil
}

// insertStorageIngest writes the job of an upload or import, then its
// package, under catalogMu (the orphan rule of DeleteStoragePackage: an
// ingesting package with no active job is deletable, so a package must never
// exist without its job). A failed package of the same key is replaced: its
// row is removed once the new job exists -- unless its files may be on disk
// (storageErrFilesOnDisk). A write that fails after the job leaves the job
// failed.
func (s *Service) insertStorageIngest(ctx context.Context, pkg routing.StoragePackage, job routing.StorageJob) error {
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	return s.insertStorageIngestLocked(ctx, pkg, job)
}

// insertStorageIngestLocked is insertStorageIngest with catalogMu held (an
// extract creating its shared package checks its packages under the same
// lock).
func (s *Service) insertStorageIngestLocked(ctx context.Context, pkg routing.StoragePackage, job routing.StorageJob) error {
	pkgs, err := s.routes.StoragePackagesByServer(ctx, pkg.ServerID)
	if err != nil {
		return err
	}
	replaced, err := s.replaceableFailedPackage(ctx, pkgs, pkg)
	if err != nil {
		return err
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return err
	}
	// Once the job exists the remaining writes must not be cut short by the
	// browser going away: a job without its package would linger until the
	// idle expiry.
	wctx := context.WithoutCancel(ctx)
	fail := func(cause error, msg string) error {
		if ferr := s.routes.FinishStorageJob(wctx, job.ID, routing.StorageJobFailed, s.clock().UTC(), storageErrJobFailed, msg, ""); ferr != nil {
			slog.Error("storage ingest: failing the job of an unwritten package failed", "job_id", job.ID, "err", ferr)
		}
		return cause
	}
	if replaced != "" {
		if err := s.routes.DeleteStoragePackage(wctx, replaced); err != nil && !errors.Is(err, routing.ErrStoragePackageNotFound) {
			return fail(err, "the failed package could not be replaced")
		}
	}
	if err := s.routes.CreateStoragePackage(wctx, pkg); err != nil {
		return fail(err, "the package could not be created")
	}
	return nil
}

// binaryPathTaken refuses a binary whose archive path a catalogued binary of
// another key records: a descriptor platform changes a package's key but not
// its path, so the key check alone would let the upload run and fail only on
// the agent (storage.package_path_exists). Same name, whatever the
// sharedness (the storage server's layout ignores it, so a plain binary
// whose recorded path equals a shared one's collides with it), a recorded
// file at one of pkg's paths: deleting gives ErrStoragePackageBusy, a failed
// package whose files are not on disk does not count, anything else is
// routing.ErrStoragePackageExists. A model's file paths are relative to its
// version's directory and never collide this way.
func binaryPathTaken(pkgs []routing.StoragePackage, pkg routing.StoragePackage) error {
	if pkg.Kind != routing.StorageKindBinary {
		return nil
	}
	paths := make(map[string]struct{}, len(pkg.Files))
	for _, f := range pkg.Files {
		paths[f.RelPath] = struct{}{}
	}
	for _, p := range pkgs {
		if p.Kind != pkg.Kind || p.Name != pkg.Name || storagePackageKeyEqual(p, pkg) ||
			!slices.ContainsFunc(p.Files, func(f routing.StoragePackageFile) bool { _, ok := paths[f.RelPath]; return ok }) {
			continue
		}
		switch {
		case p.State == routing.StoragePackageDeleting:
			return ErrStoragePackageBusy
		case p.State == routing.StoragePackageFailed && !storagePackageFilesOnDisk(p):
			continue
		}
		return routing.ErrStoragePackageExists
	}
	return nil
}

// storagePackageKeyEqual reports whether a and b have the same full key
// (kind, category, name, version, variant, platform).
func storagePackageKeyEqual(a, b routing.StoragePackage) bool {
	return a.Kind == b.Kind && a.Category == b.Category && a.Name == b.Name && a.Version == b.Version &&
		a.Variant == b.Variant && a.Platform == b.Platform
}

// replaceableFailedPackage checks pkgs for a package of pkg's full key (kind,
// category, name, version, variant, platform): none gives
// "", a failed one whose files are not on disk and that has no active job gives
// its id (it is replaced), anything else refuses the new one. A binary of
// another key at pkg's archive path refuses it too (binaryPathTaken).
func (s *Service) replaceableFailedPackage(ctx context.Context, pkgs []routing.StoragePackage, pkg routing.StoragePackage) (string, error) {
	if err := binaryPathTaken(pkgs, pkg); err != nil {
		return "", err
	}
	var replaced string
	for _, p := range pkgs {
		if !storagePackageKeyEqual(p, pkg) {
			continue
		}
		switch {
		case p.State == routing.StoragePackageDeleting:
			// Being removed (the delete of a rejected upload, or a user's
			// delete): the name is free once the delete is done.
			return "", ErrStoragePackageBusy
		case p.State != routing.StoragePackageFailed:
			return "", routing.ErrStoragePackageExists
		case storagePackageFilesOnDisk(p):
			// A rejected or late-installed ingest whose removal failed: its
			// files may still be on disk, so only a delete (through the
			// agent) frees the name.
			return "", routing.ErrStoragePackageExists
		}
		busy, err := s.packageHasActiveJob(ctx, p.ID)
		if err != nil {
			return "", err
		}
		if busy {
			return "", ErrStoragePackageBusy
		}
		replaced = p.ID
	}
	return replaced, nil
}

// checkStorageSpace checks the newest telemetry sample of the last
// storageSpaceSampleMaxAge whose disk entry lists dirKind: its free bytes
// must hold need plus the safety margin.
func (s *Service) checkStorageSpace(ctx context.Context, serverID, dirKind string, need int64) error {
	free, known, err := s.newestDiskFree(ctx, serverID, dirKind)
	if err != nil {
		return err
	}
	if !known {
		return ErrStorageSpaceUnknown
	}
	if free < uint64(need+storageSafetyMargin(need)) {
		return ErrStorageSpaceInsufficient
	}
	return nil
}

// newestDiskFree is the free space of the newest telemetry sample of the last
// storageSpaceSampleMaxAge whose disk entry lists dirKind; known is false
// when there is none. Samples come back oldest first.
func (s *Service) newestDiskFree(ctx context.Context, serverID, dirKind string) (free uint64, known bool, err error) {
	now := s.clock().UTC()
	samples, err := s.routes.TelemetrySamples(ctx, serverID, now.Add(-storageSpaceSampleMaxAge), now, 0)
	if err != nil {
		return 0, false, err
	}
	for i := len(samples) - 1; i >= 0; i-- {
		for _, d := range samples[i].Disks {
			if slices.Contains(d.Dirs, dirKind) {
				return d.FreeBytes, true, nil
			}
		}
	}
	return 0, false, nil
}

// storageDialAddress is the host the gateway dials for srv's storage
// listener and whether the listener serves TLS: the NetBird address of a
// NetBird-enabled server that has one, else its effective LAN address (or
// the Domain a LAN cluster would use). Plaintext is only allowed to a
// loopback address or, on a NetBird-enabled server, a mesh (100.64.0.0/10)
// address -- the agent accepts it only between such peers, and a LAN transfer
// without TLS is refused. A LAN address that merely lies in 100.64.0.0/10 (an
// ISP CGNAT, another overlay) on a server without NetBird is LAN, not mesh.
func (s *Service) storageDialAddress(srv routing.AIServer, caps StorageAgentStatusDTO) (host string, tls bool, err error) {
	switch {
	case srv.NetbirdEnabled && srv.NetbirdIP != "":
		host = srv.NetbirdIP
	default:
		res := LANResolutionOf(srv)
		if res.Address != "" {
			host = res.Address
		} else if res.Source == LANSourceDomain {
			host = strings.TrimSpace(srv.Domain)
		}
	}
	if host == "" {
		return "", false, ErrStorageNoSecurePath
	}
	if !caps.TLS && !meshOrLoopbackHost(srv, host) {
		return "", false, ErrStorageNoSecurePath
	}
	return host, caps.TLS, nil
}

// meshOrLoopbackHost reports whether host is a loopback IP literal or, when
// srv has NetBird enabled, a NetBird mesh IP literal (a name never is). The
// CGNAT range alone proves no mesh: copyNetworkPath likewise needs
// netbirdMeshReady before it treats a path as mesh.
func meshOrLoopbackHost(srv routing.AIServer, host string) bool {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || (srv.NetbirdEnabled && netbirdCGNAT.Contains(addr))
}

// storageListenerReachable refuses a listener that does not listen or whose
// reported port is not a TCP port (ErrStorageAgentUnreachable).
func storageListenerReachable(st StorageAgentStatusDTO) error {
	if !st.Listening || st.ListenPort <= 0 || st.ListenPort > 65535 {
		return ErrStorageAgentUnreachable
	}
	return nil
}

// storageListenerEndpoint resolves the base URL (scheme, dial host, the
// reported listen port) and certificate name of srv's listener; the secret is
// added by StorageUploadTarget. A TLS listener needs the server's certificate
// row: its domain is the name the leaf is verified against.
func (s *Service) storageListenerEndpoint(ctx context.Context, srv routing.AIServer, st StorageAgentStatusDTO) (StorageListenerTarget, error) {
	host, useTLS, err := s.storageDialAddress(srv, st)
	if err != nil {
		return StorageListenerTarget{}, err
	}
	t := StorageListenerTarget{TLS: useTLS}
	scheme := "http"
	if useTLS {
		cert, err := s.agentCertRow(ctx, srv.ID)
		if errors.Is(err, ErrCertificateNotFound) {
			return StorageListenerTarget{}, ErrStorageNoSecurePath
		}
		if err != nil {
			return StorageListenerTarget{}, err
		}
		t.ServerName, scheme = cert.Domain, "https"
	}
	t.BaseURL = scheme + "://" + net.JoinHostPort(host, strconv.Itoa(st.ListenPort))
	return t, nil
}

// StorageUploadTarget resolves where the gateway relays a chunk of jobID
// (manage gate): the job must be a running upload whose source is serverID,
// and the listener must be listening. The session secret is opened here and
// returned to the relay only.
func (s *Service) StorageUploadTarget(ctx context.Context, principal auth.Token, serverID, jobID string) (StorageListenerTarget, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageListenerTarget{}, err
	}
	job, err := s.routes.StorageJob(ctx, jobID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return StorageListenerTarget{}, ErrStorageUploadNotFound
	}
	if err != nil {
		return StorageListenerTarget{}, err
	}
	if job.Kind != routing.StorageJobUpload || job.SourceServerID != srv.ID {
		return StorageListenerTarget{}, ErrStorageUploadNotFound
	}
	if routing.IsTerminalStorageJobState(job.State) {
		return StorageListenerTarget{}, routing.ErrStorageJobFinished
	}
	if job.State != routing.StorageJobRunning {
		return StorageListenerTarget{}, ErrStorageUploadNotFound
	}
	st := s.storageStatus(ctx, srv)
	if err := storageListenerReachable(st); err != nil {
		return StorageListenerTarget{}, err
	}
	t, err := s.storageListenerEndpoint(ctx, srv, st)
	if err != nil {
		return StorageListenerTarget{}, err
	}
	secret, err := s.openSecret(job.SecretSealed)
	if err != nil {
		return StorageListenerTarget{}, fmt.Errorf("open upload secret of job %s: %w", job.ID, err)
	}
	if secret == "" {
		return StorageListenerTarget{}, fmt.Errorf("upload job %s has no secret", job.ID)
	}
	t.Secret = secret
	return t, nil
}

// recordUploadOutcome settles an upload job (recordIngestOutcome; a mismatch
// is upload.result_mismatch).
func (s *Service) recordUploadOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	return s.recordIngestOutcome(ctx, job, out, StorageErrUploadResultMismatch)
}

// recordHFImportOutcome settles a Hugging Face import job (recordIngestOutcome;
// a mismatch is hf.result_mismatch). The snapshot's expected SHA-256s are the
// listing's LFS hashes, and the ready package keeps each file's repository
// path.
func (s *Service) recordHFImportOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	return s.recordIngestOutcome(ctx, job, out, StorageErrHFResultMismatch)
}

// judgeIngestRejection judges a done ingest outcome before any lock: files
// that do not match the job fail it with mismatchCode, a descriptor that does
// not validate with StorageErrDescriptorInvalid. It returns the outcome to
// record, the reject code and whether the result was rejected (out unchanged
// and mismatchCode when not).
func judgeIngestRejection(job routing.StorageJob, out storageOutcome, mismatchCode string) (storageOutcome, string, bool) {
	if msg := ingestResultMismatch(job, out.Result); msg != "" {
		slog.Warn("storage ingest: reported files do not match the job", "job_id", job.ID, "kind", job.Kind, "reason", msg)
		return storageOutcome{State: routing.StorageJobFailed, ErrorCode: mismatchCode, ErrorMessage: msg}, mismatchCode, true
	}
	if ingestDescriptorInvalid(job, out.Result) {
		slog.Warn("storage ingest: the reported descriptor does not validate", "job_id", job.ID, "kind", job.Kind)
		return storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrDescriptorInvalid, ErrorMessage: "op-package.json is malformed or does not match the archive"}, StorageErrDescriptorInvalid, true
	}
	return out, mismatchCode, false
}

// recordIngestOutcome settles an upload or import job. A done outcome is
// checked against the job's snapshot (defence in depth: the agent already
// verified it): exactly the snapshot's files with their sizes, a
// lowercase hex SHA-256 each, equal to the expected hash where the snapshot
// has one (the operator's for an upload, the listing's LFS hash for an
// import). An image is checked against its reported image instead
// (imageResultMismatch). A match makes the package ready with the reported
// files (a binary also keeps the reported entries and unpacked size, an
// image its metadata); a failure or a cancellation fails it with the job's
// error code. A settled result may still be refused (ingestRefusal: an
// image another version already holds), which removes it like a mismatch.
//
// A mismatch fails the job with mismatchCode, but the agent has already
// installed the files and written its manifest, so the package must not stay
// behind as a failed row over files on disk: it becomes deleting behind
// a storage_delete job whose snapshot carries previous_state failed, and the
// delete outcome removes the row (or restores failed).
//
// The package is changed first and only while it is ingesting (the writes are
// idempotent, so the agent's repeated report retries safely), then the job is
// finished, both under catalogMu; the document is pushed after the lock is
// released.
func (s *Service) recordIngestOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome, mismatchCode string) error {
	agentDone := out.State == routing.StorageJobDone
	rejectCode := mismatchCode
	rejected := false
	if agentDone {
		out, rejectCode, rejected = judgeIngestRejection(job, out, mismatchCode)
	}
	s.storage.catalogMu.Lock()
	// The caller read the job running, but a cancel or the sweeper may have
	// finished it before the lock was taken. The agent installed the files
	// anyway and will not report the job again once it has left the
	// document, so a done outcome takes the late-done path here, under the
	// same lock as every other late-done delete (the deterministic id stays
	// unique).
	if agentDone {
		handled, created, err := s.lateIngestRacedLocked(ctx, job)
		if handled {
			s.storage.catalogMu.Unlock()
			if created {
				s.transferDocumentChanged(job.SourceServerID)
			}
			return err
		}
	}
	var err error
	retainImage := ""
	if !rejected {
		retainImage, err = s.settleIngestPackageLocked(ctx, job, out)
		var refusal *ingestRefusal
		switch {
		case errors.Is(err, routing.ErrStoragePackageExists):
			// The reported platform made the key equal to another package's:
			// the files are installed, so the ingest fails closed like any
			// rejected result.
			slog.Warn("storage ingest: the reported platform collides with another package", "job_id", job.ID)
			rejectCode = StorageErrPlatformConflict
			out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: rejectCode, ErrorMessage: "the package's platform matches another package of the same name, version and variant"}
			rejected, err = true, nil
		case errors.As(err, &refusal):
			slog.Warn("storage ingest: the result is refused", "job_id", job.ID, "code", refusal.code)
			rejectCode = refusal.code
			out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: refusal.code, ErrorMessage: refusal.msg}
			rejected, err = true, nil
		}
	}
	if rejected {
		err = s.removeRejectedIngestLocked(ctx, job, rejectCode)
	}
	if err == nil {
		err = s.finishStorageJobStore(ctx, job, out)
	}
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	s.transferDocumentChanged(job.SourceServerID)
	if retainImage != "" && !rejected {
		// The retention deletes take catalogMu themselves.
		s.retainWorkloadImages(context.WithoutCancel(ctx), job.SourceServerID, retainImage)
		// A new catalog version changes the image_names and the held
		// images of every agent that receives workload images.
		s.imageCatalogChanged(context.WithoutCancel(ctx))
	}
	return nil
}

// lateIngestRacedLocked handles a done outcome whose job a cancel or the
// sweeper finished after the caller read it: handled is true when the current
// row is terminal (nothing else is to be done with the outcome), created when
// a late-done delete was created. Call with catalogMu held.
func (s *Service) lateIngestRacedLocked(ctx context.Context, job routing.StorageJob) (handled, created bool, err error) {
	cur, err := s.routes.StorageJob(ctx, job.ID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if !routing.IsTerminalStorageJobState(cur.State) {
		return false, false, nil
	}
	if !lateIngestState(cur) {
		return true, false, nil
	}
	created, err = s.removeLateIngestLocked(ctx, cur)
	return true, created, err
}

// settleIngestPackageLocked gives the package of a settling upload or import
// its state. A job that is already terminal (a cancel won the race) and a
// package that is gone or no longer ingesting are left alone. retainImage
// is the name of an image package it made ready: the caller runs the image
// retention of that name (retainWorkloadImages) once catalogMu is released
// and the job is finished. Call with catalogMu held.
func (s *Service) settleIngestPackageLocked(ctx context.Context, job routing.StorageJob, out storageOutcome) (retainImage string, err error) {
	pkg, ok, err := s.ingestPackageToSettleLocked(ctx, job)
	if err != nil || !ok {
		return "", err
	}
	if out.State != routing.StorageJobDone {
		return "", s.failIngestPackage(ctx, pkg, unsettledIngestCode(out))
	}
	hfPaths := map[string]string{}
	var reference *StorageImageReference
	if snap, ok := parseStorageSnapshot(job); ok {
		for _, f := range snap.HFFiles {
			hfPaths[f.RelPath] = f.Path
		}
		reference = snap.Reference
	}
	files := make([]routing.StoragePackageFile, 0, len(out.Result.Files))
	var size int64
	for _, f := range out.Result.Files {
		files = append(files, routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256, HFPath: hfPaths[f.RelPath]})
		size += f.Size
	}
	if pkg.Kind == routing.StorageKindImage {
		if err := s.settleImagePackageLocked(ctx, pkg, out.Result.Image, reference, files, size); err != nil {
			return "", err
		}
		return pkg.Name, nil
	}
	entries, unpacked := "", int64(0)
	descriptorJSON, platform := "", pkg.Platform
	if pkg.Kind == routing.StorageKindBinary {
		entries, unpacked = string(out.Result.Entries), out.Result.UnpackedBytes
		var descPlatform string
		descriptorJSON, descPlatform = checkedDescriptor(job.ID, out.Result.Descriptor)
		if descPlatform != "" {
			// The descriptor's platform overrides the requested one.
			platform = descPlatform
		}
	}
	return "", s.routes.SetStoragePackageReady(ctx, pkg.ID, routing.StoragePackageContent{
		Files:          files,
		EntriesJSON:    entries,
		DescriptorJSON: descriptorJSON,
		Platform:       platform,
		SizeBytes:      size,
		UnpackedBytes:  unpacked,
	})
}

// unsettledIngestCode is the error code of an ingest job that did not end
// done: the outcome's own, else job-cancelled or job-failed by its state.
func unsettledIngestCode(out storageOutcome) string {
	if out.ErrorCode != "" {
		return out.ErrorCode
	}
	if out.State == routing.StorageJobCancelled {
		return StorageErrJobCancelled
	}
	return storageErrJobFailed
}

// ingestRefusal is a done ingest result settleIngestPackageLocked refuses
// with code and a fixed message: the files are installed, so the ingest
// fails closed like any rejected result (removeRejectedIngestLocked).
type ingestRefusal struct {
	code, msg string
}

func (r *ingestRefusal) Error() string { return r.code + ": " + r.msg }

// storageImageVersionLabel is the config label an image package's
// VersionLabel is taken from.
const storageImageVersionLabel = "org.opencontainers.image.version"

// settleImagePackageLocked makes an ingested image package ready with its
// layout files and the image's metadata (origin upload, the version label of
// its first platform; with ref, origin reference_build with the build's time
// and git revision, and an index digest other than ref's is refused with
// import.digest_mismatch). An image another ready image package of the same
// name on the same server already holds (the same index digest) is refused
// with image.duplicate, naming that package's version (a validated
// segment). Call with catalogMu held.
func (s *Service) settleImagePackageLocked(ctx context.Context, pkg routing.StoragePackage, img *AgentImageResultDTO, ref *StorageImageReference, files []routing.StoragePackageFile, size int64) error {
	meta := storageImageMetaOf(img)
	if ref != nil {
		if ref.IndexDigest != "" && meta.IndexDigest != ref.IndexDigest {
			return &ingestRefusal{code: ReferenceImportDigestMismatch, msg: "the image's index digest is not the one the build manifest names"}
		}
		builtAt := ref.BuiltAt.UTC()
		meta.Origin, meta.BuiltAt, meta.GitRevision = routing.StorageImageOriginReferenceBuild, &builtAt, ref.GitRevision
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, pkg.ServerID)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		if p.ID == pkg.ID || p.Kind != routing.StorageKindImage || p.Name != pkg.Name || p.State != routing.StoragePackageReady {
			continue
		}
		if m, ok := routing.ParseStorageImageMeta(p.ImageJSON); ok && m.IndexDigest == meta.IndexDigest {
			return &ingestRefusal{code: StorageErrImageDuplicate, msg: "identical to version " + p.Version}
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.routes.SetStoragePackageReady(ctx, pkg.ID, routing.StoragePackageContent{
		Files: files, ImageJSON: string(raw), SizeBytes: size,
	})
}

// storageImageMetaOf is the stored metadata of an uploaded image.
func storageImageMetaOf(img *AgentImageResultDTO) routing.StorageImageMeta {
	meta := routing.StorageImageMeta{
		IndexDigest: img.IndexDigest, IndexSize: img.IndexSize, Origin: routing.StorageImageOriginUpload,
		Platforms: make([]routing.StorageImagePlatform, 0, len(img.Platforms)),
	}
	for _, p := range img.Platforms {
		meta.Platforms = append(meta.Platforms, routing.StorageImagePlatform{
			Platform: p.Platform, ManifestDigest: p.ManifestDigest, ConfigDigest: p.ConfigDigest,
			Bytes: p.Bytes, Layers: p.Layers, Labels: maps.Clone(p.Labels), Created: p.Created,
		})
	}
	if len(img.Platforms) > 0 {
		meta.VersionLabel = img.Platforms[0].Labels[storageImageVersionLabel]
	}
	return meta
}

// failIngestPackage fails an ingesting package with code and drops the
// dependencies a GitHub import recorded when it started, so a failed row
// does not keep a shared package from being deleted.
func (s *Service) failIngestPackage(ctx context.Context, pkg routing.StoragePackage, code string) error {
	if err := s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageFailed, code); err != nil {
		return err
	}
	if len(pkg.Deps) == 0 {
		return nil
	}
	return s.routes.SetStoragePackageDeps(ctx, pkg.ID, nil)
}

// ingestDescriptorInvalid reports whether a done binary upload or import
// reported a descriptor the gateway cannot validate (parseStorageDescriptor):
// such an ingest is refused (archive.descriptor_invalid) rather than stored
// as a legacy package, so a descriptor this gateway does not understand
// (version skew with a newer storage agent) never lets a script package be
// offered as a plain archive, past the script and platform gates. The same
// fail-closed rule as copyDescriptorOf for an unparsable stored descriptor.
func ingestDescriptorInvalid(job routing.StorageJob, res *AgentTransferJobResult) bool {
	if res == nil || noDescriptor(res.Descriptor) {
		return false
	}
	snap, ok := parseStorageSnapshot(job)
	if !ok || snap.Kind != routing.StorageKindBinary {
		return false
	}
	_, err := parseStorageDescriptor(res.Descriptor)
	return err != nil
}

// noDescriptor reports whether a reported descriptor field is absent: empty
// or JSON null (the agent omits it, but null means "none" too).
func noDescriptor(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

// checkedDescriptor re-marshals a reported descriptor and returns it with
// its platform. recordIngestOutcome has refused an ingest whose descriptor
// does not validate (ingestDescriptorInvalid), so the empty answer of a
// parse failure here only guards a direct caller.
func checkedDescriptor(jobID string, raw json.RawMessage) (descriptorJSON, platform string) {
	if noDescriptor(raw) {
		return "", ""
	}
	d, err := parseStorageDescriptor(raw)
	if err != nil {
		slog.Warn("storage ingest: reported descriptor dropped", "job_id", jobID, "err", err)
		return "", ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		slog.Warn("storage ingest: descriptor could not be stored", "job_id", jobID, "err", err)
		return "", ""
	}
	return string(b), d.Platform
}

// ingestPackageToSettleLocked is the package a settling upload or import may
// still change: ok is false when the job is gone or already terminal (a cancel
// won the race) or the package is gone or no longer ingesting. Call with
// catalogMu held.
func (s *Service) ingestPackageToSettleLocked(ctx context.Context, job routing.StorageJob) (routing.StoragePackage, bool, error) {
	cur, err := s.routes.StorageJob(ctx, job.ID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return routing.StoragePackage{}, false, nil
	}
	if err != nil {
		return routing.StoragePackage{}, false, err
	}
	if routing.IsTerminalStorageJobState(cur.State) {
		return routing.StoragePackage{}, false, nil
	}
	pkg, err := s.routes.StoragePackage(ctx, job.PackageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return routing.StoragePackage{}, false, nil
	}
	if err != nil {
		return routing.StoragePackage{}, false, err
	}
	return pkg, pkg.State == routing.StoragePackageIngesting, nil
}

// removeRejectedIngestLocked sends the package of an upload or import whose
// done result was rejected to the agent for removal: a storage_delete
// job first (a crash after it leaves a running delete whose outcome
// settles the row), then the package becomes deleting, keeping code (the
// kind's result_mismatch) as its error so a failed delete can restore failed
// with it. The ingest job is finished by the caller afterwards, so the agent's
// repeated report finds the package deleting and changes nothing. Call with
// catalogMu held.
func (s *Service) removeRejectedIngestLocked(ctx context.Context, job routing.StorageJob, code string) error {
	pkg, ok, err := s.ingestPackageToSettleLocked(ctx, job)
	if err != nil || !ok {
		return err
	}
	now := s.clock().UTC()
	snap := storageDeleteSnapshot(pkg)
	snap.PreviousState = routing.StoragePackageFailed
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	del := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobStorageDelete, State: routing.StorageJobRunning,
		InitiatedBy: job.InitiatedBy, SourceServerID: pkg.ServerID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: pkg.SizeBytes, CreatedAt: now, StartedAt: &now,
	}
	if err := s.routes.CreateStorageJob(ctx, del); err != nil {
		return err
	}
	if err := s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageDeleting, code); err != nil {
		if ferr := s.routes.FinishStorageJob(context.WithoutCancel(ctx), del.ID, routing.StorageJobFailed, now, storageErrJobFailed, "the package could not be marked deleting", ""); ferr != nil {
			slog.Error("storage ingest: finishing the delete job of an unmarked package failed", "job_id", del.ID, "err", ferr)
		}
		return err
	}
	return nil
}

// ingestResultMismatch compares a done upload's or import's reported files
// with the job's snapshot (an image's with its reported image); it returns
// "" when they match, else the reason.
func ingestResultMismatch(job routing.StorageJob, res *AgentTransferJobResult) string {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		return msgSnapshotUnreadable
	}
	if res == nil {
		return "the agent reported no files"
	}
	if snap.Kind == routing.StorageKindImage {
		// The agent installs the archive as a layout: its files are not the
		// uploaded one.
		return imageResultMismatch(res)
	}
	if len(res.Files) != len(snap.Files) {
		return "the agent reported a different number of files"
	}
	want := make(map[string]StorageSnapshotFile, len(snap.Files))
	for _, f := range snap.Files {
		want[f.RelPath] = f
	}
	return ingestFilesMismatch(res.Files, want)
}

// Files of an image package's OCI layout besides its blobs.
const (
	storageImageLayoutFile = "oci-layout"
	storageImageIndexFile  = "index.json"
	storageImageBlobsDir   = "blobs/sha256/"
)

// imageResultMismatch checks a done image upload's result ("" when it
// holds): an image with platforms (linux/amd64 or linux/arm64, their
// labels, creation time and version label within the metadata's bounds),
// and its layout files -- oci-layout,
// index.json and blobs/sha256/<hex> blobs whose SHA-256 is their hex --
// with the index blob (of the reported size) and every platform's manifest
// and config among the blobs. The layers are known only by their count, and
// platforms may share a layer (a manifest may even list one twice), so the
// remaining blobs are only bounded: at least one when a platform has
// layers, at most as many as all platforms have.
func imageResultMismatch(res *AgentTransferJobResult) string {
	img := res.Image
	switch {
	case img == nil:
		return "the agent reported no image"
	case len(img.Platforms) == 0:
		return "the agent reported an image without platforms"
	}
	blobs, msg := imageLayoutBlobs(res.Files)
	if msg != "" {
		return msg
	}
	if size, ok := blobs[img.IndexDigest]; !ok || size != img.IndexSize {
		return "the image's index is not in the reported layout"
	}
	named := map[string]struct{}{img.IndexDigest: {}}
	maxLayers, sumLayers := 0, 0
	for _, p := range img.Platforms {
		if msg := imagePlatformMismatch(p, blobs, named); msg != "" {
			return msg
		}
		maxLayers, sumLayers = max(maxLayers, p.Layers), sumLayers+p.Layers
	}
	if layers := len(blobs) - len(named); layers > sumLayers || (maxLayers > 0 && layers == 0) {
		return "the reported layout's blobs are not the image's layers"
	}
	return ""
}

// imagePlatformMismatch checks one reported platform ("" when it holds): a
// supported platform within the metadata's bounds whose manifest and config
// are among the blobs, which it adds to named.
func imagePlatformMismatch(p AgentImagePlatformDTO, blobs map[string]int64, named map[string]struct{}) string {
	if !slices.Contains(storageImagePlatforms, p.Platform) {
		return "the agent reported an image platform other than linux/amd64 or linux/arm64"
	}
	if msg := imagePlatformOversize(p); msg != "" {
		return msg
	}
	for _, d := range []string{p.ManifestDigest, p.ConfigDigest} {
		if _, ok := blobs[d]; !ok {
			return "a manifest or config of the image is not in the reported layout"
		}
		named[d] = struct{}{}
	}
	return ""
}

// imagePlatformOversize checks the strings of a reported platform the
// metadata keeps against their bounds ("" when they fit): the labels
// (count, key and value length), the creation time and the version label.
func imagePlatformOversize(p AgentImagePlatformDTO) string {
	if len(p.Labels) > maxStorageImageLabels {
		return "the agent reported more image labels than the gateway keeps"
	}
	for k, v := range p.Labels {
		if len(k) > maxStorageImageLabelKey || len(v) > maxStorageImageLabelValue {
			return "the agent reported an image label longer than the gateway keeps"
		}
	}
	if len(p.Created) > maxStorageImageCreated {
		return "the agent reported an image creation time longer than the gateway keeps"
	}
	if len(p.Labels[storageImageVersionLabel]) > maxStorageImageVersionLabel {
		return "the agent reported an image version label longer than the gateway keeps"
	}
	return ""
}

// imageLayoutBlobs checks the reported files of an image layout and returns
// its blobs by digest (sha256:<hex>) with their sizes, or the mismatch.
func imageLayoutBlobs(files []AgentFileSpecDTO) (map[string]int64, string) {
	blobs := make(map[string]int64, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if _, dup := seen[f.RelPath]; dup {
			return nil, "the agent reported a file twice"
		}
		seen[f.RelPath] = struct{}{}
		if !validStorageSHA256(f.SHA256) {
			return nil, "the agent reported an invalid SHA-256"
		}
		if f.RelPath == storageImageLayoutFile || f.RelPath == storageImageIndexFile {
			continue
		}
		hex, msg := layoutBlobHex(f)
		if msg != "" {
			return nil, msg
		}
		blobs["sha256:"+hex] = f.Size
	}
	for _, rel := range []string{storageImageLayoutFile, storageImageIndexFile} {
		if _, ok := seen[rel]; !ok {
			return nil, "the reported image layout has no oci-layout or index.json"
		}
	}
	return blobs, ""
}

// layoutBlobHex returns the hex a reported blob file is named by, or the
// mismatch when it lies outside blobs/sha256 or its SHA-256 is not its name.
func layoutBlobHex(f AgentFileSpecDTO) (string, string) {
	hex, ok := strings.CutPrefix(f.RelPath, storageImageBlobsDir)
	if !ok || !validStorageSHA256(hex) {
		return "", "the agent reported a file outside the image layout"
	}
	if f.SHA256 != hex {
		return "", "the agent reported a blob whose SHA-256 is not its name"
	}
	return hex, ""
}

// ingestFilesMismatch compares the reported files with the wanted ones and
// returns the first mismatch ("" when they agree).
func ingestFilesMismatch(files []AgentFileSpecDTO, want map[string]StorageSnapshotFile) string {
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		w, ok := want[f.RelPath]
		if !ok {
			return "the agent reported a file the job does not have"
		}
		if _, dup := seen[f.RelPath]; dup {
			return "the agent reported a file twice"
		}
		seen[f.RelPath] = struct{}{}
		if msg := ingestFileMismatch(f, w); msg != "" {
			return msg
		}
	}
	return ""
}

// ingestFileMismatch compares one reported file's size and SHA-256 with the
// snapshot's ("" when they agree).
func ingestFileMismatch(f AgentFileSpecDTO, w StorageSnapshotFile) string {
	if f.Size != w.Size {
		return "the agent reported a different file size"
	}
	if !validStorageSHA256(f.SHA256) {
		return "the agent reported an invalid SHA-256"
	}
	if w.SHA256 != "" && f.SHA256 != w.SHA256 {
		return "the agent reported a SHA-256 other than the expected one"
	}
	return ""
}

// storageAgentHasVersions reports whether the agent of serverID declares
// storage_versions (an unknown declaration counts as not declared, like the
// copy verdict's).
func (s *Service) storageAgentHasVersions(serverID string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureStorageVersions)
}

// checkStorageVersions refuses, with ErrStorageAgentTooOld, an ingest of pkg
// (the requested coordinates) that needs storage_versions onto a storage
// server whose agent does not declare it.
func (s *Service) checkStorageVersions(serverID string, pkg routing.StoragePackage) error {
	if needsStorageVersions(pkg, nil) && !s.storageAgentHasVersions(serverID) {
		return ErrStorageAgentTooOld
	}
	return nil
}
