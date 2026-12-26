# File areas follow-ups (#553–#561) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Fix the verified follow-ups of PR #552 (issues #553–#561) in one branch, `fix/file-areas-follow-ups`.

**Architecture:** Each task is one issue (or one coherent part of it), in the module that owns the code. The issues are the spec: each names the verified defect with file:line and the fix. The verification reports with full evidence are `.superpowers/sdd/2026-12-26-file-areas-follow-ups/verify-gateway.md` (G1–G8) and `verify-agent.md` (A1–A8, NEW-1–3).

**Tech Stack:** Go (modules `gateway/backend` = op-ai-gateway, `server-agent` = op-ai-server-agent), React/MUI/TypeScript frontend (`gateway/frontend`), arc42 docs checked by `scripts/check-docs.sh`.

**Spec:** GitHub issues #553–#561 (read with `gh issue view <n> --repo JL0R/op-ai-gateway`) plus the two verification reports above. Architecture: `docs/architecture/cross-cutting/file-areas.md` (§16–§20), `docs/architecture/cross-cutting/workload-containers.md`.

## Global Constraints

- All repo text (code, comments, commits, docs) in English; no LAN host names or personal data; never mention Claude, no Co-Authored-By trailer.
- Commit to `fix/file-areas-follow-ups` only. Commit bodies are substantive (what and why) and name the issue (`Refs #553` style; the PR closes them).
- ServerAgent version: bump `const Version` in `server-agent/internal/agent/agent.go` from `0.41.0` to `0.41.1` exactly once, in Task 3 (no new `agent.Features` flag in this plan → PATCH).
- No new dependencies. TS lib predates ES2023: no `findLast`, `toSorted`, `toReversed`, `at` on arrays.
- Go: code must pass `golangci-lint fmt --diff` and `golangci-lint run` (v2.15.0, gofumpt, gocritic) per module; `go vet`; `go test ./...` in the touched module; agent changes also `GOOS=windows go build ./...` in `server-agent`.
- Frontend: `npm run format:check`, `npm run lint`, `npm run build`, `npx vitest run <touched files>` in `gateway/frontend`; new UI strings in both de and en.
- Error/state codes that are new: `sync.watch_limited`, `sync.final_push_failed` (container level), the stale code of the existing `areasync` code set for a truncated `PutSnapshot` (reuse, do not invent a new one).
- Path-free errors: area errors never quote a path (`gateway/backend/internal/areas/client.go:35`).
- Docs: every behaviour change updates `docs/architecture/cross-cutting/file-areas.md` (and `workload-containers.md` where it concerns containers) in the same task; §20 entries that a task resolves are removed or rewritten there. `scripts/check-docs.sh` must pass.
- The implementer never dispatches subagents.

## Review Focus

- An area whose mark list is at the limit with a long retention: restore points of every band must survive, and an admin restore must still be marked (Task 3).
- A darwin host with two case-only-different remote paths: no delete may ever be pushed for the path that was not placed (Task 5).
- A container switched to `force_stop` while its final push is still running: the push must finish with the keys it opened with (Task 6).
- A working copy whose index predates the modes upgrade: no mass push of every file on the first scan (Task 8).
- The Chat component refactor: identical rendering and behaviour for agent mode, model options and the composer (Task 9).

---

### Task 1: Project access sweeps skip a failed row (#559)

**Files:** Modify `gateway/backend/internal/portal/service_agent_areas.go` (`ProjectMemberAgentSessions` ~629-655, `ProjectAccessLostAgentSessions` ~656-684), `gateway/backend/internal/acphub/projectaccess.go` (`sweepProjectAccess`), and the callers of `ProjectMemberAgentSessions`; tests next to them.

**Interfaces:** Signatures stay `(…) (map[string]string, error)` / `([]string, error)`. New contract: on per-row lookup failures the result holds every row that was decided, and the error is `errors.Join` of the row errors (a failure of the initial `ActiveAgentSessions` list still returns `nil, err`). Callers act on the result even when the error is non-nil, and log the error.

