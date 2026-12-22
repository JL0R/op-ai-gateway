# Agent Workloads Follow-ups Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close #532 to #535: a crash shows its last stderr line, on-demand vault releases are masked, a network outage no longer reads as a ServerAgent restart, and CI covers the agent image and the agent end-to-end flow.

**Architecture:**
- The ServerAgent's workload router gains a per-process boot id on every response, a retained masked stderr tail of removed instances (`GET …/last-stderr`), and a live mask push (`POST …/mask`). Each sits behind its own feature flag, and all three share one MINOR bump to 0.39.0.
- The gateway reads the boot id from the relay's `101`. On a relay EOF it probes the router and classifies the end: same boot id → `instance_crashed` with the line, a different boot id → `instance_lost`, no answer → recovery of the live session.
- An on-demand release is masked on the instance before its value is returned, and fails closed.

**Tech Stack:** Go 1.26 (gateway/backend, server-agent), GitHub Actions.

**Spec:** `docs/superpowers/specs/2026-12-22-agent-followups-design.md`. Read §5 before every task; the section numbers below are the spec's.

## Global Constraints

- **ServerAgent version.** `Version` "0.38.0" → "0.39.0", one bump, in Task 1.
  - All three flags use `const sinceAgentFollowups = "0.39.0"`.
  - Flag names: `router_boot_id` (Task 1), `instance_last_stderr` (Task 2), `instance_mask` (Task 3). Each is declared unconditionally, with a `TestFeaturesDeclare…` guard.
  - Every existing `Version != "0.38.0"` test assertion moves to 0.39.0.
- **Boot id.** Header `X-OP-Agent-Boot-Id`. The value is 32 lowercase hex characters (128 random bits), drawn once per process and held in memory only.
- **Retained tail.** 4 KiB of stderr, kept 60 s after removal, at most 256 tails (the oldest is evicted first), already masked.
- **Mask push.**
  - The body is capped at 64 KiB and holds at most 32 values. An instance holds at most 256 masked pairs, start-time secrets included.
  - The placeholder is `${secret:vault:<name>}`. Values shorter than 8 bytes are accepted but not masked (`minMaskedSecretLen`).
- **Gateway timeouts and detail.** Probe and fetch timeout 2 s. The crash detail is the last non-empty line, trimmed and capped at 300 characters on a rune boundary.
- **Recovery window.** min(idle_timeout_seconds, 10 min), as in `recover.go` today. The final detail is "the workload server did not come back".
- **New gateway error code:** `vault.mask_failed`, HTTP 503. Access-row outcome `mask_failed`.
- **New router codes:** `mask_limit` (400) and `invalid_mask_request` (400). Existing `instance_not_found` (404) and `method_not_allowed` (405, with an `Allow` header).
- **ADR-179**, titled "The workload router's boot id classifies a lost agent relay". Check main's highest ADR before committing the docs.
- **Repo rules:**
  - SPDX header on every new file;
  - golangci-lint `fmt --diff` empty and `run` reporting 0 issues, per touched module;
  - archtest green after new imports;
  - English repo text, no mention of Claude, no Co-Authored-By, substantive commit bodies;
  - no LAN host names.
- **Do not touch** the user's Docker containers. CI changes are verified by reading the workflow and by running the same commands locally.

## Review Focus

1. **Output an agent writes in its last moments before exit** must be in the tail. The test writes stderr and exits immediately, and asserts the line is present (Task 2).
2. **A ServerAgent that restarts within the 2 s probe** must read as `instance_lost`, not as `instance_crashed` with an empty detail. The test has a probe answered by a different boot id with a 404 (Task 5).
3. **A secret split over two stderr writes after a mask push** is still masked. The test writes the value in two chunks after the push (Task 3).
4. **A release for a session that is `recovering`** returns 503 `vault.mask_failed`, and no value is returned (Task 6).
5. **A crash on an old ServerAgent** (no boot id, no flags) behaves exactly as before: the 2 s settle, `ServerAgentLost`, and an empty detail. The test uses an empty relay boot id (Task 5).

