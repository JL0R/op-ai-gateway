// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"time"
)

// The automatic import of the reference images (spec §5.3): after a gateway
// update the agent-builder leaves packed reference images and their build
// manifest (images/manifest.json) next to the agent binaries, and the
// gateway uploads every image onto the image storage servers without user
// action. The gateway package reads the manifest and streams the layouts;
// this file decides what to upload, keeps the backoff and answers the view.

// ImageReasonNoStorageServer is the problem of an import with no image
// storage server: none is marked and there is not exactly one storage
// server, or none of them can store images.
const ImageReasonNoStorageServer = "image.no_storage_server"

// States of a reference image on an image storage server
// (ReferenceImageServerImportDTO.State).
const (
	// ReferenceImportImported: the image is there (ready), or the gateway
	// imported it before (retention may have removed it since; only a manual
	// import brings it back).
	ReferenceImportImported = "imported"
	// ReferenceImportImporting: its upload is running.
	ReferenceImportImporting = "importing"
	// ReferenceImportBackoff: the last attempt failed; the next one waits
	// until RetryAt.
	ReferenceImportBackoff = "backoff"
	// ReferenceImportPending: the next pass imports it (or, with the
	// automatic import off, the next manual import does).
	ReferenceImportPending = "pending"
)

// Codes of an import the gateway fails or refuses itself.
const (
	// ReferenceImportStreamFailed is an import whose layout could not be
	// streamed to the storage listener; its upload is cancelled.
	ReferenceImportStreamFailed = "import.stream_failed"
	// ReferenceImportEntryInvalid is a manifest entry the gateway cannot
	// import: an invalid name, digest or directory, or a layout it could not
	// read.
	ReferenceImportEntryInvalid = "import.entry_invalid"
	// referenceImportStartFailed is an upload that could not be started for
	// a reason without a code of its own.
	referenceImportStartFailed = "import.start_failed"
	// referenceImportPackageExists is an upload refused because a package
	// of the version exists that the plan does not count as imported or
	// being imported (missing, or failed with its files on disk).
	referenceImportPackageExists = "storage.package_exists"
)

// referenceManifestSchema is the build manifest schema the gateway reads.
const referenceManifestSchema = 1

// The backoff of a failed import of one image onto one server: the first
// wait, doubled after each further failure up to the last.
const (
	referenceImportFirstWait = time.Minute
	referenceImportMaxWait   = time.Hour
)

var (
	// ErrReferenceManifestMissing is a manual import while the gateway has
	// read no build manifest.
	ErrReferenceManifestMissing = errors.New("workload_image.no_reference_build")
	// ErrReferenceManifestInvalid is a build manifest of another schema or
	// without a valid build time.
	ErrReferenceManifestInvalid = errors.New("workload_image.reference_build_invalid")
	// ErrReferenceNoStorageServer is a manual import with no image storage
	// server (ImageReasonNoStorageServer).
	ErrReferenceNoStorageServer = errors.New(ImageReasonNoStorageServer)
)

// StorageImageReference marks the upload of a reference build: its build
// time and git revision. The settle of the upload stores origin
// reference_build with both.
type StorageImageReference struct {
	BuiltAt     time.Time `json:"built_at"`
	GitRevision string    `json:"git_revision,omitempty"`
}

// ReferenceImageManifest is the decoded build manifest (schema 1, the
// agent-builder's images/manifest.json).
type ReferenceImageManifest struct {
	Schema      int              `json:"schema"`
	BuiltAt     string           `json:"built_at"`
	GitRevision string           `json:"git_revision"`
	Images      []ReferenceImage `json:"images"`
}

// ReferenceImage is one image of the build manifest: a packed layout in the
// directory Dir next to the manifest, or an Error code of the build.
// TarSize is not in the manifest: the gateway sets it to the size of the
// tar it streams of the layout.
type ReferenceImage struct {
	Name         string                   `json:"name"`
	VersionLabel string                   `json:"version_label,omitempty"`
	IndexDigest  string                   `json:"index_digest,omitempty"`
	IndexSize    int64                    `json:"index_size,omitempty"`
	Platforms    []ReferenceImagePlatform `json:"platforms,omitempty"`
	Dir          string                   `json:"dir,omitempty"`
	Error        string                   `json:"error,omitempty"`
	TarSize      int64                    `json:"-"`
}

