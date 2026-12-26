// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"testing"
	"time"
)

// filesLoopFake records what one files-loop pass did.
type filesLoopFake struct {
	now        time.Time
	moduleErr  error
	list       []store.FileArea
	failing    map[string]bool
	sweeps     []time.Time
	purged     []string
	compacted  []string
	marked     []string
	markedAt   []time.Time
	retentions []areas.Retention
	logs       bytes.Buffer
}

func (f *filesLoopFake) deps() filesLoopDeps {
	return filesLoopDeps{
		module: func(context.Context) error { return f.moduleErr },
		sweep: func(ctx context.Context, now time.Time, purge func(context.Context, portal.AreaAccess) error) error {
			f.sweeps = append(f.sweeps, now)
			return purge(ctx, portal.AreaAccess{Area: store.FileArea{ID: "far_purge"}})
		},
		purge: func(_ context.Context, a portal.AreaAccess) error {
			f.purged = append(f.purged, a.Area.ID)
			return nil
		},
		areas: func(context.Context) ([]store.FileArea, error) { return f.list, nil },
		compact: func(_ context.Context, id string, now time.Time, r areas.Retention) (areas.CompactResult, error) {
			if !now.Equal(f.now) {
				return areas.CompactResult{}, errors.New("compaction ran with another clock")
			}
			f.retentions = append(f.retentions, r)
			f.compacted = append(f.compacted, id)
			if f.failing[id] {
				return areas.CompactResult{}, areas.ErrUnavailable
			}
			return areas.CompactResult{CheckpointSeq: 7, DroppedEntries: 3, DeletedChunks: 2}, nil
		},
		mark: func(_ context.Context, id string, at time.Time) error {
			f.marked = append(f.marked, id)
			f.markedAt = append(f.markedAt, at)
			return nil
		},
		now: func() time.Time { return f.now },
		log: slog.New(slog.NewTextHandler(&f.logs, nil)),
	}
}

func TestFilesLoopSkipsWhileModuleOff(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for _, off := range []error{portal.ErrFilesModuleDisabled, portal.ErrStorageModuleDisabled} {
		f := &filesLoopFake{now: now, moduleErr: off, list: []store.FileArea{{ID: "far_due", CreatedAt: now.Add(-48 * time.Hour)}}}
		filesLoopPass(context.Background(), f.deps())
		if len(f.sweeps) != 0 || len(f.compacted) != 0 || len(f.marked) != 0 || f.logs.Len() != 0 {
			t.Fatalf("module off (%v): sweeps %v, compacted %v, marked %v, logs %q", off, f.sweeps, f.compacted, f.marked, f.logs.String())
		}
	}
}

func TestFilesLoopCompactsDueAreasOnly(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { ts := now.Add(-d); return &ts }
	const name = "Quarterly secret plans"
	keepHour := int64(3600)
	f := &filesLoopFake{now: now, failing: map[string]bool{"far_failing": true}, list: []store.FileArea{
		{ID: "far_never", Name: name, CreatedAt: now.Add(-48 * time.Hour)},
		{ID: "far_new", Name: name, CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "far_recent", Name: name, CreatedAt: now.Add(-10 * 24 * time.Hour), LastCompactedAt: at(23 * time.Hour)},
		{ID: "far_old", Name: name, CreatedAt: now.Add(-10 * 24 * time.Hour), LastCompactedAt: at(25 * time.Hour), RetentionAllSeconds: &keepHour},
		{ID: "far_busy", Name: name, LastCompactedAt: at(time.Hour), EntriesSinceCheckpoint: 10_000},
		{ID: "far_almost", Name: name, LastCompactedAt: at(time.Hour), EntriesSinceCheckpoint: 9_999},
		{ID: "far_deleted", Name: name, LastCompactedAt: at(48 * time.Hour), DeletedAt: at(time.Hour)},
		{ID: "far_failing", Name: name, LastCompactedAt: at(48 * time.Hour)},
	}}
	filesLoopPass(context.Background(), f.deps())

	// Each area compacts with its own retention, the defaults filling in.
	custom := areas.Retention{All: time.Hour, Hourly: areas.DefaultRetention.Hourly, Daily: areas.DefaultRetention.Daily}
	if want := []areas.Retention{areas.DefaultRetention, custom, areas.DefaultRetention, areas.DefaultRetention}; !slices.Equal(f.retentions, want) {
		t.Fatalf("retentions %v, want %v", f.retentions, want)
	}
	if len(f.sweeps) != 1 || !f.sweeps[0].Equal(now) || !slices.Equal(f.purged, []string{"far_purge"}) {
		t.Fatalf("sweeps %v, purged %v; want one sweep at now through the purge", f.sweeps, f.purged)
	}
	if want := []string{"far_never", "far_old", "far_busy", "far_failing"}; !slices.Equal(f.compacted, want) {
		t.Fatalf("compacted %v, want %v", f.compacted, want)
	}
	if want := []string{"far_never", "far_old", "far_busy"}; !slices.Equal(f.marked, want) {
		t.Fatalf("marked %v, want %v (a failed compaction is not marked)", f.marked, want)
	}
	for _, ts := range f.markedAt {
		if !ts.Equal(now) {
			t.Fatalf("marked at %v, want %v", ts, now)
		}
	}
	logs := f.logs.String()
	if !strings.Contains(logs, "far_failing") {
		t.Fatalf("the failed compaction was not logged with its area id: %q", logs)
	}
	if strings.Contains(logs, name) {
		t.Fatalf("the log names an area: %q", logs)
	}
}
