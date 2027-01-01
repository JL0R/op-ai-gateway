// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// The automatic import of the reference images (spec §5.9): after a gateway
// update the agent-builder leaves packed reference images and their build
// manifest (images/manifest.json) next to the agent binaries, and the
// gateway uploads every image onto the image storage servers without user
// action. The gateway package reads the manifest and streams the layouts;
// this file decides what to upload, keeps the backoff and answers the view.

// The problems that stop every import (WorkloadImageImportsDTO.Problem).
const (
	// ImageReasonNoStorageServer: no storage server is marked as an image
	// storage server and there is not exactly one storage server (mark one).
	ImageReasonNoStorageServer = "image.no_storage_server"
	// ImageReasonStorageImagesUnsupported: the marked storage servers (or
	// the only one) run a ServerAgent that cannot store images (upgrade it).
	ImageReasonStorageImagesUnsupported = "image.storage_images_unsupported"
)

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
	// ReferenceImportDigestMismatch is an ingested layout whose index
	// digest is not the one the build manifest names; it is not catalogued.
	ReferenceImportDigestMismatch = "import.digest_mismatch"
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
	// ErrReferenceStorageImagesUnsupported is a manual import whose image
	// storage servers cannot store images
	// (ImageReasonStorageImagesUnsupported).
	ErrReferenceStorageImagesUnsupported = errors.New(ImageReasonStorageImagesUnsupported)
)

