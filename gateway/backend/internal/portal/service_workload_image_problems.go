// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// The problems overview of the workload images (spec §5.10): one list of
// every open problem of the build, the import, the copies, the self-heal
// and the switches, each with its code, a fixed remedy and the actions the
// portal offers. It is computed from the persisted states on every read;
// only the dismissals (migration 177) are stored.

// Kinds of a workload image problem (WorkloadImageProblemDTO.Kind), in the
// order the list shows them.
const (
	ProblemKindBuildError       = "build_error"
	ProblemKindImportFailed     = "import_failed"
	ProblemKindNoImageStorage   = "no_image_storage"
	ProblemKindCopyFailed       = "copy_failed"
	ProblemKindStalled          = "stalled"
	ProblemKindDriftExhausted   = "drift_exhausted"
	ProblemKindAutoRollback     = "auto_rollback"
	ProblemKindWaitingIdle      = "waiting_idle"
	ProblemKindSwitchBlocked    = "switch_blocked"
	ProblemKindPredictedRefusal = "predicted_refusal"
	ProblemKindOldVersion       = "old_version"
)

// problemKindOrder is the position of each kind in the list.
var problemKindOrder = []string{
	ProblemKindBuildError, ProblemKindImportFailed, ProblemKindNoImageStorage, ProblemKindCopyFailed, ProblemKindStalled,
	ProblemKindDriftExhausted, ProblemKindAutoRollback, ProblemKindWaitingIdle, ProblemKindSwitchBlocked, ProblemKindPredictedRefusal,
	ProblemKindOldVersion,
}

// Severities of a workload image problem: an info row is listed but not
// counted (WorkloadImageDTO.Problems, the attention badge).
const (
	ProblemSeverityProblem = "problem"
	ProblemSeverityInfo    = "info"
)

// Actions a workload image problem offers. switch_now is the switch's force
// route (ForceWorkloadImageSwitch); switch opens the switch of the
// definition to LatestVersion (the switch preview and apply routes); retry
// and dismiss are the problem's own.
const (
	ProblemActionRetry     = "retry"
	ProblemActionSwitchNow = "switch_now"
	ProblemActionSwitch    = "switch"
	ProblemActionDismiss   = "dismiss"
)

// Codes of the problems list beside the state and refusal codes it shows.
const (
	// CodeImageSwitchWaitingIdle is a switch waiting for its definition to be
	// idle for more than imageSwitchWaitWarnAfter.
	CodeImageSwitchWaitingIdle = "image.switch_waiting_idle"
	// CodeImageNewerVersionAvailable is a definition with auto-update off on
	// a version older than its image's latest (info).
	CodeImageNewerVersionAvailable = "image.newer_version_available"
)

// imageSwitchWaitWarnAfter is how long a switch may wait for idle before it
// is listed.
const imageSwitchWaitWarnAfter = 24 * time.Hour

var (
	// ErrWorkloadImageProblemNotFound is a problem key the caller sees no
	// open problem of.
	ErrWorkloadImageProblemNotFound = errors.New("workload_image.problem_not_found")
	// ErrWorkloadImageProblemNoAction is an action the problem does not
	// offer.
	ErrWorkloadImageProblemNoAction = errors.New("workload_image.problem_action_unavailable")
	// ErrWorkloadImageProblemRetryRefused is a retry whose copy is refused;
	// the wrapped message is the refusal code.
	ErrWorkloadImageProblemRetryRefused = errors.New("workload_image.retry_refused")
)

// WorkloadImageProblemDTO is one open problem. Key names the problem and
// its occurrence: kind|server|subject|code|id, where subject is the index
// digest (the image name for a build error, empty when neither applies) and
// id the job, switch, definition or build it comes from, so a problem that
// recurs after a dismissal has a new key. Remedy is a fixed text; Since is
// when the state began (zero when unknown). Actions are those of retry,
// switch_now, switch and dismiss the caller may run, never nil. RetryAt is,
// on an import_failed row whose image backs off, when the next automatic
// attempt is due. DefinitionName is the name of the definition a switch or
// definition row is about ("" when it is gone); LatestVersion is, on an
// old_version row, the version the switch action goes to.
type WorkloadImageProblemDTO struct {
	Key          string `json:"key"`
	Kind         string `json:"kind"`
	Severity     string `json:"severity"`
	Code         string `json:"code"`
	ServerID     string `json:"server_id,omitempty"`
	ServerName   string `json:"server_name,omitempty"`
	Image        string `json:"image,omitempty"`
	Version      string `json:"version,omitempty"`
	DefinitionID string `json:"definition_id,omitempty"`
	// DefinitionName is the definition's name on a switch or definition row.
	DefinitionName string `json:"definition_name,omitempty"`
	// LatestVersion is, on an old_version row, the latest version of the
	// image, which the switch action goes to.
	LatestVersion string     `json:"latest_version,omitempty"`
	JobID         string     `json:"job_id,omitempty"`
	SwitchID      string     `json:"switch_id,omitempty"`
	Remedy        string     `json:"remedy"`
	Since         time.Time  `json:"since"`
	Actions       []string   `json:"actions"`
	RetryAt       *time.Time `json:"retry_at,omitempty"`
}

// imageProblem is a problem with the index digest its actions work on.
type imageProblem struct {
	WorkloadImageProblemDTO
	digest string
}

// imageProblemKey joins the parts of a problem key.
func imageProblemKey(kind, serverID, subject, code, id string) string {
	return strings.Join([]string{kind, serverID, subject, code, id}, "|")
}

// --- remedies ---------------------------------------------------------------

