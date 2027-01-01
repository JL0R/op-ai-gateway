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

// autoSwitchCopyRetry is how long after an auto switch whose copy could not
// be queued (CopyResultFailed) the definition gets no new auto switch to the
// same version, so a store failing on the job insert does not record one
// failed switch per definition and pass.
const autoSwitchCopyRetry = 10 * time.Minute

// autoRollbackIgnoredReasons are the reasons of a reported state that do
// not count against the new version: the operator's or the idle policy's
// own stops and an admission wait.
var autoRollbackIgnoredReasons = []string{"admission_wait", "force_stopped", "manual", "idle"}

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

// AutoSwitchWorkloadImages is one pass of the auto-update at now. Each
// definition with image_auto_update on a catalog image gets an auto switch
// when the latest version of its image is newer by build time (never a
// downgrade), it has no open switch, and that version has not failed on its
// server (imageFailedOnServer). A generic or MCP definition on an agent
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
	hasOpen := map[string]bool{}
	for _, sw := range open {
		hasOpen[sw.ContainerID] = true
	}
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
	if open, err = s.routes.OpenWorkloadImageSwitches(ctx); err != nil {
		return errors.Join(append(errs, err)...)
	}
	open = slices.DeleteFunc(open, func(sw routing.WorkloadImageSwitch) bool { return sw.Mode != routing.WorkloadImageSwitchAuto })
	if err := s.advanceImageSwitches(ctx, open, now, s.advanceAutoImageSwitch); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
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
		case sw.Mode == routing.WorkloadImageSwitchAuto && sw.State == routing.WorkloadImageSwitchRolledBack:
			if !failed || sw.UpdatedAt.After(failedAt) {
				failedAt, failed = sw.UpdatedAt, true
			}
		case (sw.Mode == routing.WorkloadImageSwitchManual || sw.Mode == routing.WorkloadImageSwitchMove) && sw.AppliedAt != nil:
			if sw.AppliedAt.After(manualAt) {
				manualAt = *sw.AppliedAt
			}
		}
	}
	return failed && !manualAt.After(failedAt)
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
// container takes it at its next start). The push that follows drops apply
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
// under imageSwitchMu. The switch's AppliedAt becomes now (the window of the
// auto-rollback starts then); its UpdatedAt stays the time the new spec was
// sent (writeIdleImageSwitchLocked), since the agent may have taken it, and
// the new container failed, any time after that.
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
	if st.RunningImage != sw.ToImage && slices.Contains([]string{"running", "starting", "pulling"}, st.State) {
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

// RollBackFailedImageSwitches is one pass of the auto-rollback at now. A
// definition is switched back when its report shows the start of an auto
// switch's new image failing (autoSwitchFailure) since the switch sent the
// new spec (autoSwitchSentAt), and either
//   - the auto switch is its latest applied switch, still in effect, applied
//     no longer ago than its startup timeout plus autoRollbackGrace, or
//   - the auto switch of a generic or MCP definition still waits for idle
//     with its image written, and the report shows the container running
//     (or failing to run) the switch's target: the agent took the new spec
//     before the confirmation pass saw it.
//
// A rollback switch to the auto switch's from-image is recorded and applied
// at once, or queued with its copy when that version is not ready on the
// server; a queued rollback is applied by ApplyQueuedImageSwitches once the
// copy is done, through the idle gate for an agent definition like any
// queued switch. Only then does the auto switch become rolled_back with the
// reported state as its error code, which marks its version failed on the
// server (imageFailedOnServer); a rollback that fails leaves it as it was,
// for the next pass to try again. Both modules must be on, else the pass
// does nothing. A failing definition is logged and left for the next pass;
// the errors are joined.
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
	waiting := map[string]routing.WorkloadImageSwitch{}
	for _, sw := range open {
		if sw.Mode == routing.WorkloadImageSwitchAuto && sw.State == routing.WorkloadImageSwitchWaitingIdle {
			waiting[sw.ContainerID] = sw
		}
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	var errs []error
	for _, c := range defs {
		if _, _, catalog := routing.ParseImageReference(c.Image); !catalog {
			continue
		}
		if err := s.rollBackFailedImageSwitch(ctx, c, waiting, values, settingsOK, now); err != nil {
			logImageStep(ctx, slog.LevelWarn, "rolling back a failed auto switch failed", imageLogFields{
				Actor:      imageActorSystem,
				Definition: c.ID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// rollBackFailedImageSwitch is RollBackFailedImageSwitches for the
// definition c; waiting are the auto switches waiting for idle by
// definition.
func (s *Service) rollBackFailedImageSwitch(ctx context.Context, c routing.WorkloadContainer, waiting map[string]routing.WorkloadImageSwitch, values map[string]string, settingsOK bool, now time.Time) error {
	if w, ok := waiting[c.ID]; ok && autoSwitchWritten(w, c) {
		code, failed, err := s.autoSwitchFailure(ctx, c, w, true, values, settingsOK)
		if err != nil || !failed {
			return err
		}
		return s.rollBackAutoImageSwitch(ctx, w.ID, code, now)
	}
	sw, ok, err := s.rollbackableImageSwitch(ctx, c)
	if err != nil || !ok || sw.Mode != routing.WorkloadImageSwitchAuto || sw.AppliedAt == nil {
		return err
	}
	window := time.Duration(c.StartupTimeoutSeconds)*time.Second + autoRollbackGrace
	if now.Sub(*sw.AppliedAt) > window {
		return nil
	}
	code, failed, err := s.autoSwitchFailure(ctx, c, sw, false, values, settingsOK)
	if err != nil || !failed {
		return err
	}
	return s.rollBackAutoImageSwitch(ctx, sw.ID, code, now)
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

// autoSwitchFailure reports whether the start of the auto switch sw's new
// image fails on the definition c, and the failing state as the code. The
// gateway-side conditions are clear (an offline agent, Docker or the VM kind
// not usable do not count), and the server's report arrived at or after the
// switch sent the new spec (autoSwitchSentAt). The report shows the
// container in start_failed, crashed or backoff, its since no earlier than
// the switch sent the new spec and its reason not one of
// autoRollbackIgnoredReasons, or one of its instances in start_failed or
// crashed. A container reported running another image than the switch's
// target fails with the old spec, which does not count; with needTarget the
// container must be reported running the target.
func (s *Service) autoSwitchFailure(ctx context.Context, c routing.WorkloadContainer, sw routing.WorkloadImageSwitch, needTarget bool, values map[string]string, settingsOK bool) (string, bool, error) {
	srv, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return "", false, err
	}
	state, _, err := s.workloadContainerGatewayState(ctx, srv, routing.EffectiveWorkloadIsolation(c, srv), values, settingsOK)
	if err != nil || state != containerStateUnknown {
		return "", false, err
	}
	sent := autoSwitchSentAt(sw)
	if at, seen := s.workloadSampleAt(c.ServerID); !seen || at.Before(sent) {
		return "", false, nil
	}
	st := reportedContainerStatus(s.workloadCapsOf(c.ServerID), c.ID)
	if st == nil || (st.RunningImage != sw.ToImage && (needTarget || st.RunningImage != "")) {
		return "", false, nil
	}
	if slices.Contains(autoRollbackStates, st.State) && !slices.Contains(autoRollbackIgnoredReasons, st.Reason) &&
		(st.Since.IsZero() || !st.Since.Before(sent)) {
		return st.State, true, nil
	}
	for _, in := range st.Instances {
		if slices.Contains(autoRollbackInstanceStates, in.State) {
			return in.State, true, nil
		}
	}
	return "", false, nil
}

// rollBackAutoImageSwitchLocked rolls the auto switch id back at now with
// the failure code, under imageSwitchMu. The switch and its definition are
// read again: an applied switch must still be the definition's rollbackable
// switch (rollbackableImageSwitch), and one waiting for idle must have its
// image written (autoSwitchWritten), else nothing happens. A rollback switch
// initiated by the image-rollout system is recorded (recordRollbackLocked):
// applied at once, or queued (queued true) for the caller to queue its copy.
// Only then does the auto switch become rolled_back with code. A rollback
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
	back, queued, err = s.recordRollbackLocked(ctx, sw, imageRolloutPrincipal.UserID, now)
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