// StorageImageReference marks the upload of a reference build: its build
// time, git revision and the index digest the build manifest names. The
// settle of the upload refuses another index digest
// (ReferenceImportDigestMismatch) and stores origin reference_build with
// the build time and revision. The persisted job snapshot carries it, so a
// later gateway run knows which digests it imported (the ledger).
type StorageImageReference struct {
	BuiltAt     time.Time `json:"built_at"`
	GitRevision string    `json:"git_revision,omitempty"`
	IndexDigest string    `json:"index_digest,omitempty"`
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
// switch, the build the gateway last read (empty before any), the code of a
// build manifest it could not read since (ManifestError; Stale then marks
// the build and its images as the last good read, not the current file),
// the problem that stops every import, whether the caller may start an
// import (it manages an image storage server), the image storage servers the
// caller may read, and per image of the build its state on each of them.
// Only a caller who may read an image storage server sees the build; the
// problem is shown to a caller who may read any storage server.
type WorkloadImageImportsDTO struct {
	AutoImport    bool                       `json:"auto_import"`
	BuiltAt       string                     `json:"built_at"`
	GitRevision   string                     `json:"git_revision"`
	ManifestError string                     `json:"manifest_error,omitempty"`
	Stale         bool                       `json:"stale,omitempty"`
	Problem       string                     `json:"problem,omitempty"`
	CanImport     bool                       `json:"can_import"`
	Servers       []ReferenceImportServerDTO `json:"servers"`
	Images        []ReferenceImageImportDTO  `json:"images"`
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

// referenceImportJob is a running upload of a plan: its key and catalog
// version.
type referenceImportJob struct {
	key     referenceImportKey
	version string
}

// referenceImportState is the bookkeeping of one key: the failures in a
// row, the last one's code, upload job ("" when none was started) and time,
// when the next attempt is due, and whether
// the gateway imported the version there before (the ledger: retention may
// remove an older build right after its ingest, and the poller must not
// bring it back minute after minute, nor after a restart: the ledger of a
// server is seeded from its finished upload jobs, seedReferenceLedger).
type referenceImportState struct {
	failures int
	code     string
	jobID    string
	failedAt time.Time
	retryAt  time.Time
	imported bool
}

// referenceImportRuntime is the volatile state of the import. planMu
// serializes the plans and guards recovered; mu guards the rest.
type referenceImportRuntime struct {
	planMu sync.Mutex
	// recovered is set once the first plan of the process cancelled the
	// reference uploads an earlier run left running (recoverReferenceImports).
	recovered bool
	mu        sync.Mutex
	// manifest is the build manifest the last plan was given.
	manifest *ReferenceImageManifest
	// manifestError is the code of a build manifest that could not be read
	// since (cleared by the next plan of a valid one), manifestErrorStamp
	// names that manifest (its mtime, or a digest of its content) the same
	// across restarts, and manifestErrorAt is when it was first noted.
	manifestError      string
	manifestErrorStamp string
	manifestErrorAt    time.Time
	states             map[referenceImportKey]*referenceImportState
	// seeded are the servers whose ledger was seeded from their jobs.
	seeded map[string]bool
	// jobs are the uploads the plans started that have not settled yet.
	jobs map[string]referenceImportJob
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

// backoff records a failure of key at now with code (of the upload jobID,
// "" for one that was never started) and returns when the next attempt is
// due: the first wait after one failure, doubled after each further one, at
// most the last wait.
func (rt *referenceImportRuntime) backoff(key referenceImportKey, code, jobID string, now time.Time) time.Time {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	st := rt.state(key)
	st.failures++
	st.jobID, st.failedAt = jobID, now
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
	for id, j := range rt.jobs {
		if j.key == key {
			return id
		}
	}
	return ""
}

// job is the running upload jobID of a plan.
func (rt *referenceImportRuntime) job(jobID string) (referenceImportJob, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	j, ok := rt.jobs[jobID]
	return j, ok
}

// takeJob forgets the upload jobID and returns it.
func (rt *referenceImportRuntime) takeJob(jobID string) (referenceImportJob, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	j, ok := rt.jobs[jobID]
	delete(rt.jobs, jobID)
	return j, ok
}

// ReferenceImportUploadTarget is where the gateway streams the chunks of
// the reference upload jobID on serverID (StorageUploadTarget as
// imageRolloutPrincipal). Only an upload a plan started and that has not
// settled is answered; any other is routing.ErrStorageJobNotFound.
func (s *Service) ReferenceImportUploadTarget(ctx context.Context, serverID, jobID string) (StorageListenerTarget, error) {
	j, ok := s.refImports.job(jobID)
	if !ok || j.key.serverID != serverID {
		return StorageListenerTarget{}, routing.ErrStorageJobNotFound
	}
	return s.StorageUploadTarget(ctx, imageRolloutPrincipal, serverID, jobID)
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
// whose agent declares storage_images. None gives a problem:
// ImageReasonNoStorageServer without a candidate (several unmarked storage
// servers, or none), ImageReasonStorageImagesUnsupported when no candidate's
// agent can store images.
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
	if len(candidates) == 0 {
		return nil, ImageReasonNoStorageServer, nil
	}
	for _, srv := range candidates {
		if s.agentHas(srv.ID, AgentFeatureStorageImages) {
			servers = append(servers, srv)
		}
	}
	if len(servers) == 0 {
		return nil, ImageReasonStorageImagesUnsupported, nil
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	return servers, "", nil
}

// storageServerRights reports whether principal may read (reads) and
// manage (manages) any storage server at all.
func (s *Service) storageServerRights(ctx context.Context, principal auth.Token) (reads, manages bool, err error) {
	all, err := s.routes.AIServers(ctx)
	if err != nil {
		return false, false, err
	}
	for _, srv := range all {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		_, canManage, err := s.authorizeStorageCatalog(ctx, principal, srv.ID)
		if errors.Is(err, ErrServerNotFound) {
			continue
		}
		if err != nil {
			return false, false, err
		}
		reads, manages = true, manages || canManage
		if manages {
			return true, true, nil
		}
	}
	return reads, manages, nil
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
	logImageStep(ctx, slog.LevelInfo, "import: image storage mark set", imageLogFields{
		Actor:  principal.UserID,
		Server: srv.ID, State: imageStorageMarkState(enabled),
	})
	return nil
}

// NoteReferenceManifestInvalid records that the gateway could not read or
// decode the build manifest whose file has the mtime modTime (zero when
// unknown): the view shows workload_image.reference_build_invalid until a
// valid one is planned.
func (s *Service) NoteReferenceManifestInvalid(modTime time.Time) {
	stamp := "mtime-" + modTime.UTC().Format(time.RFC3339Nano)
	s.refImports.noteManifestError(ErrReferenceManifestInvalid.Error(), stamp, s.clock().UTC())
}

// noteManifestError records the code of the build manifest stamp at now;
// the time is kept from the first note of that manifest until a valid one
// clears the code.
func (rt *referenceImportRuntime) noteManifestError(code, stamp string, now time.Time) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.manifestError == "" || rt.manifestErrorStamp != stamp {
		rt.manifestErrorAt = now
	}
	rt.manifestError, rt.manifestErrorStamp = code, stamp
}

// referenceManifestStamp names the build manifest m by a digest of its
// content, the same across restarts.
func referenceManifestStamp(m ReferenceImageManifest) string {
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256-" + hex.EncodeToString(sum[:8])
}

// PlanReferenceImageImports is the automatic import of the build m at now
// (imageRolloutPrincipal): it starts the uploads and returns them to be
// streamed, after the uploads a manual import planned and has not handed
// over yet. The first plan of a process cancels the reference uploads an
// earlier run left running (recoverReferenceImports). Each plan first
// settles the uploads of earlier plans: a done one (or one refused as a
// duplicate of a ready image) marks its image imported, a failed or
// cancelled one backs it off. Then, with the automatic import on and both
// the workload and the storage module on (as every other rollout pass
// requires), each image without an error gets an upload onto each image
// storage server unless:
//   - a ready image package of its name there has its index digest, or a
//     package of its name and version is ingesting or being deleted there;
//   - an upload of it onto that server is running;
//   - the gateway imported it there before (the ledger), or its backoff is
//     not over.
//
// An upload CreateStorageUpload refuses (no space, no listener, a package
// of the version in the way, …) backs the image off on that server. A build
// manifest of another schema or without a valid build time is
// ErrReferenceManifestInvalid, which the view shows.
func (s *Service) PlanReferenceImageImports(ctx context.Context, m ReferenceImageManifest, now time.Time) ([]ReferenceImageImport, error) {
	return s.planReferenceImageImports(ctx, m, now, nil)
}

// planReferenceImageImports is PlanReferenceImageImports; a non-nil onto
// is a manual import onto those image storage servers: the ledger, the
// backoff and the automatic import being off do not hold it back.
func (s *Service) planReferenceImageImports(ctx context.Context, m ReferenceImageManifest, now time.Time, onto map[string]bool) ([]ReferenceImageImport, error) {
	rt := &s.refImports
	ref, err := parseReferenceBuild(m)
	if err != nil {
		rt.noteManifestError(err.Error(), referenceManifestStamp(m), now)
		return nil, err
	}
	rt.planMu.Lock()
	defer rt.planMu.Unlock()
	kept := m
	kept.Images = slices.Clone(m.Images)
	rt.mu.Lock()
	rt.manifest, rt.manifestError, rt.manifestErrorStamp, rt.manifestErrorAt = &kept, "", "", time.Time{}
	rt.mu.Unlock()
	s.recoverReferenceImports(ctx)
	if err := s.settleReferenceImports(ctx, now); err != nil {
		return nil, err
	}
	var planned []ReferenceImageImport
	if onto != nil || (s.referenceAutoImport(ctx) && s.requireWorkloadImageModules(ctx) == nil) {
		if planned, err = s.planReferenceImportsOnServers(ctx, m, ref, now, onto); err != nil {
			return nil, err
		}
	}
	return append(rt.takeHandover(), planned...), nil
}

// SettleReferenceImageImports is the import pass while there is no build
// manifest to plan from (it cannot be read, or it was removed): as a plan
// does first, the first call of a process cancels the reference uploads an
// earlier run left running (recoverReferenceImports) and the uploads of
// earlier plans are settled; the uploads a manual import planned and has
// not handed over yet are returned to be streamed. Nothing new is planned.
func (s *Service) SettleReferenceImageImports(ctx context.Context, now time.Time) ([]ReferenceImageImport, error) {
	rt := &s.refImports
	rt.planMu.Lock()
	defer rt.planMu.Unlock()
	s.recoverReferenceImports(ctx)
	if err := s.settleReferenceImports(ctx, now); err != nil {
		return nil, err
	}
	return rt.takeHandover(), nil
}

// takeHandover returns the uploads a manual import planned that still run,
// and forgets the handover.
func (rt *referenceImportRuntime) takeHandover() []ReferenceImageImport {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []ReferenceImageImport
	for _, imp := range rt.handover {
		if _, running := rt.jobs[imp.JobID]; running {
			out = append(out, imp)
		}
	}
	rt.handover = nil
	return out
}

// recoverReferenceImports cancels, once per process, the reference uploads
// (imageRolloutPrincipal, with a reference in their snapshot) that are
// running but that no plan of this process started: an earlier gateway run
// left them when it stopped mid-stream, and nothing streams into them any
// more. Cancelling fails their packages, so the plan replaces them at once
// instead of waiting for the upload idle timeout. A failure is retried by
// the next plan. Call with planMu held.
func (s *Service) recoverReferenceImports(ctx context.Context) {
	rt := &s.refImports
	if rt.recovered {
		return
	}
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "import: listing the running uploads failed", imageLogFields{
			Actor: imageActorSystem,
			Code:  imageErrCode(err),
		})
		return
	}
	done := true
	for _, j := range jobs {
		if j.Kind != routing.StorageJobUpload || j.InitiatedBy != imageRolloutPrincipal.UserID {
			continue
		}
		snap, ok := parseStorageSnapshot(j)
		if !ok || snap.Reference == nil {
			continue
		}
		if _, mine := rt.job(j.ID); mine {
			continue
		}
		if err := s.CancelStorageJob(ctx, imageRolloutPrincipal, j.ID); err != nil && !errors.Is(err, routing.ErrStorageJobFinished) {
			logImageStep(ctx, slog.LevelWarn, "import: cancelling an upload of an earlier run failed", imageLogFields{
				Actor: imageActorSystem,
				Image: snap.Name, Version: snap.Version, Server: j.SourceServerID, Job: j.ID, Code: imageErrCode(err),
			})
			done = false
			continue
		}
		logImageStep(ctx, slog.LevelInfo, "import: an upload of an earlier run cancelled", imageLogFields{
			Actor: imageActorSystem,
			Image: snap.Name, Version: snap.Version, Server: j.SourceServerID, Job: j.ID, Code: StorageErrJobCancelled,
		})
	}
	rt.recovered = done
}

// seedReferenceLedger seeds, once per process, the ledger of serverID from
// its upload jobs: every reference upload of imageRolloutPrincipal that is
// done, or was refused as a duplicate of a ready image, marks its image and
// index digest imported there unless the key has a state already. So a
// version retention removed is not imported again after a restart either.
func (s *Service) seedReferenceLedger(ctx context.Context, serverID string) error {
	rt := &s.refImports
	rt.mu.Lock()
	seeded := rt.seeded[serverID]
	rt.mu.Unlock()
	if seeded {
		return nil
	}
	jobs, err := s.routes.StorageJobsBySource(ctx, serverID, false, 0)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, j := range jobs {
		if j.Kind != routing.StorageJobUpload || j.InitiatedBy != imageRolloutPrincipal.UserID ||
			(j.State != routing.StorageJobDone && j.ErrorCode != StorageErrImageDuplicate) {
			continue
		}
		snap, ok := parseStorageSnapshot(j)
		if !ok || snap.Reference == nil || snap.Reference.IndexDigest == "" {
			continue
		}
		key := referenceImportKey{name: snap.Name, digest: snap.Reference.IndexDigest, serverID: serverID}
		if _, known := rt.states[key]; !known {
			rt.state(key).imported = true
		}
	}
	if rt.seeded == nil {
		rt.seeded = map[string]bool{}
	}
	rt.seeded[serverID] = true
	return nil
}

// planReferenceImportsOnServers starts the uploads of m's images on every
// image storage server, or with onto (a manual import) on those of them
// (PlanReferenceImageImports).
func (s *Service) planReferenceImportsOnServers(ctx context.Context, m ReferenceImageManifest, ref *StorageImageReference, now time.Time, onto map[string]bool) ([]ReferenceImageImport, error) {
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return nil, err
	}
	if problem != "" {
		logImageStep(ctx, slog.LevelDebug, "import: nothing to import onto", imageLogFields{
			Actor: imageActorSystem,
			Code:  problem,
		})
		return nil, nil
	}
	var out []ReferenceImageImport
	for _, srv := range servers {
		if onto != nil && !onto[srv.ID] {
			continue
		}
		imports, err := s.planReferenceImportsOnServer(ctx, srv, m, ref, now, onto != nil)
		if err != nil {
			return nil, err
		}
		out = append(out, imports...)
	}
	return out, nil
}

