# Reset agent measurements of a runtime spec — design

Status: approved by the user in chat on 2026-12-21.

## Intent

An operator needs a button in the portal's runtime-spec editor that clears the
agent-measured figures of a spec. The trigger: a model is refused by the host-RAM
admission because the stored `ram_measured_mb` is stale (it was measured under
other args, quantization or context length). The spec's demand pushed to the agent
is `max(measured, estimate)`, so a stale high measurement overrides any lower
operator estimate and the portal offers no way to clear it (the measured fields are
read-only on the wire).

## Goals

- One action clears all three agent-owned measurements of one spec:
  `agent_runtime_specs.ram_measured_mb`, `agent_runtime_specs.startup_measured_ms`
  and `agent_runtime_spec_gpus.vram_measured_mb` (every GPU row).
- After the reset the spec's pushed demand falls back to the operator's estimate
  (or to the unknown 0, which the agent's cold-start bootstrap guess covers), and
  the agent receives the new document immediately (runtime-config push).

## Non-goals

- RPC cluster members' measured usage (`rpc_cluster_members` and its GPU rows) is
  not touched.
- No agent change: the agent clears its own per-process measurements when the
  process exits (`onProcExited`), so it holds nothing that would resurrect the
  values. No agent version bump.
- No "force start ignoring RAM" switch.

## Anti-goals

- A reset that silently does nothing: while the spec has a live process the next
  telemetry sample (1 s) writes the values back, so the action is refused then.

## Behaviour

- Endpoint `POST /api/portal/mappings/{mappingID}/runtime-spec/reset-measurements`
  (same authorization as the runtime-spec PUT: `authorizeMapping`).
  Response: the refreshed `RuntimeSpecDTO` (200).
- Refusals (stable error codes, 409):
  - `runtime_spec.measurements_reset_while_running` when any runtime-status row of
    the spec on its server is in a state with a live process
    (`starting`, `running`, `draining`, or any row with a process id > 0; the agent has no `stopping` state).
  - `runtime_spec.server_benchmarking` (existing) while a benchmark run holds the
    server, as for the PUT.
  - `runtime_spec.not_found` (existing, 404) when the mapping has no spec.
- The write is one store method `ResetRuntimeSpecMeasurements(ctx, specID)` in all
  three drivers, zeroing the three columns in one transaction (SQL drivers) /
  under the lock (memory). ErrNotFound when no spec has that id.
- After a successful write the service calls `notifyRuntimeChanged(server.ID)` so
  the agent gets the new document now.
- The "is a process live" fact lives in the gateway layer (runtime-status
  registry); it reaches the portal service as a hook
  (`SetRuntimeSpecProcessLiveHook(func(serverID, specID string) bool)`), the same
  pattern as `SetBenchmarkReservationHook`. A nil hook means "not live".

## Portal UI

- In `RuntimeAdminSection` beside the measured figures: a button
  "Messungen zurücksetzen" / "Reset measurements", with a confirm dialog that says
  what is cleared and that a real footprint is measured again at the next start.
- Disabled (with a hint) while the spec's live state is starting/running/draining,
  and hidden when the spec does not exist yet or nothing is measured.
- After success the editor reloads the spec (measured fields show "—").
- German and English strings together in `i18n.ts`.

## Approaches considered

1. **Dedicated reset endpoint (chosen).** Explicit, auditable, cannot be confused
   with an operator save that (by design) never touches measured fields.
2. A flag on the runtime-spec PUT (`reset_measurements: true`). Rejected: the PUT is
   a full-document replace shared with the benchmark writers; mixing an
   agent-owned reset into it blurs the documented "save never touches measured"
   rule.
3. Allow the reset while running. Rejected: the next sample rewrites the values
   within a second, so it would be a no-op that looks like it worked.

## Left to the builder

Exact component placement and test file layout; the store transaction shape per
driver; the confirm dialog component (reuse the existing confirm pattern in
`RuntimeAdminSection`).
