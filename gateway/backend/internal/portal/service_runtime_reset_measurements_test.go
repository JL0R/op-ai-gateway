// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// seedRuntimeSpecMeasurements writes agent measurements onto the fixture's
// spec the way the telemetry write-back does (RAM, startup, and VRAM on every
// GPU row), so a reset has something to clear.
func seedRuntimeSpecMeasurements(t *testing.T, svc *Service, spec RuntimeSpecDTO) {
	t.Helper()
	ctx := context.Background()
	if err := svc.routes.UpdateRuntimeSpecRAMMeasured(ctx, spec.ID, 9000); err != nil {
		t.Fatalf("UpdateRuntimeSpecRAMMeasured: %v", err)
	}
	if err := svc.routes.UpdateRuntimeSpecStartupMeasured(ctx, spec.ID, 42000); err != nil {
		t.Fatalf("UpdateRuntimeSpecStartupMeasured: %v", err)
	}
	for _, g := range spec.GPUs {
		if err := svc.routes.UpdateRuntimeSpecGPUMeasured(ctx, spec.ID, routing.GPUKey{Vendor: g.Vendor, Index: g.Index}, 20000); err != nil {
			t.Fatalf("UpdateRuntimeSpecGPUMeasured(%d): %v", g.Index, err)
		}
	}
}

// requireMeasurements asserts the stored spec's three agent-owned figures
// (RAM, startup, VRAM on every GPU row) all equal the given values, and that
// the operator's estimates are the fixture's.
func requireMeasurements(t *testing.T, dto RuntimeSpecDTO, ramMB int, startupMS int64, vramMB int) {
	t.Helper()
	if dto.RAMMeasuredMB != ramMB {
		t.Fatalf("ram_measured_mb = %d, want %d", dto.RAMMeasuredMB, ramMB)
	}
	if dto.StartupMeasuredMS != startupMS {
		t.Fatalf("startup_measured_ms = %d, want %d", dto.StartupMeasuredMS, startupMS)
	}
	if len(dto.GPUs) != 2 {
		t.Fatalf("gpus = %+v, want the fixture's two rows", dto.GPUs)
	}
	for _, g := range dto.GPUs {
		if g.VRAMMeasuredMB != vramMB {
			t.Fatalf("gpu %d vram_measured_mb = %d, want %d", g.Index, g.VRAMMeasuredMB, vramMB)
		}
		if g.VRAMEstimateMB != 18000 {
			t.Fatalf("gpu %d vram_estimate_mb = %d, want the operator's 18000 untouched", g.Index, g.VRAMEstimateMB)
		}
	}
	if dto.RAMEstimateMB != 6144 {
		t.Fatalf("ram_estimate_mb = %d, want the operator's 6144 untouched", dto.RAMEstimateMB)
	}
}

// TestResetRuntimeSpecMeasurementsClearsAndPushes: a stale measurement
// overrides a lower operator estimate in the pushed demand (max(measured,
// estimate)), and the measured fields are read-only on the PUT. The reset
// clears all three agent-owned figures, keeps the estimates, returns the same
// document a GET would, and pushes the new runtime config to the agent once.
func TestResetRuntimeSpecMeasurementsClearsAndPushes(t *testing.T) {
	ctx := context.Background()
	svc, calls, serverID, spec := benchmarkSpecFixture(t)
	seedRuntimeSpecMeasurements(t, svc, spec)
	before, err := svc.GetRuntimeSpec(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("GetRuntimeSpec: %v", err)
	}
	requireMeasurements(t, before, 9000, 42000, 20000)
	notifiedBefore := len(calls())

	got, err := svc.ResetRuntimeSpecMeasurements(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("ResetRuntimeSpecMeasurements: %v", err)
	}
	requireMeasurements(t, got, 0, 0, 0)
	if !got.Configured || got.ID != spec.ID || got.MappingID != spec.MappingID {
		t.Fatalf("returned DTO identity = configured %v id %q mapping %q, want the spec %q on %q", got.Configured, got.ID, got.MappingID, spec.ID, spec.MappingID)
	}
	if got.Role == "" {
		t.Fatal("returned DTO carries no role; want the same document GetRuntimeSpec returns")
	}

	stored, err := svc.GetRuntimeSpec(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("GetRuntimeSpec after reset: %v", err)
	}
	requireMeasurements(t, stored, 0, 0, 0)

	pushed := calls()[notifiedBefore:]
	if len(pushed) != 1 || pushed[0] != serverID {
		t.Fatalf("runtime-changed calls after reset = %v, want exactly [%s]", pushed, serverID)
	}
}