---

### Task 1: ServerAgent boot id on every router response (0.39.0)

**Files:**
- Create: `server-agent/internal/wlrt/bootid.go`, `server-agent/internal/wlrt/bootid_test.go`
- Modify:
  - `server-agent/internal/wlrt/router.go`: `ServeHTTP` sets the header first;
  - `server-agent/internal/wlrt/stdio_relay.go`: the hand-written `101` response carries the header;
  - `server-agent/internal/agent/features.go`, `agent.go` (Version and its comment), `features_test.go`.

**Interfaces:**
- Produces:
  - `wlrt.HeaderBootID = "X-OP-Agent-Boot-Id"`
  - `func wlrt.BootID() string`: process-wide and stable, 32 lowercase hex characters
  - feature `agent.FeatureRouterBootID = "router_boot_id"`
  - `sinceAgentFollowups`

- [ ] **Step 1: Write the failing tests.**
  - `TestBootIDStableAndHex`: two calls are equal and match `^[0-9a-f]{32}$`.
  - `TestRouterSetsBootIDOnEveryResponse`: table over a 401 (bad bearer), a 404 (unknown container), the 405 on a bare instance `PUT`, the 204 instance DELETE and a proxied response. Each has `X-OP-Agent-Boot-Id == BootID()`.
  - `TestStdioUpgradeCarriesBootID`: the `101` of a `/stdio` upgrade carries it.
  - `TestFeaturesDeclareRouterBootID`: the flag is declared with Since 0.39.0, and `Version == "0.39.0"`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/wlrt/ ./internal/agent/ -run 'BootID|RouterSetsBootID|StdioUpgradeCarriesBootID|RouterBootID'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Draw the id with `crypto/rand` once, at package init. If rand fails, panic at init.
  - Set the header at the top of `ServeHTTP`, before auth.
  - Add it to the `101` the stdio relay writes.
  - Bump `Version`, add the version comment `0.38.0 -> 0.39.0 is the single bump for the agent workloads follow-ups branch …`, and move every `Version != "0.38.0"` assertion to 0.39.0.
- [ ] **Step 4: Run** `go test ./internal/wlrt/ ./internal/agent/`, plus `golangci-lint fmt --diff ./...` and `golangci-lint run ./...` in server-agent. Expected: PASS, empty, 0 issues.
- [ ] **Step 5: Commit** `feat(agent): a per-process boot id on every workload router response (0.39.0)`

### Task 2: Retained stderr tail and `GET /c/<id>/u/<key>/last-stderr`

**Files:**
- Create: `server-agent/internal/wlrt/tail.go`, `server-agent/internal/wlrt/tail_test.go`
- Modify:
  - `server-agent/internal/wlrt/logs.go`: the tail from the ring;
  - `server-agent/internal/wlrt/lifecycle.go`: retain after the follower drain;
  - `server-agent/internal/wlrt/router.go`: route before the `rq.stdio` branch;
  - `server-agent/internal/agent/features.go`, `features_test.go`.

**Interfaces:**
- Consumes: Task 1's header (set by `ServeHTTP`).
- Produces:
  - `func (r *Runtime) InstanceLastStderr(ctx context.Context, id, key string) (text string, truncated bool, err error)`. It returns `ErrNotFound` when there is neither a live instance nor a retained tail.
  - The route answers `200 {"text":"…","truncated":bool}`, `404 instance_not_found`, or `405` with `Allow: GET`.
  - Feature `instance_last_stderr`.