// planReferenceImportsOnServer starts the uploads of m's images onto srv
// (planReferenceImportsOnServers), after the ledger of srv is seeded.
func (s *Service) planReferenceImportsOnServer(ctx context.Context, srv routing.AIServer, m ReferenceImageManifest, ref *StorageImageReference, now time.Time, manual bool) ([]ReferenceImageImport, error) {
	if err := s.seedReferenceLedger(ctx, srv.ID); err != nil {
		return nil, err
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
	if err != nil {
		return nil, err
	}
	var out []ReferenceImageImport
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
	return out, nil
}

// planReferenceImport starts the upload of img onto srv, whose packages are
// pkgs, when nothing stops it (PlanReferenceImageImports).
func (s *Service) planReferenceImport(ctx context.Context, srv routing.AIServer, pkgs []routing.StoragePackage, img ReferenceImage, build *StorageImageReference, now time.Time, manual bool) (ReferenceImageImport, bool, error) {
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
	ref := *build
	ref.IndexDigest = img.IndexDigest
	dto, err := s.CreateStorageUpload(ctx, imageRolloutPrincipal, srv.ID, CreateStorageUploadRequest{
		Kind: routing.StorageKindImage, Name: img.Name, Version: version, ArchiveFormat: routing.StorageArchiveOCI,
		Files: []UploadFileRequest{{RelPath: storageImageArchiveRel, Size: img.TarSize}}, Reference: &ref,
	})
	switch {
	case errors.Is(err, ErrStoragePackageBusy):
		// Another writer is deleting the version; the next plan sees what
		// is left.
		logImageStep(ctx, slog.LevelInfo, "import: the version is being changed", imageLogFields{
			Actor: imageActorSystem,
			Image: img.Name, Version: version, Server: srv.ID,
		})
		return ReferenceImageImport{}, false, nil
	case err != nil:
		code := referenceImportErrCode(err)
		rt.backoff(key, code, "", now)
		logImageStep(ctx, slog.LevelWarn, "import: the upload could not be started", imageLogFields{
			Actor: imageActorSystem,
			Image: img.Name, Version: version, Server: srv.ID, Code: code,
		})
		return ReferenceImageImport{}, false, nil
	}
	rt.mu.Lock()
	if rt.jobs == nil {
		rt.jobs = map[string]referenceImportJob{}
	}
	rt.jobs[dto.JobID] = referenceImportJob{key: key, version: version}
	rt.mu.Unlock()
	startOutcome := ""
	if manual {
		startOutcome = "manual"
	}
	logImageStep(ctx, slog.LevelInfo, "import: upload started", imageLogFields{
		Actor: imageActorSystem,
		Image: img.Name, Version: version, Server: srv.ID, Job: dto.JobID, Outcome: startOutcome,
	})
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
		j, ok := rt.takeJob(id)
		if !ok {
			continue
		}
		if job.State == routing.StorageJobDone || job.ErrorCode == StorageErrImageDuplicate {
			rt.markImported(j.key)
			logImageStep(ctx, slog.LevelInfo, "import: imported", imageLogFields{
				Actor: imageActorSystem,
				Image: j.key.name, Version: j.version, Server: j.key.serverID, Job: id, Code: job.ErrorCode,
			})
			continue
		}
		code := uploadFailureCode(job)
		rt.backoff(j.key, code, id, now)
		logImageStep(ctx, slog.LevelWarn, "import: the upload failed", imageLogFields{
			Actor: imageActorSystem,
			Image: j.key.name, Version: j.version, Server: j.key.serverID, Job: id, Code: code,
		})
	}
	return nil
}