// ReferenceImagePlatform is one platform of a packed reference image.
type ReferenceImagePlatform struct {
	Platform       string `json:"platform"`
	ManifestDigest string `json:"manifest_digest"`
	ConfigDigest   string `json:"config_digest"`
	Bytes          int64  `json:"bytes"`
}

// ReferenceImageImport is an upload the plan started: the gateway streams
// the tar of the layout Dir (TarSize bytes) into the upload JobID on the
// storage server ServerID.
type ReferenceImageImport struct {
	JobID, ServerID, Name, Dir string
	TarSize                    int64
}

// WorkloadImageImportsDTO is the state of the reference image import: the
// switch, the build the gateway last read (empty before any), the problem
// that stops every import, whether the caller may start an import (it
// manages an image storage server), the image storage servers the caller may
// read, and per image of the build its state on each of them.
type WorkloadImageImportsDTO struct {
	AutoImport  bool                       `json:"auto_import"`
	BuiltAt     string                     `json:"built_at"`
	GitRevision string                     `json:"git_revision"`
	Problem     string                     `json:"problem,omitempty"`
	CanImport   bool                       `json:"can_import"`
	Servers     []ReferenceImportServerDTO `json:"servers"`
	Images      []ReferenceImageImportDTO  `json:"images"`
}

// ReferenceImportServerDTO is an image storage server.
type ReferenceImportServerDTO struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
}

// ReferenceImageImportDTO is one image of the build: its catalog version
// and index digest, or the build's error code (then it has no servers).
type ReferenceImageImportDTO struct {
	Name        string                          `json:"name"`
	Version     string                          `json:"version,omitempty"`
	IndexDigest string                          `json:"index_digest,omitempty"`
	Error       string                          `json:"error,omitempty"`
	Servers     []ReferenceImageServerImportDTO `json:"servers"`
}

// ReferenceImageServerImportDTO is an image's import onto one image storage
// server: its state (ReferenceImport*), the running upload, and the failures
// in a row with the last one's code and when the next attempt is due.
type ReferenceImageServerImportDTO struct {
	ServerID string     `json:"server_id"`
	State    string     `json:"state"`
	JobID    string     `json:"job_id,omitempty"`
	Failures int        `json:"failures"`
	Code     string     `json:"code,omitempty"`
	RetryAt  *time.Time `json:"retry_at,omitempty"`
}

// referenceImportKey is an image version on an image storage server.
type referenceImportKey struct{ name, digest, serverID string }

// referenceImportState is the bookkeeping of one key: the failures in a
// row, the last one's code and when the next attempt is due, and whether
// the gateway imported the version there before (the ledger: retention may
// remove an older build right after its ingest, and the poller must not
// bring it back minute after minute).
type referenceImportState struct {
	failures int
	code     string
	retryAt  time.Time
	imported bool
}

// referenceImportRuntime is the volatile state of the import. planMu
// serializes the plans; mu guards the rest.
type referenceImportRuntime struct {
	planMu sync.Mutex
	mu     sync.Mutex
	// manifest is the build manifest the last plan was given.
	manifest *ReferenceImageManifest
	states   map[referenceImportKey]*referenceImportState
	// jobs are the uploads the plans started that have not settled yet.
	jobs map[string]referenceImportKey
	// handover are the uploads a manual import planned that the gateway has
	// not been handed to stream yet (the next plan hands them over).
	handover []ReferenceImageImport
}

// state is key's bookkeeping, created on first use. Call with mu held.
func (rt *referenceImportRuntime) state(key referenceImportKey) *referenceImportState {
	if rt.states == nil {
		rt.states = map[referenceImportKey]*referenceImportState{}
	}
	st, ok := rt.states[key]
	if !ok {
		st = &referenceImportState{}
		rt.states[key] = st
	}
	return st
}

