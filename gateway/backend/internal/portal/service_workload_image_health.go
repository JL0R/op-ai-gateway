// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync"
	"time"
)

// Bounds of the image monitoring (spec §5.10).
const (
	// imageSelfHealLimit is how many self-heal copies of one version onto
	// one server imageSelfHealWindow admits.
	imageSelfHealLimit  = 3
	imageSelfHealWindow = 24 * time.Hour
	// imageCopyStallAfter is how long a running image copy's progress may
	// stand still before the copy is stalled.
	imageCopyStallAfter = 10 * time.Minute
)

// Codes of the image monitoring.
const (
	// CodeImageCopyStalled ends a stalled image copy: the first as cancelled
	// (and retried once), the retry as failed.
	CodeImageCopyStalled = "image.copy_stalled"
	// CodeImageDriftExhausted is a version missing on a server after
	// imageSelfHealLimit self-heal copies in imageSelfHealWindow.
	CodeImageDriftExhausted = "image.drift_retries_exhausted"
)

// imageDriftGrace is how long after a copy finished the server's samples
// are not yet judged for drift. Until the agent's workload document holds
// the delivered version (pushed at once, else fetched by the agent's 60 s
// workload poll), the agent neither keeps nor reports it, and a version
// whose import has not begun may read missing; a done copy is importing
// meanwhile (imageJobState). The grace covers one missed push plus the
// sample after it.
const imageDriftGrace = 2 * time.Minute

// msgImageCopyStalled is the message of a job ended by the stall detection.
const msgImageCopyStalled = "the image copy made no progress for 10 minutes"

// imageHealthRuntime is the image monitoring's in-memory state. It starts
// empty with the gateway: a copy's stall is measured from its first
// progress seen by this process.
type imageHealthRuntime struct {
	mu sync.Mutex
	// marks is, per running image copy, its progress when it last changed.
	marks map[string]imageProgressMark
	// exhausted is the (version, server) pairs whose exhausted drift
	// retries were logged, so the log line is written once per change.
	exhausted map[imageServerKey]bool
}

// imageProgressMark is a running copy's reported phase and bytes, and since
// when they hold.
type imageProgressMark struct {
	phase string
	bytes int64
	since time.Time
}

// --- desired set ----------------------------------------------------------------

// imageDesire answers which storage-delivered references the gateway wants
// on a workload server: the ones its definitions pin plus its held images
// (heldImagesIn), the set its workload document names. Each server's set,
// and the catalog, are read once, on first use.
type imageDesire struct {
	s        *Service
	versions map[string][]*workloadImageVersion
	read     bool
	refs     map[string]map[string]bool
}

func (s *Service) newImageDesire() *imageDesire {
	return &imageDesire{s: s, refs: map[string]map[string]bool{}}
}

// catalog is every catalogued image version (allImageVersions).
func (d *imageDesire) catalog(ctx context.Context) (map[string][]*workloadImageVersion, error) {
	if !d.read {
		versions, err := d.s.allImageVersions(ctx)
		if err != nil {
			return nil, err
		}
		d.versions, d.read = versions, true
	}
	return d.versions, nil
}

// set is the references the gateway wants on serverID, canonical.
func (d *imageDesire) set(ctx context.Context, serverID string) (map[string]bool, error) {
	if refs, ok := d.refs[serverID]; ok {
		return refs, nil
	}
	defs, err := d.s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	versions, err := d.catalog(ctx)
	if err != nil {
		return nil, err
	}
	pinned := pinnedImageRefs(defs)
	held, err := d.s.heldImagesIn(ctx, serverID, defs, pinned, versions)
	if err != nil {
		return nil, err
	}
	refs := maps.Clone(pinned)
	for _, h := range held {
		refs[h.Image] = true
	}
	d.refs[serverID] = refs
	return refs, nil
}

// --- drift ------------------------------------------------------------------------

