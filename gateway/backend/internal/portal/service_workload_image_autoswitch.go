// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"time"
)

// Auto-update of definitions (spec §5.8): a definition with
// image_auto_update moves to the latest catalog version once it is ready on
// its server, and only when nothing live is interrupted. An agent definition
// is switched through the agent hub's idle gate (no live session, session
// starts held meanwhile); a generic or MCP definition gets the new image
// with apply "when_idle", and the agent takes it in the container's first
// quiet moment (ConfirmIdleImageSwitches sees it taken). An auto switch
// whose first start fails is rolled back (RollBackFailedImageSwitches), and
// its version counts as failed on that server until a manual switch to it.

// AgentFeatureWorkloadImageApplyWhenIdle is the feature an agent declares
// (since agent 0.43.0) when it honours a container entry's apply "when_idle"
// and reports switch_pending. Only such an agent is sent apply, and only its
// generic and MCP definitions are auto-switched.
const AgentFeatureWorkloadImageApplyWhenIdle = "workload_image_apply_when_idle"

// workloadApplyWhenIdle is the apply value of a document entry whose new
// spec the agent takes only in the container's first quiet moment.
const workloadApplyWhenIdle = "when_idle"

// autoRollbackGrace is how long past its startup timeout an auto-switched
// definition's failing start still rolls the switch back.
const autoRollbackGrace = 5 * time.Minute

// autoRollbackStates are the reported container states that roll an auto
// switch back.
var autoRollbackStates = []string{"start_failed", "crashed", "backoff"}

// autoRollbackInstanceStates are the reported instance states that roll an
// auto switch back. An instance reports no reason, so its backoff (an
// admission wait among others) does not count.
var autoRollbackInstanceStates = []string{"start_failed", "crashed"}

// autoRollbackReasons are the reasons of a reported container state that
// count against the new version (spec §5.8: a start or image reason): the
// image could not be delivered, pulled, loaded, found or prepared, or the
// container did not come up (its startup timeout, an exit, out of memory,
// no port), with autoRollbackStartFailedReasons in start_failed. Any other
// reason is not the image's: an operator's or the idle policy's stop, an
// admission wait, a volume, area or lease problem, Docker or the VM backend
// not usable.
var autoRollbackReasons = []string{
	"image_not_delivered", "image_pull_failed", "image_load_failed", "image_ref_invalid", "image_not_allowed",
	"image_digest_required", "not_found", "rootfs_prepare_failed",
	"start_timeout", "exited", "oom_killed", "no_port",
}

// autoRollbackStartFailedReasons count against the new version only while
// the container is in start_failed: the start call itself failed. On
// Docker a start the daemon refuses (an entrypoint missing from the image,
// an image of another architecture) is docker_error; the VM backend's
// start failure, a guest refusing the image's start config included, is
// start_failed. In any other state the same reasons are the backend's, not
// the image's.
var autoRollbackStartFailedReasons = []string{"docker_error", "start_failed"}

// autoRollbackReason reports whether a reported container state with reason
// counts against the new version.
func autoRollbackReason(state, reason string) bool {
	return slices.Contains(autoRollbackReasons, reason) ||
		(state == "start_failed" && slices.Contains(autoRollbackStartFailedReasons, reason))
}

// autoSwitchStartedStates are the reported states of a container that show
// a start attempt.
var autoSwitchStartedStates = []string{"pulling", "starting", "running", "backoff", "start_failed", "crashed"}

// autoSwitchCopyRetry is how long after an auto switch whose copy could not
// be queued (CopyResultFailed) the definition gets no new auto switch to the
// same version, so a store failing on the job insert does not record one
// failed switch per definition and pass.
const autoSwitchCopyRetry = 10 * time.Minute

// SetAgentIdleSwitchGate sets (or replaces) the agent hub's idle gate: fn
// runs apply, the image switch of the agent definition containerID, only
// while no session is live on it, holding session starts for it meanwhile,
// and reports whether it ran (false: a session is live). A setter for the
// same construction-order reason as SetTransferDocumentChangedHook; nil
// applies every switch at once.
func (s *Service) SetAgentIdleSwitchGate(fn func(containerID string, apply func() error) (bool, error)) {
	s.agentIdleSwitchGate = fn
}

// --- auto-switch --------------------------------------------------------------