// backoff records a failure of key at now with code and returns when the
// next attempt is due: the first wait after one failure, doubled after each
// further one, at most the last wait.
func (rt *referenceImportRuntime) backoff(key referenceImportKey, code string, now time.Time) time.Time {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	st := rt.state(key)
	st.failures++
	wait := referenceImportMaxWait
	if st.failures <= 7 {
		wait = min(referenceImportFirstWait<<(st.failures-1), referenceImportMaxWait)
	}
	st.code, st.retryAt = code, now.Add(wait)
	return st.retryAt
}

// markImported records key as imported: the failures are forgotten.
func (rt *referenceImportRuntime) markImported(key referenceImportKey) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	st := rt.state(key)
	*st = referenceImportState{imported: true}
}

// jobOf is the running upload of key ("" when none).
func (rt *referenceImportRuntime) jobOf(key referenceImportKey) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for id, k := range rt.jobs {
		if k == key {
			return id
		}
	}
	return ""
}

// takeJob forgets the upload jobID and returns its key.
func (rt *referenceImportRuntime) takeJob(jobID string) (referenceImportKey, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	key, ok := rt.jobs[jobID]
	delete(rt.jobs, jobID)
	return key, ok
}

// ImageRolloutPrincipal is who the gateway's automatic image steps act as
// (imageRolloutPrincipal). The gateway package uses it only to stream the
// uploads of the reference image import; it is never taken from a request.
func ImageRolloutPrincipal() auth.Token {
	p := imageRolloutPrincipal
	p.Scopes = slices.Clone(p.Scopes)
	return p
}

// referenceVersion is the catalog version of a reference image: its version
// label and the first 12 hex digits of its index digest (label-<hex>), or
// ref-<hex> without a label or when label-<hex> is not a safe segment.
func referenceVersion(label, indexDigest string) string {
	hex := strings.TrimPrefix(indexDigest, "sha256:")
	if len(hex) > 12 {
		hex = hex[:12]
	}
	if label != "" {
		if v := label + "-" + hex; routing.ValidStorageSegment(v) {
			return v
		}
	}
	return "ref-" + hex
}

// referenceEntryCode is why a manifest entry is not imported ("" when it
// is): the build's error code, or ReferenceImportEntryInvalid for an
// invalid name, index digest or directory, or a layout the gateway could
// not read (no tar size).
func referenceEntryCode(img ReferenceImage) string {
	if img.Error != "" {
		return img.Error
	}
	if _, _, ok := routing.ParseImageReference(routing.ImageReference(img.Name, img.IndexDigest)); !ok ||
		!routing.ValidImageName(img.Name) || !routing.ValidStorageSegment(img.Dir) ||
		img.TarSize <= 0 || img.TarSize > maxStorageImageArchiveBytes {
		return ReferenceImportEntryInvalid
	}
	return ""
}

// parseReferenceBuild checks m's schema and returns its build as the
// reference an upload carries.
func parseReferenceBuild(m ReferenceImageManifest) (*StorageImageReference, error) {
	if m.Schema != referenceManifestSchema {
		return nil, ErrReferenceManifestInvalid
	}
	builtAt, err := time.Parse(time.RFC3339, m.BuiltAt)
	if err != nil {
		return nil, ErrReferenceManifestInvalid
	}
	return &StorageImageReference{BuiltAt: builtAt.UTC(), GitRevision: m.GitRevision}, nil
}

// referenceAutoImport reports whether the automatic import is on: the
// switch, default true; an unreadable settings store imports nothing
// automatically.
func (s *Service) referenceAutoImport(ctx context.Context) bool {
	values, ok := s.systemSettingsSnapshot(ctx)
	return WorkloadImagesAutoImport(values) && (ok || s.settings == nil)
}