// TestResetRuntimeSpecMeasurementsRefusedWhileLive: with a live process the
// next telemetry sample writes the values straight back, so the reset would
// look like it worked and do nothing. It is refused, writes nothing and
// notifies nobody. The hook is asked about this spec on this server.
func TestResetRuntimeSpecMeasurementsRefusedWhileLive(t *testing.T) {
	ctx := context.Background()
	svc, calls, serverID, spec := benchmarkSpecFixture(t)
	seedRuntimeSpecMeasurements(t, svc, spec)
	notifiedBefore := len(calls())
	var askedServer, askedSpec string
	svc.SetRuntimeSpecProcessLiveHook(func(server, specID string) bool {
		askedServer, askedSpec = server, specID
		return true
	})

	if _, err := svc.ResetRuntimeSpecMeasurements(ctx, ownerToken(), spec.MappingID); !errors.Is(err, ErrRuntimeSpecProcessLive) {
		t.Fatalf("ResetRuntimeSpecMeasurements err = %v, want ErrRuntimeSpecProcessLive", err)
	}
	if askedServer != serverID || askedSpec != spec.ID {
		t.Fatalf("live hook asked about (%q, %q), want (%q, %q)", askedServer, askedSpec, serverID, spec.ID)
	}
	stored, err := svc.GetRuntimeSpec(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("GetRuntimeSpec: %v", err)
	}
	requireMeasurements(t, stored, 9000, 42000, 20000)
	if got := len(calls()); got != notifiedBefore {
		t.Fatalf("a refused reset notified the agent: %d calls, want %d", got, notifiedBefore)
	}
}

// TestResetRuntimeSpecMeasurementsNotLiveWithAHookSayingNo: a hook that says
// "not live" (another spec's process, say) lets the reset through.
func TestResetRuntimeSpecMeasurementsNotLiveWithAHookSayingNo(t *testing.T) {
	ctx := context.Background()
	svc, _, _, spec := benchmarkSpecFixture(t)
	seedRuntimeSpecMeasurements(t, svc, spec)
	svc.SetRuntimeSpecProcessLiveHook(func(_, specID string) bool { return specID != spec.ID })

	got, err := svc.ResetRuntimeSpecMeasurements(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("ResetRuntimeSpecMeasurements: %v", err)
	}
	requireMeasurements(t, got, 0, 0, 0)
}

// TestResetRuntimeSpecMeasurementsRefusedWhileBenchmarking: a benchmark run
// holding the server is measuring; clearing figures under it is refused the
// same way the PUT is.
func TestResetRuntimeSpecMeasurementsRefusedWhileBenchmarking(t *testing.T) {
	ctx := context.Background()
	svc, calls, serverID, spec := benchmarkSpecFixture(t)
	seedRuntimeSpecMeasurements(t, svc, spec)
	notifiedBefore := len(calls())
	svc.SetBenchmarkReservationHook(func(id string) bool { return id == serverID })

	if _, err := svc.ResetRuntimeSpecMeasurements(ctx, ownerToken(), spec.MappingID); !errors.Is(err, ErrRuntimeSpecServerBenchmarking) {
		t.Fatalf("ResetRuntimeSpecMeasurements err = %v, want ErrRuntimeSpecServerBenchmarking", err)
	}
	stored, err := svc.GetRuntimeSpec(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("GetRuntimeSpec: %v", err)
	}
	requireMeasurements(t, stored, 9000, 42000, 20000)
	if got := len(calls()); got != notifiedBefore {
		t.Fatalf("a refused reset notified the agent: %d calls, want %d", got, notifiedBefore)
	}
}

// TestResetRuntimeSpecMeasurementsNoSpec: a mapping without a launch spec has
// nothing to reset.
func TestResetRuntimeSpecMeasurementsNoSpec(t *testing.T) {
	ctx := context.Background()
	svc, calls, _, spec := benchmarkSpecFixture(t)
	if err := svc.DeleteRuntimeSpec(ctx, ownerToken(), spec.MappingID); err != nil {
		t.Fatalf("DeleteRuntimeSpec: %v", err)
	}
	notifiedBefore := len(calls())

	if _, err := svc.ResetRuntimeSpecMeasurements(ctx, ownerToken(), spec.MappingID); !errors.Is(err, ErrRuntimeSpecNotFound) {
		t.Fatalf("ResetRuntimeSpecMeasurements err = %v, want ErrRuntimeSpecNotFound", err)
	}
	if got := len(calls()); got != notifiedBefore {
		t.Fatalf("a reset with no spec notified the agent: %d calls, want %d", got, notifiedBefore)
	}
}

// TestResetRuntimeSpecMeasurementsForeignMapping: a principal with no claim
// to the mapping gets exactly the error the PUT gives it, learns nothing
// about the server behind it (the benchmark and live checks come after
// authorization), and changes nothing.
func TestResetRuntimeSpecMeasurementsForeignMapping(t *testing.T) {
	ctx := context.Background()
	svc, _, _, spec := benchmarkSpecFixture(t)
	seedRuntimeSpecMeasurements(t, svc, spec)
	svc.SetBenchmarkReservationHook(func(string) bool { return true })
	svc.SetRuntimeSpecProcessLiveHook(func(string, string) bool { return true })

	_, putErr := svc.PutRuntimeSpec(ctx, otherToken(), spec.MappingID, putRequestFromDTO(spec))
	if putErr == nil {
		t.Fatal("PutRuntimeSpec by a foreign principal succeeded; the fixture assumption is broken")
	}
	_, err := svc.ResetRuntimeSpecMeasurements(ctx, otherToken(), spec.MappingID)
	if !errors.Is(err, putErr) || !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("ResetRuntimeSpecMeasurements err = %v, want the PUT's %v", err, putErr)
	}
	stored, err := svc.GetRuntimeSpec(ctx, ownerToken(), spec.MappingID)
	if err != nil {
		t.Fatalf("GetRuntimeSpec: %v", err)
	}
	requireMeasurements(t, stored, 9000, 42000, 20000)
}