- [ ] **Step 1: Write the failing tests.**
  - `TestStderrTailFiltersAndCaps`: the ring holds stdout, stderr and event entries totalling more than 4 KiB of stderr. The tail holds only stderr, at most 4096 bytes on a rune boundary, with `truncated == true`.
  - `TestTailIncludesOutputWrittenJustBeforeExit` (Review Focus 1): a fake instance writes `fatal: boom\n` to stderr and exits at once. After removal, `InstanceLastStderr` contains `fatal: boom`.
  - `TestRetainedTailExpiresAfter60s`: use the runtime's fake clock. The tail is present at 59 s and gives `ErrNotFound` at 61 s.
  - `TestRetainedTailsCappedAt256`: the 257th removal evicts the oldest.
  - `TestTailIsMasked`: a spec secret printed to stderr appears as its placeholder.
  - `TestRouterLastStderr`: GET on a live instance gives 200, GET after removal gives 200, an unknown key gives 404 `instance_not_found`, and POST gives 405 with `Allow: GET`. It is an agent container only: an MCP container gets the route's 404.
  - `TestFeaturesDeclareInstanceLastStderr`.
- [ ] **Step 2: Run** `go test ./internal/wlrt/ ./internal/agent/ -run 'Tail|LastStderr'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Take the snapshot once the follower has drained. Use the `after` callback of `stopFollow` in `stopDone`, or wait on `c.prevTail` before `forget`. Pick whichever makes `TestTailIncludesOutputWrittenJustBeforeExit` pass deterministically.
  - Retained tails live under the runtime owner or the `logHub` mutex, each with an expiry time. They are checked on read and pruned on insert.
- [ ] **Step 4: Run** the wlrt and agent tests, then golangci-lint for the module. Expected: PASS, 0 issues.
- [ ] **Step 5: Commit** `feat(agent): keep a removed agent instance's stderr tail and serve it to the gateway`

### Task 3: Live mask push `POST /c/<id>/u/<key>/mask`

**Files:**
- Create: `server-agent/internal/wlrt/mask_push.go`, `server-agent/internal/wlrt/mask_push_test.go`
- Modify:
  - `server-agent/internal/wlrt/logs.go`: a registry of live `*streamMask` per id, and the masker swap;
  - `server-agent/internal/wlrt/secret_mask.go`, if a pairs accessor is needed;
  - `server-agent/internal/wlrt/router.go`;
  - `features.go`, `features_test.go`.

**Interfaces:**
- Produces:
  - `type MaskValue struct{ Name, Value string }`
  - `func (r *Runtime) AddInstanceMask(ctx context.Context, id, key string, values []MaskValue) (masked int, err error)`, which returns `ErrNotFound` or `ErrMaskLimit`
  - the route takes the JSON body `{"values":[{"name","value"}]}` and answers `200 {"masked":n}`, `400 invalid_mask_request` (malformed, more than 32 values, or more than 64 KiB), `400 mask_limit` (more than 256 pairs), or `404 instance_not_found`
  - feature `instance_mask`

- [ ] **Step 1: Write the failing tests.**
  - `TestMaskPushMasksLaterOutput`: after a push of `{Name:"api", Value:"s3cr3t-value-123"}`, a stderr write of that value shows `${secret:vault:api}` in the ring and in a running follower's output.
  - `TestMaskPushSplitAcrossWrites` (Review Focus 3): after the push, the value is written in two chunks and is masked.
  - `TestMaskPushShortValueNotMasked`: a 7-byte value gives `masked == 0`, and the push is accepted.
  - `TestMaskPushDedupesAndCaps`: pushing the same value twice keeps the pair count unchanged. Going beyond 256 pairs, start-time secrets included, gives `ErrMaskLimit`.
  - `TestMaskPushKeepsStartSecrets`: start-time secrets stay masked after a push.
  - `TestRouterMask`:
    - 200 with `{"masked":1}`;
    - 400 `invalid_mask_request` for bad JSON, for 33 values, and for a body over 64 KiB;
    - 400 `mask_limit`;
    - 404 for an unknown key;
    - 405 with `Allow: POST`.
  - `TestFeaturesDeclareInstanceMask`.