// NoteReferenceImageImport records how the stream of the upload jobID
// ended. A finished stream leaves the upload to the storage server's
// ingest; a failed one cancels the upload (which frees its version) and
// backs the image off on that server at now.
func (s *Service) NoteReferenceImageImport(ctx context.Context, jobID string, err error, now time.Time) {
	if err == nil {
		if j, ok := s.refImports.job(jobID); ok {
			logImageStep(ctx, slog.LevelInfo, "import: layout streamed", imageLogFields{
				Actor: imageActorSystem,
				Image: j.key.name, Version: j.version, Server: j.key.serverID, Job: jobID,
			})
		}
		return
	}
	j, ok := s.refImports.takeJob(jobID)
	if !ok {
		return
	}
	s.refImports.backoff(j.key, ReferenceImportStreamFailed, jobID, now)
	if cerr := s.CancelStorageJob(ctx, imageRolloutPrincipal, jobID); cerr != nil && !errors.Is(cerr, routing.ErrStorageJobFinished) {
		logImageStep(ctx, slog.LevelWarn, "import: cancelling the upload of a failed stream failed", imageLogFields{
			Actor: imageActorSystem,
			Image: j.key.name, Version: j.version, Server: j.key.serverID, Job: jobID, Code: imageErrCode(cerr),
		})
	}
	logImageStep(ctx, slog.LevelWarn, "import: the stream failed", imageLogFields{
		Actor: imageActorSystem,
		Image: j.key.name, Version: j.version, Server: j.key.serverID, Job: jobID, Code: ReferenceImportStreamFailed,
	})
}

