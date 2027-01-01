# #592 — Instance count and an honest state for instanced definitions

Branch-local working document (removed before the PR).

## Intent

Agent definitions (one instance per session, ADR-178) and per-user MCP definitions never run a
container of their own; only their instances run. The agent reports the definition itself as
`stopped` and lists the instances beside it. The portal today shows "stopped" on the container
definition, "unknown" on the agent template, and no count anywhere. Operators read that as a fault.
Wanted: "ready · 3 instances" where that is the truth.

## Goals

- The container DTO carries the number of active instances of an instanced definition; the
  workload container view shows it.
- An instanced definition the agent reports `stopped` with reason `""` or `idle` reads `ready`.
- The agent template layers the agent's report onto the gateway precheck (as the container DTO
  already does), so a healthy template reads `ready`, with the instance count in the management
  lists (operator and personal agents overview).
- One reusable helper for the counting, so #591 (workload image deploy, switch preview needs live
  instances) reuses it.

## Non-goals / anti-goals

- No ServerAgent change, no migration (the sample already carries `instances`; verified in
  `server-agent/internal/wlrt/status.go` and `parseWorkloadInstances`).
- No instance list in the DTO (keys are hashes, meaningless to an admin; `last_used` is not parsed
  by the gateway today and stays so).
- The usable-template list (what regular users may start) must not reveal how many sessions other
  users run: it gets the honest state but no count.
- No change to single-instance containers' states.

## Decided design

1. **Instanced** = `workload_type` `agent`, or an `mcp` definition whose MCP server has identity
   `per_user` (`workloadPerUser`). Only the gateway knows this; the report alone cannot tell a
   per-user definition with zero instances from a stopped single container.
2. **Helper** `WorkloadInstancesRunning(st *WorkloadContainerStatus) int` (exported for reuse) counts instances in
   `pulling`, `starting` or `running` (stopping/stopped/crashed/backoff do not count). Lives in
   `service_workload_servers.go` next to `parseWorkloadInstances`.
3. **State `ready`** (new gateway-composed state value): instanced, gateway precheck clear, agent
   reports `stopped` with reason `""` or `idle` → state `ready`, reason cleared. Any other reported
   state or reason (force_stopped, manual, docker_not_usable, not_permitted, …) stays as reported.
   Unreported stays `unknown`.
4. **Container DTO**: `instances_running` (`*int`, omitted for single-instance definitions; `0`
   for an instanced one without instances or not yet reported). The view renders
   "Ready · 3 instances" / "Bereit · 3 Instanzen" (count also beside other states when non-nil and
   > 0).
5. **Agent template DTO**: `state`/`reason` after the precheck take the report (same composition
   as the container); `instances_running` (`*int`, omitempty) is set only in the management
   listings/detail (operator and personal `AgentsView`), never in `UsableAgentTemplates`.
6. Frontend: `ready` added to `WorkloadContainerState`, label/hint keys in DE+EN, badge `ok`-like;
   the count rendered in `WorkloadContainersView` and `AgentsView`.

## Approaches considered

- **A (chosen):** gateway composes `ready` + count in the DTOs, shared helper. One source of truth
  for both views and for #591.
- B: frontend derives "ready" from `stopped` + an instance field. Rejected: the template view has no
  container report, and two UIs would duplicate the rule.
- C: agent reports `ready` itself. Rejected: needs an agent change/version bump, and the gateway
  already has everything.

## Left to the builder

Exact i18n wording, badge colour for `ready`, test layout.