// imageSampleJudges reports whether the server's newest sample (sampleAt,
// sampled false before any) may judge what the copy j delivered: it
// arrived more than imageDriftGrace after j finished.
func imageSampleJudges(j routing.StorageJob, sampleAt time.Time, sampled bool) bool {
	return sampled && j.FinishedAt != nil && sampleAt.After(j.FinishedAt.Add(imageDriftGrace))
}

// imageCopyReason is the reason the snapshot of the copy j records ("" when
// it records none or does not parse).
func imageCopyReason(j routing.StorageJob) string {
	snap, ok := parseStorageSnapshot(j)
	if !ok {
		return ""
	}
	return snap.Reason
}

// imageDrifted reports whether the version ref that j, its newest copy onto
// serverID that was not cancelled, sent has drifted away from the server
// (spec §5.10, "desired but not reported"):
//   - j delivered it (done), or j was a self-heal copy that failed other
//     than by a stall (the self-heal tries again, within its bound);
//   - the server's newest sample judges j (imageSampleJudges);
//   - that sample reports ref missing, or it carries an images block
//     (reporting) without an entry for ref. A sample without an images
//     block (an agent older than the feature) judges nothing;
//   - the gateway wants ref there (desire).
//
// An entry the agent reports failed keeps its code and never drifts.
func imageDrifted(ctx context.Context, desire *imageDesire, serverID string, j routing.StorageJob, ref string, entry WorkloadImageEntry, hasEntry, reporting bool, sampleAt time.Time, sampled bool) (bool, error) {
	switch {
	case j.State == routing.StorageJobDone:
	case j.State == routing.StorageJobFailed && j.ErrorCode != CodeImageCopyStalled && imageCopyReason(j) == ImageCopyReasonSelfHeal:
	default:
		return false, nil
	}
	if !imageSampleJudges(j, sampleAt, sampled) {
		return false, nil
	}
	switch {
	case hasEntry && entry.State == imageEntryMissing:
	case !hasEntry && reporting:
	default:
		return false, nil
	}
	refs, err := desire.set(ctx, serverID)
	if err != nil {
		return false, err
	}
	return refs[ref], nil
}

// imageEntryMissing is the agent's state of a reference it keeps but does
// not hold.
const imageEntryMissing = "missing"

// driftedImageState is the state at now of the version digest whose copy j
// drifted: missing, or failed with image.drift_retries_exhausted once jobs
// (the server's copy history) hold imageSelfHealLimit self-heal copies of
// it created in the window.
func driftedImageState(j routing.StorageJob, jobs []routing.StorageJob, digest string, now time.Time) WorkloadImageServerState {
	st := WorkloadImageServerState{
		State: WorkloadImageStateMissing, JobID: j.ID, SourceServerID: j.SourceServerID, BytesTotal: j.BytesTotal, Since: j.CreatedAt,
	}
	if j.FinishedAt != nil {
		st.Since = *j.FinishedAt
	}
	if selfHealAttempts(jobs, digest, now) >= imageSelfHealLimit {
		st.State, st.Code = WorkloadImageStateFailed, CodeImageDriftExhausted
	}
	return st
}

// selfHealAttempts counts the self-heal copies of the version digest among
// jobs created in the imageSelfHealWindow before now, whatever their state.
func selfHealAttempts(jobs []routing.StorageJob, digest string, now time.Time) int {
	from := now.Add(-imageSelfHealWindow)
	n := 0
	for _, j := range jobs {
		if !j.CreatedAt.After(from) || j.CreatedAt.After(now) {
			continue
		}
		if _, d, ok := imageCopyVersion(j); ok && d == digest && imageCopyReason(j) == ImageCopyReasonSelfHeal {
			n++
		}
	}
	return n
}

// driftTarget is one self-heal copy HealWorkloadImageDrift queues, with
// the version's current state on the server.
type driftTarget struct {
	imageCopyTarget
	st WorkloadImageServerState
}

