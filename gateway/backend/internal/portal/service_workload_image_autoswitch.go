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

// autoRollbackStates are the reported states that roll an auto switch back.
var autoRollbackStates = []string{"start_failed", "crashed", "backoff"}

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
			slog.Warn("workload image: auto-switching a definition failed", "definition", c.ID, "err", err)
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
	logImageSwitch("workload image: auto switch recorded", sw)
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
		logImageSwitch("workload image: switch failed, the agent cannot apply it when idle", sw)
		return false, nil
	}
	return false, s.writeIdleImageSwitchLocked(ctx, sw, now)
}

// writeIdleImageSwitchLocked turns the queued switch sw of a generic or MCP
// definition waiting_idle at now and writes its image (applyImageSwitch),
// which pushes the entry with apply when_idle. A definition gone or changed
// meanwhile ends the switch. The caller holds imageSwitchMu.
func (s *Service) writeIdleImageSwitchLocked(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) error {
	if sw.State != routing.WorkloadImageSwitchWaitingIdle {
		sw.State, sw.ErrorCode, sw.UpdatedAt = routing.WorkloadImageSwitchWaitingIdle, "", now
		if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
			return err
		}
		logImageSwitch("workload image: switch waits for the container to be idle", sw)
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
			slog.Warn("workload image: confirming an idle switch failed", "switch", sw.ID, "definition", sw.ContainerID, "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// confirmIdleImageSwitch is ConfirmIdleImageSwitches for the switch id,
// under imageSwitchMu.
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
	sw.State, sw.ErrorCode, sw.UpdatedAt, sw.AppliedAt = routing.WorkloadImageSwitchApplied, "", now, &at
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	logImageSwitch("workload image: switch applied", sw)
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

// RollBackFailedImageSwitches is one pass of the auto-rollback at now: a
// definition whose latest applied switch, still in effect, is an auto switch
// applied no longer ago than its startup timeout plus autoRollbackGrace, and
// whose report since then shows the start failing (autoSwitchFailure), is
// switched back. The auto switch becomes rolled_back with the reported state
// as its error code, which marks its version failed on the server
// (imageFailedOnServer), and a rollback switch to its from-image is recorded
// and applied at once (queued with its copy when that version is not ready
// on the server). Both modules must be on, else the pass does nothing. A
// failing definition is logged and left for the next pass; the errors are
// joined.
func (s *Service) RollBackFailedImageSwitches(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	var errs []error
	for _, c := range defs {
		if _, _, catalog := routing.ParseImageReference(c.Image); !catalog {
			continue
		}
		if err := s.rollBackFailedImageSwitch(ctx, c, values, settingsOK, now); err != nil {
			slog.Warn("workload image: rolling back a failed auto switch failed", "definition", c.ID, "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// rollBackFailedImageSwitch is RollBackFailedImageSwitches for the
// definition c.
func (s *Service) rollBackFailedImageSwitch(ctx context.Context, c routing.WorkloadContainer, values map[string]string, settingsOK bool, now time.Time) error {
	sw, ok, err := s.rollbackableImageSwitch(ctx, c)
	if err != nil || !ok || sw.Mode != routing.WorkloadImageSwitchAuto || sw.AppliedAt == nil {
		return err
	}
	window := time.Duration(c.StartupTimeoutSeconds)*time.Second + autoRollbackGrace
	if now.Sub(*sw.AppliedAt) > window {
		return nil
	}
	code, failed, err := s.autoSwitchFailure(ctx, c, *sw.AppliedAt, values, settingsOK)
	if err != nil || !failed {
		return err
	}
	back, queued, err := s.rollBackAutoImageSwitchLocked(ctx, sw.ID, code, now)
	if err != nil || !queued {
		return err
	}
	return s.queueImageSwitchCopy(ctx, back.ID, now)
}

// autoSwitchFailure reports whether the definition c's start fails since
// appliedAt, and the failing state as the code: the gateway-side conditions
// are clear (an offline agent, Docker or the VM kind not usable do not
// count), the server's report arrived at or after appliedAt, and it shows
// the container, or one of its instances, in start_failed, crashed or
// backoff, the container's since no earlier than appliedAt and its reason
// not one of autoRollbackIgnoredReasons.
func (s *Service) autoSwitchFailure(ctx context.Context, c routing.WorkloadContainer, appliedAt time.Time, values map[string]string, settingsOK bool) (string, bool, error) {
	srv, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return "", false, err
	}
	state, _, err := s.workloadContainerGatewayState(ctx, srv, routing.EffectiveWorkloadIsolation(c, srv), values, settingsOK)
	if err != nil || state != containerStateUnknown {
		return "", false, err
	}
	if at, seen := s.workloadSampleAt(c.ServerID); !seen || at.Before(appliedAt) {
		return "", false, nil
	}
	st := reportedContainerStatus(s.workloadCapsOf(c.ServerID), c.ID)
	if st == nil {
		return "", false, nil
	}
	if slices.Contains(autoRollbackStates, st.State) && !slices.Contains(autoRollbackIgnoredReasons, st.Reason) &&
		(st.Since.IsZero() || !st.Since.Before(appliedAt)) {
		return st.State, true, nil
	}
	for _, in := range st.Instances {
		if slices.Contains(autoRollbackStates, in.State) {
			return in.State, true, nil
		}
	}
	return "", false, nil
}

// rollBackAutoImageSwitchLocked rolls the auto switch id back at now with
// the failure code, under imageSwitchMu: the switch, read again, must still
// be applied and its definition's rollbackable switch
// (rollbackableImageSwitch), else nothing happens. It becomes rolled_back
// with code, and a rollback switch initiated by the image-rollout system is
// recorded (recordRollbackLocked): applied at once, or queued (queued true)
// for the caller to queue its copy.
func (s *Service) rollBackAutoImageSwitchLocked(ctx context.Context, id, code string, now time.Time) (back routing.WorkloadImageSwitch, queued bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || sw.State != routing.WorkloadImageSwitchApplied || sw.Mode != routing.WorkloadImageSwitchAuto {
		return routing.WorkloadImageSwitch{}, false, err
	}
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadImageSwitch{}, false, nil
	}
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	latest, ok, err := s.rollbackableImageSwitch(ctx, c)
	if err != nil || !ok || latest.ID != sw.ID {
		return routing.WorkloadImageSwitch{}, false, err
	}
	sw.State, sw.ErrorCode, sw.UpdatedAt = routing.WorkloadImageSwitchRolledBack, code, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	logImageSwitch("workload image: auto switch rolled back, its start failed", sw)
	return s.recordRollbackLocked(ctx, sw, imageRolloutPrincipal.UserID, now)
}