// imageStorageServers are the servers the reference images are imported
// onto, sorted by id: the storage servers marked StorageWorkloadImages, or,
// when none is marked, the only storage server there is; of these, those
// whose agent declares storage_images. None gives the problem
// ImageReasonNoStorageServer (several unmarked storage servers among them).
func (s *Service) imageStorageServers(ctx context.Context) (servers []routing.AIServer, problem string, err error) {
	all, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, "", err
	}
	var storage, marked []routing.AIServer
	for _, srv := range all {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		storage = append(storage, srv)
		if srv.StorageWorkloadImages {
			marked = append(marked, srv)
		}
	}
	candidates := marked
	if len(marked) == 0 && len(storage) == 1 {
		candidates = storage
	}
	for _, srv := range candidates {
		if s.agentHas(srv.ID, AgentFeatureStorageImages) {
			servers = append(servers, srv)
		}
	}
	if len(servers) == 0 {
		return nil, ImageReasonNoStorageServer, nil
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	return servers, "", nil
}

// SetStorageServerWorkloadImages marks (or unmarks) serverID as an image
// storage server (manage gate). The mark takes effect only while the
// server's agent declares storage_images (imageStorageServers).
func (s *Service) SetStorageServerWorkloadImages(ctx context.Context, principal auth.Token, serverID string, enabled bool) error {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return err
	}
	if err := s.routes.SetServerStorageWorkloadImages(ctx, srv.ID, enabled); err != nil {
		return err
	}
	slog.Info("workload image import: image storage mark set", "server_id", srv.ID, "enabled", enabled, "user_id", principal.UserID)
	return nil
}

// PlanReferenceImageImports starts the uploads of the build m at now
// (imageRolloutPrincipal) and returns them to be streamed, after the
// uploads a manual import planned and has not handed over yet. It first
// settles the uploads of earlier plans: a done one (or one refused as a
// duplicate of a ready image) marks its image imported, a failed or
// cancelled one backs it off. Then, with the automatic import on or manual,
// each image without an error gets an upload onto each image storage
// server unless:
//   - a ready image package of its name there has its index digest, or a
//     package of its name and version is ingesting or being deleted there;
//   - an upload of it onto that server is running;
//   - without manual: the gateway imported it there before, or its backoff
//     is not over.
//
// An upload CreateStorageUpload refuses (no space, no listener, a package
// of the version in the way, …) backs the image off on that server.
func (s *Service) PlanReferenceImageImports(ctx context.Context, m ReferenceImageManifest, now time.Time, manual bool) ([]ReferenceImageImport, error) {
	ref, err := parseReferenceBuild(m)
	if err != nil {
		return nil, err
	}
	rt := &s.refImports
	rt.planMu.Lock()
	defer rt.planMu.Unlock()
	kept := m
	kept.Images = slices.Clone(m.Images)
	rt.mu.Lock()
	rt.manifest = &kept
	rt.mu.Unlock()
	if err := s.settleReferenceImports(ctx, now); err != nil {
		return nil, err
	}
	var planned []ReferenceImageImport
	if manual || s.referenceAutoImport(ctx) {
		if planned, err = s.planReferenceImportsOnServers(ctx, m, ref, now, manual); err != nil {
			return nil, err
		}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []ReferenceImageImport
	for _, imp := range rt.handover {
		if _, running := rt.jobs[imp.JobID]; running {
			out = append(out, imp)
		}
	}
	rt.handover = nil
	return append(out, planned...), nil
}

// planReferenceImportsOnServers starts the uploads of m's images on every
// image storage server (PlanReferenceImageImports).
func (s *Service) planReferenceImportsOnServers(ctx context.Context, m ReferenceImageManifest, ref *StorageImageReference, now time.Time, manual bool) ([]ReferenceImageImport, error) {
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return nil, err
	}
	if problem != "" {
		slog.Debug("workload image import: nothing to import onto", "problem", problem)
		return nil, nil
	}
	var out []ReferenceImageImport
	for _, srv := range servers {
		pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		for _, img := range m.Images {
			if referenceEntryCode(img) != "" {
				continue
			}
			imp, ok, err := s.planReferenceImport(ctx, srv, pkgs, img, ref, now, manual)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, imp)
			}
		}
	}
	return out, nil
}

