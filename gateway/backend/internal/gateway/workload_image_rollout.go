// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/tracing"
	"time"

	"go.opentelemetry.io/otel/codes"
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
		if err := s.tracedRolloutPass(ctx, p.name, now, p.run); err != nil {
			portal.LogImageStep(ctx, slog.LevelWarn, "rollout pass failed: "+p.name, portal.ImageLogFields{
				Actor: portal.ImageActorSystem, Code: portal.ImageErrCode(err),
			})
		}
	}
}

// tracedRolloutPass runs one pass under its own span, named after the pass
// (gateway.WorkloadImageRollout.<name>), so every pass, the reference import
// that is no portal.API method included, has one span whose children are the
// spans of the portal calls it makes. It is kept on all eight passes, not
// only the import: the seven portal passes also have a decorator span
// (portal.Service.<Method>), which nests under this one, so a pass is one
// trace root. A failed pass is recorded on it.
func (s *Server) tracedRolloutPass(ctx context.Context, name string, now time.Time, run func(context.Context, time.Time) error) error {
	ctx, span := tracing.Start(ctx, "gateway.WorkloadImageRollout."+name)
	defer span.End()
	err := run(ctx, now)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "pass failed")
	}
	return err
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
