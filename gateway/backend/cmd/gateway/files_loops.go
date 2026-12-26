// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/gateway"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/store"
	"time"
)

// The files loop's cadence and its compaction triggers: an area compacts
// once 24 h passed since its last compaction (since its creation when it
// never compacted), or when 10,000 entries piled up since its checkpoint.
const (
	filesLoopInterval     = time.Hour
	filesCompactAfter     = 24 * time.Hour
	filesCompactAtEntries = 10_000
	filesLoopLogComponent = "files_loop"
)

// filesLoopDeps is what one files-loop pass works with; startFilesLoop wires
// it to the portal and the server's area client, tests to fakes.
type filesLoopDeps struct {
	// module is the files guard (portal.RequireFilesModule).
	module func(ctx context.Context) error
	// sweep is portal.SweepFileAreas; purge is what it purges with.
	sweep func(ctx context.Context, now time.Time, purge func(context.Context, portal.AreaAccess) error) error
	purge func(ctx context.Context, a portal.AreaAccess) error
	// areas lists the live areas, compact compacts one of them and mark
	// records a finished compaction.
	areas   func(ctx context.Context) ([]store.FileArea, error)
	compact func(ctx context.Context, areaID string, now time.Time, r areas.Retention) (areas.CompactResult, error)
	mark    func(ctx context.Context, areaID string, at time.Time) error
	now     func() time.Time
	log     *slog.Logger
}

// compactionDue reports whether a live area should compact at now.
func compactionDue(a *store.FileArea, now time.Time) bool {
	if a.DeletedAt != nil {
		return false
	}
	if a.EntriesSinceCheckpoint >= filesCompactAtEntries {
		return true
	}
	since := a.CreatedAt
	if a.LastCompactedAt != nil {
		since = *a.LastCompactedAt
	}
	return now.Sub(since) >= filesCompactAfter
}

// filesLoopPass is one hourly pass: the orphan and soft-delete sweep (with
// the purge of areas past their window), then the compaction of every due
// area with the area's own retention. It does nothing while the files module is off. Logs carry area ids
// and counts only: never an area's name, a chat or group title, or a path.
func filesLoopPass(ctx context.Context, d filesLoopDeps) {
	if d.module(ctx) != nil {
		return
	}
	now := d.now()
	if err := d.sweep(ctx, now, d.purge); err != nil {
		d.log.Warn("file area sweep failed", "component", filesLoopLogComponent, "error", err)
	}
	list, err := d.areas(ctx)
	if err != nil {
		d.log.Warn("listing file areas for compaction failed", "component", filesLoopLogComponent, "error", err)
		return
	}
	for i := range list {
		a := &list[i]
		if ctx.Err() != nil {
			return
		}
		if !compactionDue(a, now) {
			continue
		}
		res, err := d.compact(ctx, a.ID, now, gateway.FileAreaRetention(*a))
		if err != nil {
			d.log.Warn("file area compaction failed", "component", filesLoopLogComponent, "area_id", a.ID, "error", err)
			continue
		}
		if err := d.mark(ctx, a.ID, now); err != nil {
			d.log.Warn("recording a file area compaction failed", "component", filesLoopLogComponent, "area_id", a.ID, "error", err)
			continue
		}
		d.log.Info("file area compacted", "component", filesLoopLogComponent, "area_id", a.ID,
			"checkpoint_seq", res.CheckpointSeq, "dropped_entries", res.DroppedEntries,
			"deleted_chunks", res.DeletedChunks, "kept_recent_chunks", res.KeptRecent)
	}
}

// startFilesLoop runs the files loop hourly (no pass at startup) and
// returns its cancel, which waits for a running pass. A server without the
// portal or an area client has nothing to do.
func startFilesLoop(srv *gateway.Server) context.CancelFunc {
	if srv.Portal == nil || srv.Areas == nil {
		return func() {
			// Nothing was started, so there is nothing to cancel or wait for.
		}
	}
	d := filesLoopDeps{
		module: srv.Portal.RequireFilesModule,
		sweep:  srv.Portal.SweepFileAreas,
		purge:  srv.PurgeFileArea,
		areas:  srv.Portal.LiveFileAreas,
		// Compaction runs as the system (gateway.Server wraps the system
		// caller for it); purge takes its access directly.
		compact: srv.CompactFileArea,
		mark:    srv.Portal.MarkFileAreaCompacted,
		now:     func() time.Time { return time.Now().UTC() },
		log:     slog.Default(),
	}
	return startLoop(loopOpts{
		Interval: func() time.Duration { return filesLoopInterval },
		Pass:     func(ctx context.Context) { filesLoopPass(ctx, d) },
	})
}