// imageProblemRemedies are the fixed remedies by code.
var imageProblemRemedies = map[string]string{
	ImageReasonServerOffline:            "bring the server's ServerAgent online",
	CopyReasonAgentTooOld:               "update the server's ServerAgent to 0.43.0 or later",
	CopyReasonKindNotConfigured:         "give the server's ServerAgent an image root with Docker or the VM kind usable",
	ImageReasonNoPlatform:               "upload a build of the image for the server's platform",
	ImageReasonNoSpace:                  "free space on the volume of the server's image root",
	ImageReasonNoSource:                 "make a storage server that holds the version reachable from the server",
	CodeImageCopyStalled:                "check the network path between the storage server and the server, then retry",
	CodeImageDriftExhausted:             "find out why the server loses the image (pruned by hand, a wiped image store), then retry",
	CodeImageSwitchWaitingIdle:          "switch now, which ends the live work of the definition, or wait until it is idle",
	CodeImageNewerVersionAvailable:      "switch the definition to the latest version, or turn its auto-update on",
	ErrReferenceManifestInvalid.Error(): "rebuild the reference images or repair the build manifest",
	ReferenceImportEntryInvalid:         "rebuild the reference images",
	ImageReasonStorageImagesUnsupported: "update the image storage server's ServerAgent to 0.43.0 or later",
}

// imageProblemKindRemedies are the remedies of a kind whose code has none
// of its own.
var imageProblemKindRemedies = map[string]string{
	ProblemKindBuildError:       "check the build log of the gateway update and rebuild the reference images",
	ProblemKindImportFailed:     "fix the cause on the image storage server, then import now",
	ProblemKindCopyFailed:       "check the copy job on the storage server and the server's image store, then retry",
	ProblemKindAutoRollback:     "the definition runs the earlier version again; find out why the new one failed to start before switching to it by hand",
	ProblemKindPredictedRefusal: "fix the cause on the server; the next pre-copy pass copies the version",
	ProblemKindSwitchBlocked:    "the switch waits for a version that does not reach the server: fix the cause, or switch the definition to another version",
}

// imageProblemRemedy is the fixed remedy of code in a problem of kind.
func imageProblemRemedy(kind, code string) string {
	if r, ok := imageProblemRemedies[code]; ok {
		return r
	}
	return imageProblemKindRemedies[kind]
}

// noImageStorageRemedy is the remedy of image.no_storage_server with
// storageServers storage servers: none (add one) or several unmarked ones
// (mark one).
func noImageStorageRemedy(storageServers int) string {
	if storageServers == 0 {
		return "add a storage server; with a single one the reference images go there"
	}
	return "mark one storage server as the image storage server"
}

// --- rights -------------------------------------------------------------------

// imageProblemRights answers, cached for one list, what the caller may see
// and run: the workload right on a server (authorizeWorkloadServer), the
// storage catalog read and manage rights on a storage server
// (authorizeStorageCatalog), the definitions it manages
// (imageManagedDefinitions) and those whose image it may switch
// (authorizeImageDefinitionIn).
type imageProblemRights struct {
	s         *Service
	principal auth.Token
	workload  map[string]bool
	storage   map[string]storageRights
	defs      map[string]bool
	switches  map[string]bool
	templates map[string]routing.AgentTemplate
}

// storageRights are the storage catalog rights on one storage server.
type storageRights struct{ read, manage bool }

func (s *Service) newImageProblemRights(principal auth.Token) *imageProblemRights {
	return &imageProblemRights{
		s: s, principal: principal, workload: map[string]bool{}, storage: map[string]storageRights{}, switches: map[string]bool{},
	}
}

// workloadRight reports the workload right on serverID.
func (r *imageProblemRights) workloadRight(ctx context.Context, serverID string) (bool, error) {
	if ok, known := r.workload[serverID]; known {
		return ok, nil
	}
	_, err := r.s.authorizeWorkloadServer(ctx, r.principal, serverID)
	if err != nil && !errors.Is(err, ErrServerNotFound) {
		return false, err
	}
	r.workload[serverID] = err == nil
	return err == nil, nil
}

// storageRights are the storage catalog rights on serverID.
func (r *imageProblemRights) storageRights(ctx context.Context, serverID string) (storageRights, error) {
	if rights, known := r.storage[serverID]; known {
		return rights, nil
	}
	_, manage, err := r.s.authorizeStorageCatalog(ctx, r.principal, serverID)
	if err != nil && !errors.Is(err, ErrServerNotFound) {
		return storageRights{}, err
	}
	rights := storageRights{read: err == nil, manage: err == nil && manage}
	r.storage[serverID] = rights
	return rights, nil
}

// storageRead reports the storage catalog read right on serverID.
func (r *imageProblemRights) storageRead(ctx context.Context, serverID string) (bool, error) {
	rights, err := r.storageRights(ctx, serverID)
	return rights.read, err
}

// switchRight reports whether the caller may switch the image of the
// definition containerID (authorizeImageDefinitionIn), as the switch's
// force route requires.
func (r *imageProblemRights) switchRight(ctx context.Context, containerID string) (bool, error) {
	if ok, known := r.switches[containerID]; known {
		return ok, nil
	}
	if r.templates == nil {
		templates, err := r.s.agentTemplatesByContainer(ctx)
		if err != nil {
			return false, err
		}
		r.templates = templates
	}
	_, err := r.s.authorizeImageDefinitionIn(ctx, r.principal, containerID, r.templates)
	if err != nil && !errors.Is(err, ErrContainerNotFound) {
		return false, err
	}
	r.switches[containerID] = err == nil
	return err == nil, nil
}

// server reports whether a problem of serverID whose copy came from the
// storage server sourceID ("" for none) is visible: the workload right on
// serverID or the read right on sourceID.
func (r *imageProblemRights) server(ctx context.Context, serverID, sourceID string) (bool, error) {
	if ok, err := r.workloadRight(ctx, serverID); ok || err != nil {
		return ok, err
	}
	if sourceID == "" {
		return false, nil
	}
	return r.storageRead(ctx, sourceID)
}

// definition reports whether a problem of the definition containerID on
// serverID is visible: the caller manages the definition, or holds the
// workload right on serverID.
func (r *imageProblemRights) definition(ctx context.Context, containerID, serverID string) (bool, error) {
	if r.defs == nil {
		defs, err := r.s.imageManagedDefinitions(ctx, r.principal)
		if err != nil {
			return false, err
		}
		r.defs = map[string]bool{}
		for _, c := range defs {
			r.defs[c.ID] = true
		}
	}
	if r.defs[containerID] {
		return true, nil
	}
	return r.workloadRight(ctx, serverID)
}