// RequestReferenceImageImport imports the build the gateway last read now
// ("import now") onto the image storage servers the caller manages; a
// caller who manages none is refused (ErrStorageManageForbidden). It plans
// manually (the ledger and the backoff do not hold it back, nor does the
// automatic import being off) and hands the uploads to the next plan, whose
// caller streams them. With no image storage server, a caller who manages a
// storage server learns the problem; anyone else is refused.
func (s *Service) RequestReferenceImageImport(ctx context.Context, principal auth.Token) error {
	return s.requestReferenceImageImport(ctx, principal, "")
}

// requestReferenceImageImport is RequestReferenceImageImport, with only set
// restricted to that one image storage server (the retry of one server's
// import_failed row): the manage right is checked on it alike, and it is
// refused (ErrStorageManageForbidden) when it is no image storage server
// any more.
func (s *Service) requestReferenceImageImport(ctx context.Context, principal auth.Token, only string) error {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return err
	}
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return err
	}
	if problem != "" {
		return s.referenceImportProblemError(ctx, principal, problem)
	}
	onto, err := s.manageableImageServers(ctx, principal, servers, only)
	if err != nil {
		return err
	}
	if len(onto) == 0 {
		return ErrStorageManageForbidden
	}
	s.refImports.mu.Lock()
	m := s.refImports.manifest
	s.refImports.mu.Unlock()
	if m == nil {
		return ErrReferenceManifestMissing
	}
	imports, err := s.planReferenceImageImports(ctx, *m, s.clock().UTC(), onto)
	if err != nil {
		return err
	}
	s.refImports.mu.Lock()
	s.refImports.handover = append(s.refImports.handover, imports...)
	s.refImports.mu.Unlock()
	logImageStep(ctx, slog.LevelInfo, "import: requested", imageLogFields{Actor: principal.UserID, Outcome: "manual"})
	return nil
}

