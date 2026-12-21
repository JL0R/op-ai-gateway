// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestRuntimeSpecProcessLive: the reset's live check reads EVERY status row of
// the spec on the server -- a replicable spec publishes one per instance, and a
// burst instance that runs while instance 0 is stopped still writes its
// measurements back on the next sample. The live states are the agent's
// states with a process (starting, running, draining); a row with a process id
// counts too, whatever its state.
func TestRuntimeSpecProcessLive(t *testing.T) {
	cases := []struct {
		name string
		rows []RuntimeStatusDTO
		want bool
	}{
		{"instance 1 running behind a stopped instance 0", []RuntimeStatusDTO{{SpecID: "s1", Instance: 0, State: "stopped"}, {SpecID: "s1", Instance: 1, State: "running"}}, true},
		{"starting", []RuntimeStatusDTO{{SpecID: "s1", State: "starting"}}, true},
		{"draining", []RuntimeStatusDTO{{SpecID: "s1", State: "draining"}}, true},
		{"start_failed with its process still up", []RuntimeStatusDTO{{SpecID: "s1", State: "start_failed", PID: 4242}}, true},
		{"no process in any row", []RuntimeStatusDTO{{SpecID: "s1", Instance: 0, State: "stopped"}, {SpecID: "s1", Instance: 1, State: "crashed"}, {SpecID: "s1", Instance: 2, State: "not_permitted"}}, false},
		{"another spec running", []RuntimeStatusDTO{{SpecID: "s1", State: "stopped"}, {SpecID: "s2", State: "running", PID: 7}}, false},
		{"no rows", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewTestServer()
			srv.RuntimeStatus.publish("srv_live", tc.rows)
			if got := srv.RuntimeSpecProcessLive("srv_live", "s1"); got != tc.want {
				t.Fatalf("RuntimeSpecProcessLive = %v, want %v", got, tc.want)
			}
		})
	}

	srv := NewTestServer()
	srv.RuntimeStatus.publish("srv_live", []RuntimeStatusDTO{{SpecID: "s1", State: "running"}})
	if srv.RuntimeSpecProcessLive("srv_unknown", "s1") {
		t.Fatal("RuntimeSpecProcessLive on a server that never reported = true, want false")
	}
}

func postResetMeasurements(srv *Server, method string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, newJSONRequest(method, "/api/portal/mappings/"+actionMapping+"/runtime-spec/reset-measurements", ""))
	return rec
}

// TestPortalResetRuntimeSpecMeasurementsEndpoint runs the real route, handler,
// portal service and runtime-status registry: POST clears the agent-owned
// figures and answers the refreshed runtime spec; any other method is 405
// with Allow: POST; a live process of the spec is a 409 with the stable code.
func TestPortalResetRuntimeSpecMeasurementsEndpoint(t *testing.T) {
	ctx := context.Background()
	srv := NewTestServer()
	seedRuntimeAction(t, srv)
	svc, ok := srv.Portal.(*portal.Service)
	if !ok {
		t.Fatalf("test server's portal is %T, want *portal.Service", srv.Portal)
	}
	svc.SetRuntimeSpecProcessLiveHook(srv.RuntimeSpecProcessLive)
	if err := srv.Routes.SetRuntimeSpecGPUs(ctx, actionSpec, []routing.RuntimeSpecGPU{{SpecID: actionSpec, GPUIndex: 0, VRAMEstimateMB: 8000}}); err != nil {
		t.Fatalf("SetRuntimeSpecGPUs: %v", err)
	}
	seed := func() {
		t.Helper()
		if err := srv.Routes.UpdateRuntimeSpecRAMMeasured(ctx, actionSpec, 9000); err != nil {
			t.Fatalf("UpdateRuntimeSpecRAMMeasured: %v", err)
		}
		if err := srv.Routes.UpdateRuntimeSpecStartupMeasured(ctx, actionSpec, 42000); err != nil {
			t.Fatalf("UpdateRuntimeSpecStartupMeasured: %v", err)
		}
		if err := srv.Routes.UpdateRuntimeSpecGPUMeasured(ctx, actionSpec, routing.GPUKey{Index: 0}, 12000); err != nil {
			t.Fatalf("UpdateRuntimeSpecGPUMeasured: %v", err)
		}
	}
	seed()

	rec := postResetMeasurements(srv, http.MethodGet)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET = %d (Allow %q), want 405 with Allow: POST", rec.Code, rec.Header().Get("Allow"))
	}

	actionRows(srv, "0:stopped", "1:running")
	rec = postResetMeasurements(srv, http.MethodPost)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST with a live instance = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if code := decodeErrorCode(t, rec.Body.Bytes()); code != "runtime_spec.measurements_reset_while_running" {
		t.Fatalf("POST with a live instance code = %q, want runtime_spec.measurements_reset_while_running", code)
	}
	spec, _, err := srv.Routes.RuntimeSpecByMapping(ctx, actionMapping)
	if err != nil {
		t.Fatalf("RuntimeSpecByMapping: %v", err)
	}
	if spec.RAMMeasuredMB != 9000 || spec.StartupMeasuredMS != 42000 {
		t.Fatalf("a refused reset changed the stored spec: ram %d startup %d", spec.RAMMeasuredMB, spec.StartupMeasuredMS)
	}

	actionRows(srv, "0:stopped", "1:stopped")
	rec = postResetMeasurements(srv, http.MethodPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var dto portal.RuntimeSpecDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	if dto.ID != actionSpec || dto.MappingID != actionMapping {
		t.Fatalf("answer is spec %q on %q, want %q on %q", dto.ID, dto.MappingID, actionSpec, actionMapping)
	}
	if dto.RAMMeasuredMB != 0 || dto.StartupMeasuredMS != 0 || len(dto.GPUs) != 1 || dto.GPUs[0].VRAMMeasuredMB != 0 {
		t.Fatalf("answer after reset = ram %d startup %d gpus %+v, want every measurement 0", dto.RAMMeasuredMB, dto.StartupMeasuredMS, dto.GPUs)
	}
	if dto.GPUs[0].VRAMEstimateMB != 8000 {
		t.Fatalf("vram_estimate_mb = %d after reset, want the operator's 8000 untouched", dto.GPUs[0].VRAMEstimateMB)
	}
}
