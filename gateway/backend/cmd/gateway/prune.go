// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"log"
	"op-ai-gateway/internal/portal"
	"time"
)

// capturePruneInterval is how often the retention job scans for expired captures.
const capturePruneInterval = time.Hour

// capturePruner is the store surface the capture retention loop needs.
// *store.SQLiteStore satisfies it via SystemSettings + PruneCaptures.
type capturePruner interface {
	SystemSettings(ctx context.Context) (map[string]string, error)
	PruneCaptures(ctx context.Context, olderThan time.Time) (int64, error)
}

// runCapturePruneLoop deletes captures past their retention window on a fixed
// interval, re-reading capture_retention_days each tick so a setting change takes
// effect without a restart. It returns when ctx is cancelled. Production has no
// graceful shutdown (main dies via log.Fatal on ListenAndServe, so defer cleanup
// never runs); clean stop-on-cancel is a test/embedded guarantee, and a stateless
// prune loop being killed by process exit is acceptable.
func runCapturePruneLoop(ctx context.Context, pruner capturePruner, interval time.Duration, now func() time.Time) {
	runLoop(ctx, loopOpts{
		Interval: func() time.Duration { return interval }, // fixed cadence: only the retention window is re-read each pass, inside pruneCapturesOnce
		Pass:     func(ctx context.Context) { pruneCapturesOnce(ctx, pruner, now()) },
	})
}

// startCapturePruneLoop launches runCapturePruneLoop in a goroutine and returns the
// cancel func that stops it. sqliteDeps (Task 5.4) calls this with the sqlite store
// and capturePruneInterval, folding the returned cancel into cleanup. It is a package
// var so the Task 5.4 test can substitute a countable fake pruner + a short interval
// and observe that the goroutine actually starts and stops.
var startCapturePruneLoop = func(pruner capturePruner, interval time.Duration) context.CancelFunc {
	return startCancellable(func(ctx context.Context) {
		runCapturePruneLoop(ctx, pruner, interval, func() time.Time { return time.Now().UTC() })
	})
}

// pruneCapturesOnce reads the current retention window and deletes captures older
// than it. Errors are logged and swallowed so the loop keeps running.
func pruneCapturesOnce(ctx context.Context, pruner capturePruner, now time.Time) {
	values, err := pruner.SystemSettings(ctx)
	if err != nil {
		log.Printf("capture prune: read system settings failed: %v", err)
		return
	}
	days := portal.CaptureRetentionDays(values)
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	deleted, err := pruner.PruneCaptures(ctx, cutoff)
	if err != nil {
		log.Printf("capture prune: %v", err)
		return
	}
	if deleted > 0 {
		log.Printf("capture prune: removed %d captures older than %s", deleted, cutoff.Format(time.RFC3339))
	}
}

// telemetryPruneInterval is how often the telemetry retention job scans for
// expired rich telemetry samples.
const telemetryPruneInterval = time.Hour

// telemetryPruner is the store surface the telemetry retention loop needs.
// *store.SQLStore satisfies it via PruneTelemetrySamples, PruneBenchmarkRuns and
// PruneRPCSessions (all three share the telemetry retention window: the closed
// RPC cluster sessions are telemetry-derived records the energy accounting reads
// for the same window) and PruneServerAvailabilitySamples (its own, longer
// availability retention window).
type telemetryPruner interface {
	PruneTelemetrySamples(ctx context.Context, before time.Time) error
	PruneBenchmarkRuns(ctx context.Context, before time.Time) error
	PruneRPCSessions(ctx context.Context, before time.Time) error
	PruneServerAvailabilitySamples(ctx context.Context, before time.Time) error
}

// runTelemetryPruneLoop deletes telemetry samples past the retention window on a
// fixed interval. Unlike the capture loop, the retention window is a fixed config
// value (OP_AI_GATEWAY_TELEMETRY_RETENTION_HOURS), not a live system setting, so it
// is captured once at startup rather than re-read each tick. It returns when ctx is
// cancelled (see runCapturePruneLoop's note on shutdown semantics).
func runTelemetryPruneLoop(ctx context.Context, pruner telemetryPruner, retention, availabilityRetention, interval time.Duration, now func() time.Time) {
	runLoop(ctx, loopOpts{
		Interval: func() time.Duration { return interval }, // fixed cadence: retention windows are startup-captured, not re-read
		Pass:     func(ctx context.Context) { pruneTelemetryOnce(ctx, pruner, retention, availabilityRetention, now()) },
	})
}