// HealWorkloadImageDrift is one pass of the drift self-heal at now (spec
// §5.10). For each workload server whose agent declares workload_images and
// whose newest sample carries an images block, the wanted references
// (imageDesire) are compared with what it reports:
//   - a version whose state is missing (imageDrifted), or one the agent
//     reports missing that no copy onto the server has sent (never
//     delivered, or only cancelled copies), gets a self-heal copy queued as
//     the image-rollout system, while fewer than imageSelfHealLimit
//     self-heal copies of it were created in the imageSelfHealWindow
//     before now;
//   - beyond that bound its state is failed with
//     image.drift_retries_exhausted, logged once, and nothing is queued;
//   - a version with a copy on its way, ready, or failed (with the agent's
//     code, or a copy's other than a self-heal's, or a stalled retry's) is
//     left alone: a failure is shown, not retried.
//
// A reference the agent leaves out while no copy of it finished is not
// judged: there is no moment its silence could be measured from, and the
// agent reports every reference its document names, as missing once it
// lacks it. The copies are started together (startImageCopies) and no
// image switch lock is taken. Both modules must be on, else the pass does
// nothing. A failing server is logged and left for the next pass; the
// errors are joined.
func (s *Service) HealWorkloadImageDrift(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	desire := s.newImageDesire()
	inputs := map[[2]string]imagePlanInput{}
	var created []routing.StorageJob
	var errs []error
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) || !s.agentHas(srv.ID, AgentFeatureWorkloadImages) {
			continue
		}
		targets, err := s.driftTargets(ctx, srv.ID, desire, now)
		if err != nil {
			slog.Warn("workload image: judging drift failed", "server_id", srv.ID, "err", err)
			errs = append(errs, err)
			continue
		}
		for _, t := range targets {
			job, err := s.autoImageCopy(ctx, t.imageCopyTarget, t.st, inputs, ImageCopyReasonSelfHeal)
			switch {
			case err != nil:
				slog.Warn("workload image: queueing a self-heal copy failed", "image", t.name, "version", t.version,
					"index_digest", t.digest, "server_id", t.serverID, "err", err)
				errs = append(errs, err)
			case job != nil:
				slog.Info("workload image: missing on the server, copying it again", "image", t.name, "version", t.version,
					"index_digest", t.digest, "server_id", t.serverID, "state", WorkloadImageStateMissing, "job_id", job.ID)
				created = append(created, *job)
			}
		}
	}
	s.startImageCopies(ctx, created)
	return errors.Join(errs...)
}

// driftTargets are the self-heal copies serverID needs at now, sorted by
// reference (HealWorkloadImageDrift); it notes the exhausted ones
// (noteDriftExhausted). A server whose newest sample has no images block
// needs none.
func (s *Service) driftTargets(ctx context.Context, serverID string, desire *imageDesire, now time.Time) ([]driftTarget, error) {
	caps := s.workloadCapsOf(serverID)
	if caps == nil || caps.Images == nil {
		return nil, nil
	}
	jobs, err := s.routes.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		return nil, err
	}
	states := map[imageServerKey]WorkloadImageServerState{}
	if err := s.addImageServerStates(ctx, serverID, jobs, now, desire, states); err != nil {
		return nil, err
	}
	refs, err := desire.set(ctx, serverID)
	if err != nil {
		return nil, err
	}
	versions, err := desire.catalog(ctx)
	if err != nil {
		return nil, err
	}
	reported := reportedImageEntries(caps.Images)
	exhausted := map[imageServerKey]string{}
	var out []driftTarget
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		name, digest, ok := routing.ParseImageReference(ref)
		if !ok {
			continue
		}
		key := imageServerKey{IndexDigest: digest, ServerID: serverID}
		st, known := states[key]
		switch {
		case known && st.State == WorkloadImageStateMissing:
		case known && st.Code == CodeImageDriftExhausted:
			exhausted[key] = name
			continue
		case !known && reported[digest].State == imageEntryMissing:
			if selfHealAttempts(jobs, digest, now) >= imageSelfHealLimit {
				exhausted[key] = name
				continue
			}
		default:
			continue
		}
		t := imageCopyTarget{name: name, version: imageVersionLabel(versions, ref), digest: digest, serverID: serverID}
		out = append(out, driftTarget{imageCopyTarget: t, st: st})
	}
	s.noteDriftExhausted(serverID, exhausted)
	return out, nil
}