// --- the list -------------------------------------------------------------------

// imageProblemList collects the problems one caller sees. states are the
// states of every version on the workload servers (imageServerStatesFor),
// desire the references the gateway wants on them, inputs the plan inputs
// of the predicted refusals.
type imageProblemList struct {
	s        *Service
	rights   *imageProblemRights
	now      time.Time
	servers  []routing.AIServer
	names    map[string]string
	versions map[string][]*workloadImageVersion
	states   map[imageServerKey]WorkloadImageServerState
	desire   *imageDesire
	inputs   map[[2]string]imagePlanInput
	out      []imageProblem
	// defs are the definitions by id, read once (definitions).
	defs map[string]routing.WorkloadContainer
}

// definitions are every definition by id, read once per list.
func (l *imageProblemList) definitions(ctx context.Context) (map[string]routing.WorkloadContainer, error) {
	if l.defs != nil {
		return l.defs, nil
	}
	list, err := l.s.routes.WorkloadContainers(ctx)
	if err != nil {
		return nil, err
	}
	l.defs = make(map[string]routing.WorkloadContainer, len(list))
	for _, c := range list {
		l.defs[c.ID] = c
	}
	return l.defs, nil
}

// add adds p, filling its server name, severity, remedy and key; a problem
// whose key is listed already is not added twice.
func (l *imageProblemList) add(p imageProblem, subject, id string) {
	key := imageProblemKey(p.Kind, p.ServerID, subject, p.Code, id)
	if slices.ContainsFunc(l.out, func(o imageProblem) bool { return o.Key == key }) {
		return
	}
	p.ServerName = l.names[p.ServerID]
	if p.Severity == "" {
		p.Severity = ProblemSeverityProblem
	}
	if p.Remedy == "" {
		p.Remedy = imageProblemRemedy(p.Kind, p.Code)
	}
	if p.Actions == nil {
		p.Actions = []string{}
	}
	p.Key = key
	l.out = append(l.out, p)
}

// visibleImageProblems is every open problem principal sees, dismissed ones
// included, sorted: problems before info rows, then by kind
// (problemKindOrder), server name, image, version and key.
func (s *Service) visibleImageProblems(ctx context.Context, principal auth.Token) ([]imageProblem, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	workload := slices.DeleteFunc(slices.Clone(servers), func(srv routing.AIServer) bool { return !srv.HasRole(routing.ServerRoleWorkload) })
	states, err := s.imageServerStatesFor(ctx, workload)
	if err != nil {
		return nil, err
	}
	desire := s.newImageDesire()
	desire.versions, desire.read = versions, true
	l := &imageProblemList{
		s: s, rights: s.newImageProblemRights(principal), now: s.clock().UTC(), servers: servers,
		names: map[string]string{}, versions: versions, states: states, desire: desire, inputs: map[[2]string]imagePlanInput{},
	}
	for _, srv := range servers {
		l.names[srv.ID] = srv.Name
	}
	for _, step := range []func(context.Context) error{l.addImportProblems, l.addCopyProblems, l.addSwitchProblems, l.addDefinitionProblems} {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(l.out, func(a, b imageProblem) int {
		return cmp.Or(
			cmp.Compare(severityRank(a.Severity), severityRank(b.Severity)),
			cmp.Compare(slices.Index(problemKindOrder, a.Kind), slices.Index(problemKindOrder, b.Kind)),
			strings.Compare(a.ServerName, b.ServerName), strings.Compare(a.Image, b.Image),
			strings.Compare(a.Version, b.Version), strings.Compare(a.Key, b.Key),
		)
	})
	return l.out, nil
}

// severityRank orders problems before info rows.
func severityRank(severity string) int {
	if severity == ProblemSeverityInfo {
		return 1
	}
	return 0
}

// openImageProblems is visibleImageProblems without the dismissed ones.
func (s *Service) openImageProblems(ctx context.Context, principal auth.Token) ([]WorkloadImageProblemDTO, error) {
	list, err := s.visibleImageProblems(ctx, principal)
	if err != nil {
		return nil, err
	}
	dismissed, err := s.routes.WorkloadImageProblemDismissals(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WorkloadImageProblemDTO, 0, len(list))
	for _, p := range list {
		if _, gone := dismissed[p.Key]; !gone {
			out = append(out, p.WorkloadImageProblemDTO)
		}
	}
	return out, nil
}

// WorkloadImageProblems lists the open problems of the workload images the
// caller sees (spec §5.10), not dismissed:
//   - build_error: an entry of the build manifest with an error, and a build
//     manifest the gateway could not read (reference_build_invalid, the last
//     good build's rows staying), keyed by the manifest's mtime or content
//     so a dismissal holds until it changes; dismiss;
//   - import_failed: an image of the build whose newest upload onto an
//     image storage server failed (the persisted job history), or that the
//     gateway could not start an upload of since (importFailureLocked), with
//     that code and, while it backs off, the next attempt's time; retry
//     imports now onto that server (requestReferenceImageImport);
//   - no_image_storage: the problem that stops every import, no action;
//   - copy_failed, stalled, drift_exhausted: the state of a version on a
//     workload server (imageServerStatesFor) failed with a copy or import
//     code, stalled (running without progress, or a stall retry that
//     stalled) or failed with image.drift_retries_exhausted, while the
//     version is catalogued and the gateway still wants it there
//     (addCopyProblems); retry, and dismiss but on drift_exhausted;
//   - auto_rollback: a definition's newest auto switch, rolled back with the
//     failing state as its code; dismiss;
//   - waiting_idle: a switch waiting for idle for more than 24 hours;
//     switch_now;
//   - switch_blocked: a queued switch whose target cannot reach its server:
//     its copy failed there (the failure's code), or it could not be queued
//     and nothing of it is on the server (the refusal kept on the switch);
//     dismiss;
//   - predicted_refusal: the verdict the pre-copy meets (planAutoImageCopy)
//     refusing the latest version on a server whose definitions run an
//     older one, and the verdict the self-heal meets refusing the copy of a
//     wanted version the server misses (addMissingRefusals); dismiss;
//   - old_version (info): a definition with auto-update off on a version
//     older than the latest, with that latest version; switch (for whoever
//     may switch the definition's image) and dismiss.
//
// A server's problem is visible with the workload right on the server or
// the storage catalog read right on the storage server its copy came from; a
// switch's or definition's problem also to whoever manages the definition
// (imageManagedDefinitions). The build and import problems need the read
// right on an image storage server, no_image_storage the read right on any
// storage server (WorkloadImageImports). A row offers only the actions the
// caller may run: retry of an import needs the manage right on its storage
// server, retry of a copy the workload right on its server, switch_now and
// switch the right to switch the definition's image
// (authorizeImageDefinitionIn); dismiss is for whoever sees the row. A
// switch or definition row carries the definition's name.
func (s *Service) WorkloadImageProblems(ctx context.Context, principal auth.Token) ([]WorkloadImageProblemDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return nil, err
	}
	return s.openImageProblems(ctx, principal)
}