- [ ] **Step 2: Run** `go test ./internal/wlrt/ ./internal/agent/ -run 'MaskPush|RouterMask|InstanceMask'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Rebuild the masker from the old pairs plus the new ones; the masker is immutable.
  - Set it on the `clog` and on every live `streamMask` registered for the id, under `h.mu`.
  - The registry entry is added in `newStreamMask` and removed when the follower ends and on `forget`.
  - Keep rotation semantics: `configure` still leaves running followers alone.
- [ ] **Step 4: Run** the wlrt and agent tests, plus `go test -race ./internal/wlrt/`, plus golangci-lint. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): add vault values to a live agent instance's log masker`

### Task 4: Gateway router client — boot id, tail, mask

**Files:**
- Modify:
  - `gateway/backend/internal/mcpgw/router_relay.go`
  - `gateway/backend/internal/mcpgw/router_relay_test.go` (or a new `_test.go`)
  - `gateway/backend/internal/acphub/hub.go`: the `Relay` interface
  - `gateway/backend/internal/gateway/agent_relay.go`
  - the hub test fakes that implement `Relay`
- Test: `gateway/backend/internal/gateway/agent_relay_test.go`

**Interfaces:**
- Produces in `mcpgw`:
  - `func DialInstanceRelay(ctx, target RouterTarget, instanceKey string, env map[string]string) (io.ReadWriteCloser, string, error)`. The string is the boot id of the `101`, validated as 32 lowercase hex characters, else "".
  - `func InstanceLastStderr(ctx, target RouterTarget, instanceKey string) (LastStderr, error)`, where `type LastStderr struct{ Text string; Truncated bool; BootID string }`. On a 404 it returns `ErrInstanceNotFound` *and* the `BootID` that came with the 404.
  - `func MaskInstance(ctx, target RouterTarget, instanceKey string, values []MaskValue) (MaskResult, error)`, where `type MaskValue struct{ Name, Value string }` and `type MaskResult struct{ Masked int; BootID string }`. Errors: `ErrInstanceNotFound`, `ErrMaskLimit`, and `*UnavailableError` for a 503 or no answer.
- Produces in `acphub`:
  - `Relay.Dial(ctx, containerID, instanceKey string, env map[string]string) (io.ReadWriteCloser, string, error)`
  - `Relay.LastStderr(ctx, containerID, instanceKey string) (text, bootID string, err error)`
  - sentinel errors `acphub.ErrInstanceGone` (router 404), `acphub.ErrRouterUnreachable` (no answer, 503 or connection error) and `acphub.ErrRelayUnsupported` (server lacks `instance_last_stderr`)
- Produces in `gateway`: `func (a agentRelay) MaskInstance(ctx, containerID, instanceKey string, values []mcpgw.MaskValue) (int, error)`. It returns `portal.ErrMaskUnsupported` when the server lacks `instance_mask`, and otherwise the mapped errors. Task 6 wires it.

- [ ] **Step 1: Write the failing tests.**
  - `TestDialInstanceRelayReturnsBootID`: also covers a missing or invalid header, which gives "".
  - `TestInstanceLastStderr`: 200 parsed with its boot id; 404 gives `ErrInstanceNotFound` plus the boot id; 503 gives `*UnavailableError`; a refused connection gives an unavailable error.
  - `TestMaskInstance`: 200 with its count and boot id; 400 `mask_limit` gives `ErrMaskLimit`; 404; 503.
  - `TestAgentRelayLastStderrNeedsFeature`: a server without `instance_last_stderr` gives `acphub.ErrRelayUnsupported` without any HTTP call.
  - `TestAgentRelayMaskNeedsFeature`: a server without `instance_mask` gives `portal.ErrMaskUnsupported`.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/mcpgw/ ./internal/gateway/ -run 'BootID|LastStderr|MaskInstance|NeedsFeature'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Copy the `StopInstance` request shape and transport.
  - Update every `Relay` implementation and caller: the hub, `recover.go` and the test fakes. Until Task 5 they ignore the boot id.
  - Declare `portal.ErrMaskUnsupported` in `portal/service_vault_release.go` and `mcpgw.ErrMaskLimit` beside `ErrInstanceNotFound`, or reuse it if it exists.