// noteDriftExhausted logs each of serverID's (version, server) pairs in
// exhausted (by image name) whose drift retries became exhausted since the
// last pass, and forgets the server's pairs no longer exhausted.
func (s *Service) noteDriftExhausted(serverID string, exhausted map[imageServerKey]string) {
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	if s.imageHealth.exhausted == nil {
		s.imageHealth.exhausted = map[imageServerKey]bool{}
	}
	for key := range s.imageHealth.exhausted {
		if _, still := exhausted[key]; key.ServerID == serverID && !still {
			delete(s.imageHealth.exhausted, key)
		}
	}
	for key, name := range exhausted {
		if s.imageHealth.exhausted[key] {
			continue
		}
		s.imageHealth.exhausted[key] = true
		slog.Warn("workload image: still missing after the self-heal copies", "image", name, "index_digest", key.IndexDigest,
			"server_id", serverID, "state", WorkloadImageStateFailed, "code", CodeImageDriftExhausted)
	}
}

// --- stalls -----------------------------------------------------------------------

// stallJudgedPhase reports whether a running copy in phase can stall: the
// transfer and its verification (and a phase not reported yet). A copy the
// agent queues waits for its slot, and its import and VM preparation run
// under the agent's own bounds (15 and 6 minutes), whose timeout codes the
// gateway only shows.
func stallJudgedPhase(phase string) bool {
	switch phase {
	case "queued", transferPhaseImporting, transferPhasePreparing:
		return false
	}
	return true
}

// noteCopyProgress records the running copy jobID's progress (copyPhaseOf)
// at now and reports whether it has stood still for imageCopyStallAfter in
// a phase that can stall. A change of phase or bytes restarts the measure.
func (s *Service) noteCopyProgress(jobID string, now time.Time) bool {
	var st WorkloadImageServerState
	phase := s.copyPhaseOf(jobID, &st)
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	m, ok := s.imageHealth.marks[jobID]
	if !ok || m.phase != phase || m.bytes != st.BytesDone {
		if s.imageHealth.marks == nil {
			s.imageHealth.marks = map[string]imageProgressMark{}
		}
		s.imageHealth.marks[jobID] = imageProgressMark{phase: phase, bytes: st.BytesDone, since: now}
		return false
	}
	return stallJudgedPhase(phase) && now.Sub(m.since) >= imageCopyStallAfter
}

// copyStalled reports whether the running copy jobID, now in phase with
// bytes done, is stalled at now: the stall detection saw the same progress
// imageCopyStallAfter ago and it has not changed since.
func (s *Service) copyStalled(jobID, phase string, bytes int64, now time.Time) bool {
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	m, ok := s.imageHealth.marks[jobID]
	return ok && m.phase == phase && m.bytes == bytes && stallJudgedPhase(phase) && now.Sub(m.since) >= imageCopyStallAfter
}

// forgetCopyProgress drops the progress marks of the copies not in running.
func (s *Service) forgetCopyProgress(running map[string]bool) {
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	for id := range s.imageHealth.marks {
		if !running[id] {
			delete(s.imageHealth.marks, id)
		}
	}
}

