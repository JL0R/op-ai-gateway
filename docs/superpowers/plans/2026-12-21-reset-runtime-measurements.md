# Reset Runtime-Spec Measurements Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A portal button that clears a runtime spec's agent-measured RAM, VRAM and startup figures, so a stale measurement stops overriding the operator's estimate in admission.

**Architecture:** One new store method zeroes the three agent-owned columns (all three drivers). A portal-service method authorizes, refuses while a process of the spec is live (hook into the gateway's runtime-status registry) or a benchmark holds the server, writes, and pushes the runtime config. A new POST sub-route exposes it; `RuntimeAdminSection` gets a confirm-guarded button.

**Tech Stack:** Go (gateway backend, `internal/routing`, `internal/store`, `internal/portal`, `internal/gateway`), React/TypeScript/vitest (portal).

**Spec:** `docs/superpowers/specs/2026-12-21-reset-runtime-measurements-design.md`

## Global Constraints

- No agent change, no agent version bump.
- Endpoint: `POST /api/portal/mappings/{mappingID}/runtime-spec/reset-measurements`, 200 with the refreshed `RuntimeSpecDTO`.
- New stable error code: `runtime_spec.measurements_reset_while_running` (HTTP 409). Reused: `runtime_spec.server_benchmarking` (409), `runtime_spec.not_found` (404).
- "Live process": a status row in `starting`, `running` or `draining`, or with `pid > 0` (the agent has no `stopping` state; gateway `vramStatesWithProcess`).
- All three store drivers (memory/sqlite/postgres); verify the store task with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set (provision Postgres like CI).
- i18n keys added in German and English together.
- No `Co-Authored-By`/Claude trailer in commits.
- Go lint: `golangci-lint fmt --diff` + `run` per module must be clean; frontend: `npm run format:check`, `npm run lint`, `npm run build`, `npm test`.
- Generated tracing wrappers (`internal/tracing/routingstore_gen.go`, `internal/portal/api_tracing_gen.go`) are regenerated with `go generate ./internal/tracing/` (gowrap is installed at `~/go/bin/gowrap`), never hand-edited.

## Review Focus

- Replicable spec: several status rows, one `running`, others `stopped` → must refuse (any row live, not the representative row only).
- No agent connected / no status rows for the server → reset allowed (nothing will rewrite the values).
- Spec with GPU rows of two vendors (NVIDIA 0 and AMD 0) → every GPU row's `vram_measured_mb` zeroed, estimates untouched.
- Reset on a spec with nothing measured → 200, idempotent, still pushes.
- Operator estimates (`ram_estimate_mb`, each `vram_estimate_mb`) and every other spec field survive the reset byte for byte.

---

### Task 1: Store method `ResetRuntimeSpecMeasurements`

**Files:**
- Modify: `gateway/backend/internal/routing/store.go` (Store interface, next to `UpdateRuntimeSpecStartupMeasured`)
- Modify: `gateway/backend/internal/routing/memory_store.go` (next to `UpdateRuntimeSpecStartupMeasured`)
- Modify: `gateway/backend/internal/store/sqlite_runtime.go` (next to `UpdateRuntimeSpecStartupMeasured`; this store serves sqlite and postgres through the dialect seam)
- Regenerate: `gateway/backend/internal/tracing/routingstore_gen.go`
- Test: `gateway/backend/internal/store/routing_store_conformance_test.go`

**Interfaces:**
- Produces: `ResetRuntimeSpecMeasurements(ctx context.Context, specID string) error` on `routing.Store` — sets `ram_measured_mb = 0`, `startup_measured_ms = 0` on the spec row and `vram_measured_mb = 0` on every `agent_runtime_spec_gpus` row of the spec, atomically (one transaction in the SQL store, one lock hold in memory). `ErrNotFound` (the store package's / routing's existing sentinel, as `UpdateRuntimeSpecRAMMeasured` returns) when no spec has that id.

- [ ] **Step 1: Write the failing test** `TestRoutingStoreResetRuntimeSpecMeasurements` using `forEachRoutingStore`, seeded like `TestRoutingStoreRuntimeSpecRAM` (server/app/mapping), a spec with `RAMEstimateMB: 4096` and two GPU rows `{nvidia,0,est 8000}` and `{amd,0,est 6000}`. Then set measurements via `UpdateRuntimeSpecRAMMeasured(…, 9000)`, `UpdateRuntimeSpecStartupMeasured(…, 12000)`, `UpdateRuntimeSpecGPUMeasured` for both keys (9500, 7000). Assert:
  - absent id → `ErrNotFound`;
  - after reset: `RAMMeasuredMB == 0`, `StartupMeasuredMS == 0`, both GPU rows `VRAMMeasuredMB == 0`;
  - `RAMEstimateMB == 4096`, GPU estimates 8000/6000, `Binary` unchanged;
  - a second reset on the same spec returns nil (idempotent).
- [ ] **Step 2: Run it, expect a compile failure** — `cd gateway/backend && go test ./internal/store/ -run TestRoutingStoreResetRuntimeSpecMeasurements` → `undefined: ResetRuntimeSpecMeasurements`.
- [ ] **Step 3: Implement** the interface method (doc comment: agent-owned columns only, used by the portal's reset action), the memory store, and the SQL store (transaction: update spec row, `requireAffected`, then update GPU rows without requiring affected rows). Run `go generate ./internal/tracing/`.
- [ ] **Step 4: Run** the test on all drivers: `OP_AI_GATEWAY_TEST_POSTGRES_DSN=<dsn> go test ./internal/store/ -run 'TestRoutingStoreResetRuntimeSpecMeasurements|TestRoutingStoreRuntimeSpecRAM' -v` → PASS for memory, sqlite, postgres (postgres subtest must not be SKIPped). Also `go build ./...` and `go vet ./internal/...`.
- [ ] **Step 5: Commit** `feat(store): reset a runtime spec's agent measurements`.

### Task 2: Portal service, gateway endpoint, wiring, API docs

**Files:**
- Modify: `gateway/backend/internal/portal/service_runtime.go` (new method + error var, near `DeleteRuntimeSpec`)
- Modify: `gateway/backend/internal/portal/service.go` (hook field + setter next to `SetBenchmarkReservationHook`)
- Modify: `gateway/backend/internal/portal/api.go` (API interface) and regenerate `internal/portal/api_tracing_gen.go`
- Modify: `gateway/backend/internal/gateway/portal_mapping_endpoints.go` (route `parts == [id, "runtime-spec", "reset-measurements"]`)
- Modify: `gateway/backend/internal/gateway/portal_runtime_endpoints.go` (handler + error-table row)
- Modify: gateway method for the hook (new func in `internal/gateway/runtime_registry.go` or beside `runtimeStatusesForServer`) and `gateway/backend/cmd/gateway/main.go:453` area (wire the hook)
- Modify: `docs/architecture/reference/api-surface.md` (runtime-spec row), `docs/architecture/reference/openapi.yaml` (new path next to `/api/portal/mappings/{id}/runtime-spec`)
- Test: `gateway/backend/internal/portal/service_runtime_reset_measurements_test.go`, `gateway/backend/internal/gateway/portal_runtime_reset_measurements_test.go`

**Interfaces:**
- Consumes: `routing.Store.ResetRuntimeSpecMeasurements` (Task 1).
- Produces:
  - `func (s *Service) ResetRuntimeSpecMeasurements(ctx context.Context, principal auth.Token, mappingID string) (RuntimeSpecDTO, error)` — `authorizeMapping`; `ErrRuntimeSpecServerBenchmarking` if `serverIsBenchmarking`; `ErrRuntimeSpecNotFound` without a spec; `ErrRuntimeSpecProcessLive` if the hook says live; store reset; `s.notifyRuntimeChanged(server.ID)`; return the same DTO `GetRuntimeSpec` would.
  - `var ErrRuntimeSpecProcessLive = errors.New(...)` mapped to 409 `runtime_spec.measurements_reset_while_running`, message: "a process of this runtime spec is live; its next telemetry sample would write the measurements back — stop it first".
  - `func (s *Service) SetRuntimeSpecProcessLiveHook(fn func(serverID, specID string) bool)` — nil = never live.
  - `func (s *Server) RuntimeSpecProcessLive(serverID, specID string) bool` in package gateway — true when any `s.RuntimeStatus.statusSnapshot(serverID)` row with `SpecID == specID` has `State` in {starting, running, draining} or PID > 0.
  - HTTP: POST only (405 with `Allow: POST` otherwise), body ignored, 200 → DTO JSON.

- [ ] **Step 1: Write failing service tests** (memory store fixture like the existing runtime-spec service tests):
  - `TestResetRuntimeSpecMeasurementsClearsAndPushes`: measured RAM/startup/VRAM set → after call all 0, estimates kept, returned DTO shows 0s, runtime-changed hook called once with the server id.
  - `TestResetRuntimeSpecMeasurementsRefusedWhileLive`: hook returns true → `ErrRuntimeSpecProcessLive`, values unchanged, no push.
  - `TestResetRuntimeSpecMeasurementsRefusedWhileBenchmarking` → `ErrRuntimeSpecServerBenchmarking`.
  - `TestResetRuntimeSpecMeasurementsNoSpec` → `ErrRuntimeSpecNotFound`.
  - `TestResetRuntimeSpecMeasurementsForeignMapping`: a principal without access gets the same error `PutRuntimeSpec` gives for it.
- [ ] **Step 2: Write failing gateway tests**:
  - `TestRuntimeSpecProcessLive`: publish rows for spec `s1` (instance 0 `stopped`, instance 1 `running`) → true; only `stopped`/`crashed`/`not_permitted` → false; unknown server → false.
  - `TestPortalResetRuntimeSpecMeasurementsEndpoint`: POST → 200 with zeroed DTO; GET → 405; live row published → 409 with code `runtime_spec.measurements_reset_while_running`.
- [ ] **Step 3: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'ResetRuntimeSpecMeasurements|RuntimeSpecProcessLive'` → compile failures.
- [ ] **Step 4: Implement** service method, hook, error mapping, route, handler, gateway method, `main.go` wiring (`deps.SetRuntimeSpecProcessLiveHook(srv.RuntimeSpecProcessLive)` beside the benchmark hook); add the method to `portal.API` and run `go generate ./internal/tracing/`.
- [ ] **Step 5: Run** the focused tests → PASS; then `go test ./internal/portal/ ./internal/gateway/ ./cmd/...` and `go test ./internal/archtest/...` → PASS.
- [ ] **Step 6: Docs**: api-surface row (method, auth `gateway:use` + ownership, what it clears, the three refusals); openapi path with 200/404/405/409 responses reusing the runtime-spec DTO schema. Run `make lint-docs` → clean.
- [ ] **Step 7: Commit** `feat(portal): endpoint to reset a runtime spec's agent measurements`.

### Task 3: Portal button

**Files:**
- Modify: `gateway/frontend/src/api/runtime.ts` (`runtimeApi`: new `resetRuntimeSpecMeasurements`)
- Modify: `gateway/frontend/src/components/RuntimeAdminSection.tsx` (button + confirm near where the measured RAM/VRAM figures are shown, `ramMeasuredMb` state ~line 3055)
- Modify: `gateway/frontend/src/i18n.ts` (de + en)
- Test: `gateway/frontend/src/components/RuntimeAdminSection.test.tsx` (or a new focused `RuntimeAdminSection.resetMeasurements.test.tsx` following the file's existing setup)

**Interfaces:**
- Consumes: endpoint from Task 2.
- Produces: `resetRuntimeSpecMeasurements(mappingId: string): Promise<RuntimeSpec>` — POST to `/api/portal/mappings/${encodeURIComponent(mappingId)}/runtime-spec/reset-measurements`, same fetcher/CSRF handling as the existing runtime-spec calls.

Copy (exact):
- `runtimeSpecResetMeasurements`: de "Messungen zurücksetzen" / en "Reset measurements"
- `runtimeSpecResetMeasurementsConfirm`: de "Gemessenen RAM, VRAM und die Startzeit dieses Modells löschen? Bis zur nächsten Messung gilt wieder deine Schätzung. Braucht das Modell den Speicher wirklich, wird er beim nächsten Start erneut gemessen." / en "Clear this model's measured RAM, VRAM and startup time? Your estimate applies again until the next measurement. If the model really needs the memory, it is measured again at the next start."
- `runtimeSpecResetMeasurementsLive`: de "Nur möglich, solange das Modell nicht läuft." / en "Only possible while the model is not running."
- `runtimeSpecResetMeasurementsDone`: de "Messungen zurückgesetzt." / en "Measurements reset."

Behaviour: button shown only for a stored spec with at least one measured figure (`ram_measured_mb > 0`, any `vram_measured_mb > 0`, or `startup_measured_ms > 0`); disabled with the `…Live` hint as title/help text while the spec's live state (the editor's existing live status for the spec) is starting/running/draining (or pid > 0); click → existing confirm pattern in the file → API call → success toast + reload the spec into the form (measured fields then render the "not measured" em-dash); a 409 shows the server message as an error toast.

- [ ] **Step 1: Write failing tests**: (a) button absent when nothing is measured; (b) disabled while live state is `running`; (c) click + confirm calls POST to the exact URL and afterwards the measured RAM shows the em-dash; (d) cancel in the confirm sends nothing.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/RuntimeAdminSection` → new tests FAIL.
- [ ] **Step 3: Implement** API function, i18n keys, button and handler.
- [ ] **Step 4: Run** `npx vitest run src/components/RuntimeAdminSection src/api` → PASS; `npm run build`, `npm run lint`, `npm run format:check` → clean.
- [ ] **Step 5: Commit** `feat(portal): button to reset a runtime spec's agent measurements`.

### Task 4: Architecture docs

**Files:**
- Modify: `docs/architecture/cross-cutting/agent-runtime-manager.md` (where measured vs estimate / `max(measured, estimate)` is described): a short subsection "Resetting measurements" — what is cleared, why it is refused while a process is live, that the agent keeps nothing across a process exit, that RPC cluster members are not touched, the push.
- Modify: `docs/architecture/09-architecture-decisions.md` only if the doc's convention requires an ADR for a new operator action — check the highest ADR number on `origin/main` first; prefer no ADR (it is a small action, no new mechanism).

- [ ] **Step 1:** Write the subsection; link it from the api-surface row added in Task 2.
- [ ] **Step 2:** `make lint-docs` → clean.
- [ ] **Step 3: Commit** `docs: reset of a runtime spec's agent measurements`.