// referenceImportProblemError is the refusal of a manual import while no
// image storage server is usable (problem): a caller who manages no storage
// server is refused, anyone else learns the problem.
func (s *Service) referenceImportProblemError(ctx context.Context, principal auth.Token, problem string) error {
	if _, manages, err := s.storageServerRights(ctx, principal); err != nil {
		return err
	} else if !manages {
		return ErrStorageManageForbidden
	}
	if problem == ImageReasonStorageImagesUnsupported {
		return ErrReferenceStorageImagesUnsupported
	}
	return ErrReferenceNoStorageServer
}

// manageableImageServers returns the ids of the servers (or of only, when
// set) the caller may manage storage on; a server that is gone or that the
// caller may not manage is left out.
func (s *Service) manageableImageServers(ctx context.Context, principal auth.Token, servers []routing.AIServer, only string) (map[string]bool, error) {
	onto := map[string]bool{}
	for _, srv := range servers {
		if only != "" && srv.ID != only {
			continue
		}
		_, err := s.authorizeStorageManage(ctx, principal, srv.ID)
		if err == nil {
			onto[srv.ID] = true
			continue
		}
		if !errors.Is(err, ErrServerNotFound) && !errors.Is(err, ErrStorageManageForbidden) {
			return nil, err
		}
	}
	return onto, nil
}