// DetectWorkloadImageStalls is one pass of the stall detection at now
// (spec §5.10). Each running image copy onto a workload server has its
// progress read (the live progress, else the phase the portal noted); one
// whose phase and bytes have not changed for imageCopyStallAfter in a phase
// that can stall (stallJudgedPhase) is stalled:
//   - the first stall of a copy ends it as cancelled with
//     image.copy_stalled (the portal's job cancel path, endStorageJob) and
//     queues one retry of the same version for the same reason, as the
//     image-rollout system;
//   - a stall of that retry (the copy of the version onto the server just
//     before it was cancelled with image.copy_stalled) ends it as failed
//     with image.copy_stalled, and nothing retries it.
//
// The progress is measured in memory, from the first pass of this process
// that sees the copy. The retries are started together (startImageCopies)
// and no image switch lock is taken. Both modules must be on, else the pass
// does nothing. A failing copy is logged and left for the next pass; the
// errors are joined.
func (s *Service) DetectWorkloadImageStalls(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	running := map[string]bool{}
	var stalled []routing.StorageJob
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) {
			continue
		}
		jobs, err := s.routes.StorageJobsByTargetKind(ctx, srv.ID, routing.StorageJobCopy, true, 0)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if j.State != routing.StorageJobRunning {
				continue
			}
			if _, _, ok := imageCopyVersion(j); !ok {
				continue
			}
			running[j.ID] = true
			if s.noteCopyProgress(j.ID, now) {
				stalled = append(stalled, j)
			}
		}
	}
	s.forgetCopyProgress(running)
	inputs := map[[2]string]imagePlanInput{}
	var created []routing.StorageJob
	var errs []error
	for _, j := range stalled {
		job, err := s.endStalledCopy(ctx, j, inputs)
		switch {
		case err != nil:
			slog.Warn("workload image: ending a stalled copy failed", "job_id", j.ID, "server_id", j.TargetServerID, "err", err)
			errs = append(errs, err)
		case job != nil:
			created = append(created, *job)
		}
	}
	s.startImageCopies(ctx, created)
	return errors.Join(errs...)
}

// endStalledCopy ends the stalled running copy j (DetectWorkloadImageStalls)
// and, for a first stall, inserts its retry (autoImageCopy), returned for
// the caller to start; nil when it was a retry, the verdict refuses a new
// copy, or j ended meanwhile.
func (s *Service) endStalledCopy(ctx context.Context, j routing.StorageJob, inputs map[[2]string]imagePlanInput) (*routing.StorageJob, error) {
	name, digest, _ := imageCopyVersion(j)
	snap, _ := parseStorageSnapshot(j)
	history, err := s.routes.StorageJobsByTargetKind(ctx, j.TargetServerID, routing.StorageJobCopy, false, 0)
	if err != nil {
		return nil, err
	}
	retry := stallRetry(j, digest, history)
	state := routing.StorageJobCancelled
	if retry {
		state = routing.StorageJobFailed
	}
	err = s.endStorageJob(ctx, j, state, CodeImageCopyStalled, msgImageCopyStalled)
	if errors.Is(err, routing.ErrStorageJobFinished) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slog.Warn("workload image: copy stalled", "image", name, "version", snap.Version, "index_digest", digest,
		"server_id", j.TargetServerID, "job_id", j.ID, "state", state, "code", CodeImageCopyStalled, "retried", !retry)
	s.imageHealth.mu.Lock()
	delete(s.imageHealth.marks, j.ID)
	s.imageHealth.mu.Unlock()
	if retry {
		return nil, nil
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: j.TargetServerID}})
	if err != nil {
		return nil, err
	}
	t := imageCopyTarget{name: name, version: snap.Version, digest: digest, serverID: j.TargetServerID}
	return s.autoImageCopy(ctx, t, states[imageServerKey{IndexDigest: digest, ServerID: j.TargetServerID}], inputs, snap.Reason)
}

// stallRetry reports whether the copy j of the version digest is the retry
// of a stall: the copy of that version onto the same server created just
// before it, in history (newest first), was cancelled with
// image.copy_stalled.
func stallRetry(j routing.StorageJob, digest string, history []routing.StorageJob) bool {
	for _, k := range history {
		if k.ID == j.ID || k.CreatedAt.After(j.CreatedAt) {
			continue
		}
		if _, d, ok := imageCopyVersion(k); !ok || d != digest {
			continue
		}
		return k.State == routing.StorageJobCancelled && k.ErrorCode == CodeImageCopyStalled
	}
	return false
}