// addImportProblems adds the build and import problems
// (WorkloadImageProblems).
func (l *imageProblemList) addImportProblems(ctx context.Context) error {
	imageServers, problem, err := l.s.imageStorageServers(ctx)
	if err != nil {
		return err
	}
	if problem != "" {
		return l.addNoImageStorage(ctx, problem)
	}
	view, err := l.readableImportServers(ctx, imageServers)
	if err != nil || len(view.readable) == 0 {
		return err
	}
	if view.retry, err = l.importRetryRights(ctx, view.readable); err != nil {
		return err
	}
	rt := &l.s.refImports
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.manifestError != "" {
		l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
			Kind: ProblemKindBuildError, Code: rt.manifestError, Since: rt.manifestErrorAt, Actions: []string{ProblemActionDismiss},
		}}, "", rt.manifestErrorStamp)
	}
	if rt.manifest == nil {
		return nil
	}
	l.addManifestImageProblemsLocked(rt, view)
	return nil
}

// importServersView is the image storage servers the caller may read with
// what the import problems read of them: their packages and reference
// uploads by server id, and whether the caller may retry an import there.
type importServersView struct {
	readable []routing.AIServer
	pkgs     map[string][]routing.StoragePackage
	uploads  map[string][]routing.StorageJob
	retry    map[string]bool
}

// readableImportServers reads the packages and reference uploads of the
// image storage servers the caller may read the storage catalog of.
func (l *imageProblemList) readableImportServers(ctx context.Context, imageServers []routing.AIServer) (importServersView, error) {
	view := importServersView{
		pkgs:    map[string][]routing.StoragePackage{},
		uploads: map[string][]routing.StorageJob{},
	}
	for _, srv := range imageServers {
		ok, err := l.rights.storageRead(ctx, srv.ID)
		if err != nil {
			return view, err
		}
		if !ok {
			continue
		}
		if view.pkgs[srv.ID], err = l.s.routes.StoragePackagesByServer(ctx, srv.ID); err != nil {
			return view, err
		}
		if view.uploads[srv.ID], err = l.s.referenceUploads(ctx, srv.ID); err != nil {
			return view, err
		}
		view.readable = append(view.readable, srv)
	}
	return view, nil
}

// importRetryRights reports, by server id, whether the caller manages the
// storage of each of the servers (and so may retry an import there).
func (l *imageProblemList) importRetryRights(ctx context.Context, servers []routing.AIServer) (map[string]bool, error) {
	retry := map[string]bool{}
	for _, srv := range servers {
		rights, err := l.rights.storageRights(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		retry[srv.ID] = rights.manage
	}
	return retry, nil
}

// addManifestImageProblemsLocked adds the build error of each manifest entry
// that is unusable and the import_failed problem of each of the others on
// each readable server. Call with rt.mu held and the manifest set.
func (l *imageProblemList) addManifestImageProblemsLocked(rt *referenceImportRuntime, view importServersView) {
	m := rt.manifest
	var builtAt time.Time
	if at, err := time.Parse(time.RFC3339, m.BuiltAt); err == nil {
		builtAt = at.UTC()
	}
	for _, img := range m.Images {
		if code := referenceEntryCode(img); code != "" {
			l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
				Kind: ProblemKindBuildError, Code: code, Image: img.Name, Since: builtAt, Actions: []string{ProblemActionDismiss},
			}}, img.Name, m.BuiltAt)
			continue
		}
		version := referenceVersion(img.VersionLabel, img.IndexDigest)
		for _, srv := range view.readable {
			p, ok := rt.importFailureLocked(img, version, srv.ID, view.pkgs[srv.ID], view.uploads[srv.ID], l.now)
			if !ok {
				continue
			}
			if view.retry[srv.ID] {
				p.Actions = []string{ProblemActionRetry}
			}
			l.add(p, img.IndexDigest, p.JobID)
		}
	}
}

// referenceUploads are the reference uploads (imageRolloutPrincipal, with a
// reference in their snapshot) from serverID, newest first.
func (s *Service) referenceUploads(ctx context.Context, serverID string) ([]routing.StorageJob, error) {
	jobs, err := s.routes.StorageJobsBySource(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(j routing.StorageJob) bool {
		if j.Kind != routing.StorageJobUpload || j.InitiatedBy != imageRolloutPrincipal.UserID {
			return true
		}
		snap, ok := parseStorageSnapshot(j)
		return !ok || snap.Reference == nil || snap.Reference.IndexDigest == ""
	}), nil
}

