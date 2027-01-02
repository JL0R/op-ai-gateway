// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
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

// selfHealBackoff is how long after the newest self-heal copy of a version
// onto a server ended (or, not ended, was created) the next may be queued:
// after the first attempt, then after each later one. It spreads the
// imageSelfHealLimit attempts, so copies that fail fast do not use up the
// window in minutes.
var selfHealBackoff = [...]time.Duration{10 * time.Minute, time.Hour}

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

// imageProgressMark is a running copy's target server, its reported phase
// and bytes, and since when they hold.
type imageProgressMark struct {
	serverID string
	phase    string
	bytes    int64
	since    time.Time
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
	// resets are the self-heal reset points (driftResetKey), read once.
	resets     map[string]time.Time
	resetsRead bool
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

// healReset is the reset point of the self-heal bound of the version digest
// on serverID: the time an operator retried it after its retries were
// exhausted (RetryWorkloadImageProblem), zero for none. The bound counts only
// the self-heal copies created at or after it. It is persisted with the
// problem dismissals, under driftResetKey, so a restart keeps it.
func (d *imageDesire) healReset(ctx context.Context, serverID, digest string) (time.Time, error) {
	if !d.resetsRead {
		all, err := d.s.routes.WorkloadImageProblemDismissals(ctx)
		if err != nil {
			return time.Time{}, err
		}
		d.resets, d.resetsRead = all, true
	}
	return d.resets[driftResetKey(serverID, digest)], nil
}

// driftResetKeyPrefix prefixes the keys of the self-heal reset points among
// the problem dismissals; no problem kind starts so.
const driftResetKeyPrefix = "drift_reset|"

// driftResetKey is the dismissals key of the self-heal reset point of the
// version digest on serverID.
func driftResetKey(serverID, digest string) string {
	return driftResetKeyPrefix + serverID + "|" + digest
}

// --- drift ------------------------------------------------------------------------

// imageServerView is what a workload server's newest sample says about its
// images: the entries by index digest, whether the sample carries an images
// block at all (reporting; an agent older than the feature sends none), and
// when it arrived (sampled false before any sample of this process).
type imageServerView struct {
	serverID  string
	entries   map[string]WorkloadImageEntry
	reporting bool
	sampleAt  time.Time
	sampled   bool
}

// imageServerViewOf is serverID's imageServerView.
func (s *Service) imageServerViewOf(serverID string) imageServerView {
	v := imageServerView{serverID: serverID}
	v.sampleAt, v.sampled = s.workloadSampleAt(serverID)
	var report *WorkloadImageReport
	if caps := s.workloadCapsOf(serverID); caps != nil {
		report = caps.Images
	}
	v.reporting = report != nil
	v.entries = reportedImageEntries(report)
	return v
}

// judges reports whether the view's sample may judge what the copy j
// delivered: it arrived more than imageDriftGrace after j finished.
func (v imageServerView) judges(j routing.StorageJob) bool {
	return v.sampled && j.FinishedAt != nil && v.sampleAt.After(j.FinishedAt.Add(imageDriftGrace))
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
// v's server that was not cancelled, sent has drifted away from the server
// (spec §5.10, "desired but not reported"):
//   - j delivered it (done), or j failed other than by a stall, whatever
//     its reason: the self-heal owns re-delivery, within its bound;
//   - v's sample judges j (imageServerView.judges);
//   - that sample reports ref missing, or it carries an images block
//     without an entry for ref. A sample without an images block judges
//     nothing;
//   - the gateway wants ref there (desire).
//
// An entry the agent reports failed keeps its code and never drifts, and
// neither does a copy that failed with image.copy_stalled (a stalled
// retry waits for an operator).
func imageDrifted(ctx context.Context, desire *imageDesire, v imageServerView, j routing.StorageJob, ref string) (bool, error) {
	switch {
	case j.State == routing.StorageJobDone:
	case j.State == routing.StorageJobFailed && j.ErrorCode != CodeImageCopyStalled:
	default:
		return false, nil
	}
	if !v.judges(j) {
		return false, nil
	}
	_, digest, _ := routing.ParseImageReference(ref)
	entry, hasEntry := v.entries[digest]
	switch {
	case hasEntry && entry.State == imageEntryMissing:
	case !hasEntry && v.reporting:
	default:
		return false, nil
	}
	refs, err := desire.set(ctx, v.serverID)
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
// it created in the window, at or after reset (the bound's reset point).
func driftedImageState(j routing.StorageJob, jobs []routing.StorageJob, digest string, now, reset time.Time) WorkloadImageServerState {
	st := WorkloadImageServerState{
		State: WorkloadImageStateMissing, JobID: j.ID, SourceServerID: j.SourceServerID, BytesTotal: j.BytesTotal, Since: j.CreatedAt,
	}
	if j.FinishedAt != nil {
		st.Since = *j.FinishedAt
	}
	if selfHealAttempts(jobs, digest, now, reset) >= imageSelfHealLimit {
		st.State, st.Code = WorkloadImageStateFailed, CodeImageDriftExhausted
	}
	return st
}

// addExhaustedUncopied adds to out the failed image.drift_retries_exhausted
// state of each version v's sample reports missing that the gateway wants
// there and that no copy in jobs sent except cancelled ones (seen lists the
// versions another copy sent), once imageSelfHealLimit self-heal copies of
// it were created in the window before now (and at or after the bound's
// reset point, imageDesire.healReset). Its job is the newest of those
// copies. Below the bound such a version has no state: a switch still
// queues its first copy, and the self-heal judges it (driftTargets).
func addExhaustedUncopied(ctx context.Context, desire *imageDesire, v imageServerView, jobs []routing.StorageJob, seen map[string]bool, now time.Time, out map[imageServerKey]WorkloadImageServerState) error {
	for digest, e := range v.entries {
		if seen[digest] || e.State != imageEntryMissing {
			continue
		}
		st, ok, err := exhaustedUncopiedState(ctx, desire, v, jobs, digest, e, now)
		if err != nil {
			return err
		}
		if ok {
			out[imageServerKey{IndexDigest: digest, ServerID: v.serverID}] = st
		}
	}
	return nil
}

// exhaustedUncopiedState is the failed image.drift_retries_exhausted state
// of the version digest the sample v reports missing as e, when the gateway
// wants it on the server and imageSelfHealLimit self-heal copies of it were
// created (see addExhaustedUncopied); ok is false otherwise.
func exhaustedUncopiedState(ctx context.Context, desire *imageDesire, v imageServerView, jobs []routing.StorageJob, digest string, e WorkloadImageEntry, now time.Time) (st WorkloadImageServerState, ok bool, err error) {
	reset, err := desire.healReset(ctx, v.serverID, digest)
	if err != nil {
		return st, false, err
	}
	if selfHealAttempts(jobs, digest, now, reset) < imageSelfHealLimit {
		return st, false, nil
	}
	refs, err := desire.set(ctx, v.serverID)
	if err != nil {
		return st, false, err
	}
	name, _, _ := routing.ParseImageReference(e.Image)
	if !refs[routing.ImageReference(name, digest)] {
		return st, false, nil
	}
	st = WorkloadImageServerState{State: WorkloadImageStateFailed, Code: CodeImageDriftExhausted}
	if i := slices.IndexFunc(jobs, func(j routing.StorageJob) bool { _, d, ok := imageCopyVersion(j); return ok && d == digest }); i >= 0 {
		j := jobs[i]
		st.JobID, st.SourceServerID, st.BytesTotal, st.Since = j.ID, j.SourceServerID, j.BytesTotal, j.CreatedAt
		if j.FinishedAt != nil {
			st.Since = *j.FinishedAt
		}
	}
	return st, true, nil
}

// selfHealAttempts counts the self-heal copies of the version digest among
// jobs created in the imageSelfHealWindow before now and not before reset
// (the bound's reset point, zero for none), whatever their state.
func selfHealAttempts(jobs []routing.StorageJob, digest string, now, reset time.Time) int {
	n, _ := selfHealHistory(jobs, digest, now, reset)
	return n
}

// selfHealHistory is selfHealAttempts and, when there is one, the newest of
// those copies (jobs are newest first).
func selfHealHistory(jobs []routing.StorageJob, digest string, now, reset time.Time) (n int, newest *routing.StorageJob) {
	from := now.Add(-imageSelfHealWindow)
	for i, j := range jobs {
		if !j.CreatedAt.After(from) || j.CreatedAt.After(now) || j.CreatedAt.Before(reset) {
			continue
		}
		if _, d, ok := imageCopyVersion(j); ok && d == digest && imageCopyReason(j) == ImageCopyReasonSelfHeal {
			if n == 0 {
				newest = &jobs[i]
			}
			n++
		}
	}
	return n, newest
}

// selfHealBackingOff reports whether the next self-heal copy of the version
// digest must still wait at now (selfHealBackoff): a self-heal copy of it
// was created in the window, not before reset, and ended (else was created)
// less than the backoff of the attempts so far before now.
func selfHealBackingOff(jobs []routing.StorageJob, digest string, now, reset time.Time) bool {
	n, newest := selfHealHistory(jobs, digest, now, reset)
	if n == 0 {
		return false
	}
	at := newest.CreatedAt
	if newest.FinishedAt != nil {
		at = *newest.FinishedAt
	}
	return now.Before(at.Add(selfHealBackoff[min(n, len(selfHealBackoff))-1]))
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
//   - a version whose state is missing (imageDrifted: a delivered copy, or
//     a failed copy of any reason but a stall, and the agent reports the
//     version missing or leaves it out), or one the agent reports missing
//     that no copy onto the server has sent (never delivered, or only
//     cancelled copies), gets a self-heal copy queued as the image-rollout
//     system, while fewer than imageSelfHealLimit self-heal copies of it
//     were created in the imageSelfHealWindow before now and the backoff
//     since the newest has passed (selfHealBackingOff); copies created
//     before the bound's reset point (an operator's retry,
//     imageDesire.healReset) do not count;
//   - beyond that bound its state is failed with
//     image.drift_retries_exhausted, logged once, and nothing is queued;
//   - a version with a copy on its way, ready, or failed with the agent's
//     code or with image.copy_stalled is left alone: that failure is shown,
//     not retried.
//
// A reference the agent leaves out while no copy of it finished is not
// judged: there is no moment its silence could be measured from, and the
// agent reports every reference its document names, as missing once it
// lacks it. A copy an operator cancelled does not stop the self-heal:
// while the gateway wants the version there and the agent reports it
// missing, a later pass copies it again, within the bound. The copies are
// started together (startImageCopies) and no image switch lock is taken.
// Both modules must be on, else the pass does nothing. A failing server is
// logged and left for the next pass; the errors are joined.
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
	exhausted := map[imageServerKey]string{}
	failedServers := map[string]bool{}
	var created []routing.StorageJob
	var errs []error
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) || !s.agentHas(srv.ID, AgentFeatureWorkloadImages) {
			continue
		}
		targets, err := s.driftTargets(ctx, srv.ID, desire, now, exhausted)
		if err != nil {
			logImageStep(ctx, slog.LevelWarn, "judging drift failed", imageLogFields{
				Actor:  imageActorSystem,
				Server: srv.ID, Code: imageErrCode(err),
			})
			failedServers[srv.ID] = true
			errs = append(errs, err)
			continue
		}
		for _, t := range targets {
			job, code, err := s.autoImageCopy(ctx, t.imageCopyTarget, t.st, inputs, ImageCopyReasonSelfHeal)
			switch {
			case err != nil:
				logImageStep(ctx, slog.LevelWarn, "queueing a self-heal copy failed", imageLogFields{
					Actor: imageActorSystem,
					Image: t.name, Version: t.version, Digest: t.digest, Server: t.serverID, Code: imageErrCode(err),
				})
				errs = append(errs, err)
			case job != nil:
				logImageStep(ctx, slog.LevelInfo, "missing on the server, copying it again", imageLogFields{
					Actor: imageActorSystem,
					Image: t.name, Version: t.version, Digest: t.digest, Server: t.serverID, Job: job.ID, State: WorkloadImageStateMissing,
				})
				created = append(created, *job)
			default:
				logImageStep(ctx, slog.LevelDebug, "missing on the server, not copied", imageLogFields{
					Actor: imageActorSystem,
					Image: t.name, Version: t.version, Digest: t.digest, Server: t.serverID, Code: code,
				})
			}
		}
	}
	s.noteDriftExhausted(ctx, exhausted, failedServers)
	s.startImageCopies(ctx, created)
	return errors.Join(errs...)
}

// driftTargets are the self-heal copies serverID needs at now, sorted by
// reference (HealWorkloadImageDrift); it adds the server's exhausted pairs
// (by image name) to exhausted. A server whose newest sample has no images
// block needs none.
func (s *Service) driftTargets(ctx context.Context, serverID string, desire *imageDesire, now time.Time, exhausted map[imageServerKey]string) ([]driftTarget, error) {
	v := s.imageServerViewOf(serverID)
	if !v.reporting {
		return nil, nil
	}
	jobs, err := s.routes.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		return nil, err
	}
	states := map[imageServerKey]WorkloadImageServerState{}
	if err := s.addImageServerStatesFrom(ctx, v, jobs, now, desire, states); err != nil {
		return nil, err
	}
	refs, versions, err := desire.setAndCatalog(ctx, serverID)
	if err != nil {
		return nil, err
	}
	var out []driftTarget
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		name, digest, ok := routing.ParseImageReference(ref)
		if !ok {
			continue
		}
		key := imageServerKey{IndexDigest: digest, ServerID: serverID}
		st, known := states[key]
		switch driftVerdictOf(st, known, v.entries[digest]) {
		case driftExhausted:
			exhausted[key] = name
			continue
		case driftSettled:
			continue
		}
		backingOff, err := driftBackingOff(ctx, desire, jobs, serverID, digest, now)
		if err != nil {
			return nil, err
		}
		if backingOff {
			continue
		}
		t := imageCopyTarget{name: name, version: imageVersionLabel(versions, ref), digest: digest, serverID: serverID}
		out = append(out, driftTarget{imageCopyTarget: t, st: st})
	}
	return out, nil
}