- [ ] Write failing tests: `TestProjectAccessLostSkipsFailedRow` (two sessions lost their access, a third row's `ChatMetaByID` fails with a non-NotFound error → both lost sessions in the map, error non-nil), `TestProjectMemberAgentSessionsSkipsFailedRow` (same shape), and an acphub test `TestSweepProjectAccessEndsPartialResult` (the dep returns a map plus an error → the sessions in the map are ended, the error is logged).
- [ ] Implement; update the doc comments ("a lookup that fails is an error" → the row is skipped and reported, nothing ends on a guess).
- [ ] Run `go test ./internal/portal/ ./internal/acphub/` and lint; commit `fix(portal): let the project access sweeps skip a failed row (#559)`.

### Task 2: Area client refresh gate, refresh cause, dead caller, broker test race (#560)

**Files:** Modify `gateway/backend/internal/areas/cache.go` (`viewCurrent` ~255-264, `refresh` ~401-429, `areaState`), `gateway/backend/internal/gateway/area_transport.go:229-237`, `gateway/backend/cmd/gateway/files_loops.go:112-113` (comment), `gateway/backend/internal/gateway/broker_test.go` (`brokerEnv`, lines ~59, ~331, ~545); tests in `internal/areas/cache_test.go`.

- [ ] Write failing tests: `TestStaleTreeRefreshSingleFlight` (setup of `TestStaleTreeRefusedWhileStreamDown`: mute the stream, advance the clock 46 s, make the fake delay journal reads, fire 8 concurrent `Stat` of one area → `journalReadCount()` rose by exactly 1 and all 8 succeed) and `TestStaleTreeRefusalKeepsCause` (journal reads answer 401 → `Code(err) == "files.storage_unavailable"` and `err.Error()` contains `401`).
- [ ] Implement a one-slot refresh gate (`chan struct{}` of capacity 1 on `areaState`, acquired with a `select` on the caller's ctx, `stale()` re-checked after acquiring), in the style of the existing `loadGate`. The subscription loop's refresh uses the same gate. Error text: `fmt.Errorf("%w: the area is out of date and could not be brought to the head: %w", ErrUnavailable, err)`.
- [ ] Drop the dead `withAreaCaller` line in `PurgeFileArea`; reword its doc comment and the `files_loops.go` comment (the system caller is wrapped for compaction only).
- [ ] Add `func (x *brokerEnv) setHandler(h http.HandlerFunc)` that assigns under `x.mu`; use it at both assignments. Verify `go test -race -count=3 -run TestBrokerCapsBodies ./internal/gateway/` passes.
- [ ] Run `go test ./internal/areas/ ./internal/gateway/` (and `-race` for `./internal/areas/`), lint; commit `fix(areas): single-flight stale-tree refreshes and keep the refresh cause (#560)`.

### Task 3: Snapshot marks keep their restore points (#553)

**Files:** Modify `server-agent/internal/areastore/snapshots.go` (`PutSnapshot` ~200-240, `pruneOldestAuto` ~248-265, `MaxSnapshots` comment ~21-24), `server-agent/internal/areasync/copy.go:432-455` (PutSnapshot error mapping), `server-agent/internal/agent/agent.go` (`Version` → `0.41.1`); tests in `areastore`, `areasync`; gateway `internal/areas` `RetainedMarks` test; docs file-areas (marks section, §20).

**Rules (exact):**
1. Thinning at the limit replaces `pruneOldestAuto`: candidates are marks with `Kind == auto`, excluding the newest restored mark (highest `Gen` among state `restored`) and excluding the mark with the highest seq. Drop the candidate `j` with minimal `Time[next] - Time[prev]` (its neighbours in the full seq-ordered list; a candidate at either end uses its single neighbour's gap), ties to the older. No candidate → `ErrSnapshotLimit`.
2. A new named or restored mark may make room with the same rule (NEW-1).
3. A new restored mark no longer deletes other restored marks: each other mark with state `restored` gets `Kind = auto` (keeps `State`, `Gen`, `Time`, label dropped). A no-op restore over an existing auto mark makes that mark named/restored as today.
4. An auto re-put at a seq that holds an auto mark keeps the better state (`clean` > `paused` > `torn`; `restored` is never lowered, as today) and refreshes only `Time`.
5. `PutSnapshot` answered `410 area.journal_truncated` maps to the copy's existing stale code, not `sync.storage_unavailable`.

- [ ] Bump `Version` to `0.41.1` (first commit of the branch's agent work).
- [ ] Write failing tests in `areastore`: `TestMarkLimitThinsDenseRun` (limit 8 via the test seam, fake clock: 3 marks a day apart, then 5 marks a minute apart, one more auto put → the 3 day-spaced marks remain, count 8), `TestRestoredMarkMakesRoomAtLimit` (limit 3, three auto marks, put named restored → ok, one auto mark gone), `TestSupersededRestoredMarkIsDemoted` (auto clean at 5; named restored at 5; named restored at 7 → a mark at 5 exists with kind auto, state restored, its gen; only 7 is named), `TestAutoRePutKeepsCleanState` (auto clean at 5, auto torn at 5 → state clean, time refreshed). In `areasync`: a truncated-410 `PutSnapshot` reports the stale code. Gateway: `RetainedMarks` keeps a demoted mark while inside the all band and drops it outside every band.
- [ ] Implement; confirm the agent's restored-generation check (`server-agent/internal/wlrt/areas.go` ~1089-1097, max `Gen` over state `restored`) still holds and add a comment there.
- [ ] Docs: the marks rules in file-areas.md (only the newest restore stays *named*; older ones become auto marks under retention; thinning at the limit); fix the `MaxSnapshots` comment.
- [ ] Run `go test ./internal/areastore/ ./internal/areasync/ ./internal/wlrt/` (server-agent), `go test ./internal/areas/` (backend), lint, windows build; commit `fix(areastore): thin marks at the limit and keep superseded restore points (#553)`.

### Task 4: Watch exhaustion is reported, no no-op push after a remote apply, descriptor chmod (#558)

**Files:** Modify `server-agent/internal/areasync/watch_linux.go` (~102-105, ~145), `server-agent/internal/areasync/engine.go` (~155-158, ~176-181), the pull's place/remove paths in `areasync/pull.go`, `server-agent/internal/wlrt/areas.go:1625-1632` (`removeInstanceDir`); tests in `areasync`, `wlrt`; docs file-areas §16/§20, portal i18n for the new state code if the sync chip maps codes (`gateway/frontend`).

- [ ] Write failing tests: `TestWatchAddFailureReportsWatchLimited` (inject an add error through a seam → the copy's state carries `sync.watch_limited`, logged once), `TestWatchInitFailureReportsWatchLimited`, `TestRemoteApplyDoesNotArmPush` (live copy, a remote record batch is applied → no push runs within 1 s: journal read count unchanged), and a `wlrt` test that the grace delete still removes a read-only tree.
- [ ] Implement: failed adds counted, one log per copy, `sync.watch_limited` while the count is > 0 or the watcher is absent on Linux. The engine records the names it placed or removed during an apply; watcher events for exactly those names, arriving before the debounce fires, do not arm a push (any other event still does). `removeInstanceDir` uses the descriptor-based `chmodDir` of `areasync/local.go:214-223` (export or share it within the module as fits).
- [ ] Frontend: if the sync chip maps codes to texts, add `sync.watch_limited` (de/en).
- [ ] Run `go test ./internal/areasync/ ./internal/wlrt/` (+ Linux leg: run the linux-tagged areasync tests in the local `golang:1.26` image with the module cache mounted and `GOPROXY=off`), lint, windows build; commit `fix(areasync): report watch exhaustion and skip the push after a remote apply (#558)`.

### Task 5: Case-insensitive hosts never push a delete for a case twin (#557)

**Files:** Modify `server-agent/internal/areasync/` (`copy.go` Open, `pull.go` place/`putOverLocal`, the remote-tree walk); tests in `areasync`; docs file-areas §16/§20.

**Interfaces:** `Copy` learns `foldsCase bool` at `Open` by a probe: create `<work dir>/.opsync-<16 hex>.tmp` (the existing temp-name pattern, so a crash-left probe is swept) and `Lstat` its case-swapped name; remove the probe. A test seam forces `foldsCase` true.

- [ ] Write failing tests (run on Linux with the seam, and natively on darwin where the probe finds APFS folding): `TestCaseTwinSkippedOnFoldingHost` (remote `/A.txt` and `/a.txt` → exactly one is materialized — the first in byte order of the full path, `/A.txt` — the other is reported `sync.entry_skipped` and not in the index; a following scan + push sends no delete and no conflict copy), `TestCaseTwinDirectories` (remote `/Src/x` and `/src/y` → `/Src/x` placed, `/src/y` skipped, no delete pushed), `TestCaseTwinResolvedWhenOneGoes` (the placed twin is deleted remotely → at the next pull the other is placed).
- [ ] Implement: on a folding host keep a case-folded map (`strings.ToLower` of each path segment is enough; document Unicode folding as a limit) of the placed remote tree; a remote path whose folded key collides with a placed path of a different spelling is skipped with `sync.entry_skipped`, never materialized, never indexed; a local path is never taken as the twin's base. Report the count in the copy state as for other skips.
- [ ] Docs: file-areas §16 (case-insensitive hosts) and §20.
- [ ] Run `go test ./internal/areasync/` natively (darwin) and in the Linux container, lint, windows build; commit `fix(areasync): skip case-only twins on case-insensitive hosts instead of deleting one (#557)`.

### Task 6: No keys for admin-stopped volumes; area ids for removed volumes; docs on the document cache (#555)

**Files:** Modify `gateway/backend/internal/portal/service_workload_volumes.go` (`documentVolumes` ~349-394), `service_workload_document.go` (~428-435 `VolumeAreaIDs`), possibly `server-agent/internal/wlrt` volume entry validation; tests in `portal` (and `wlrt` if touched); docs file-areas §18/§20, `docs/architecture/11-risks-and-technical-debt.md` §11.1, workload-containers.md.

- [ ] First read how the agent validates a volume entry without `DEK`/`Secret` (`server-agent/internal/wlrt`). If it rejects the whole document, change it to refuse only at start with the existing volume-unavailable reason; record which in the report.
- [ ] Write failing tests: `TestDocumentVolumesNoKeysWhenForceStopped` (admin_state `force_stop` → volume entries carry `AreaID`, no `DEK`/`Secret`; spec hash equals the running container's), `TestDocumentVolumesNoKeysWhenManualStopped` (`mode: manual` without `force_running`), `TestDocumentVolumesKeysBackOnStart` (`force_running` → DEK present), `TestDocumentVolumeAreaIDsAfterAllVolumesRemoved` (a container with live volume areas and no declared volumes gets `VolumeAreaIDs`), `TestUpdateKeepsVolumesOnOldStorageAgent` (an update with an unchanged volume set against a storage agent without `area_exclusive` is not refused). Agent: a running container switched to `force_stop` with a key-less document still completes its final push (the open set keeps its keys).
- [ ] Implement.
- [ ] Docs: state that every declared volume's DEK and bearer are also in the agent's on-disk document cache (sealed by an agent-key subkey on the same host), not only in memory, and that admin-stopped containers carry none; risks §11.1 likewise.
- [ ] Run `go test ./internal/portal/` (backend; the Postgres leg is not needed: no store change), agent tests if touched, lint; commit `fix(portal): send no volume keys for admin-stopped containers (#555)`.

### Task 7: Show a failing final push and the lease holder (#554)

**Files:** Modify `server-agent/internal/sample/sample.go` (`WorkloadContainerStatus` ~229-244), `server-agent/internal/wlrt/status.go` (~54-76), `server-agent/internal/wlrt/areas.go` (`instanceAreas.close` ~1211-1281, lease refusal path ~1056-1060), gateway status ingestion (`internal/portal/service_workload_servers.go` ~186, `service_workload_containers.go` ~344-349) and the container DTO, `gateway/frontend/src/components/WorkloadContainersView.tsx` (~225-240) + i18n; tests in each; docs file-areas §18/§20, workload-containers.md.

**Interfaces:** `WorkloadContainerStatus` gains `Sync string \`json:"sync,omitempty"\`` (value `sync.final_push_failed` while the container's own area set has a failed close) and `LeaseHolderServer string \`json:"lease_holder_server,omitempty"\`` (only the server id part of the holder, set with reason `volume_leased`). The DTO carries `sync` and `lease_holder_server_name` (the gateway maps the id to the server's name; an unknown id shows the id).

- [ ] First check whether the storage agent's lease refusal tells the acquirer the current holder. If yes, carry its server id part; if not, add it to the refusal body (storage side, same module) — never the session/user part of the holder.
- [ ] Write failing tests: `wlrt` — a container blocked while running whose volume close fails reports state `stopping`, reason `image_not_permitted`, sync `sync.final_push_failed`; after a successful retry `not_permitted` and no sync; a start refused with `volume_leased` reports the holder's server id. Gateway — the DTO carries `sync` and the holder's server name. Frontend — the row shows the captions "final push of a volume is failing" and "volume held by <server>, final push pending" (de/en).
- [ ] Implement.
- [ ] Docs: §18/§20 — a moved container's failed final push ends as a deletion on the old host after the grace; `break-lease` gives the same outcome at once; the new fields.
- [ ] Run agent + backend + frontend checks; commit `feat: show a volume's failing final push and its lease holder (#554)`.

### Task 8: Volumes keep file modes and owners (#556)

**Files:** Modify `gateway/backend/internal/areas/wire.go` (~155-183 `putPayload`, `putPayloadBound`), `areas.Node`, `history.go` (`restorePutOp` ~520-530, `sameNode`, `CopyAt`), `server-agent/internal/areaclient/tree.go` (~274-287, `Node`), `server-agent/internal/areasync` (`localNode`/`nodeOf`, `indexEntry`, `localChanged`, `wireNode`, `fileMode` in `pull.go` ~595-605, directory create/`chmodDir`), `areasync.Spec` (`KeepModes bool`), `server-agent/internal/wlrt` (volume copies set `KeepModes`; `chownTree` ~1193-1206 per-entry owners); new ADR-191 in `docs/architecture/09-architecture-decisions.md` (check that ADR-191 is still free on main first); docs file-areas §18/§20.

**Interfaces:** payload JSON fields `mode` (uint32: permission bits plus setuid/setgid/sticky, `omitempty`), `uid`, `gid` (`*int`, `omitempty`); `Node.Mode uint32`, `Node.UID, Node.GID *int` in both modules. `putPayloadBound` fixed part 256 → 320.

- [ ] Write failing tests: payload round trip with and without `mode`/`uid`/`gid` in both modules (an old payload decodes to mode 0 → defaults); `areasync` — a `KeepModes` copy pushes a `chmod 0600` as a change and a fresh copy materializes `0600` files and `0700` directories; a pre-upgrade index entry without a mode does not push on the first scan (adopts the local mode); a non-`KeepModes` copy never sends modes; `wlrt` — a `0700` directory and a `0600` file owned by uid 999 survive stop/start into a fresh working copy (owner applied when running as root or with `CAP_CHOWN`, otherwise skipped with the image-user fallback as today); gateway — an in-place restore and a restore into a new volume keep the modes, and a restore that changes only a mode is not a no-op.
- [ ] Implement.
- [ ] ADR-191 "Area entries carry optional file mode and owner for volumes" (context, decision, compatibility: older readers ignore the fields, an older gateway's restore drops them); mark the §20 limit resolved; file-areas §18.
- [ ] Run backend `go test ./internal/areas/ ./internal/gateway/` and `go test -tags e2e_area ./internal/areas/ ./internal/gateway/`, agent `go test ./...` + Linux leg (wlrt, areasync, areaclient with `-race`), lint both modules, windows build; commit `feat: keep file modes and owners of volumes in area entries (#556)`.

### Task 9: Split the Chat component (#561)

**Files:** Modify `gateway/frontend/src/components/Chat.tsx` (component from line 247); create helper/components files next to it (e.g. `chat/chatDerivations.ts`, `chat/ChatToolbar.tsx`, `chat/ChatComposer.tsx`, `chat/ChatTranscriptRows.tsx` — follow the existing folder layout); tests next to them. Report G7 in `verify-gateway.md` lists the responsibilities and helper names.

- [ ] First add tests for the two uncovered branches (`serverOverrideFilteredHint`, `chatModelsLoadingForToken`) against the current code; they pass before the refactor.
- [ ] Move the derivations into pure, exported, unit-tested helpers and the toolbar, composer and transcript rows into components. No behaviour or markup change: `Chat.test.tsx` and the other suites pass unchanged (no test edits besides imports).
- [ ] Target: no function in the touched files over cognitive complexity 15 (check with the repo's Sonar tooling or `eslint-plugin-sonarjs` if present; otherwise reason per function and say so in the report).
- [ ] Run format:check, lint, build, vitest for the touched and dependent suites; commit `refactor(chat): split the Chat component into helpers and parts (#561)`.

### Task 10: Docs pass and consistency (all)

**Files:** `docs/architecture/cross-cutting/file-areas.md` (§20 "Known limits that remain" and "Smaller notes"), `workload-containers.md`, `docs/architecture/11-risks-and-technical-debt.md`, `docs/architecture/09-architecture-decisions.md` index if ADR-191 needs listing, any README/operator doc listing sync state codes.

- [ ] Remove or rewrite every §20 entry the tasks resolved (marks, modes, case folding, watch, the smaller notes on refresh cause/single flight/`PurgeFileArea`/forgotten `stopping`), add the remaining limits (Unicode case folding not covered; #562 hardware checks), and make sure every new code (`sync.watch_limited`, container `sync`, `lease_holder_server`) is documented once.
- [ ] Run `scripts/check-docs.sh`; commit `docs: update the file-areas known limits after the follow-ups`.
