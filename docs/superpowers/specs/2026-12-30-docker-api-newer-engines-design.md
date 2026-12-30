# Docker Engine API: 1.41 and newer (short design)

## Intent

A workload server whose Docker Engine accepts API versions only from 1.44
(Docker 29 raised the daemon's default minimum to 1.44) is refused today with
`docker_api_unsupported`: the agent's client range is exactly 1.41..1.41. The
agent should work with every engine that accepts 1.41 or anything newer.

## Goals / non-goals

- Goal: an engine whose minimum is above 1.41 (1.44 today, higher later) works.
- Goal: engines that work today keep speaking exactly what they speak today
  (`/v1.41`), so nothing changes for them.
- Non-goal: engines below 1.41 (Docker 19.03 and older). The stats reading's
  `one-shot` exists only from 1.41; that exclusion stays.
- Anti-goal: moving every host to the newest API version.

## Approaches

1. **Lowest version the engine accepts, at least 1.41, no upper bound**
   (picked). Speak `max(1.41, engine minimum)`; refuse only when the engine's
   maximum is below 1.41 (or below its own minimum). Working hosts stay on 1.41;
   a future raise of Docker's minimum needs no agent release. Risk: a later,
   unchecked API version could change a field the agent uses; that would show
   as an operational error, not a clean refusal.
2. Raise the ceiling to the newest checked version (1.57) and speak
   `min(engine maximum, ceiling)`. Rejected: changes the version on every
   working host, and breaks again once Docker's minimum passes the ceiling.
3. Approach 1 plus a ceiling for the minimum (refuse minimum > 1.57). Rejected:
   brings back the refusal the user hit, one Docker release later.

The user picked approach 1.

## Compatibility check (done)

The Engine API changelog v1.42..v1.57 removes or changes nothing the agent's
calls send or read: create (only `KernelMemory` 1.42 and `MacAddress` 1.52
were removed; neither is sent), container inspect (1.52 drops the legacy
top-level `NetworkSettings` IP fields; only `Ports` is read), stats (1.52 adds
`os_type`), pull progress (`error` deprecated in favour of `errorDetail`; both
are checked), stop/kill/restart/pause/attach/logs/exec, networks, `/version`,
`/_ping`.

## Design

- `docker.NegotiateAPIVersion(engineMax, engineMin)`: parse both as today;
  `engineMax < 1.41` → unsupported; `chosen = max(1.41, engineMin)` (engineMin
  empty → 1.41); `chosen > engineMax` → unsupported; return `chosen`.
- `ClientMaxAPIVersion` goes away; `ClientMinAPIVersion = "1.41"` stays as the
  floor. The workload kind probe (`internal/workload/docker.go`) uses the same
  function and follows automatically.
- `/_ping` fallback (maximum only, no minimum) keeps speaking 1.41 — builder's
  call, unchanged.
- Tests: rewrite the negotiation table (1.44 minimum → 1.44, current engines
  with low minimum → 1.41, maximum below 1.41 → refused, minimum above maximum
  → refused) and the re-negotiation test where an upgraded daemon refuses 1.41.
- Docs: `workload-containers.md` API-version paragraph and reason table,
  `workload-servers.md` reason table, the portal reason text in `i18n.ts`
  (de/en, "spricht API 1.41"), a new ADR-197 superseding the fixed-version part.
- ServerAgent `Version` PATCH bump 0.42.0 → 0.42.1 (behaviour change, no new
  feature flag).

## Left to the builder

Wording of docs and messages; exact test cases beyond the ones above.
