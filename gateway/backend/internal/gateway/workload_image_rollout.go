// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"time"
)

// workloadImageRolloutInterval is how often the workload image rollout loop
// runs its passes.
const workloadImageRolloutInterval = time.Minute

// RunWorkloadImageRollout runs the workload image switch passes, the
// reference image import, the pre-copy, the stall detection and the drift
// self-heal every
// workloadImageRolloutInterval until ctx is cancelled; the caller runs it in
// its own goroutine. The import also runs once at the start, so the build
// manifest is read then; a manual import streams under ctx as well.
func (s *Server) RunWorkloadImageRollout(ctx context.Context) {
	s.refImages.setLoopContext(ctx)
	s.startReferenceImageImport(ctx, time.Now().UTC(), false)
	ticker := time.NewTicker(workloadImageRolloutInterval)
	defer ticker.Stop()
	s.runWorkloadImageRollout(ctx, ticker.C)
}

// runWorkloadImageRollout runs the passes on every tick, at the tick's time,
// until ctx ends.
func (s *Server) runWorkloadImageRollout(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case at := <-ticks:
			s.workloadImageRolloutPass(ctx, at.UTC())
		}
	}
}

// workloadImageRolloutPass runs the passes in order at now: the queued
// switches whose target became ready, the auto-switch, the confirmation of
// switches waiting for idle, the auto-rollback, the reference image import
// (started in the background, referenceImportPass), the pre-copy of each
// image's latest ready version onto the servers whose definitions run an
// older one (a version the import just made ready is pre-copied by a later
// pass), the stall detection, which cancels and retries a copy without
// progress, and last the drift self-heal, which copies a delivered version
// a server lost again (the copies the earlier passes queued count as on
// their way, so it does not duplicate them). One pass's error is logged and
// does not stop the later ones. Each switch pass, the pre-copy, the stall
// detection and the self-heal is a portal.API method, so it gets its span
// from the tracing decorator; so do the import's plan and outcome calls.
func (s *Server) workloadImageRolloutPass(ctx context.Context, now time.Time) {
	if s.Portal == nil {
		return
	}
	passes := []struct {
		name string
		run  func(context.Context, time.Time) error
	}{
		{"apply_queued", s.Portal.ApplyQueuedImageSwitches},
		{"auto_switch", s.Portal.AutoSwitchWorkloadImages},
		{"confirm_idle", s.Portal.ConfirmIdleImageSwitches},
		{"rollback_failed", s.Portal.RollBackFailedImageSwitches},
		{"reference_import", s.referenceImportPass},
		{"pre_copy", s.Portal.PreCopyWorkloadImages},
		{"detect_stalls", s.Portal.DetectWorkloadImageStalls},
		{"heal_drift", s.Portal.HealWorkloadImageDrift},
	}
	for _, p := range passes {
		if ctx.Err() != nil {
			return
		}
		if err := p.run(ctx, now); err != nil {
			slog.Warn("workload image rollout: a pass failed", "pass", p.name, "err", err)
		}
	}
}

// AgentSwitchWhenIdle is the portal's agent idle switch gate: it runs apply,
// the image switch of the agent definition containerID, only while no
// session is live on it, holding session starts for it meanwhile
// (acphub.Hub.SwitchWhenIdle). Without a hub no session can be live, so
// apply runs at once.
func (s *Server) AgentSwitchWhenIdle(containerID string, apply func() error) (bool, error) {
	if s.AgentHub == nil {
		if err := apply(); err != nil {
			return false, err
		}
		return true, nil
	}
	return s.AgentHub.SwitchWhenIdle(containerID, apply)
}