// importFailureLocked is the import_failed problem of img (catalog
// version) on serverID, whose packages are pkgs and reference uploads
// uploads (newest first), at now; ok is false when its import did not fail.
// It failed when no package of it is ready or being written there and
//   - the newest upload of its name and index digest failed or was
//     cancelled (and was no duplicate of a ready image), with the job's
//     code, or the code the gateway noted for it (a stream that failed): the
//     persisted history, so a restart, or the automatic import being off,
//     keeps the problem;
//   - or, after that upload, the gateway could not start one (the refusal
//     it backs off on, kept in memory only).
//
// RetryAt is when the backoff lets the next automatic attempt run. Call
// with mu held.
func (rt *referenceImportRuntime) importFailureLocked(img ReferenceImage, version, serverID string, pkgs []routing.StoragePackage, uploads []routing.StorageJob, now time.Time) (imageProblem, bool) {
	if referencePackageState(pkgs, img.Name, img.IndexDigest, version) != "" {
		return imageProblem{}, false
	}
	newest := newestReferenceUpload(uploads, img)
	st, known := rt.states[referenceImportKey{name: img.Name, digest: img.IndexDigest, serverID: serverID}]
	p := imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: ProblemKindImportFailed, ServerID: serverID, Image: img.Name, Version: version,
	}, digest: img.IndexDigest}
	switch {
	case known && st.failures > 0 && st.code != "" && st.jobID == "" && (newest == nil || st.failedAt.After(newest.CreatedAt)):
		p.Code, p.Since = st.code, st.failedAt
	case newest == nil || newest.ErrorCode == StorageErrImageDuplicate ||
		(newest.State != routing.StorageJobFailed && newest.State != routing.StorageJobCancelled):
		return imageProblem{}, false
	default:
		p.Code, p.JobID, p.Since = uploadFailureCode(*newest), newest.ID, newest.CreatedAt
		if newest.FinishedAt != nil {
			p.Since = *newest.FinishedAt
		}
		if known && st.jobID == newest.ID && st.code != "" {
			p.Code = st.code
		}
	}
	if known && now.Before(st.retryAt) {
		retryAt := st.retryAt
		p.RetryAt = &retryAt
	}
	return p, true
}

// newestReferenceUpload is the newest of uploads (newest first) that
// imports img, nil when there is none.
func newestReferenceUpload(uploads []routing.StorageJob, img ReferenceImage) *routing.StorageJob {
	for i, j := range uploads {
		if snap, _ := parseStorageSnapshot(j); snap.Name == img.Name && snap.Reference.IndexDigest == img.IndexDigest {
			return &uploads[i]
		}
	}
	return nil
}

// uploadFailureCode is the code of a failed or cancelled upload: its error
// code, else job.failed or job.cancelled.
func uploadFailureCode(j routing.StorageJob) string {
	switch {
	case j.ErrorCode != "":
		return j.ErrorCode
	case j.State == routing.StorageJobCancelled:
		return StorageErrJobCancelled
	}
	return storageErrJobFailed
}

// addNoImageStorage adds the problem that stops every import, for a caller
// who may read a storage server.
func (l *imageProblemList) addNoImageStorage(ctx context.Context, problem string) error {
	reads, _, err := l.s.storageServerRights(ctx, l.rights.principal)
	if err != nil || !reads {
		return err
	}
	p := imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{Kind: ProblemKindNoImageStorage, Code: problem}}
	if problem == ImageReasonNoStorageServer {
		n := 0
		for _, srv := range l.servers {
			if srv.HasRole(routing.ServerRoleStorage) {
				n++
			}
		}
		p.Remedy = noImageStorageRemedy(n)
	}
	l.add(p, "", "")
	return nil
}

// copyProblemKind is the kind and code of a version's state on a workload
// server, "" when the state is no problem.
func copyProblemKind(st WorkloadImageServerState) (kind, code string) {
	switch {
	case st.State == WorkloadImageStateStalled:
		return ProblemKindStalled, CodeImageCopyStalled
	case st.State != WorkloadImageStateFailed:
		return "", ""
	case st.Code == CodeImageDriftExhausted:
		return ProblemKindDriftExhausted, st.Code
	case st.Code == CodeImageCopyStalled:
		return ProblemKindStalled, st.Code
	case st.Code == "":
		return ProblemKindCopyFailed, CopyResultFailed
	}
	return ProblemKindCopyFailed, st.Code
}

// addCopyProblems adds the copy, stall and drift problems of every workload
// server (WorkloadImageProblems). A problem is kept only while its version
// is catalogued and the gateway still wants it on the server (imageDesire:
// a definition pins it, or it is held: the pre-copy target of a pinned
// version, an open switch's target, a rollback, the newest delivery, a copy
// on its way); a version no longer wanted, or deleted, is no problem.
func (l *imageProblemList) addCopyProblems(ctx context.Context) error {
	for key, st := range l.states {
		p, ok, err := l.copyProblem(ctx, key, st)
		if err != nil {
			return err
		}
		if ok {
			l.add(p, key.IndexDigest, st.JobID)
		}
	}
	return l.addMissingRefusals(ctx)
}

// copyProblem is the problem of the version state st on a workload server
// (addCopyProblems); ok is false when the state is no problem, its version
// is no longer catalogued or wanted there, or the caller does not see it.
func (l *imageProblemList) copyProblem(ctx context.Context, key imageServerKey, st WorkloadImageServerState) (imageProblem, bool, error) {
	kind, code := copyProblemKind(st)
	if kind == "" {
		return imageProblem{}, false, nil
	}
	name, version, catalogued := l.catalogVersion(key.IndexDigest)
	if !catalogued {
		return imageProblem{}, false, nil
	}
	wanted, err := l.desire.set(ctx, key.ServerID)
	if err != nil || !wanted[routing.ImageReference(name, key.IndexDigest)] {
		return imageProblem{}, false, err
	}
	if ok, err := l.rights.server(ctx, key.ServerID, st.SourceServerID); err != nil || !ok {
		return imageProblem{}, false, err
	}
	var actions []string
	if ok, err := l.rights.workloadRight(ctx, key.ServerID); err != nil {
		return imageProblem{}, false, err
	} else if ok {
		actions = append(actions, ProblemActionRetry)
	}
	if kind != ProblemKindDriftExhausted {
		actions = append(actions, ProblemActionDismiss)
	}
	return imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: kind, Code: code, ServerID: key.ServerID, Image: name, Version: version, JobID: st.JobID,
		Since: st.Since, Actions: actions,
	}, digest: key.IndexDigest}, true, nil
}