// planReferenceImport starts the upload of img onto srv, whose packages are
// pkgs, when nothing stops it (PlanReferenceImageImports).
func (s *Service) planReferenceImport(ctx context.Context, srv routing.AIServer, pkgs []routing.StoragePackage, img ReferenceImage, ref *StorageImageReference, now time.Time, manual bool) (ReferenceImageImport, bool, error) {
	rt := &s.refImports
	key := referenceImportKey{name: img.Name, digest: img.IndexDigest, serverID: srv.ID}
	version := referenceVersion(img.VersionLabel, img.IndexDigest)
	switch referencePackageState(pkgs, img.Name, img.IndexDigest, version) {
	case ReferenceImportImported:
		rt.markImported(key)
		return ReferenceImageImport{}, false, nil
	case ReferenceImportImporting:
		return ReferenceImageImport{}, false, nil
	}
	if rt.jobOf(key) != "" {
		return ReferenceImageImport{}, false, nil
	}
	rt.mu.Lock()
	st := *rt.state(key)
	rt.mu.Unlock()
	if !manual && (st.imported || now.Before(st.retryAt)) {
		return ReferenceImageImport{}, false, nil
	}
	dto, err := s.CreateStorageUpload(ctx, imageRolloutPrincipal, srv.ID, CreateStorageUploadRequest{
		Kind: routing.StorageKindImage, Name: img.Name, Version: version, ArchiveFormat: routing.StorageArchiveOCI,
		Files: []UploadFileRequest{{RelPath: storageImageArchiveRel, Size: img.TarSize}}, Reference: ref,
	})
	switch {
	case errors.Is(err, ErrStoragePackageBusy):
		// Another writer is deleting the version; the next plan sees what
		// is left.
		slog.Info("workload image import: the version is being changed", "image", img.Name, "version", version, "server_id", srv.ID)
		return ReferenceImageImport{}, false, nil
	case err != nil:
		code := referenceImportErrCode(err)
		retryAt := rt.backoff(key, code, now)
		slog.Warn("workload image import: the upload could not be started", "image", img.Name, "version", version,
			"server_id", srv.ID, "code", code, "retry_at", retryAt)
		return ReferenceImageImport{}, false, nil
	}
	rt.mu.Lock()
	if rt.jobs == nil {
		rt.jobs = map[string]referenceImportKey{}
	}
	rt.jobs[dto.JobID] = key
	rt.mu.Unlock()
	slog.Info("workload image import: upload started", "image", img.Name, "version", version, "server_id", srv.ID,
		"job_id", dto.JobID, "manual", manual)
	return ReferenceImageImport{JobID: dto.JobID, ServerID: srv.ID, Name: img.Name, Dir: img.Dir, TarSize: img.TarSize}, true, nil
}

// referencePackageState is what the packages of a storage server say about
// the reference version (name, digest, version): ReferenceImportImported
// when a ready image package of name has digest, ReferenceImportImporting
// when a package of name and version is ingesting or being deleted, else
// "".
func referencePackageState(pkgs []routing.StoragePackage, name, digest, version string) string {
	state := ""
	for _, p := range pkgs {
		if p.Kind != routing.StorageKindImage || p.Name != name {
			continue
		}
		if p.State == routing.StoragePackageReady {
			if meta, ok := routing.ParseStorageImageMeta(p.ImageJSON); ok && meta.IndexDigest == digest {
				return ReferenceImportImported
			}
			continue
		}
		if p.Version == version && (p.State == routing.StoragePackageIngesting || p.State == routing.StoragePackageDeleting) {
			state = ReferenceImportImporting
		}
	}
	return state
}

// referenceImportErrCodes are the refusals of CreateStorageUpload whose
// text is their code.
var referenceImportErrCodes = []error{
	ErrStorageAgentUnreachable, ErrStorageNoSecurePath, ErrStorageSpaceUnknown, ErrStorageSpaceInsufficient,
	ErrStorageDirNotConfigured, ErrStorageImageUnsupported, ErrStorageImageInvalid, ErrStorageUploadInvalid,
	ErrStorageAgentTooOld, ErrStorageManageForbidden, ErrServerNotFound, ErrSMTPKeyRequired,
}