// setAndCatalog returns the image references the gateway wants on serverID
// and the catalog's versions.
func (d *imageDesire) setAndCatalog(ctx context.Context, serverID string) (map[string]bool, map[string][]*workloadImageVersion, error) {
	refs, err := d.set(ctx, serverID)
	if err != nil {
		return nil, nil, err
	}
	versions, err := d.catalog(ctx)
	if err != nil {
		return nil, nil, err
	}
	return refs, versions, nil
}

// driftBackingOff reports whether the self-heal of the version digest on
// serverID is backing off at now (selfHealBackingOff), given its copies jobs
// and the bound's reset point.
func driftBackingOff(ctx context.Context, desire *imageDesire, jobs []routing.StorageJob, serverID, digest string, now time.Time) (bool, error) {
	reset, err := desire.healReset(ctx, serverID, digest)
	if err != nil {
		return false, err
	}
	return selfHealBackingOff(jobs, digest, now, reset), nil
}

// driftVerdict is what the drift pass finds of one wanted version.
type driftVerdict int

const (
	// driftMissing: the version is missing on the server and may be healed.
	driftMissing driftVerdict = iota
	// driftExhausted: the self-heal's retries for it are exhausted.
	driftExhausted
	// driftSettled: the version needs no self-heal copy.
	driftSettled
)