// addMissingRefusals adds a predicted_refusal row for each version a
// workload server misses (its state missing, or no state while the agent
// reports it missing) whose self-heal copy meets a refusal
// (planAutoImageCopy, the self-heal's own verdict): such a version never
// reaches drift_exhausted, since a refused copy is never created, so without
// the row the problem would show only in a log. Only a catalogued version
// the gateway wants on the server counts, for a caller with the workload
// right on the server; dismiss.
func (l *imageProblemList) addMissingRefusals(ctx context.Context) error {
	for _, srv := range l.servers {
		if !srv.HasRole(routing.ServerRoleWorkload) {
			continue
		}
		if ok, err := l.rights.workloadRight(ctx, srv.ID); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		if err := l.addServerMissingRefusals(ctx, srv.ID); err != nil {
			return err
		}
	}
	return nil
}

// addServerMissingRefusals is addMissingRefusals for the workload server
// serverID, on which the caller has the workload right.
func (l *imageProblemList) addServerMissingRefusals(ctx context.Context, serverID string) error {
	wanted, err := l.desire.set(ctx, serverID)
	if err != nil {
		return err
	}
	view := l.s.imageServerViewOf(serverID)
	for _, ref := range slices.Sorted(maps.Keys(wanted)) {
		if !wanted[ref] {
			continue
		}
		if err := l.addMissingRefusal(ctx, serverID, ref, view); err != nil {
			return err
		}
	}
	return nil
}

// addMissingRefusal adds the predicted_refusal problem of the wanted
// reference ref when serverID misses it (view: the server's sample) and its
// self-heal copy meets a refusal.
func (l *imageProblemList) addMissingRefusal(ctx context.Context, serverID, ref string, view imageServerView) error {
	name, digest, ok := routing.ParseImageReference(ref)
	if !ok {
		return nil
	}
	st, known := l.states[imageServerKey{IndexDigest: digest, ServerID: serverID}]
	if (known && st.State != WorkloadImageStateMissing) || (!known && view.entries[digest].State != imageEntryMissing) {
		return nil
	}
	_, version, catalogued := l.catalogVersion(digest)
	if !catalogued {
		return nil
	}
	t := imageCopyTarget{name: name, version: version, digest: digest, serverID: serverID}
	_, plan, err := l.s.planAutoImageCopy(ctx, t, st, l.inputs)
	if err != nil {
		return err
	}
	if slices.Contains(predictedRefusalSkipped, plan.code) {
		return nil
	}
	l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: ProblemKindPredictedRefusal, Code: plan.code, ServerID: serverID, Image: name, Version: version,
		Remedy: plan.remedy, Since: st.Since, Actions: []string{ProblemActionDismiss},
	}, digest: digest}, digest, "")
	return nil
}

// catalogVersion is the image name and catalog version of the index
// digest; catalogued is false for a version the catalog no longer has.
func (l *imageProblemList) catalogVersion(digest string) (name, version string, catalogued bool) {
	for _, n := range slices.Sorted(maps.Keys(l.versions)) {
		if r := imageVersionRank(l.versions[n], digest); r >= 0 {
			return n, l.versions[n][r].head.Version, true
		}
	}
	return "", "", false
}

// addSwitchProblems adds the switches waiting for idle too long and the
// rolled-back auto switches (WorkloadImageProblems).
func (l *imageProblemList) addSwitchProblems(ctx context.Context) error {
	open, err := l.s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	for _, sw := range open {
		if err := l.addOpenSwitchProblem(ctx, sw); err != nil {
			return err
		}
	}
	defs, err := l.definitions(ctx)
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(defs)) {
		if err := l.addAutoRollbackProblem(ctx, defs[id]); err != nil {
			return err
		}
	}
	return nil
}

// addOpenSwitchProblem adds the switch_blocked problem of the open switch
// sw, else its waiting_idle problem when it waits for idle too long.
func (l *imageProblemList) addOpenSwitchProblem(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	if code := blockedSwitchCode(sw, l.states); code != "" {
		return l.addSwitchProblem(ctx, sw, ProblemKindSwitchBlocked, code, []string{ProblemActionDismiss})
	}
	if sw.State != routing.WorkloadImageSwitchWaitingIdle || l.now.Sub(sw.UpdatedAt) <= imageSwitchWaitWarnAfter {
		return nil
	}
	var actions []string
	if ok, err := l.rights.switchRight(ctx, sw.ContainerID); err != nil {
		return err
	} else if ok {
		actions = []string{ProblemActionSwitchNow}
	}
	return l.addSwitchProblem(ctx, sw, ProblemKindWaitingIdle, CodeImageSwitchWaitingIdle, actions)
}

// addAutoRollbackProblem adds the auto_rollback problem of the definition c
// when its newest auto switch was rolled back with a code.
func (l *imageProblemList) addAutoRollbackProblem(ctx context.Context, c routing.WorkloadContainer) error {
	if _, _, catalog := routing.ParseImageReference(c.Image); !catalog {
		return nil
	}
	switches, err := l.s.routes.WorkloadImageSwitchesByContainer(ctx, c.ID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(switches, func(sw routing.WorkloadImageSwitch) bool { return sw.Mode == routing.WorkloadImageSwitchAuto })
	if i < 0 {
		return nil
	}
	if sw := switches[i]; sw.State == routing.WorkloadImageSwitchRolledBack && sw.ErrorCode != "" {
		return l.addSwitchProblem(ctx, sw, ProblemKindAutoRollback, sw.ErrorCode, []string{ProblemActionDismiss})
	}
	return nil
}

// blockedSwitchCode is the code of a queued switch sw whose catalog target
// cannot reach its server, as states show it: the code of its failed state
// there (CopyResultFailed when it has none), or, while the server has no
// state of it, the refusal its copy met (the switch's error code). "" when
// the switch is not blocked: its copy is on its way, done, or was queued.
func blockedSwitchCode(sw routing.WorkloadImageSwitch, states map[imageServerKey]WorkloadImageServerState) string {
	_, digest, ok := routing.ParseImageReference(sw.ToImage)
	if !ok || sw.State != routing.WorkloadImageSwitchQueued {
		return ""
	}
	st, known := states[imageServerKey{IndexDigest: digest, ServerID: sw.ServerID}]
	switch {
	case !known:
		return sw.ErrorCode
	case st.State != WorkloadImageStateFailed:
		return ""
	case st.Code != "":
		return st.Code
	}
	return CopyResultFailed
}

// addSwitchProblem adds the problem of kind with code and actions of the
// switch sw, when the caller sees its definition.
func (l *imageProblemList) addSwitchProblem(ctx context.Context, sw routing.WorkloadImageSwitch, kind, code string, actions []string) error {
	if ok, err := l.rights.definition(ctx, sw.ContainerID, sw.ServerID); err != nil || !ok {
		return err
	}
	defs, err := l.definitions(ctx)
	if err != nil {
		return err
	}
	_, digest, _ := routing.ParseImageReference(sw.ToImage)
	l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: kind, Code: code, ServerID: sw.ServerID, Image: sw.ImageName, Version: imageVersionLabel(l.versions, sw.ToImage),
		DefinitionID: sw.ContainerID, DefinitionName: defs[sw.ContainerID].Name, SwitchID: sw.ID, Since: sw.UpdatedAt, Actions: actions,
	}, digest: digest}, digest, sw.ID)
	return nil
}

