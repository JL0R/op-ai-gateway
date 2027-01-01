// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"op-ai-gateway/internal/portal"
	"slices"
	"testing"
	"time"
)

// rolloutPassCall is one pass the loop ran, with the time it was given.
type rolloutPassCall struct {
	pass string
	now  time.Time
}

// fakeRolloutPortal records the rollout passes in the order they run; the
// queued-switch pass fails.
type fakeRolloutPortal struct {
	portal.API
	calls chan rolloutPassCall
}

func (f *fakeRolloutPortal) ApplyQueuedImageSwitches(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"apply_queued", now}
	return errors.New("store down")
}

func (f *fakeRolloutPortal) AutoSwitchWorkloadImages(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"auto_switch", now}
	return nil
}

func (f *fakeRolloutPortal) ConfirmIdleImageSwitches(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"confirm_idle", now}
	return nil
}

func (f *fakeRolloutPortal) RollBackFailedImageSwitches(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"rollback_failed", now}
	return errors.New("store down")
}

func (f *fakeRolloutPortal) PreCopyWorkloadImages(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"pre_copy", now}
	return nil
}

func (f *fakeRolloutPortal) DetectWorkloadImageStalls(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"detect_stalls", now}
	return errors.New("store down")
}

func (f *fakeRolloutPortal) HealWorkloadImageDrift(_ context.Context, now time.Time) error {
	f.calls <- rolloutPassCall{"heal_drift", now}
	return nil
}

func TestRolloutLoopRunsPassesInOrder(t *testing.T) {
	fp := &fakeRolloutPortal{calls: make(chan rolloutPassCall, 16)}
	s := &Server{Portal: fp}
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.runWorkloadImageRollout(ctx, ticks)
		close(done)
	}()
	// Without an agent binary directory the reference import starts nothing.
	want := []string{"apply_queued", "auto_switch", "confirm_idle", "rollback_failed", "pre_copy", "detect_stalls", "heal_drift"}
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for round := range 2 {
		at := t0.Add(time.Duration(round) * workloadImageRolloutInterval)
		ticks <- at
		var got []string
		for range want {
			select {
			case c := <-fp.calls:
				if !c.now.Equal(at) {
					t.Fatalf("round %d: %s ran at %v, want %v", round, c.pass, c.now, at)
				}
				got = append(got, c.pass)
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d: passes %v", round, got)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("round %d: passes %v, want %v", round, got, want)
		}
	}
	cancel()
	<-done
	select {
	case c := <-fp.calls:
		t.Fatalf("a pass after the loop ended: %+v", c)
	default:
	}
}

func TestRolloutLoopWithoutPortal(t *testing.T) {
	s := &Server{}
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.runWorkloadImageRollout(ctx, ticks)
		close(done)
	}()
	cancel()
	<-done
}

func TestAgentSwitchWhenIdleWithoutHub(t *testing.T) {
	s := &Server{}
	ran := false
	applied, err := s.AgentSwitchWhenIdle("wlc_1", func() error { ran = true; return nil })
	if err != nil || !applied || !ran {
		t.Fatalf("applied %v, err %v, ran %v", applied, err, ran)
	}
}