// startTelemetryPruneLoop launches runTelemetryPruneLoop in a goroutine and returns
// the cancel func that stops it. sqliteDeps/postgresDeps call this with the SQL
// store, the configured retention, and telemetryPruneInterval, folding the returned
// cancel into cleanup. It is a package var so a test can substitute a countable fake
// pruner + a short interval.
var startTelemetryPruneLoop = func(pruner telemetryPruner, retention, availabilityRetention, interval time.Duration) context.CancelFunc {
	return startCancellable(func(ctx context.Context) {
		runTelemetryPruneLoop(ctx, pruner, retention, availabilityRetention, interval, func() time.Time { return time.Now().UTC() })
	})
}

// pruneTelemetryOnce deletes telemetry/benchmark samples and closed RPC cluster
// sessions older than the telemetry retention window and availability samples
// older than their own (typically longer) retention window. Each block is
// independently guarded: a non-positive retention disables just that block, so
// the two windows are decoupled. Errors are logged and swallowed so the loop
// keeps running.
func pruneTelemetryOnce(ctx context.Context, pruner telemetryPruner, retention, availabilityRetention time.Duration, now time.Time) {
	if retention > 0 {
		cutoff := now.Add(-retention)
		if err := pruner.PruneTelemetrySamples(ctx, cutoff); err != nil {
			log.Printf("telemetry prune: %v", err)
		}
		if err := pruner.PruneBenchmarkRuns(ctx, cutoff); err != nil {
			log.Printf("benchmark prune: %v", err)
		}
		if err := pruner.PruneRPCSessions(ctx, cutoff); err != nil {
			log.Printf("rpc session prune: %v", err)
		}
	}
	if availabilityRetention > 0 {
		if err := pruner.PruneServerAvailabilitySamples(ctx, now.Add(-availabilityRetention)); err != nil {
			log.Printf("availability prune: %v", err)
		}
	}
}

// mcpCallPruneInterval and mcpImagePruneInterval are the MCP sweeper cadences:
// tool-call records daily (the window is days), expired image ids hourly (their
// lifetime is hours).
const (
	mcpCallPruneInterval  = 24 * time.Hour
	mcpImagePruneInterval = time.Hour
)

// mcpPruner is the store surface of the two MCP sweepers.
type mcpPruner interface {
	SystemSettings(ctx context.Context) (map[string]string, error)
	PruneMcpToolCalls(ctx context.Context, before time.Time) (int64, error)
	PruneExpiredMcpImages(ctx context.Context, now time.Time) (int64, error)
	PruneOAuth(ctx context.Context, now time.Time) (int64, error)
	PruneOAuthClients(ctx context.Context, unusedBefore time.Time) (int64, error)
	PruneOAuthGrants(ctx context.Context, now, createdBefore time.Time) (int64, error)
}

// oauthClientUnusedFor is how long a registered OAuth client may sit unused
// before the daily sweep deletes it (MCP Gateway §17.2).
const oauthClientUnusedFor = 30 * 24 * time.Hour

// oauthGrantSweepGrace spares a grant younger than this from the dead-grant
// sweep: the code exchange stores the grant before its tokens, so a fresh grant
// without tokens may be one whose exchange is still running.
const oauthGrantSweepGrace = time.Hour

// The OAuth sweeper cadences: expired codes and tokens hourly (their lifetimes
// are minutes to days), dead grants and unused clients daily.
const (
	oauthTokenPruneInterval  = time.Hour
	oauthClientPruneInterval = 24 * time.Hour
)

// startMcpPruneLoops launches the tool-call retention loop and the expired
// image-id loop and returns one cancel stopping both. A package var so a test can
// observe the wiring.
var startMcpPruneLoops = func(p mcpPruner) context.CancelFunc {
	cancelCalls := startCancellable(func(ctx context.Context) {
		runLoop(ctx, loopOpts{
			// Immediate: a gateway restarted more often than daily must still prune.
			Immediate: true,
			Interval:  func() time.Duration { return mcpCallPruneInterval },
			Pass:      func(ctx context.Context) { pruneMcpCallsOnce(ctx, p, time.Now().UTC()) },
		})
	})
	cancelImages := startCancellable(func(ctx context.Context) {
		runLoop(ctx, loopOpts{
			Immediate: true,
			Interval:  func() time.Duration { return mcpImagePruneInterval },
			Pass:      func(ctx context.Context) { pruneMcpImagesOnce(ctx, p, time.Now().UTC()) },
		})
	})
	// Expired authorization codes and tokens hourly, dead grants and unused
	// clients daily.
	cancelOAuth := startCancellable(func(ctx context.Context) {
		runLoop(ctx, loopOpts{
			Immediate: true,
			Interval:  func() time.Duration { return oauthTokenPruneInterval },
			Pass:      func(ctx context.Context) { pruneOAuthOnce(ctx, p, time.Now().UTC()) },
		})
	})
	cancelOAuthClients := startCancellable(func(ctx context.Context) {
		runLoop(ctx, loopOpts{
			Immediate: true,
			Interval:  func() time.Duration { return oauthClientPruneInterval },
			Pass:      func(ctx context.Context) { pruneOAuthClientsOnce(ctx, p, time.Now().UTC()) },
		})
	})
	return func() {
		cancelCalls()
		cancelImages()
		cancelOAuth()
		cancelOAuthClients()
	}
}