- [ ] **Step 4: Run** `go build ./... && go vet ./... && go test ./internal/mcpgw/ ./internal/acphub/ ./internal/gateway/ ./internal/archtest/`, plus golangci-lint. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agents): read the router boot id, an instance's stderr tail and push masks from the gateway`

### Task 5: Classify a relay EOF and recover a live session (ADR-179 behaviour)

**Files:**
- Modify:
  - `gateway/backend/internal/acphub/session.go` (`onConnDone`, `onRelayEnded`, setup and dial keep `relayBootID`)
  - `gateway/backend/internal/acphub/recover.go` (a live-session entry, reusing the dial, init, auth and `session/load` steps)
  - `gateway/backend/internal/acphub/hub.go`, only if constants are needed
- Test: `gateway/backend/internal/acphub/instance_lost_test.go` (extend) and a new `gateway/backend/internal/acphub/relay_eof_test.go`

**Interfaces:**
- Consumes: Task 4's `Relay.Dial`, `Relay.LastStderr` and the error sentinels.
- Produces:
  - a session field `relayBootID string`, set on every successful dial, including recovery dials;
  - `func lastLine(tail string) string`: the last non-empty line, trimmed and capped at 300 characters on a rune boundary;
  - no new exported API.

- [ ] **Step 1: Write the failing tests** (fake relay and clock). Cases with a relay boot id of "aaaa…" (32 hex):
  - `TestEOFSameBootIDTailIsCrashedWithLine`: the probe answers 200 with the same boot id and tail `"x\nfatal: boom\n\n"`. The session ends `instance_crashed` with the detail `fatal: boom`, and there is no 2 s settle: the end happens without advancing the clock by 2 s.
  - `TestEOFSameBootID404IsCrashedEmpty`.
  - `TestEOFDifferentBootIDIsLost` (Review Focus 2): the probe answers 404 with boot id "bbbb…". The session ends `instance_lost`.
  - `TestEOFUnreachableRecoversSameProcess`:
    - the probe gives `ErrRouterUnreachable`, so the state becomes `recovering`;
    - a running turn ends with stop reason `interrupted`;
    - prompts in this phase are refused with `ErrNotReady`;
    - the next probe answers with the same boot id and a live instance, the relay is re-dialed and `session/load` runs;
    - the state returns to `ready`, and attached frontends stay attached and receive no duplicated replay;
    - the run token is not revoked.
  - `TestEOFUnreachableThenRestartedIsLost`: the next probe answers with a different boot id, giving `instance_lost`.
  - `TestEOFUnreachableThenGoneIsCrashed`: the next probe answers 404 with the same boot id and a tail, giving `instance_crashed` with its line.
  - `TestEOFUnreachableWindowPassesIsLost`: no answer until min(idle, 10 min), giving `instance_lost` with the detail `the workload server did not come back`.
  - `TestEOFEmptyBootIDKeepsLegacyRule` (Review Focus 5): with an empty relay boot id, the existing settle plus `ServerAgentLost` tests still pass unchanged. When the result is crashed and `LastStderr` returns a tail, the detail is its line. When it returns `ErrRelayUnsupported`, the detail is empty.
  - `TestLastLine`: covers trailing blank lines, CRLF, a 400-character line capped at 300 on a rune boundary (multibyte), and empty input.
- [ ] **Step 2: Run** `go test ./internal/acphub/ -run 'EOF|LastLine'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - The session goroutine owns all state changes, through `s.post`. The probe and the recovery dials run off-goroutine and post their results back.
  - Reuse `recover.go`'s backoff and handshake.
  - Where `recover` assumes no attached frontends or no running turn, add the live-session handling: interrupt the turn, keep the frontends, and suppress replay to frontends that already hold the history, the way the gateway-restart path treats replay.
  - Name each such change in the report.
- [ ] **Step 4: Run** `go test ./internal/acphub/ ./internal/gateway/` and `go test -race ./internal/acphub/`, plus golangci-lint. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agents): tell an instance crash, a ServerAgent restart and an outage apart by the router boot id`