// AutoSwitchWorkloadImages is one pass of the auto-update at now. An auto
// switch still queued (its image not written) whose target is no longer the
// latest version of its image is superseded first
// (supersedeOutdatedAutoSwitch), so a version that cannot reach a server
// (a failed copy, a missing platform) does not hold the definition back from
// a newer one. Each definition with image_auto_update on a catalog image
// gets an auto switch when the latest version of its image is newer by
// build time (never a downgrade), it has no open switch, and that version
// has not failed on its server (imageFailedOnServer). A generic or MCP definition on an agent
// known not to declare AgentFeatureWorkloadImageApplyWhenIdle gets the
// switch failed with copy.agent_too_old instead, once per version until the
// agent declares it. Then every open auto switch advances
// (advanceAutoImageSwitch): the copy of a target that is not ready is
// queued; a ready one is applied through the idle gate for an agent
// definition, or written with apply when_idle (waiting_idle) for a generic
// or MCP one. Both modules must be on, else the pass does nothing. A failing
// definition or switch is logged and left for the next pass; the errors are
// joined.
func (s *Service) AutoSwitchWorkloadImages(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return err
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return err
	}
	hasOpen, errs := s.openSwitchContainers(ctx, open, versions, now)
	errs = append(errs, s.autoSwitchDefinitions(ctx, defs, hasOpen, versions, now)...)
	if open, err = s.routes.OpenWorkloadImageSwitches(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	open = slices.DeleteFunc(open, func(sw routing.WorkloadImageSwitch) bool { return sw.Mode != routing.WorkloadImageSwitchAuto })
	if err := s.advanceImageSwitches(ctx, open, now, s.advanceAutoImageSwitch); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// openSwitchContainers returns the definitions that still have an open
// switch in open after the outdated queued auto switches among them were
// superseded (supersedeOutdatedAutoSwitch), and the errors of that.
func (s *Service) openSwitchContainers(ctx context.Context, open []routing.WorkloadImageSwitch, versions map[string][]*workloadImageVersion, now time.Time) (map[string]bool, []error) {
	hasOpen := map[string]bool{}
	var errs []error
	for _, sw := range open {
		if autoSwitchOutdated(sw, versions) {
			ended, err := s.supersedeOutdatedAutoSwitch(ctx, sw.ID, versions, now)
			if err != nil {
				errs = append(errs, err)
			}
			if ended {
				continue
			}
		}
		hasOpen[sw.ContainerID] = true
	}
	return hasOpen, errs
}

// autoSwitchDefinitions gives each definition with auto-update on and no
// open switch its auto switch (autoSwitchCandidate); a failing one is logged
// and its error returned.
func (s *Service) autoSwitchDefinitions(ctx context.Context, defs []routing.WorkloadContainer, hasOpen map[string]bool, versions map[string][]*workloadImageVersion, now time.Time) []error {
	var errs []error
	switchesOn := map[string][]routing.WorkloadImageSwitch{}
	for _, c := range defs {
		if !c.ImageAutoUpdate || hasOpen[c.ID] {
			continue
		}
		if err := s.autoSwitchCandidate(ctx, c, versions, switchesOn, now); err != nil {
			logImageStep(ctx, slog.LevelWarn, "auto-switching a definition failed", imageLogFields{
				Actor:      imageActorSystem,
				Definition: c.ID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		}
	}
	return errs
}

// autoSwitchOutdated reports whether sw is a queued auto switch whose
// target is no longer the latest version of its image in versions: a newer
// one is ready, or the target left the catalog while another version is
// ready.
func autoSwitchOutdated(sw routing.WorkloadImageSwitch, versions map[string][]*workloadImageVersion) bool {
	if sw.Mode != routing.WorkloadImageSwitchAuto || sw.State != routing.WorkloadImageSwitchQueued {
		return false
	}
	name, digest, ok := routing.ParseImageReference(sw.ToImage)
	if !ok {
		return false
	}
	latest := latestImageVersion(versions[name])
	if latest == nil || !latest.hasMeta || latest.meta.IndexDigest == digest {
		return false
	}
	at := imageVersionRank(versions[name], digest)
	return at < 0 || slices.Index(versions[name], latest) < at
}

// supersedeOutdatedAutoSwitch supersedes the auto switch id at now, under
// imageSwitchMu, when it is read again still queued and outdated
// (autoSwitchOutdated): it never wrote its image, so nothing is undone, and
// the pass records the switch to the latest version instead. Its definition
// is read again first (openImageSwitchDefinitionLocked): a switch whose
// image was written but whose applied record was lost is recorded applied,
// so it keeps its rollback and its hold, and one whose definition is gone
// or changed ends as that says. ended reports that the switch is no longer
// open.
func (s *Service) supersedeOutdatedAutoSwitch(ctx context.Context, id string, versions map[string][]*workloadImageVersion, now time.Time) (ended bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || !autoSwitchOutdated(sw, versions) {
		return false, err
	}
	sw, _, open, err := s.openImageSwitchDefinitionLocked(ctx, sw, now)
	if err != nil || !open {
		return err == nil, err
	}
	if _, _, err := s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchSuperseded, now); err != nil {
		return false, err
	}
	return true, nil
}

// autoSwitchCandidate records the auto switch of the definition c to the
// latest version of its image when one is due (AutoSwitchWorkloadImages).
// switchesOn caches the switches of each server's definitions for the pass.
func (s *Service) autoSwitchCandidate(ctx context.Context, c routing.WorkloadContainer, versions map[string][]*workloadImageVersion, switchesOn map[string][]routing.WorkloadImageSwitch, now time.Time) error {
	name, digest, ok := routing.ParseImageReference(c.Image)
	if !ok {
		return nil
	}
	next, newer := newerLatestImage(versions[name], digest)
	if !newer {
		return nil
	}
	ref := routing.ImageReference(name, next)
	if _, cached := switchesOn[c.ServerID]; !cached {
		list, err := s.serverImageSwitches(ctx, c.ServerID)
		if err != nil {
			return err
		}
		switchesOn[c.ServerID] = list
	}
	if imageFailedOnServer(switchesOn[c.ServerID], c.ServerID, ref) {
		return nil
	}
	tooOld := false
	if !isAgentDefinition(c) {
		known, has := s.agentApplyWhenIdleState(c.ServerID)
		if !known {
			return nil
		}
		if tooOld = !has; tooOld && agentTooOldRecorded(switchesOn[c.ServerID], c.ID, ref) {
			return nil
		}
	}
	if autoSwitchCopyFailedRecently(switchesOn[c.ServerID], c.ID, ref, now) {
		return nil
	}
	return s.recordAutoImageSwitch(ctx, c, name, ref, tooOld, now)
}

// agentApplyWhenIdleState reports whether the declaration of serverID's
// agent is known, and whether it declares
// AgentFeatureWorkloadImageApplyWhenIdle.
func (s *Service) agentApplyWhenIdleState(serverID string) (known, has bool) {
	if s.agentFeatures == nil || !s.agentFeatures.Known(serverID) {
		return false, false
	}
	return true, s.agentFeatures.Has(serverID, AgentFeatureWorkloadImageApplyWhenIdle)
}

// serverImageSwitches lists the switches of the definitions on serverID.
func (s *Service) serverImageSwitches(ctx context.Context, serverID string) ([]routing.WorkloadImageSwitch, error) {
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	var out []routing.WorkloadImageSwitch
	for _, c := range defs {
		list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	return out, nil
}

// imageFailedOnServer reports whether the image ref failed on serverID in
// switches: an auto switch to it there was rolled back, and no manual (or
// move) switch to it there was applied after that.
func imageFailedOnServer(switches []routing.WorkloadImageSwitch, serverID, ref string) bool {
	var failedAt, manualAt time.Time
	failed := false
	for _, sw := range switches {
		if sw.ServerID != serverID || sw.ToImage != ref {
			continue
		}
		switch {
		case isRolledBackAutoSwitch(sw):
			if !failed || sw.UpdatedAt.After(failedAt) {
				failedAt, failed = sw.UpdatedAt, true
			}
		case isAppliedManualSwitch(sw):
			if sw.AppliedAt.After(manualAt) {
				manualAt = *sw.AppliedAt
			}
		}
	}
	return failed && !manualAt.After(failedAt)
}

// isRolledBackAutoSwitch reports whether sw is an auto switch that was
// rolled back.
func isRolledBackAutoSwitch(sw routing.WorkloadImageSwitch) bool {
	return sw.Mode == routing.WorkloadImageSwitchAuto && sw.State == routing.WorkloadImageSwitchRolledBack
}

// isAppliedManualSwitch reports whether sw is a manual or move switch that
// was applied.
func isAppliedManualSwitch(sw routing.WorkloadImageSwitch) bool {
	return (sw.Mode == routing.WorkloadImageSwitchManual || sw.Mode == routing.WorkloadImageSwitchMove) && sw.AppliedAt != nil
}

// agentTooOldRecorded reports whether the definition containerID has an
// auto switch to ref failed with copy.agent_too_old already.
func agentTooOldRecorded(switches []routing.WorkloadImageSwitch, containerID, ref string) bool {
	return slices.ContainsFunc(switches, func(sw routing.WorkloadImageSwitch) bool {
		return sw.ContainerID == containerID && sw.ToImage == ref && sw.Mode == routing.WorkloadImageSwitchAuto &&
			sw.State == routing.WorkloadImageSwitchFailed && sw.ErrorCode == CopyReasonAgentTooOld
	})
}

// autoSwitchCopyFailedRecently reports whether the definition containerID
// has an auto switch to ref whose copy could not be queued
// (CopyResultFailed) less than autoSwitchCopyRetry before now.
func autoSwitchCopyFailedRecently(switches []routing.WorkloadImageSwitch, containerID, ref string, now time.Time) bool {
	return slices.ContainsFunc(switches, func(sw routing.WorkloadImageSwitch) bool {
		return sw.ContainerID == containerID && sw.ToImage == ref && sw.Mode == routing.WorkloadImageSwitchAuto &&
			sw.State == routing.WorkloadImageSwitchFailed && sw.ErrorCode == CopyResultFailed && now.Sub(sw.UpdatedAt) < autoSwitchCopyRetry
	})
}

// recordAutoImageSwitch records the auto switch of c to ref at now, under
// imageSwitchMu: queued, or failed with copy.agent_too_old (tooOld). The
// definition is read again and must still run c's image with auto-update on
// and have no open switch, else nothing is recorded.
func (s *Service) recordAutoImageSwitch(ctx context.Context, c routing.WorkloadContainer, name, ref string, tooOld bool, now time.Time) error {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	cur, err := s.routes.WorkloadContainer(ctx, c.ID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !cur.ImageAutoUpdate || cur.Image != c.Image || cur.ServerID != c.ServerID {
		return nil
	}
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, c.ID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(list, func(sw routing.WorkloadImageSwitch) bool {
		return sw.State == routing.WorkloadImageSwitchQueued || sw.State == routing.WorkloadImageSwitchWaitingIdle
	}) {
		return nil
	}
	sw := routing.WorkloadImageSwitch{
		ID: "wis_" + compactRandomHex(16), ContainerID: c.ID, ServerID: c.ServerID, ImageName: name,
		FromImage: c.Image, ToImage: ref, Mode: routing.WorkloadImageSwitchAuto, State: routing.WorkloadImageSwitchQueued,
		InitiatedBy: imageRolloutPrincipal.UserID, CreatedAt: now, UpdatedAt: now,
	}
	if tooOld {
		sw.State, sw.ErrorCode = routing.WorkloadImageSwitchFailed, CopyReasonAgentTooOld
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	logImageSwitch(ctx, "auto switch recorded", sw)
	return nil
}

// advanceAutoImageSwitch is AutoSwitchWorkloadImages for the open auto
// switch id, under imageSwitchMu; copyTarget reports a target with no state
// on the server, whose copy the caller queues once the lock is released. A
// definition gone or changed ends the switch (openImageSwitchDefinitionLocked);
// one whose auto-update was turned off cancels a switch that has not
// written its image yet. A target that is not ready waits for its copy. A
// ready one is applied through the idle gate for an agent definition
// (applyImageSwitchGatedLocked). A generic or MCP definition's switch turns
// waiting_idle first and then writes the image, so its document entry never
// goes out with the new image and without apply when_idle; on an agent that
// lacks AgentFeatureWorkloadImageApplyWhenIdle it fails copy.agent_too_old.
// A generic or MCP switch that is waiting_idle already is
// ConfirmIdleImageSwitches's.
func (s *Service) advanceAutoImageSwitch(ctx context.Context, id string, states map[imageServerKey]WorkloadImageServerState, now time.Time) (copyTarget bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || (sw.State != routing.WorkloadImageSwitchQueued && sw.State != routing.WorkloadImageSwitchWaitingIdle) {
		return false, err
	}
	sw, c, ok, err := s.openImageSwitchDefinitionLocked(ctx, sw, now)
	if err != nil || !ok {
		return false, err
	}
	agent := isAgentDefinition(c)
	if sw.State == routing.WorkloadImageSwitchWaitingIdle && !agent {
		return false, nil
	}
	if !c.ImageAutoUpdate {
		_, _, err = s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchCancelled, now)
		return false, err
	}
	if ready, known := imageSwitchTargetState(sw, states); !ready {
		return !known && sw.State == routing.WorkloadImageSwitchQueued, nil
	}
	if agent {
		_, err = s.applyImageSwitchGatedLocked(ctx, sw, now)
		return false, err
	}
	known, has := s.agentApplyWhenIdleState(c.ServerID)
	switch {
	case !known:
		return false, nil
	case !has:
		sw.State, sw.ErrorCode, sw.UpdatedAt = routing.WorkloadImageSwitchFailed, CopyReasonAgentTooOld, now
		if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
			return false, err
		}
		logImageSwitch(ctx, "switch failed, the agent cannot apply it when idle", sw)
		return false, nil
	}
	return false, s.writeIdleImageSwitchLocked(ctx, sw, now)
}

// writeIdleImageSwitchLocked turns the queued switch sw of a generic or MCP
// definition waiting_idle at now and writes its image (applyImageSwitch),
// which pushes the entry with apply when_idle. A definition gone or changed
// meanwhile ends the switch. The caller holds imageSwitchMu. The switch's
// UpdatedAt becomes now, also when it was waiting_idle already (its image
// write failed before): it is when the new spec was sent, which the
// confirmation keeps and the auto-rollback judges a failing start from
// (autoSwitchSentAt).
func (s *Service) writeIdleImageSwitchLocked(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) error {
	waited := sw.State == routing.WorkloadImageSwitchWaitingIdle
	sw.State, sw.ErrorCode, sw.UpdatedAt = routing.WorkloadImageSwitchWaitingIdle, "", now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	if !waited {
		logImageSwitch(ctx, "switch waits for the container to be idle", sw)
	}
	err := s.applyImageSwitch(ctx, sw)
	switch {
	case errors.Is(err, ErrContainerNotFound):
		_, _, err = s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchCancelled, now)
	case errors.Is(err, errImageSwitchStale):
		_, _, err = s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchSuperseded, now)
	}
	return err
}

// --- confirmation of idle switches ----------------------------------------------

// ConfirmIdleImageSwitches is one pass at now over the waiting_idle
// switches of generic and MCP definitions: a switch becomes applied once the
// agent took the new spec, as its report after the switch turned
// waiting_idle shows: no switch_pending, and either the container runs the
// switch's target or it is not running, starting or pulling (a stopped
// container takes it at its next start). An agent that no longer declares
// AgentFeatureWorkloadImageApplyWhenIdle (replaced by an older one) gets no
// apply and takes the new spec at once: its next report confirms the
// switch, whatever the container's state. The push that follows drops apply
// from the entry, an ETag-only change. A switch whose image write failed is
// written again. Both modules must be on, else the pass does nothing. A
// failing switch is logged and left for the next pass; the errors are
// joined.
func (s *Service) ConfirmIdleImageSwitches(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, sw := range open {
		if sw.State != routing.WorkloadImageSwitchWaitingIdle {
			continue
		}
		if err := s.confirmIdleImageSwitch(ctx, sw.ID, now); err != nil {
			logImageStep(ctx, slog.LevelWarn, "confirming an idle switch failed", imageLogFields{
				Actor:  imageActorSystem,
				Switch: sw.ID, Definition: sw.ContainerID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// confirmIdleImageSwitch is ConfirmIdleImageSwitches for the switch id,
// under imageSwitchMu. The switch's AppliedAt becomes now (from then on the
// report's instances are the new image's, autoSwitchReport); its UpdatedAt
// stays the time the new spec was sent (writeIdleImageSwitchLocked), since
// the agent may have taken it, and the new container failed, any time after
// that.
func (s *Service) confirmIdleImageSwitch(ctx context.Context, id string, now time.Time) error {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || sw.State != routing.WorkloadImageSwitchWaitingIdle {
		return err
	}
	sw, c, ok, err := s.openImageSwitchDefinitionLocked(ctx, sw, now)
	if err != nil || !ok || isAgentDefinition(c) {
		return err
	}
	if c.Image != sw.ToImage {
		return s.writeIdleImageSwitchLocked(ctx, sw, now)
	}
	if at, seen := s.workloadSampleAt(c.ServerID); !seen || at.Before(sw.UpdatedAt) {
		return nil
	}
	st := reportedContainerStatus(s.workloadCapsOf(c.ServerID), c.ID)
	if st == nil || st.SwitchPending {
		return nil
	}
	// An agent that no longer declares the feature (replaced by an older
	// one) is sent no apply: it takes the new spec at once, and it reports
	// no running image.
	known, has := s.agentApplyWhenIdleState(c.ServerID)
	takesAtOnce := known && !has
	if !takesAtOnce && st.RunningImage != sw.ToImage && slices.Contains([]string{"running", "starting", "pulling"}, st.State) {
		return nil
	}
	prev, hasPrev, err := s.latestAppliedImageSwitch(ctx, c.ID)
	if err != nil {
		return err
	}
	at := nextImageSwitchAppliedAt(prev, hasPrev, now)
	sw.State, sw.ErrorCode, sw.AppliedAt = routing.WorkloadImageSwitchApplied, "", &at
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	logImageSwitch(ctx, "switch applied", sw)
	s.workloadDocumentChanged(c.ServerID)
	return nil
}

// addApplyWhenIdle sets apply when_idle on the entries of serverID's
// workload document doc whose definition is a generic or MCP one with a
// waiting_idle switch to the image the entry names, only for an agent
// declaring AgentFeatureWorkloadImageApplyWhenIdle: any other agent's
// document stays byte for byte what it was. apply never enters a spec_hash;
// it enters the ETag, so its end is pushed.
func (s *Service) addApplyWhenIdle(ctx context.Context, serverID string, doc *AgentWorkloadDocumentDTO) error {
	if !s.agentHas(serverID, AgentFeatureWorkloadImageApplyWhenIdle) || len(doc.Containers) == 0 {
		return nil
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	waiting := map[string]string{}
	for _, sw := range open {
		if sw.State == routing.WorkloadImageSwitchWaitingIdle && sw.ServerID == serverID {
			waiting[sw.ContainerID] = sw.ToImage
		}
	}
	for i := range doc.Containers {
		e := &doc.Containers[i]
		if to, ok := waiting[e.ID]; ok && to == e.Image && e.WorkloadType != routing.WorkloadTypeAgent {
			e.Apply = workloadApplyWhenIdle
		}
	}
	return nil
}

// --- auto-rollback ----------------------------------------------------------------

// RollBackFailedImageSwitches is one pass of the auto-rollback at now (spec
// §5.8): an auto switch whose new image fails at its first start is switched
// back. A failure is judged from the definition's report
// (autoSwitchFailure) and counts when either
//   - the auto switch is the definition's latest applied switch, still in
//     effect, and its new image first started (autoSwitchFirstStart) no
//     longer ago than the definition's startup timeout plus
//     autoRollbackGrace: an agent definition's first session since the
//     switch, a generic or MCP definition's first reported start. An
//     on-demand definition idle when it was switched is judged at its first
//     use, however much later that comes; or
//   - the auto switch of a generic or MCP definition still waits for idle
//     with its image written, and the report shows the container running
//     (or failing to run) the switch's target: the agent took the new spec
//     before the confirmation pass saw it.
//
// A rollback switch to the auto switch's from-image is recorded
// (recordRollbackLocked). An agent definition's goes through the idle gate
// like every automatic switch of it: applied while no session is live, else
// it waits in waiting_idle, and ApplyQueuedImageSwitches applies it once the
// definition is idle, so a rollback never ends a session that still works.
// A generic or MCP definition's is applied at once. Either is queued with
// its copy when the from-image is not ready on the server. Only then does
// the auto switch become rolled_back with the reported state as its error
// code, which marks its version failed on the server (imageFailedOnServer);
// a rollback that fails leaves it as it was, for the next pass to try again.
// Both modules must be on, else the pass does nothing. A failing definition
// is logged and left for the next pass; the errors are joined.
func (s *Service) RollBackFailedImageSwitches(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return err
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	templates, err := s.agentTemplatesByContainer(ctx)
	if err != nil {
		return err
	}
	waiting := map[string]routing.WorkloadImageSwitch{}
	for _, sw := range open {
		if sw.Mode == routing.WorkloadImageSwitchAuto && sw.State == routing.WorkloadImageSwitchWaitingIdle {
			waiting[sw.ContainerID] = sw
		}
	}
	p := autoRollbackPass{
		waiting: waiting, templates: templates, now: now,
	}
	p.values, p.settingsOK = s.systemSettingsSnapshot(ctx)
	var errs []error
	for _, c := range defs {
		if _, _, catalog := routing.ParseImageReference(c.Image); !catalog {
			continue
		}
		if err := s.rollBackFailedImageSwitch(ctx, c, p); err != nil {
			logImageStep(ctx, slog.LevelWarn, "rolling back a failed auto switch failed", imageLogFields{
				Actor:      imageActorSystem,
				Definition: c.ID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// autoRollbackPass is what one auto-rollback pass shares: the auto switches
// waiting for idle by definition, the agent templates by container id, the
// system settings.
type autoRollbackPass struct {
	waiting    map[string]routing.WorkloadImageSwitch
	templates  map[string]routing.AgentTemplate
	values     map[string]string
	settingsOK bool
	now        time.Time
}

// rollBackFailedImageSwitch is RollBackFailedImageSwitches for the
// definition c.
func (s *Service) rollBackFailedImageSwitch(ctx context.Context, c routing.WorkloadContainer, p autoRollbackPass) error {
	if w, ok := p.waiting[c.ID]; ok && autoSwitchWritten(w, c) {
		return s.rollBackWaitingAutoSwitch(ctx, c, w, p)
	}
	return s.rollBackAppliedAutoSwitch(ctx, c, p)
}

// rollBackWaitingAutoSwitch rolls back the auto switch w of the generic or
// MCP definition c, waiting for idle with its image written, when the
// definition is reported failing on the target.
func (s *Service) rollBackWaitingAutoSwitch(ctx context.Context, c routing.WorkloadContainer, w routing.WorkloadImageSwitch, p autoRollbackPass) error {
	r := s.readAutoSwitchReport(c, w)
	r.needTarget = true
	code, failed, err := s.autoSwitchFailure(ctx, c, w, r, p.values, p.settingsOK)
	if err != nil || !failed {
		return err
	}
	return s.rollBackAutoImageSwitch(ctx, w.ID, code, p.now)
}

// rollBackAppliedAutoSwitch rolls back the applied auto switch of c, when
// the new image's start fails within the startup window.
func (s *Service) rollBackAppliedAutoSwitch(ctx context.Context, c routing.WorkloadContainer, p autoRollbackPass) error {
	sw, ok, err := s.rollbackableImageSwitch(ctx, c)
	if err != nil || !ok || sw.Mode != routing.WorkloadImageSwitchAuto || sw.AppliedAt == nil {
		return err
	}
	r := s.readAutoSwitchReport(c, sw)
	if t, ok := p.templates[c.ID]; ok && r.agent {
		if r.sessions, r.firstSession, err = s.sessionStartsSince(ctx, t.ID, r.sent); err != nil {
			return err
		}
	}
	start, started, err := s.autoSwitchFirstStart(ctx, sw, r)
	if err != nil {
		return err
	}
	window := time.Duration(c.StartupTimeoutSeconds)*time.Second + autoRollbackGrace
	if !started || p.now.Sub(start) > window {
		return nil
	}
	code, failed, err := s.autoSwitchFailure(ctx, c, sw, r, p.values, p.settingsOK)
	if err != nil || !failed {
		return err
	}
	return s.rollBackAutoImageSwitch(ctx, sw.ID, code, p.now)
}

// autoSwitchWritten reports whether sw, an auto switch waiting for idle, is
// one of the generic or MCP definition c whose image it wrote already.
func autoSwitchWritten(sw routing.WorkloadImageSwitch, c routing.WorkloadContainer) bool {
	return !isAgentDefinition(c) && c.Image == sw.ToImage && c.ServerID == sw.ServerID
}

// rollBackAutoImageSwitch rolls the auto switch id back at now with the
// failure code (rollBackAutoImageSwitchLocked) and, for a rollback that is
// queued, queues its copy once imageSwitchMu is released. A copy that cannot
// be queued fails the rollback (queueImageSwitchCopy), and the auto switch
// is put back as it was (reopenAutoImageSwitch) for the next pass to try
// again.
func (s *Service) rollBackAutoImageSwitch(ctx context.Context, id, code string, now time.Time) error {
	auto, back, queued, err := s.rollBackAutoImageSwitchLocked(ctx, id, code, now)
	if err != nil || !queued {
		return err
	}
	if err := s.queueImageSwitchCopy(ctx, back.ID, now); err != nil {
		s.reopenAutoImageSwitch(ctx, auto, back.ID, now)
		return err
	}
	return nil
}

// autoSwitchSentAt is when the auto switch sw sent the new spec: the
// earlier of its UpdatedAt and AppliedAt. An agent definition's switch is
// applied when its image is written; a generic or MCP definition's keeps,
// once confirmed, the UpdatedAt of its image write (confirmIdleImageSwitch),
// and one still waiting for idle has no AppliedAt.
func autoSwitchSentAt(sw routing.WorkloadImageSwitch) time.Time {
	if sw.AppliedAt != nil && sw.AppliedAt.Before(sw.UpdatedAt) {
		return *sw.AppliedAt
	}
	return sw.UpdatedAt
}

// autoSwitchReport is what the auto-rollback reads of an auto switch's
// definition: when the switch sent the new spec, the agent's latest report
// of the definition (st, nil when none) when it was received at or after
// that (fresh, at sampleAt), and for an agent definition the start of every
// session created since, by instance key, with the first of them.
type autoSwitchReport struct {
	sent         time.Time
	agent        bool
	fresh        bool
	sampleAt     time.Time
	st           *WorkloadContainerStatus
	sessions     map[string]time.Time
	firstSession time.Time
	// instances reports whether the report's instances are the new
	// image's: an agent definition's count by their session
	// (sessions), a generic or MCP definition's only in a report received
	// at or after the switch's confirmation, which saw the agent take the
	// new spec (an instance still on the old one keeps switch_pending).
	instances bool
	// needTarget: the container must be reported running the switch's
	// target (an auto switch still waiting for idle), and its instances do
	// not count.
	needTarget bool
}

// readAutoSwitchReport reads the report of the definition c for its auto
// switch sw (autoSwitchReport, without the sessions).
func (s *Service) readAutoSwitchReport(c routing.WorkloadContainer, sw routing.WorkloadImageSwitch) autoSwitchReport {
	r := autoSwitchReport{sent: autoSwitchSentAt(sw), agent: isAgentDefinition(c)}
	at, seen := s.workloadSampleAt(c.ServerID)
	if !seen || at.Before(r.sent) {
		return r
	}
	r.fresh, r.sampleAt = true, at
	r.st = reportedContainerStatus(s.workloadCapsOf(c.ServerID), c.ID)
	r.instances = r.agent || (sw.AppliedAt != nil && !at.Before(*sw.AppliedAt))
	return r
}

// sessionStartsSince are the sessions of the agent template templateID
// created at or after sent, as their creation time by instance key, and the
// first of them (zero when none). The store lists at most
// routing.DefaultAgentSessionListLimit sessions, newest first: when every
// one listed is that recent, an earlier one may be cut, and sent stands for
// the first.
func (s *Service) sessionStartsSince(ctx context.Context, templateID string, sent time.Time) (map[string]time.Time, time.Time, error) {
	list, err := s.routes.AgentSessionsByTemplates(ctx, []string{templateID}, 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	starts := map[string]time.Time{}
	var first time.Time
	for _, a := range list {
		if a.CreatedAt.Before(sent) {
			continue
		}
		if a.InstanceKey != "" {
			starts[a.InstanceKey] = a.CreatedAt
		}
		if first.IsZero() || a.CreatedAt.Before(first) {
			first = a.CreatedAt
		}
	}
	if len(list) >= routing.DefaultAgentSessionListLimit && !first.IsZero() && !list[len(list)-1].CreatedAt.Before(sent) {
		first = sent
	}
	return starts, first, nil
}

// autoSwitchFirstStart is the first start of the applied auto switch sw's
// new image. It is persisted on the switch (FirstStartedAt, set once), so a
// gateway restart does not take a later failure of a long-running
// container for its first start. Until then it is read from r: an agent
// definition's first session since the switch sent the new spec; a
// container reported in a state that shows a start attempt
// (autoSwitchStartedStates) on the switch's target (or an image not
// reported), at its since when that is no earlier than the switch sent the
// new spec (the receive time when it has none); and the receive time of a
// report that shows a generic or MCP definition's instances on the new
// image. The earliest seen is stored. started is false while the new image
// has not started.
func (s *Service) autoSwitchFirstStart(ctx context.Context, sw routing.WorkloadImageSwitch, r autoSwitchReport) (time.Time, bool, error) {
	if sw.FirstStartedAt != nil {
		return *sw.FirstStartedAt, true, nil
	}
	seen := autoSwitchStartsSeen(sw, r)
	if len(seen) == 0 {
		return time.Time{}, false, nil
	}
	first, err := s.routes.NoteWorkloadImageSwitchFirstStart(ctx, sw.ID, slices.MinFunc(seen, func(a, b time.Time) int { return a.Compare(b) }))
	if err != nil {
		return time.Time{}, false, err
	}
	return first, true, nil
}

// autoSwitchStartsSeen lists the starts of the applied auto switch sw's new
// image that its report r shows (see autoSwitchFirstStart).
func autoSwitchStartsSeen(sw routing.WorkloadImageSwitch, r autoSwitchReport) []time.Time {
	var seen []time.Time
	if !r.firstSession.IsZero() {
		seen = append(seen, r.firstSession)
	}
	st := r.st
	if !r.fresh || st == nil {
		return seen
	}
	if slices.Contains(autoSwitchStartedStates, st.State) && (st.RunningImage == "" || st.RunningImage == sw.ToImage) {
		switch {
		case st.Since.IsZero():
			seen = append(seen, r.sampleAt)
		case !st.Since.Before(r.sent):
			seen = append(seen, st.Since)
		}
	}
	if !r.agent && r.instances && len(st.Instances) > 0 {
		seen = append(seen, r.sampleAt)
	}
	return seen
}

// autoSwitchFailure reports whether the start of the auto switch sw's new
// image fails on the definition c, as its report r shows, and the failing
// state as the code. The gateway-side conditions are clear (an offline
// agent, Docker or the VM kind not usable do not count), and the report is
// fresh (received at or after the switch sent the new spec). It shows the
// container in start_failed, crashed or backoff, its since no earlier than
// the switch sent the new spec and its reason a start or image reason
// (autoRollbackReason), or one of its instances of the new image
// (autoSwitchReport.instances) in start_failed or crashed: for an agent
// definition only the instance of a session created since the switch, so an
// instance that crashed before it, and stays crashed while its stop runs,
// does not count. A container reported running another image than the
// switch's target fails with the old spec, which does not count; with
// needTarget it must be reported running the target, and its instances do
// not count.
func (s *Service) autoSwitchFailure(ctx context.Context, c routing.WorkloadContainer, sw routing.WorkloadImageSwitch, r autoSwitchReport, values map[string]string, settingsOK bool) (string, bool, error) {
	srv, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return "", false, err
	}
	state, _, err := s.workloadContainerGatewayState(ctx, srv, routing.EffectiveWorkloadIsolation(c, srv), values, settingsOK)
	if err != nil || state != containerStateUnknown {
		return "", false, err
	}
	st := r.st
	if !r.fresh || st == nil || (st.RunningImage != sw.ToImage && (r.needTarget || st.RunningImage != "")) {
		return "", false, nil
	}
	if slices.Contains(autoRollbackStates, st.State) && autoRollbackReason(st.State, st.Reason) &&
		(st.Since.IsZero() || !st.Since.Before(r.sent)) {
		return st.State, true, nil
	}
	if r.needTarget || !r.instances {
		return "", false, nil
	}
	code, failed := failingInstanceState(r, st)
	return code, failed, nil
}

// failingInstanceState returns the state of the first instance in st that
// is start_failed or crashed and, for an agent definition, belongs to a
// session created since the switch (autoSwitchReport.sessions).
func failingInstanceState(r autoSwitchReport, st *WorkloadContainerStatus) (string, bool) {
	for _, in := range st.Instances {
		if !slices.Contains(autoRollbackInstanceStates, in.State) {
			continue
		}
		if _, since := r.sessions[in.Key]; r.agent && !since {
			continue
		}
		return in.State, true
	}
	return "", false
}

// rollBackAutoImageSwitchLocked rolls the auto switch id back at now with
// the failure code, under imageSwitchMu. The switch and its definition are
// read again: an applied switch must still be the definition's rollbackable
// switch (rollbackableImageSwitch), and one waiting for idle must have its
// image written (autoSwitchWritten), else nothing happens. A rollback switch
// initiated by the image-rollout system is recorded (recordRollbackLocked):
// an agent definition's through the idle gate (applied, or waiting_idle
// while a session is live), any other's applied at once; or queued (queued
// true) for the caller to queue its copy. Only then does the auto switch
// become rolled_back with code. A rollback
// that fails leaves the auto switch as it was (settleAutoImageSwitchLocked),
// so the next pass tries again. auto is the switch as it was read.
func (s *Service) rollBackAutoImageSwitchLocked(ctx context.Context, id, code string, now time.Time) (auto, back routing.WorkloadImageSwitch, queued bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	none := routing.WorkloadImageSwitch{}
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || sw.Mode != routing.WorkloadImageSwitchAuto {
		return none, none, false, err
	}
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return none, none, false, nil
	}
	if err != nil {
		return none, none, false, err
	}
	switch sw.State {
	case routing.WorkloadImageSwitchApplied:
		latest, ok, err := s.rollbackableImageSwitch(ctx, c)
		if err != nil || !ok || latest.ID != sw.ID {
			return none, none, false, err
		}
	case routing.WorkloadImageSwitchWaitingIdle:
		if !autoSwitchWritten(sw, c) {
			return none, none, false, nil
		}
	default:
		return none, none, false, nil
	}
	back, queued, err = s.recordRollbackLocked(ctx, sw, imageRolloutPrincipal.UserID, isAgentDefinition(c), now)
	if err != nil {
		s.settleAutoImageSwitchLocked(ctx, sw, code, now)
		return none, none, false, err
	}
	done := sw
	done.State, done.ErrorCode, done.UpdatedAt = routing.WorkloadImageSwitchRolledBack, code, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, done); err != nil {
		return none, none, false, err
	}
	logImageSwitch(ctx, "auto switch rolled back, its start failed", done)
	return sw, back, queued, nil
}

// settleAutoImageSwitchLocked writes the auto switch orig, as it was before
// its rollback failed at now, back as it was; the caller holds
// imageSwitchMu. The failed rollback may have marked it rolled_back already
// (applyImageSwitchLocked does, before it records the rollback applied). A
// rollback that wrote the definition's image before it failed took effect
// anyway: the auto switch becomes rolled_back with code. A failure is logged
// only: the rollback's own error is the one returned.
func (s *Service) settleAutoImageSwitchLocked(ctx context.Context, orig routing.WorkloadImageSwitch, code string, now time.Time) {
	want := orig
	if c, err := s.routes.WorkloadContainer(ctx, orig.ContainerID); err == nil && c.ServerID == orig.ServerID && c.Image == orig.FromImage {
		want.State, want.ErrorCode, want.UpdatedAt = routing.WorkloadImageSwitchRolledBack, code, now
	}
	if cur, err := s.routes.WorkloadImageSwitch(ctx, orig.ID); err == nil && cur.State == want.State && cur.ErrorCode == want.ErrorCode {
		return
	}
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, want); err != nil {
		logImageStep(ctx, slog.LevelWarn, "settling an auto switch after its rollback failed failed", imageLogFields{
			Actor:  imageActorSystem,
			Switch: orig.ID, Definition: orig.ContainerID, Code: imageErrCode(err),
		})
		return
	}
	logImageSwitch(ctx, "auto switch settled after its rollback failed", want)
}

// reopenAutoImageSwitch puts the auto switch orig back as it was, under
// imageSwitchMu, after the copy of its queued rollback backID could not be
// queued at now: only when the rollback failed (queueImageSwitchCopy) and
// the auto switch is still rolled_back with its definition running the
// switch's target, so the next pass rolls it back again. A failure is logged
// only.
func (s *Service) reopenAutoImageSwitch(ctx context.Context, orig routing.WorkloadImageSwitch, backID string, now time.Time) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	back, err := s.routes.WorkloadImageSwitch(ctx, backID)
	if err != nil || back.State != routing.WorkloadImageSwitchFailed {
		return
	}
	cur, err := s.routes.WorkloadImageSwitch(ctx, orig.ID)
	if err != nil || cur.State != routing.WorkloadImageSwitchRolledBack {
		return
	}
	s.settleAutoImageSwitchLocked(ctx, orig, cur.ErrorCode, now)
}