// referenceImportErrCode is the code of an upload that could not be
// started. A package of the version that is neither ready nor being
// written (missing, or failed with its files on disk) blocks it until an
// operator deletes it: storage.package_exists.
func referenceImportErrCode(err error) string {
	if errors.Is(err, routing.ErrStoragePackageExists) {
		return referenceImportPackageExists
	}
	for _, e := range referenceImportErrCodes {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return referenceImportStartFailed
}

// settleReferenceImports settles the uploads of earlier plans that ended: a
// done one, or one the storage server refused as a duplicate of a ready
// image, marks its image imported; a failed or cancelled one backs it off
// at now with the job's code.
func (s *Service) settleReferenceImports(ctx context.Context, now time.Time) error {
	rt := &s.refImports
	rt.mu.Lock()
	ids := slices.Sorted(maps.Keys(rt.jobs))
	rt.mu.Unlock()
	for _, id := range ids {
		job, err := s.routes.StorageJob(ctx, id)
		switch {
		case errors.Is(err, routing.ErrStorageJobNotFound):
			rt.takeJob(id)
			continue
		case err != nil:
			return err
		case !routing.IsTerminalStorageJobState(job.State):
			continue
		}
		key, ok := rt.takeJob(id)
		if !ok {
			continue
		}
		if job.State == routing.StorageJobDone || job.ErrorCode == StorageErrImageDuplicate {
			rt.markImported(key)
			slog.Info("workload image import: imported", "image", key.name, "server_id", key.serverID, "job_id", id)
			continue
		}
		code := job.ErrorCode
		if code == "" {
			code = storageErrJobFailed
			if job.State == routing.StorageJobCancelled {
				code = StorageErrJobCancelled
			}
		}
		retryAt := rt.backoff(key, code, now)
		slog.Warn("workload image import: the upload failed", "image", key.name, "server_id", key.serverID, "job_id", id,
			"code", code, "retry_at", retryAt)
	}
	return nil
}

// NoteReferenceImageImport records how the stream of the upload jobID
// ended. A finished stream leaves the upload to the storage server's
// ingest; a failed one cancels the upload (which frees its version) and
// backs the image off on that server at now.
func (s *Service) NoteReferenceImageImport(ctx context.Context, jobID string, err error, now time.Time) {
	if err == nil {
		slog.Info("workload image import: layout streamed", "job_id", jobID)
		return
	}
	key, ok := s.refImports.takeJob(jobID)
	if !ok {
		return
	}
	retryAt := s.refImports.backoff(key, ReferenceImportStreamFailed, now)
	if cerr := s.CancelStorageJob(ctx, imageRolloutPrincipal, jobID); cerr != nil && !errors.Is(cerr, routing.ErrStorageJobFinished) {
		slog.Warn("workload image import: cancelling the upload of a failed stream failed", "job_id", jobID, "err", cerr)
	}
	slog.Warn("workload image import: the stream failed", "image", key.name, "server_id", key.serverID, "job_id", jobID,
		"err", err, "retry_at", retryAt)
}

// RequestReferenceImageImport imports the build the gateway last read now
// ("import now"): the caller must manage an image storage server. It plans
// with manual (the ledger and the backoff do not hold it back, nor does the
// automatic import being off) and hands the uploads to the next plan, whose
// caller streams them.
func (s *Service) RequestReferenceImageImport(ctx context.Context, principal auth.Token) error {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return err
	}
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return err
	}
	if problem != "" {
		return ErrReferenceNoStorageServer
	}
	mayManage := false
	for _, srv := range servers {
		_, err := s.authorizeStorageManage(ctx, principal, srv.ID)
		if err == nil {
			mayManage = true
			break
		}
		if !errors.Is(err, ErrServerNotFound) && !errors.Is(err, ErrStorageManageForbidden) {
			return err
		}
	}
	if !mayManage {
		return ErrStorageManageForbidden
	}
	s.refImports.mu.Lock()
	m := s.refImports.manifest
	s.refImports.mu.Unlock()
	if m == nil {
		return ErrReferenceManifestMissing
	}
	imports, err := s.PlanReferenceImageImports(ctx, *m, s.clock().UTC(), true)
	if err != nil {
		return err
	}
	s.refImports.mu.Lock()
	s.refImports.handover = append(s.refImports.handover, imports...)
	s.refImports.mu.Unlock()
	slog.Info("workload image import: requested", "user_id", principal.UserID, "uploads", len(imports))
	return nil
}