// pruneOAuthOnce deletes the expired OAuth codes and tokens. Errors are logged
// and swallowed.
func pruneOAuthOnce(ctx context.Context, p mcpPruner, now time.Time) {
	deleted, err := p.PruneOAuth(ctx, now)
	if err != nil {
		log.Printf("oauth prune: %v", err)
		return
	}
	if deleted > 0 {
		log.Printf("oauth prune: removed %d expired codes and tokens", deleted)
	}
}

// pruneOAuthClientsOnce is the daily OAuth pass: it first deletes the dead
// grants (no access or refresh token unexpired, so the client can neither call
// /mcp nor refresh), then the clients unused for 30 days, so a client only a
// dead grant kept goes in the same pass. Errors are logged and swallowed; a
// failed grant sweep does not stop the client sweep.
func pruneOAuthClientsOnce(ctx context.Context, p mcpPruner, now time.Time) {
	grants, err := p.PruneOAuthGrants(ctx, now, now.Add(-oauthGrantSweepGrace))
	switch {
	case err != nil:
		log.Printf("oauth grant prune: %v", err)
	case grants > 0:
		log.Printf("oauth grant prune: removed %d grants without a live token", grants)
	}
	deleted, err := p.PruneOAuthClients(ctx, now.Add(-oauthClientUnusedFor))
	if err != nil {
		log.Printf("oauth client prune: %v", err)
		return
	}
	if deleted > 0 {
		log.Printf("oauth client prune: removed %d clients unused for 30 days", deleted)
	}
}

// pruneMcpCallsOnce deletes MCP tool-call records older than the current
// mcp_call_retention_days (re-read each pass). Errors are logged and swallowed.
func pruneMcpCallsOnce(ctx context.Context, p mcpPruner, now time.Time) {
	values, err := p.SystemSettings(ctx)
	if err != nil {
		log.Printf("mcp call prune: read system settings failed: %v", err)
		return
	}
	cutoff := now.Add(-time.Duration(portal.McpCallRetentionDays(values)) * 24 * time.Hour)
	deleted, err := p.PruneMcpToolCalls(ctx, cutoff)
	if err != nil {
		log.Printf("mcp call prune: %v", err)
		return
	}
	if deleted > 0 {
		log.Printf("mcp call prune: removed %d tool-call records older than %s", deleted, cutoff.Format(time.RFC3339))
	}
}

// pruneMcpImagesOnce deletes image ids whose lifetime has ended. Errors are
// logged and swallowed.
func pruneMcpImagesOnce(ctx context.Context, p mcpPruner, now time.Time) {
	deleted, err := p.PruneExpiredMcpImages(ctx, now)
	if err != nil {
		log.Printf("mcp image prune: %v", err)
		return
	}
	if deleted > 0 {
		log.Printf("mcp image prune: removed %d expired image ids", deleted)
	}
}

// mcpKeyRotationInterval is how often the MCP signing key is checked for
// rotation: daily (the key lives 90 days).
const mcpKeyRotationInterval = 24 * time.Hour

// mcpKeyRotator is the portal surface of the signing-key rotation loop.
type mcpKeyRotator interface {
	RotateMcpSigningKeyIfDue(ctx context.Context, now time.Time) error
}

// startMcpKeyRotationLoop launches the daily rotation check and returns its
// cancel. It runs regardless of the module switch, like the MCP sweepers. A
// package var so a test can observe the wiring.
var startMcpKeyRotationLoop = func(r mcpKeyRotator) context.CancelFunc {
	return startCancellable(func(ctx context.Context) {
		runLoop(ctx, loopOpts{
			// Immediate: a gateway restarted more often than daily must still check.
			Immediate: true,
			Interval:  func() time.Duration { return mcpKeyRotationInterval },
			Pass:      func(ctx context.Context) { rotateMcpKeyOnce(ctx, r, time.Now().UTC()) },
		})
	})
}

// rotateMcpKeyOnce runs one rotation check; errors are logged and swallowed so
// the loop keeps running.
func rotateMcpKeyOnce(ctx context.Context, r mcpKeyRotator, now time.Time) {
	if err := r.RotateMcpSigningKeyIfDue(ctx, now); err != nil {
		log.Printf("mcp signing key rotation: %v", err)
	}
}