// WorkloadImageImports is the state of the reference image import
// (WorkloadImageImportsDTO) as the caller sees it: the servers and their
// rows are the image storage servers the caller may read. A caller who may
// read none sees only the switch, and the problem when it may read another
// storage server.
func (s *Service) WorkloadImageImports(ctx context.Context, principal auth.Token) (WorkloadImageImportsDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageImportsDTO{}, err
	}
	out := WorkloadImageImportsDTO{AutoImport: s.referenceAutoImport(ctx), Servers: []ReferenceImportServerDTO{}, Images: []ReferenceImageImportDTO{}}
	servers, problem, err := s.imageStorageServers(ctx)
	if err != nil {
		return WorkloadImageImportsDTO{}, err
	}
	pkgs := map[string][]routing.StoragePackage{}
	var readable []routing.AIServer
	for _, srv := range servers {
		canManage, ok, err := s.readableImageServerPackages(ctx, principal, srv.ID, pkgs)
		if err != nil {
			return WorkloadImageImportsDTO{}, err
		}
		if !ok {
			continue
		}
		out.CanImport = out.CanImport || canManage
		readable = append(readable, srv)
		out.Servers = append(out.Servers, ReferenceImportServerDTO{ServerID: srv.ID, ServerName: srv.Name})
	}
	if len(readable) == 0 {
		if out.Problem, err = s.readerImageProblem(ctx, principal, problem); err != nil {
			return WorkloadImageImportsDTO{}, err
		}
		return out, nil
	}
	rt := &s.refImports
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out.ManifestError = rt.manifestError
	if rt.manifest == nil {
		return out, nil
	}
	out.Stale = rt.manifestError != ""
	out.BuiltAt, out.GitRevision = rt.manifest.BuiltAt, rt.manifest.GitRevision
	now := s.clock().UTC()
	for _, img := range rt.manifest.Images {
		out.Images = append(out.Images, rt.imageImportRowLocked(img, readable, pkgs, now))
	}
	slices.SortStableFunc(out.Images, func(a, b ReferenceImageImportDTO) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// readerImageProblem is the image storage problem a caller who may read no
// image storage server sees: problem when the caller may read another
// storage server, else none.
func (s *Service) readerImageProblem(ctx context.Context, principal auth.Token, problem string) (string, error) {
	if problem == "" {
		return "", nil
	}
	reads, _, err := s.storageServerRights(ctx, principal)
	if err != nil || !reads {
		return "", err
	}
	return problem, nil
}

// readableImageServerPackages adds the packages of serverID to pkgs when the
// caller may read its catalog (ok) and reports whether the caller may manage
// it; a server that is gone is not readable.
func (s *Service) readableImageServerPackages(ctx context.Context, principal auth.Token, serverID string, pkgs map[string][]routing.StoragePackage) (canManage, ok bool, err error) {
	_, canManage, err = s.authorizeStorageCatalog(ctx, principal, serverID)
	if errors.Is(err, ErrServerNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if pkgs[serverID], err = s.routes.StoragePackagesByServer(ctx, serverID); err != nil {
		return false, false, err
	}
	return canManage, true, nil
}

// imageImportRowLocked is the row of img with its state on each readable
// server, at now. Call with mu held.
func (rt *referenceImportRuntime) imageImportRowLocked(img ReferenceImage, readable []routing.AIServer, pkgs map[string][]routing.StoragePackage, now time.Time) ReferenceImageImportDTO {
	row := ReferenceImageImportDTO{Name: img.Name, Servers: []ReferenceImageServerImportDTO{}}
	if code := referenceEntryCode(img); code != "" {
		row.Error = code
		return row
	}
	row.Version, row.IndexDigest = referenceVersion(img.VersionLabel, img.IndexDigest), img.IndexDigest
	for _, srv := range readable {
		row.Servers = append(row.Servers, rt.serverImportLocked(img, row.Version, srv.ID, pkgs[srv.ID], now))
	}
	return row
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
	for id, j := range rt.jobs {
		if j.key == key {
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

// imageStorageMarkState is the state word logged for the image storage mark.
func imageStorageMarkState(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}
