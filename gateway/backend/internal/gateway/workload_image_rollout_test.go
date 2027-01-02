// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-gateway/internal/logbuffer"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/tracing"
	"path/filepath"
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

// TestRolloutPassesHaveSpans: one loop pass, with the tracing installed
// through tracing.Setup and its in-memory log mirror, ends one span per
// pass method, from ApplyQueuedImageSwitches to DetectWorkloadImageStalls,
// including the import and the heal passes, whether or not a pass fails.
func TestRolloutPassesHaveSpans(t *testing.T) {
	logs := logbuffer.NewBuffer(64, logbuffer.LevelTrace)
	prev := slog.Default()
	slog.SetDefault(slog.New(logs.Handler(io.Discard)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	p, err := tracing.Setup(tracing.Options{Enabled: true, SampleRatio: 1}, logs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	fp := &fakeRolloutPortal{calls: make(chan rolloutPassCall, 16)}
	s := &Server{Portal: fp}
	s.workloadImageRolloutPass(context.Background(), time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))

	var got []string
	for _, r := range logs.Snapshot() {
		if r.Msg == "span" {
			got = append(got, fmt.Sprint(r.Attrs["span"]))
		}
	}
	want := []string{
		"gateway.WorkloadImageRollout.apply_queued",
		"gateway.WorkloadImageRollout.auto_switch",
		"gateway.WorkloadImageRollout.confirm_idle",
		"gateway.WorkloadImageRollout.rollback_failed",
		"gateway.WorkloadImageRollout.reference_import",
		"gateway.WorkloadImageRollout.pre_copy",
		"gateway.WorkloadImageRollout.detect_stalls",
		"gateway.WorkloadImageRollout.heal_drift",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("spans = %v\nwant %v", got, want)
	}
}

// TestReferenceImportHasItsOwnSpan: the import the pass starts runs in the
// background, past the pass's span, under a root span of its own
// (gateway.WorkloadImageImport), not as a child of the ended pass span
// (final review B-M5).
func TestReferenceImportHasItsOwnSpan(t *testing.T) {
	logs := logbuffer.NewBuffer(64, logbuffer.LevelTrace)
	prev := slog.Default()
	slog.SetDefault(slog.New(logs.Handler(io.Discard)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	p, err := tracing.Setup(tracing.Options{Enabled: true, SampleRatio: 1}, logs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	dir := t.TempDir()
	layout := writeTestLayout(t, filepath.Join(dir, "images", "agent-codex"), []byte("layer"))
	writeTestManifest(t, dir, "2027-01-01T10:00:00Z", layout.indexDigest)
	fp := &importRecordingPortal{}
	s := &Server{Portal: rolloutImportPortal{fp}, agentBinaryDir: dir}
	s.workloadImageRolloutPass(context.Background(), time.Now().UTC())
	spans := func() map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, r := range logs.Snapshot() {
			if r.Msg == "span" {
				out[fmt.Sprint(r.Attrs["span"])] = r.Attrs
			}
		}
		return out
	}
	deadline := time.Now().Add(5 * time.Second)
	for spans()["gateway.WorkloadImageImport"] == nil {
		if time.Now().After(deadline) {
			t.Fatalf("spans = %v", spans())
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := spans()
	imp, pass := got["gateway.WorkloadImageImport"], got["gateway.WorkloadImageRollout.reference_import"]
	if _, child := imp["parent_span_id"]; child || pass == nil || imp["trace_id"] == pass["trace_id"] {
		t.Fatalf("import span %v, pass span %v", imp, pass)
	}
}