### Task 6: Mask before an on-demand vault release

**Files:**
- Modify:
  - `gateway/backend/internal/portal/service_vault_release.go`: the hook, the state check, the outcome row;
  - `gateway/backend/internal/portal/service.go` (or wherever hooks are set): `SetInstanceMasker`;
  - `gateway/backend/internal/gateway/vault_endpoints.go`: map `ErrVaultMaskFailed` to 503 `vault.mask_failed`;
  - `gateway/backend/internal/gateway/agent_hub.go`, or the server wiring: inject `agentRelay`'s masker;
  - `docs/architecture/reference/openapi.yaml` and `api-surface.md`: the 503 on `GET /vault/v1/entries/{name}`.
- Test: `gateway/backend/internal/portal/service_vault_release_test.go`, `gateway/backend/internal/gateway/vault_endpoints_test.go`

**Interfaces:**
- Consumes: Task 4's `agentRelay.MaskInstance` and `portal.ErrMaskUnsupported`.
- Produces:
  - `type InstanceMasker interface { MaskInstance(ctx context.Context, containerID, instanceKey string, values []mcpgw.MaskValue) (int, error) }`. If archtest forbids `portal` importing `mcpgw`, define a portal-local `MaskValue` and convert in `gateway`.
  - `func (s *Service) SetInstanceMasker(m InstanceMasker)`
  - `portal.ErrVaultMaskFailed`
  - the access-row outcome `"mask_failed"`

- [ ] **Step 1: Write the failing tests.**
  - `TestReleaseOnDemandMasksBeforeReturning`: the fake masker records a call with the container id from the template, the session's instance key, and the value `{Name: entry name, Value: plain}` before the DTO is returned. The access row is `release_on_demand`, outcome `ok`.
  - `TestReleaseOnDemandMaskFailureRefuses`: the masker returns an error, so the result is `ErrVaultMaskFailed`, no value is returned, and the access row has outcome `mask_failed` and 0 bytes.
  - `TestReleaseOnDemandMaskUnsupportedProceeds`: `ErrMaskUnsupported` gives a release as today.
  - `TestReleaseOnDemandRecoveringSessionRefused` (Review Focus 4): with the session state `recovering`, the result is `ErrVaultMaskFailed`. The same holds for a starting or ending session. The masker is not called.
  - `TestReleaseOnDemandRefusalsUnchanged`: the existing not-found, not-granted and not-allowed cases are unchanged, and the masker is not called.
  - `TestVaultReleaseMaskFailed503`: the endpoint answers 503 with the code `vault.mask_failed`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'ReleaseOnDemand|VaultRelease'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Keep the existing reads, order and refusals: the timing property stays.
  - The state check and the mask push happen only after a positive decision.
  - A nil masker counts as unsupported.
- [ ] **Step 4: Run** `go test ./internal/portal/ ./internal/gateway/ ./internal/archtest/`, plus golangci-lint. Expected: PASS.
- [ ] **Step 5: Commit** `feat(vault): mask an on-demand release on the agent instance before returning it`

### Task 7: End-to-end coverage and CI (#534)

**Files:**
- Modify:
  - `gateway/backend/internal/gateway/agent_e2e_test.go`: the stand-in router `e2eRouter` gains the boot-id header, `GET …/last-stderr` and `POST …/mask`;
  - `gateway/backend/internal/acphub/testdata/stub-acp-agent/main.go`: a mode that writes a stderr line and exits, and an on-demand release call;
  - `.github/workflows/ci.yml`;
  - `images/agent-codex/entrypoint_test.sh`, only if needed so its real-git case runs in CI.