// predictedRefusalSkipped are the verdicts that are no refusal to list: the
// copy would be queued, or the version is there or on its way.
var predictedRefusalSkipped = []string{"", CopyReasonAlreadyPresent, CopyReasonAlreadyRunning}

// addDefinitionProblems adds the predicted refusals of the pre-copy
// targets and the info rows of definitions on an older version
// (WorkloadImageProblems). A predicted refusal is the verdict the pre-copy
// itself meets (planAutoImageCopy): a version ready on the server, or on its
// way, is none, whatever else the server's state.
func (l *imageProblemList) addDefinitionProblems(ctx context.Context) error {
	targets, err := l.s.preCopyTargets(ctx)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if err := l.addPreCopyRefusal(ctx, t); err != nil {
			return err
		}
	}
	defs, err := l.definitions(ctx)
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(defs)) {
		if err := l.addOldVersionProblem(ctx, defs[id]); err != nil {
			return err
		}
	}
	return nil
}

// addPreCopyRefusal adds the predicted_refusal problem of the pre-copy
// target t, when the caller has the workload right on its server and the
// pre-copy would be refused.
func (l *imageProblemList) addPreCopyRefusal(ctx context.Context, t imageCopyTarget) error {
	if ok, err := l.rights.workloadRight(ctx, t.serverID); err != nil || !ok {
		return err
	}
	_, plan, err := l.s.planAutoImageCopy(ctx, t, l.states[imageServerKey{IndexDigest: t.digest, ServerID: t.serverID}], l.inputs)
	if err != nil {
		return err
	}
	if slices.Contains(predictedRefusalSkipped, plan.code) {
		return nil
	}
	l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: ProblemKindPredictedRefusal, Code: plan.code, ServerID: t.serverID, Image: t.name, Version: t.version,
		Remedy: plan.remedy, Since: l.latestSince(t.name), Actions: []string{ProblemActionDismiss},
	}, digest: t.digest}, t.digest, "")
	return nil
}

// addOldVersionProblem adds the old_version info row of the definition c,
// when it has auto-update off on a version older than the latest and the
// caller sees it.
func (l *imageProblemList) addOldVersionProblem(ctx context.Context, c routing.WorkloadContainer) error {
	if c.ImageAutoUpdate {
		return nil
	}
	name, digest, ok := routing.ParseImageReference(c.Image)
	if !ok {
		return nil
	}
	latest, newer := newerLatestImage(l.versions[name], digest)
	if !newer {
		return nil
	}
	if ok, err := l.rights.definition(ctx, c.ID, c.ServerID); err != nil || !ok {
		return err
	}
	actions := []string{ProblemActionDismiss}
	if ok, err := l.rights.switchRight(ctx, c.ID); err != nil {
		return err
	} else if ok {
		actions = []string{ProblemActionSwitch, ProblemActionDismiss}
	}
	l.add(imageProblem{WorkloadImageProblemDTO: WorkloadImageProblemDTO{
		Kind: ProblemKindOldVersion, Severity: ProblemSeverityInfo, Code: CodeImageNewerVersionAvailable, ServerID: c.ServerID,
		Image: name, Version: imageVersionLabel(l.versions, c.Image), DefinitionID: c.ID, DefinitionName: c.Name,
		LatestVersion: imageVersionLabel(l.versions, routing.ImageReference(name, latest)), Since: l.latestSince(name),
		Actions: actions,
	}, digest: latest}, latest, c.ID)
	return nil
}

// latestSince is when the latest version of the image name was first
// catalogued (zero when none is ready).
func (l *imageProblemList) latestSince(name string) time.Time {
	if v := latestImageVersion(l.versions[name]); v != nil {
		return v.createdAt()
	}
	return time.Time{}
}

// --- actions --------------------------------------------------------------------

// workloadImageProblem is the problem key among those principal sees
// (dismissed ones included), when it offers action.
func (s *Service) workloadImageProblem(ctx context.Context, principal auth.Token, key, action string) (imageProblem, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return imageProblem{}, err
	}
	list, err := s.visibleImageProblems(ctx, principal)
	if err != nil {
		return imageProblem{}, err
	}
	i := slices.IndexFunc(list, func(p imageProblem) bool { return p.Key == key })
	if i < 0 {
		return imageProblem{}, ErrWorkloadImageProblemNotFound
	}
	if !slices.Contains(list[i].Actions, action) {
		return imageProblem{}, ErrWorkloadImageProblemNoAction
	}
	return list[i], nil
}

// DismissWorkloadImageProblem dismisses the problem key the caller sees, when
// it offers dismiss; it stays hidden for everyone until it recurs under a
// new key. Dismissing again is harmless. An unknown or invisible key is
// ErrWorkloadImageProblemNotFound, a kind without dismiss
// ErrWorkloadImageProblemNoAction.
func (s *Service) DismissWorkloadImageProblem(ctx context.Context, principal auth.Token, key string) error {
	p, err := s.workloadImageProblem(ctx, principal, key, ProblemActionDismiss)
	if err != nil {
		return err
	}
	if err := s.routes.DismissWorkloadImageProblem(ctx, key, principal.UserID, s.clock().UTC()); err != nil {
		return err
	}
	logImageStep(ctx, slog.LevelInfo, "problem dismissed", imageLogFields{
		Actor: principal.UserID,
		Image: p.Image, Version: p.Version, Server: p.ServerID, Job: p.JobID, Switch: p.SwitchID, State: p.Kind, Code: p.Code,
	})
	return nil
}