// driftVerdictOf judges a wanted version from its state st (known): the
// retries are exhausted, the state says missing, or, without a state, the
// sample's entry e reports it missing.
func driftVerdictOf(st WorkloadImageServerState, known bool, e WorkloadImageEntry) driftVerdict {
	switch {
	case known && st.Code == CodeImageDriftExhausted:
		return driftExhausted
	case known && st.State == WorkloadImageStateMissing, !known && e.State == imageEntryMissing:
		return driftMissing
	}
	return driftSettled
}

// noteDriftExhausted logs each (version, server) pair of exhausted (by
// image name) whose drift retries became exhausted since the last pass, and
// forgets the logged pairs no longer exhausted: of servers the pass judged
// and of servers it no longer judges (gone, without the workload role or
// the feature, or without an images block). The pairs of keep, servers
// whose judgement failed, stay as they were.
func (s *Service) noteDriftExhausted(ctx context.Context, exhausted map[imageServerKey]string, keep map[string]bool) {
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	if s.imageHealth.exhausted == nil {
		s.imageHealth.exhausted = map[imageServerKey]bool{}
	}
	for key := range s.imageHealth.exhausted {
		if _, still := exhausted[key]; !still && !keep[key.ServerID] {
			delete(s.imageHealth.exhausted, key)
		}
	}
	for _, key := range slices.SortedFunc(maps.Keys(exhausted), func(a, b imageServerKey) int {
		return cmp.Or(strings.Compare(a.ServerID, b.ServerID), strings.Compare(a.IndexDigest, b.IndexDigest))
	}) {
		if s.imageHealth.exhausted[key] {
			continue
		}
		s.imageHealth.exhausted[key] = true
		logImageStep(ctx, slog.LevelWarn, "still missing after the self-heal copies", imageLogFields{
			Actor: imageActorSystem,
			Image: exhausted[key], Digest: key.IndexDigest, Server: key.ServerID, State: WorkloadImageStateFailed, Code: CodeImageDriftExhausted,
		})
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

// noteCopyProgress records the progress (copyPhaseOf) of j, a running copy,
// at now and reports whether it has stood still for imageCopyStallAfter in
// a phase that can stall. A change of phase or bytes restarts the measure;
// so does a first sight of j in this process, however old j is.
func (s *Service) noteCopyProgress(j routing.StorageJob, now time.Time) bool {
	var st WorkloadImageServerState
	phase := s.copyPhaseOf(j.ID, &st)
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	m, ok := s.imageHealth.marks[j.ID]
	if !ok || m.phase != phase || m.bytes != st.BytesDone {
		if s.imageHealth.marks == nil {
			s.imageHealth.marks = map[string]imageProgressMark{}
		}
		s.imageHealth.marks[j.ID] = imageProgressMark{serverID: j.TargetServerID, phase: phase, bytes: st.BytesDone, since: now}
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

// forgetCopyProgress drops the progress marks of the copies not in
// running, except those onto a server in keep (its copies could not be
// read this pass).
func (s *Service) forgetCopyProgress(running, keep map[string]bool) {
	s.imageHealth.mu.Lock()
	defer s.imageHealth.mu.Unlock()
	for id, m := range s.imageHealth.marks {
		if !running[id] && !keep[m.serverID] {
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
//     image-rollout system, its snapshot naming the stalled copy (RetryOf).
//     A self-heal copy is retried only while the self-heal bound admits
//     another (selfHealAttempts);
//   - a stall of that retry ends it as failed with image.copy_stalled, and
//     nothing retries it automatically: neither the self-heal
//     (imageDrifted) nor the pre-copy (preCopyBlocked).
//
// The progress is measured in memory, from the first pass of this process
// that sees the copy. The retries are started together (startImageCopies)
// and no image switch lock is taken. Both modules must be on, else the pass
// does nothing. A server whose copies cannot be read, or a copy that cannot
// be ended, is logged and left for the next pass (the other servers' stalls
// still end); the errors are joined.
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
	unread := map[string]bool{}
	var stalled []routing.StorageJob
	var errs []error
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) {
			continue
		}
		found, err := s.stalledCopiesOn(ctx, srv.ID, now, running)
		if err != nil {
			unread[srv.ID] = true
			errs = append(errs, err)
			continue
		}
		stalled = append(stalled, found...)
	}
	s.forgetCopyProgress(running, unread)
	inputs := map[[2]string]imagePlanInput{}
	var created []routing.StorageJob
	for _, j := range stalled {
		job, err := s.endStalledCopy(ctx, j, now, inputs)
		switch {
		case err != nil:
			logImageStep(ctx, slog.LevelWarn, "ending a stalled copy failed", imageLogFields{
				Actor: imageActorSystem,
				Job:   j.ID, Server: j.TargetServerID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		case job != nil:
			created = append(created, *job)
		}
	}
	s.startImageCopies(ctx, created)
	return errors.Join(errs...)
}

// selfHealBoundReached reports whether imageSelfHealLimit self-heal copies
// of the version digest were created onto serverID in the window before now.
func (s *Service) selfHealBoundReached(ctx context.Context, serverID, digest string, now time.Time) (bool, error) {
	history, err := s.routes.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobCopy, false, 0)
	if err != nil {
		return false, err
	}
	reset, err := s.newImageDesire().healReset(ctx, serverID, digest)
	if err != nil {
		return false, err
	}
	return selfHealAttempts(history, digest, now, reset) >= imageSelfHealLimit, nil
}

// stalledCopiesOn reads the running image copies onto serverID at now, notes
// their progress (adding them to running) and returns those that stalled. A
// failed read is logged and returned.
func (s *Service) stalledCopiesOn(ctx context.Context, serverID string, now time.Time, running map[string]bool) ([]routing.StorageJob, error) {
	jobs, err := s.routes.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobCopy, true, 0)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "reading copies for the stall detection failed", imageLogFields{
			Actor:  imageActorSystem,
			Server: serverID, Code: imageErrCode(err),
		})
		return nil, err
	}
	var stalled []routing.StorageJob
	for _, j := range jobs {
		if j.State != routing.StorageJobRunning {
			continue
		}
		if _, _, ok := imageCopyVersion(j); !ok {
			continue
		}
		running[j.ID] = true
		if s.noteCopyProgress(j, now) {
			stalled = append(stalled, j)
		}
	}
	return stalled, nil
}

// endStalledCopy ends the stalled running copy j at now
// (DetectWorkloadImageStalls) and, for a first stall, inserts its retry
// (autoImageCopy), returned for the caller to start; nil when j was a
// retry, no retry is admitted, or j ended meanwhile.
func (s *Service) endStalledCopy(ctx context.Context, j routing.StorageJob, now time.Time, inputs map[[2]string]imagePlanInput) (*routing.StorageJob, error) {
	name, digest, _ := imageCopyVersion(j)
	snap, _ := parseStorageSnapshot(j)
	isRetry := snap.RetryOf != ""
	state := routing.StorageJobCancelled
	if isRetry {
		state = routing.StorageJobFailed
	}
	// The retry of a self-heal copy is a self-heal attempt: the stalled copy
	// counts, and the bound decides before the copy ends.
	bounded := false
	if !isRetry && snap.Reason == ImageCopyReasonSelfHeal {
		var err error
		if bounded, err = s.selfHealBoundReached(ctx, j.TargetServerID, digest, now); err != nil {
			return nil, err
		}
	}
	err := s.endStorageJob(ctx, j, state, CodeImageCopyStalled, msgImageCopyStalled)
	if errors.Is(err, routing.ErrStorageJobFinished) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.imageHealth.mu.Lock()
	delete(s.imageHealth.marks, j.ID)
	s.imageHealth.mu.Unlock()
	// logStall logs the stall with what became of it: outcome "retried" with
	// the retry job as Job, "refused" with the refusal code, "exhausted" (the
	// self-heal bound is reached) or "failed" (a retry stalled, or the retry
	// could not be queued). The stalled job is Job on every line but the
	// retried one, whose stalled job the retry's snapshot links.
	logStall := func(outcome, retryJob, refusal string) {
		f := imageLogFields{
			Actor: imageActorSystem, Image: name, Version: snap.Version, Digest: digest, Server: j.TargetServerID,
			Job: j.ID, State: state, Code: CodeImageCopyStalled, Outcome: outcome,
		}
		if retryJob != "" {
			f.Job = retryJob
		}
		if refusal != "" {
			f.Code = refusal
		}
		logImageStep(ctx, slog.LevelWarn, "copy stalled", f)
	}
	switch {
	case isRetry:
		logStall("failed", "", "")
		return nil, nil
	case bounded:
		logStall("exhausted", "", CodeImageDriftExhausted)
		return nil, nil
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: j.TargetServerID}})
	if err != nil {
		logStall("failed", "", "")
		return nil, err
	}
	t := imageCopyTarget{name: name, version: snap.Version, digest: digest, serverID: j.TargetServerID, retryOf: j.ID}
	job, code, err := s.autoImageCopy(ctx, t, states[imageServerKey{IndexDigest: digest, ServerID: j.TargetServerID}], inputs, snap.Reason)
	switch {
	case err != nil:
		logStall("failed", "", "")
	case job != nil:
		logStall("retried", job.ID, "")
	default:
		logStall("refused", "", code)
	}
	return job, err
}