**Interfaces:** consumes Tasks 1 to 6.

- [ ] **Step 1: Extend `TestAgentEndToEnd`.**
  - (a) The stub releases a vault entry on demand. The stand-in router records a `POST …/mask` carrying that value *before* the stub receives it.
  - (b) A second session's stub writes `fatal: e2e crash` to stderr and exits. The chat shows the session ended `instance_crashed` with the detail `fatal: e2e crash`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run TestAgentEndToEnd -tags e2e_agent -count=1`, also with `-race`. Expected: PASS.
- [ ] **Step 3: CI, `go` job, backend steps.**
  - Add `go vet -tags e2e_agent ./...`.
  - Change `golangci-lint run` to `golangci-lint run --build-tags e2e_agent`, after confirming that one tagged run also lints untagged files.
  - Add `go test ./internal/gateway/ -run TestAgentEndToEnd -tags e2e_agent -count=1`.
- [ ] **Step 4: CI, new job `agent-image`** (`ubuntu-latest`). It runs when `images/agent-codex/**` or `.github/workflows/ci.yml` changed, and on every push to main. Its steps:
  - checkout;
  - `docker build -t op-agent-codex:ci images/agent-codex`;
  - the entrypoint test inside the image under dash:
    `docker run --rm --entrypoint sh -v "$PWD/images/agent-codex:/t:ro" op-agent-codex:ci -c 'cp /t/*.sh /tmp && cd /tmp && sh ./entrypoint_test.sh'`;
  - the entrypoint test on the host, so its real-git case runs: `sh images/agent-codex/entrypoint_test.sh`;
  - an ACP smoke check: pipe one `initialize` line into `docker run -i --rm op-agent-codex:ci`, bounded by `timeout 60`, and assert the output contains `"version":"2.16.1"`.

  Without a third-party paths-filter action: a first step computes the changed paths with `git diff --name-only` against the base or `github.event.before`, and the later steps are skipped when nothing relevant changed.
- [ ] **Step 5: Verify locally.**
  - Run the backend commands from Step 3.
  - Run the image commands from Step 4 against the local Docker, which is already running; do not start or stop any other container. Remove the `op-agent-codex:ci` tag afterwards.
  - Check the workflow YAML with `python3 -c 'import yaml,sys; yaml.safe_load(open(".github/workflows/ci.yml"))'`.
- [ ] **Step 6: Commit** `ci: build the agent image, test its entrypoint under dash and run the agent end-to-end test`

### Task 8: Architecture docs and ADR-179

**Files:**
- Modify:
  - `docs/architecture/cross-cutting/agent-workloads.md`
  - `docs/architecture/cross-cutting/workload-containers.md` (the router routes and the retained tail)
  - `docs/architecture/cross-cutting/agent-runtime-manager.md` (§7.1 0.39.0 history and the three features)
  - `docs/architecture/09-architecture-decisions.md` (ADR-179)
  - `docs/architecture/11-risks-and-technical-debt.md`
  - the CI description doc: grep for `e2e-rpc-cluster` under `docs/` to find it
  - `images/agent-codex/README.md`, if Task 7 changed the test
  - `docs/architecture/12-glossary.md`, if "boot id" needs an entry

**Interfaces:** describes Tasks 1 to 7. Every value must match the code.

- [ ] **Step 1: Write** the docs per spec §6.
  - The risks file loses or narrows three entries:
    - the stderr reason;
    - on-demand values unmasked;
    - an outage read as `instance_lost`.
  - It keeps the remaining edges:
    - ServerAgents before 0.39.0;
    - values under 8 bytes;
    - a value split across the swap;
    - output before the release;
    - an outage longer than the recovery window ends `instance_lost`.
- [ ] **Step 2: Run** `bash scripts/check-docs.sh`. Expected: only the known `docs/superpowers` reference fails.
- [ ] **Step 3: Commit** `docs: agent workloads follow-ups, ADR-179`