// RetryWorkloadImageProblem retries the problem key the caller sees, when
// it offers retry (workloadImageProblem: the caller may run it):
//   - import_failed imports the build now onto the row's image storage
//     server, with the manage right on it (requestReferenceImageImport);
//   - copy_failed and stalled queue a copy of the version onto the server
//     for the caller (planCallerImageCopy: the workload right on the server
//     and a readable source). A stalled copy still running is ended, as the
//     stall detection ends it, only once the new copy's verdict admits it;
//   - drift_exhausted queues a self-heal copy at once as the image-rollout
//     system, once its verdict (planAutoImageCopy) admits it, and only then
//     resets the self-heal bound of the version on the server: the reset
//     point is persisted (driftResetKey), and the earlier self-heal copies no
//     longer count.
//
// A copy whose verdict refuses it is ErrWorkloadImageProblemRetryRefused with
// the refusal code, and nothing changed.
func (s *Service) RetryWorkloadImageProblem(ctx context.Context, principal auth.Token, key string) error {
	p, err := s.workloadImageProblem(ctx, principal, key, ProblemActionRetry)
	if err != nil {
		return err
	}
	switch p.Kind {
	case ProblemKindImportFailed:
		return s.requestReferenceImageImport(ctx, principal, p.ServerID)
	case ProblemKindDriftExhausted:
		return s.retryImageDrift(ctx, principal, p)
	}
	return s.retryImageCopy(ctx, principal, p)
}

// imageRetryRefused is the retry refusal with code.
func imageRetryRefused(code string) error {
	return fmt.Errorf("%w: %s", ErrWorkloadImageProblemRetryRefused, code)
}

// requireRetryServer checks the workload right on p's server for a retry
// (the right may have gone since the list offered it).
func (s *Service) requireRetryServer(ctx context.Context, principal auth.Token, p imageProblem) error {
	_, err := s.authorizeWorkloadServer(ctx, principal, p.ServerID)
	if errors.Is(err, ErrServerNotFound) {
		return imageRetryRefused(copyResultServerNotFound)
	}
	return err
}

// retryImageCopy is the retry of a copy_failed or stalled problem p
// (RetryWorkloadImageProblem).
func (s *Service) retryImageCopy(ctx context.Context, principal auth.Token, p imageProblem) error {
	var running *routing.StorageJob
	if p.Kind == ProblemKindStalled && p.JobID != "" {
		j, err := s.routes.StorageJob(ctx, p.JobID)
		if err != nil {
			return err
		}
		if j.State == routing.StorageJobRunning {
			running = &j
		}
	}
	ignore := ""
	if running != nil {
		ignore = running.ID
	}
	dst, plan, err := s.planCallerImageCopy(ctx, principal, p.Image, p.digest, p.ServerID, ignore)
	if err != nil {
		return err
	}
	if plan.code != "" {
		return imageRetryRefused(plan.code)
	}
	if running != nil {
		if err := s.endStorageJob(ctx, *running, routing.StorageJobCancelled, CodeImageCopyStalled, msgImageCopyStalled); err != nil &&
			!errors.Is(err, routing.ErrStorageJobFinished) {
			return err
		}
		s.imageHealth.mu.Lock()
		delete(s.imageHealth.marks, running.ID)
		s.imageHealth.mu.Unlock()
	}
	job, code, err := s.insertImageCopy(ctx, principal, plan, dst, ImageCopyReasonRollout, "")
	if err != nil {
		return err
	}
	if code != "" {
		return imageRetryRefused(code)
	}
	s.startImageCopies(ctx, []routing.StorageJob{job})
	logImageStep(ctx, slog.LevelInfo, "problem retried", imageLogFields{
		Actor: principal.UserID,
		Image: p.Image, Version: p.Version, Server: p.ServerID, Job: job.ID, Switch: p.SwitchID, State: p.Kind, Code: p.Code,
	})
	return nil
}

// retryImageDrift is the retry of a drift_exhausted problem p
// (RetryWorkloadImageProblem).
func (s *Service) retryImageDrift(ctx context.Context, principal auth.Token, p imageProblem) error {
	if err := s.requireRetryServer(ctx, principal, p); err != nil {
		return err
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: p.ServerID}})
	if err != nil {
		return err
	}
	t := imageCopyTarget{name: p.Image, version: p.Version, digest: p.digest, serverID: p.ServerID}
	dst, plan, err := s.planAutoImageCopy(ctx, t, states[imageServerKey{IndexDigest: p.digest, ServerID: p.ServerID}], map[[2]string]imagePlanInput{})
	if err != nil {
		return err
	}
	if plan.code != "" {
		return imageRetryRefused(plan.code)
	}
	if err := s.routes.DismissWorkloadImageProblem(ctx, driftResetKey(p.ServerID, p.digest), principal.UserID, s.clock().UTC()); err != nil {
		return err
	}
	logImageStep(ctx, slog.LevelInfo, "self-heal bound reset", imageLogFields{
		Actor: principal.UserID,
		Image: p.Image, Version: p.Version, Digest: p.digest, Server: p.ServerID, Code: p.Code,
	})
	job, code, err := s.insertImageCopy(ctx, imageRolloutPrincipal, plan, dst, ImageCopyReasonSelfHeal, "")
	if err != nil {
		return err
	}
	if code != "" {
		return imageRetryRefused(code)
	}
	logImageStep(ctx, slog.LevelInfo, "missing on the server, copying it again", imageLogFields{
		Actor: principal.UserID,
		Image: p.Image, Version: p.Version, Digest: p.digest, Server: p.ServerID, Job: job.ID, State: WorkloadImageStateMissing,
	})
	s.startImageCopies(ctx, []routing.StorageJob{job})
	return nil
}
