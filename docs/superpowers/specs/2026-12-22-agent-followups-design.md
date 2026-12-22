# Agent workloads follow-ups (#532, #533, #534, #535): design

Approved by the operator on 2026-12-22. Work happens on branch `feat/agent-workloads-followups`, cut from main after #531. It ships as one PR.

## 1. Intent

#531 shipped agent workloads with four documented gaps. This change closes them:

- **#532**: a crashed agent ends `instance_crashed` without a reason, so the user cannot see why it died.
- **#533**: a vault value released on demand is not masked in the container's stderr log.
- **#534**: the agent image, its entrypoint under dash, and the agent end-to-end flow are never exercised in CI.
- **#535**: the gateway cannot tell a ServerAgent restart from a network outage. An outage therefore ends a live session as `instance_lost`, and every relay EOF waits 2 s before the session ends.

Success: a crash shows its last stderr line in the chat. An on-demand released secret printed to stderr shows as a placeholder in the log. A network blip no longer kills a session. CI fails on a broken image, entrypoint or agent flow.

## 2. Goals, non-goals, anti-goals

**Goals:** the four issues as below, with tests, docs and one ServerAgent bump.

**Non-goals:**
- persistent instances across ServerAgent restarts (#509);
- egress control (#528);
- masking output that is already in the log before a release (only new writes get masked);
- masking values shorter than 8 bytes (the existing `minMaskedSecretLen` rule).

**Anti-goals:**
- **No secret in clear on any new path.** The tail the router serves holds only masked text, and the mask request travels only over the authenticated router connection.
- **No release that escapes masking silently on a ServerAgent that supports masking.** The release fails closed.
- **No regression for a ServerAgent without the new features.** It keeps today's behaviour exactly.

## 3. Constraints

- **Version:** ServerAgent `Version` 0.38.0 → **0.39.0**, one MINOR bump for the whole branch. Three new feature flags share one `since` constant, `sinceAgentFollowups = "0.39.0"`:
  - `instance_last_stderr`
  - `instance_mask`
  - `router_boot_id`

  Each flag gets a `TestFeaturesDeclare…` guard. `agent.go` gets the version comment "0.38.0 -> 0.39.0 is the single bump for the agent workloads follow-ups branch". `agent-runtime-manager.md` §7.1 gets its history entry.
- **Feature gating:** the gateway checks each flag per server with `AgentFeatures.Has(serverID, …)`, which fails closed. The features are agent-only, so `gatewayAgentFeatures` gets no entries.
- **ADR:** the next free number is ADR-179. Check main again before finalizing (see the serial-PR collision rule).
- **Router API:** new router routes are intercepted in `wlrt/router.go` `ServeHTTP` before the `rq.stdio` branch, or `stdioRefusal` would answer 400. They are authenticated with the router bearer like every route.
- **Gateway → router calls:** copy the `mcpgw.StopInstance` shape (`mcpgw/router_relay.go`), with the same `agentRouterTransport` and the same 503 and 404 mapping, exposed through `acphub.Relay`.
- **Usual rules:**
  - SPDX headers on new files;
  - golangci-lint per module;
  - frontend rules, if any frontend file changes (none is expected);
  - English repo text, no mention of Claude;
  - the Postgres leg only if store code changes (none is expected).

## 4. Approaches considered

**Boot id transport (#535):**
- **(a) Picked (controller call after the builder check): the workload router stamps every response with `X-OP-Agent-Boot-Id`**, including the `101` of the `/stdio` upgrade and every `last-stderr` and `mask` answer. The gateway learns the boot id of the very process that serves the relay when it dials it, and of the process that answers each probe. Nothing depends on the stream.
- (b) A request header on the stream WebSocket dial. This was the first sketch, and it was dropped: the stream's boot id is not authoritative for the router that was dialled, and a probe answered by a quickly restarted process cannot be told apart without comparing that process's own id.
- (c) A field in each telemetry sample, or a new first frame. The gateway would know the id only after the first sample, and it would have the same authority problem as (b).

**Tail of a dead instance (#532):**
- **(a) Picked: the ServerAgent keeps a masked stderr tail after removal, and the gateway reads it with a router GET.**
- (b) The gateway watches every agent's log live. Rejected: the watch set is capped at 64 containers (one template allows 200 sessions), and it would stream all agent stderr permanently.

**Masking (#533):**
- **(a) Picked: a router POST that adds values to the live instance's masker, including its running log follower.**
- (b) Restart the follower with a new masker. Rejected: output is lost in the gap, and it is more complex.

## 5. Design

### 5.1 ServerAgent: retained stderr tail (#532)

- **Taking the tail.** When an instance (a `ctr` with `parent != ""`) is removed, the runtime keeps the last **4 KiB of its stderr entries**, already masked, for **60 s**.
  - The ring is mixed: stdout, stderr and event chunks, all masked. The tail filters `Stream == stderr` and joins the last chunks up to 4 KiB, cut on a rune boundary.
  - It is taken **after the log follower has drained**, so the last lines are included. That is the `stopFollow` `after` callback in `stopDone`, or a wait on `c.prevTail`. Whichever is used, a test must prove that output written just before exit is in the tail.
  - Retention is bounded by time (60 s) and by count (at most 256 retained tails; the oldest goes first). It lives on the runtime owner or `logHub` under its existing serialization.
- **Route `GET /c/<id>/u/<key>/last-stderr`** (agent containers only):
  - `200 {"text": "<masked tail>", "truncated": <bool>}`. If the instance is still live, the tail comes from its current ring. If it was removed in the last 60 s, it comes from the retained tail.
  - `404 instance_not_found` when there is neither.
  - Any method other than GET gets `405` with `Allow: GET`.
- **Feature flag:** `instance_last_stderr`.

### 5.2 ServerAgent: add masks to a live instance (#533)

- **Route `POST /c/<id>/u/<key>/mask`** (agent containers only):
  - The body is `{"values":[{"name":"<vault entry name>","value":"<plain>"}]}`. It is capped at 64 KiB and holds at most 32 values.
  - On success it answers `200 {"masked": n}`, the number of values long enough to mask. An unknown or removed instance gets `404 instance_not_found`. A malformed body gets `400`.
  - The placeholder is `${secret:vault:<name>}`.
- **Effect:**
  - A new masker is built from the old pairs plus the new ones. The masker is immutable, so it is rebuilt, not changed in place.
  - The new masker is set on the instance's `clog` **and on its running follower's `streamMask`**. The hub keeps a per-id registry of live `streamMask`s, set when the follower starts and cleared on forget. The swap happens under `h.mu`, which `write` already holds.
  - Values shorter than 8 bytes are accepted but cannot be masked, the same as start-time secrets.
- **Known edge:** a value split across the moment of the swap may be emitted unmasked. Only writes after the swap are masked. Both are documented.
- **Feature flag:** `instance_mask`.

### 5.3 ServerAgent: boot id (#535)

- At process start the ServerAgent draws a random 128-bit id, encoded as 32 hex characters, and keeps it in memory only, so a new process gets a new id.
- The workload router sets the header `X-OP-Agent-Boot-Id` on **every** response it writes, including errors, the `101` of the `/stdio` upgrade, `last-stderr` and `mask`. Proxied MCP responses carry it too; that is harmless.
- **Feature flag:** `router_boot_id`. All three flags are declared unconditionally, like `workload_agent`, because every platform that runs the workload router has the log ring and the masker.

### 5.4 Gateway: classifying a relay EOF (#532 + #535, ADR-179)

- **Recording the boot id.**
  - `mcpgw.DialInstanceRelay` returns the `X-OP-Agent-Boot-Id` of the `101` response, validated as 32 lowercase hex characters, else empty.
  - `Relay.Dial` passes it up, and the session keeps it as **the relay's boot id**.
  - The router probes (`last-stderr`, `mask`) return the boot id of the answering process the same way.
- **Classification after a relay EOF**, when the relay's boot id is non-empty and the server declares `router_boot_id`:
  1. **Probe the router** with `GET …/last-stderr` and a 2 s timeout. The router runs in the ServerAgent process.
     - The answer carries the **same boot id** → the process is alive and the instance itself ended. End **`instance_crashed`**.
       - On 200 the detail is the last non-empty line of the tail, trimmed and capped at 300 characters on a rune boundary.
       - On 404 the detail is empty.
     - The answer carries a **different boot id** → the ServerAgent restarted, and its adoption removed the instance. End **`instance_lost`**.
     - **No answer** (connection refused, timeout, 503 `agent_offline` from the gateway's own route checks, or a missing boot id) → the ServerAgent is unreachable. **Enter recovery** (below).
  2. **Recovery of a live session.**
     - The session state becomes `recovering`. It is the state a session has after a gateway restart, so the portal and external clients already know it.
     - The running turn, if any, is lost with the relay. It ends with stop reason `interrupted`, the same marker the gateway-restart path writes.
     - The hub retries the probe and the relay dial with the existing recovery backoff. The window is min(idle_timeout_seconds, 10 min), and the run token and the session slot are kept meanwhile, as after a gateway restart.
     - A probe answer with a different boot id → `instance_lost`.
     - The same boot id with the instance live → re-dial the relay, then `initialize`, `authenticate` and `session/load` exactly as `recover.go` does. Replayed updates are handled as there; the builder checks that the existing replay handling holds for frontends that stay attached, and adapts it if not.
     - The same boot id with a 404 → `instance_crashed`, with the retained tail's last line if there is one.
     - The window passes → **`instance_lost`** with the detail "the workload server did not come back".
     - The builder reuses `recover.go`'s machinery where it fits. Where it assumes a fresh hub (no attached frontends, no turn), the plan names the changes.
- **Without `router_boot_id`, or with an empty relay boot id:** today's rule stays as it is: the 2 s settle, then `ServerAgentLost` with the 5 s margin. If that rule decides `instance_crashed` and the server declares `instance_last_stderr`, the hub fetches the tail for the detail, best effort with a 2 s timeout.
- **Prompts during the probe or recovery:** they are refused as `not_ready` (portal 409 `portal.agent_session_busy`, ACP `not_ready`), as in the settle window today.
- **Rules that do not change:**
  - The other end paths keep their reasons: a stop, the idle timer, `max_session_seconds`, parent locked, module off, and the spec-change `instance_lost` (`StopContainer`).
  - The run token is unchanged during recovery and is revoked when the session ends.
  - `ServerAgentLost` stays for the fallback path only.

### 5.5 Gateway: mask before an on-demand release (#533)

- **Where it happens.** `ReleaseOnDemand` decides the release as today: same reads, same order, same refusals, and the same timing property. Only after a positive decision, and before the value is returned, the gateway asks the instance's router to mask the value.
  - The session gives `InstanceKey`. Its template gives `ContainerID`. The router target comes from the `gateway` package, through an injected hook on the portal service (for example `InstanceMasker`), wired in `gateway`.
- **Server with `instance_mask`:**
  - The mask push must succeed (2xx), or the release is refused with **`503 vault.mask_failed`**, and the value is not returned.
  - The access row records the outcome: a released row on success, and a refused row with reason `mask_failed` otherwise.
  - A value shorter than 8 bytes is released and recorded as unmasked (`masked: 0`), as documented.
- **Server without `instance_mask`:** the release proceeds as today, and the gap stays documented for such ServerAgents.
- **Edge rules** (controller calls):
  - A session that is not `ready` or `prompting` (for example `recovering`, starting or ending) gets **`503 vault.mask_failed`**. So does a router 404 on `mask`: the instance is gone, and nothing that is not the instance should get the value.
  - Repeated releases of the same value are pushed again. The router dedupes pairs by value, so this costs nothing.
  - The router holds at most **256 masked pairs per instance**, start-time secrets included. A push beyond that gets `400 mask_limit`, and the gateway answers `503 vault.mask_failed`.

### 5.6 CI (#534)

- **`go` job, backend:**
  - add `go test ./internal/gateway/ -run TestAgentEndToEnd -tags e2e_agent -count=1`;
  - add `go vet -tags e2e_agent ./...`;
  - run `golangci-lint run --build-tags e2e_agent` in addition to the plain run. Check whether one run with the tag covers both and is enough.
- **New job `agent-image`** on `ubuntu-latest`. It runs when `images/agent-codex/**` or the workflow changes, and always on pushes to main.
  - `docker build -t op-agent-codex:ci images/agent-codex`, without a push;
  - the entrypoint test inside the built image under dash (`docker run --rm --entrypoint sh -v …:/t:ro op-agent-codex:ci -c 'cp /t/*.sh /tmp && cd /tmp && sh ./entrypoint_test.sh'`);
  - a smoke check that `codex-acp` answers an ACP `initialize` on stdin with `agentInfo.version` `2.16.1`. The check is bounded by a timeout, and a missing answer fails the job;
  - the entrypoint test's real-git case either runs on the runner host (`sh images/agent-codex/entrypoint_test.sh`) or stops needing python3. The builder picks; the case must run somewhere in CI.
- **Path filtering:** if it complicates the workflow, a job-level `if` or a cheap `git diff` check is enough. The image build takes about a minute.

### 5.7 Tests

- **Each layer gets unit tests:**
  - `wlrt`: the tail is taken after the drain, its retention and expiry, the routes and their methods, the masker swap on a running follower, the 256 cap, and the boot-id header on every response;
  - `mcpgw`: the probe, mask and dial boot-id parsing;
  - `acphub`: the classification table, with live, crashed, restarted, unreachable then back, and unreachable then the window passing, and recovery of a live session with an interrupted turn;
  - the portal and gateway: mask before release, fail-closed, and each edge rule.
- **The e2e stand-in router** (`e2eRouter` in `agent_e2e_test.go`) grows the boot-id header, `last-stderr` and `mask`. `TestAgentEndToEnd` asserts that a crash shows the stub's last stderr line in the chat, and that an on-demand release pushes a mask before the value reaches the stub.

## 6. Docs

- `docs/architecture/cross-cutting/agent-workloads.md`: the end classification (§5.4), the crash detail, the masking of on-demand releases and the `vault.mask_failed` code.
- `docs/architecture/cross-cutting/workload-containers.md`: the router routes `GET …/last-stderr` and `POST …/mask`, and the retained tail.
- `docs/architecture/cross-cutting/agent-runtime-manager.md`: 0.39.0 and the three features.
- `docs/architecture/09-architecture-decisions.md`: **ADR-179**, "The workload router's boot id classifies a lost agent relay".
- `docs/architecture/11-risks-and-technical-debt.md`:
  - remove or narrow the three entries (no stderr reason; on-demand values unmasked; outage reads as `instance_lost`);
  - keep the remaining edges: ServerAgents before 0.39.0, values under 8 bytes, a value split across the mask swap, and output before the release.
- `api-surface.md` and `openapi.yaml`: the `vault.mask_failed` refusal on `GET /vault/v1/entries/{name}`.
- The CI doc (`development-and-quality.md` or wherever the CI jobs are described): the new job and steps.
- `images/agent-codex/README.md`, if the entrypoint test changes.

## 7. Left to the builder

- Exact helper and type names.
- Whether the tail snapshot uses the `after` callback or `prevTail`. Either is fine if the test proves the last output is included.
- The exact shape of the injected masker hook.
- How the CI path filter is expressed.