// WorkloadImageImports is the state of the reference image import
// (WorkloadImageImportsDTO) as the caller sees it: the servers and their
// rows are the image storage servers the caller may read.
func (s *Service) WorkloadImageImports(ctx context.Context, principal auth.Token) (WorkloadImageImportsDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageImportsDTO{}, err
	}
	out := WorkloadImageImportsDTO{AutoImport: s.referenceAutoImport(ctx), Servers: []ReferenceImportServerDTO{}, Images: []ReferenceImageImportDTO{}}
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return WorkloadImageImportsDTO{}, err
	}
	out.Problem = problem
	pkgs := map[string][]routing.StoragePackage{}
	var readable []routing.AIServer
	for _, srv := range servers {
		_, canManage, err := s.authorizeStorageCatalog(ctx, principal, srv.ID)
		if errors.Is(err, ErrServerNotFound) {
			continue
		}
		if err != nil {
			return WorkloadImageImportsDTO{}, err
		}
		if pkgs[srv.ID], err = s.routes.StoragePackagesByServer(ctx, srv.ID); err != nil {
			return WorkloadImageImportsDTO{}, err
		}
		out.CanImport = out.CanImport || canManage
		readable = append(readable, srv)
		out.Servers = append(out.Servers, ReferenceImportServerDTO{ServerID: srv.ID, ServerName: srv.Name})
	}
	rt := &s.refImports
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.manifest == nil {
		return out, nil
	}
	out.BuiltAt, out.GitRevision = rt.manifest.BuiltAt, rt.manifest.GitRevision
	now := s.clock().UTC()
	for _, img := range rt.manifest.Images {
		row := ReferenceImageImportDTO{Name: img.Name, Servers: []ReferenceImageServerImportDTO{}}
		if code := referenceEntryCode(img); code != "" {
			row.Error = code
			out.Images = append(out.Images, row)
			continue
		}
		row.Version, row.IndexDigest = referenceVersion(img.VersionLabel, img.IndexDigest), img.IndexDigest
		for _, srv := range readable {
			row.Servers = append(row.Servers, rt.serverImportLocked(img, row.Version, srv.ID, pkgs[srv.ID], now))
		}
		out.Images = append(out.Images, row)
	}
	slices.SortStableFunc(out.Images, func(a, b ReferenceImageImportDTO) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// serverImportLocked is the row of img (catalog version) on serverID, whose
// packages are pkgs, at now. Call with mu held.
func (rt *referenceImportRuntime) serverImportLocked(img ReferenceImage, version, serverID string, pkgs []routing.StoragePackage, now time.Time) ReferenceImageServerImportDTO {
	key := referenceImportKey{name: img.Name, digest: img.IndexDigest, serverID: serverID}
	row := ReferenceImageServerImportDTO{ServerID: serverID, State: ReferenceImportPending}
	st, known := rt.states[key]
	if known {
		row.Failures, row.Code = st.failures, st.code
	}
	for id, k := range rt.jobs {
		if k == key {
			row.JobID = id
		}
	}
	switch pkgState := referencePackageState(pkgs, img.Name, img.IndexDigest, version); {
	case pkgState == ReferenceImportImported:
		row.State = ReferenceImportImported
	case row.JobID != "" || pkgState == ReferenceImportImporting:
		row.State = ReferenceImportImporting
	case known && st.imported:
		row.State = ReferenceImportImported
	case known && now.Before(st.retryAt):
		retryAt := st.retryAt
		row.State, row.RetryAt = ReferenceImportBackoff, &retryAt
	}
	return row
}
