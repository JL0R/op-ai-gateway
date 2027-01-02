# Agent chat resume (#593) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A new prompt in an ended agent chat resumes the agent's conversation: from its own state (hand-over of the state area + ACP `session/load`) when possible, else from the chat text, and the divider says which.

**Architecture:** The gateway computes a resume plan (portal) before launching the new session; the hub (acphub) runs `session/load` instead of `session/new` for a state resume and falls back to `session/new` plus a transcript block on the first prompt; the portal hands the state area to the new session when the instance env is built; the sweep keeps a resume source's state area while the chat binds it; the entrypoint keeps an existing branch.

**Tech Stack:** Go (gateway/backend: `internal/store`, `internal/routing`, `internal/portal`, `internal/acphub`, `internal/gateway`, `internal/mcpgw`), POSIX sh (`images/agent-codex`), Python livecheck, React/TypeScript portal (`gateway/frontend`).

**Spec:** `docs/superpowers/specs/2027-01-02-agent-resume-design.md` (read it first; section refs below are to it).

## Global Constraints

- State resume end reasons: `idle`, `max_duration`, `user_stopped` (or a `failed` start whose `resume_mode = state`). Everything else: transcript fallback.
- `resume_mode` values: `''` (not a resume), `state`, `transcript`, `none`, `load_failed`.
- Transcript cap: **32 KiB** (32768 bytes of the assembled block); omission marker when anything was left out.
- Token and model may change on resume; template id, repo URL and ref may not (→ transcript); vault selection must contain every entry of the source's; current template `state_dir` must equal the source row's `state_dir`.
- `area_leased` retry window for a state resume: **45 s**.
- Migration and ADR numbers: **the next free ones at implementation time** (main at plan time ends at migration 177, ADR-203). Re-check `git fetch origin && grep` right before Task 1's commit and again before the PR.
- All three store drivers; run the Postgres leg with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set (provision like CI) for Tasks 1–2.
- i18n: German and English keys together in `gateway/frontend/src/i18n.ts`. German uses "Sitzung" (existing `agentSessionDivider: 'Neue Sitzung'`).
- No ServerAgent change, no agent version bump. No new error codes.
- Commits: no Claude name, no co-author trailer; substantive bodies; English.
- Go lint: `golangci-lint fmt --diff` and `golangci-lint run` per module (gofumpt, gocritic).

## Review Focus

1. **A chat with a second resume in a row (s1 → s2 → s3)**: the area must follow every hand-over; s3 loads the same thread. Test in Task 8 (`TestResumeChainLoadsSameThread`).
2. **A resume whose start fails before the dial** (`area_leased` after retries, gateway down): the next prompt still resumes with memory. Tests in Task 4 (plan picks the failed resume as source) and Task 7 (`TestStateResumeWithoutDialInheritsClean`).
3. **The transcript never lands in the chat document or the echo**: only the agent's first prompt carries it. Test in Task 8 (`TestTranscriptOnlyToAgent`).
4. **Old chats without the new fields** (divider without `agent_resume`, session rows with empty columns) render and behave as today. Tests in Task 10 (divider fallback text) and Task 1 (defaults).
5. **A template switch between runs**: no hand-over, transcript fallback, and the old state area is released to the sweep. Tests in Task 4 (plan) and Task 5 (sweep).

---

## Phase 1 — Store

### Task 1: Session columns

**Files:**
- Modify: `gateway/backend/internal/routing/agents.go` (struct `AgentSession`, constants)
- Modify: `gateway/backend/internal/store/migrate.go` (new migration, next free number)
- Modify: `gateway/backend/internal/store/sqlite_agents.go` (`agentSessionColumns`, `agentSessionArgs`, `scanAgentSession`, `UpdateAgentSession`)
- Modify: `gateway/backend/internal/routing/memory_store_agents.go` (copies the new fields; nothing to add if it stores the struct whole — check)
- Test: `gateway/backend/internal/store/agents_conformance_test.go`

**Interfaces:**
- Produces: `routing.AgentSession` fields `ResumedFrom string`, `ResumeMode string`, `WorktreeKey string`, `StateDir string`, `StateClean bool`; constants `routing.AgentResumeState = "state"`, `AgentResumeTranscript = "transcript"`, `AgentResumeNone = "none"`, `AgentResumeLoadFailed = "load_failed"`; `func (s AgentSession) EffectiveWorktreeKey() string` (WorktreeKey, or ID when empty); `func AgentEndResumable(reason string) bool` (true for idle, max_duration, user_stopped).
- Columns: `resumed_from text not null default ''`, `resume_mode text not null default ''`, `worktree_key text not null default ''`, `state_dir text not null default ''`, `state_clean integer not null default 0` (bool via the dialect's existing bool handling; follow how other boolean columns of agent tables are declared). `UpdateAgentSession` writes all five (they are mutable: `resume_mode`, `state_clean` change during the life; `acp_session_id` already is).

- [ ] **Step 1: Write the failing conformance test** `TestAgentSessionResumeColumns` in the agents conformance suite: create a session with all five fields set, read it back equal; update `ResumeMode` to `load_failed` and `StateClean` to true, read back; a session created without them reads `""`/false. Plus a unit test in routing for `EffectiveWorktreeKey` and `AgentEndResumable` (`parent_locked`, `instance_crashed`, `task_done` false).
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/store/ -run 'Conformance.*|TestAgentSessionResumeColumns' ./internal/routing/` — expect FAIL (unknown fields).
- [ ] **Step 3: Implement** the fields, constants, the migration (`addColumnIfMissing` ×5, like migration 176) and the store columns.
- [ ] **Step 4: Run** the same tests, then with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set — expect PASS on memory, sqlite, postgres. Also `go test ./internal/store/ -run Migrat`.
- [ ] **Step 5: Commit** `feat(agents): store resume fields on agent sessions (#593)`.

### Task 2: Hand-over of an area's owner

**Files:**
- Modify: `gateway/backend/internal/store/sqlite_file_areas.go`, `gateway/backend/internal/store/memory_file_areas.go`
- Modify: `gateway/backend/internal/portal/service_files_module.go` (the `fileAreas` interface)
- Regenerate: the tracing wrapper if the interface is wrapped (`go generate` as the repo does for `*_gen.go`; check `internal/tracing`)
- Test: `gateway/backend/internal/store/file_areas_conformance_test.go`

**Interfaces:**
- Produces: `ReassignLiveFileAreaOwner(ctx context.Context, ownerKind, fromOwnerID, toOwnerID, scope, scopeRef string) (bool, error)` — one conditional update of the **live** row (`deleted_at is null`) from `fromOwnerID` to `toOwnerID`; `true` when a row moved; `false, nil` when none matched; `storeerr.ErrConflict` when `toOwnerID` already owns a live row of that kind/scope (the unique live index).

- [ ] **Step 1: Failing conformance test** `TestReassignLiveFileAreaOwner`: moves a live session/state area (then `LiveFileAreaFor(session, to, state, "")` finds it by the same id, `from` is not found); a soft-deleted area is not moved (false); a second call is false (idempotent); a target that already owns a live state area is `ErrConflict` and nothing moved.
- [ ] **Step 2: Run** `go test ./internal/store/ -run TestReassignLiveFileAreaOwner` — FAIL.
- [ ] **Step 3: Implement** in both stores (SQL: `update file_areas set owner_id = ? where owner_kind = ? and owner_id = ? and scope = ? and scope_ref = ? and deleted_at is null`; map the unique violation to `ErrConflict` as the store does elsewhere).
- [ ] **Step 4: Run** all three drivers — PASS.
- [ ] **Step 5: Commit** `feat(files): hand a live area over to another owner (#593)`.

## Phase 2 — Portal

### Task 3: Transcript builder

**Files:**
- Create: `gateway/backend/internal/portal/agent_transcript.go`
- Test: `gateway/backend/internal/portal/agent_transcript_test.go`

**Interfaces:**
- Produces: `const AgentTranscriptCapBytes = 32768`; `func AgentTranscript(messages []json.RawMessage, capBytes int) string` — "" when no message qualifies.

Rules (spec §5.4): qualifying messages have `role` `user` or `assistant`, non-empty `content`, and no `agent_session_divider`; `reasoning`, tool calls, plans, error-only messages are ignored. Output: a framing paragraph, then oldest-first paragraphs `User: <content>` / `Agent: <content>`, then an end line. Pick newest-first until the next would exceed the cap (framing and end line count); when anything was dropped add the line `(earlier messages omitted)` right after the framing; a single newest message larger than the room left is cut at a rune boundary and marked `[…]`. Framing text (exact):

```
[Context from the gateway] This chat continues an earlier conversation. Your previous session ended and its memory could not be restored, so here is the earlier conversation as the chat shows it, oldest first. Treat it as background; the user's new message follows after it.
```

End line: `[End of the earlier conversation]`.

- [ ] **Step 1: Failing tests** `TestAgentTranscriptOrderAndRoles` (user+assistant oldest first, divider/reasoning-only/error-only skipped, tool calls absent), `TestAgentTranscriptCap` (40 messages of 2 KiB → result ≤ 32768 bytes, contains the omission line and the newest message, not the oldest), `TestAgentTranscriptHugeSingleMessage` (one 100 KiB message with multibyte runes → ≤ cap, valid UTF-8, ends the message with `[…]`), `TestAgentTranscriptEmpty` ("" for only dividers).
- [ ] **Step 2: Run** `go test ./internal/portal/ -run TestAgentTranscript` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: Commit** `feat(agents): build a capped chat transcript for a resume (#593)`.

### Task 4: The resume plan

**Files:**
- Create: `gateway/backend/internal/portal/service_agent_resume.go`
- Test: `gateway/backend/internal/portal/service_agent_resume_test.go`
- Modify: `gateway/backend/internal/portal/api.go` (+ regenerate `api_tracing_gen.go`) if the gateway reaches the service through the `API` interface

**Interfaces:**
- Consumes: Task 1 fields and helpers; Task 3 `AgentTranscript`; existing `readableAgentChatDoc`, `areasReady`, `agentFeatures.Has(serverID, AgentFeatureAreaSync)`, `fileAreas.LiveFileAreaFor`, `AgentSessionsWithAreaKeys` (or the per-session check the sweep uses).
- Produces:

```go
type AgentResumePlan struct {
	Mode         string // routing.AgentResumeState / Transcript / None
	ResumedFrom  string // the session whose state area and thread are taken over (state), else the previous session id
	ACPSessionID string // state only: the thread to load
	WorktreeKey  string // inherited key, or "" (the new session uses its own id)
	Transcript   string // transcript and state (the fallback if the load is refused); "" for none
}
func (s *Service) PlanAgentResume(ctx context.Context, owner auth.Token, chatID string, prev routing.AgentSession, plan AgentStartPlan) (AgentResumePlan, error)
```

Decision (spec §5.1): **source** = `prev` if `AgentEndResumable(prev.EndReason)` and state ended, or `prev.State == failed && prev.ResumeMode == state`. **State owner** = `prev.ID` when prev owns a live state area, else `prev.ResumedFrom` when `prev.ResumeMode == state` and that id owns one. Mode `state` needs: a source; `prev.ACPSessionID != ""`; `prev.StateClean`; `plan.Template.ID == prev.TemplateID`; `plan.RepoURL == prev.RepoURL && plan.RepoRef == prev.RepoRef`; every `prev.VaultEntryIDs` in `plan.VaultEntryIDs`; `plan.Template.StateDir != "" && == prev.StateDir`; areas ready; area_sync on the template's server; a state owner. Then `ResumedFrom` = state owner. Otherwise `transcript` if the transcript of the chat's messages is non-empty, else `none`; `ResumedFrom = prev.ID`. `WorktreeKey = prev.EffectiveWorktreeKey()` when same repo URL+ref, `prev.RepoURL != ""` and prev holds no area keys; else "". A lookup failure is an error; a missing row/area is just "condition false".

- [ ] **Step 1: Failing table test** `TestPlanAgentResume` with a base case that yields `state`, then one row per condition turned false (each → `transcript`), plus: empty chat → `none`; `parent_locked` → `transcript`; failed `state` resume before hand-over (area owned by `ResumedFrom`) → `state` with `ResumedFrom` = the first session; failed `load_failed` → `transcript`; a vault selection with an extra entry → `state`, one missing → `transcript`; token change (different `ParentTokenID`) → `state`; worktree key inherited for same repo, not for another ref, not while prev holds keys.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run TestPlanAgentResume` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** — PASS.
- [ ] **Step 5: Commit** `feat(agents): decide how an ended agent chat resumes (#593)`.

### Task 5: Hand-over at env build, worktree key, sweep

**Files:**
- Modify: `gateway/backend/internal/portal/service_agent_areas.go` (`AgentSessionAreas` / `addStateArea`)
- Modify: `gateway/backend/internal/portal/service_agent_sessions.go` (`agentRepoEnv` call site and signature)
- Modify: `gateway/backend/internal/portal/service_file_area_sweep.go` (`agentSessionGone`)
- Tests: `service_agent_areas_test.go`, `service_agent_sessions_test.go` (or where `agentRepoEnv` is tested), `service_file_area_sweep_test.go`

**Interfaces:**
- Consumes: Task 2 `ReassignLiveFileAreaOwner`; Task 1 fields.
- Produces: `agentRepoEnv(worktreeKey, repoURL string, areas []InstanceAreaDTO)` (callers pass `sess.EffectiveWorktreeKey()`; the key names `.worktrees/<key>` and `op/<key>`).

Behaviour: before the state area is ensured, when `sess.ResumeMode == state && sess.ResumedFrom != ""`, call `ReassignLiveFileAreaOwner(session, sess.ResumedFrom, sess.ID, state, "")`; `false` or `ErrConflict` (already ours) continue to `ensureExclusiveArea` unchanged; log Info `agents: state area handed over` (`session`, `from`). Sweep: `agentSessionGone(id)` is false (keep) while the chat exists and either (a) the chat's bound `agent_session_id == id` and the session is a resume source (same rule as Task 4, exported as an unexported helper `agentResumeSource(sess) bool` shared by both), or (b) the chat's bound session has `ResumedFrom == id` and `ResumeMode == state`. Read the bound id from the chat settings (`AgentChatSettings`-style read without an owner token: use the chats store the sweep already has).

- [ ] **Step 1: Failing tests** `TestAgentSessionAreasHandsStateOver` (s2 with resume fields gets s1's area id in its `kind: state` entry with lease holder `<server>/<s2>`; a second call is stable), `TestAgentRepoEnvInheritedKey` (key `ags_1` → `.worktrees/ags_1`, `op/ags_1`), sweep tests `TestSweepKeepsResumeSourceState` (ended idle, bound, no keys → kept), `TestSweepKeepsStateDuringHandOverGap` (chat bound to s2 with ResumedFrom s1 → s1's kept), `TestSweepReleasesStateAfterTemplateSwitch` (chat bound to s2 with ResumeMode transcript → s1's soft-deleted), `TestSweepReleasesStateOfNonResumableEnd` (`parent_locked` → soft-deleted as today).
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'TestAgentSessionAreasHandsStateOver|TestAgentRepoEnvInheritedKey|TestSweep'` — FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the whole portal package — PASS.
- [ ] **Step 5: Commit** `feat(agents): hand the state area to the resuming session and keep it while the chat binds it (#593)`.

### Task 6: Divider outcome and session DTO

**Files:**
- Modify: `gateway/backend/internal/portal/service_agent_chats.go`
- Modify: `gateway/backend/internal/portal/service_agent_sessions.go` (`AgentSessionDTO` + its builder)
- Tests: `service_agent_chats_test.go`, the DTO test

**Interfaces:**
- Produces: `func (s *Service) MarkAgentResume(ctx context.Context, owner auth.Token, chatID, sessionID, mode string) error` — sets `"agent_resume": mode` on the message whose `agent_session_divider == sessionID`; no such divider → no-op; same access rules as `BindAgentChat`. DTO fields `ResumedFrom string json:"resumed_from,omitempty"`, `ResumeMode string json:"resume_mode,omitempty"`.

- [ ] **Step 1: Failing tests** `TestMarkAgentResumeSetsDivider`, `TestMarkAgentResumeWithoutDividerNoop`, DTO round-trip of the two fields.
- [ ] **Step 2–4:** run → FAIL, implement, run → PASS.
- [ ] **Step 5: Commit** `feat(agents): record how a session resumed on its chat divider (#593)`.

## Phase 3 — Hub

### Task 7: Clean stop

**Files:**
- Modify: `gateway/backend/internal/acphub/hub.go` (`Relay` interface), `session.go` (`stopInstanceAndRevoke`, a `dialed bool` set when a relay opens), `areakeys.go` (caller)
- Modify: `gateway/backend/internal/gateway/agent_relay.go`, `gateway/backend/internal/mcpgw/router_relay.go`
- Modify: every fake `Relay` in tests (`acphub/fakeagent_test.go`, `gateway/agent_chat_endpoints_test.go`, `gateway/agent_relay_test.go`, others `grep -rn 'StopInstance(' --include=*_test.go`)
- Tests: `acphub/hub_test.go` (or a new `resume_test.go`), `mcpgw` router relay test

**Interfaces:**
- Produces: `type StopResult int` with `StopRemoved` (router answered 204/200: stopped, final push done, removed) and `StopNotFound` (404 `instance_not_found`); `Relay.StopInstance(ctx, containerID, instanceKey string) (StopResult, error)`; `mcpgw.StopInstance` returns `(mcpgw.StopResult, error)` likewise (or a bool `removed`; keep one enum shared by name).

Behaviour: at the end, `row.StateClean = result == StopRemoved || (row.ResumeMode == state && !s.dialed)` — a state resume that never opened a relay left the handed-over state untouched. Saved with the ended row. The area-key settle path keeps its current logic (`err == nil` = confirmed) and does not set `StateClean`.

- [ ] **Step 1: Failing tests** `TestEndSetsStateCleanOnRemovedStop`, `TestEndNotCleanOnNotFoundStop`, `TestEndNotCleanOnFailedStop`, `TestStateResumeWithoutDialInheritsClean`, and an mcpgw test for 204 → `StopRemoved`, 404 instance_not_found → `StopNotFound`.
- [ ] **Step 2–4:** FAIL → implement → `go test ./internal/acphub/ ./internal/mcpgw/ ./internal/gateway/` PASS.
- [ ] **Step 5: Commit** `feat(agents): remember whether a session's instance stopped cleanly (#593)`.

### Task 8: Load instead of new, fallback, transcript

**Files:**
- Modify: `gateway/backend/internal/acphub/hub.go` (`StartRequest`, `Launch`), `session.go` (`setup`, `prompt`), `recover.go` (reuse `recoverMethod`, the replay suppression)
- Test: `gateway/backend/internal/acphub/resume_test.go` (new; use the fake agent in `fakeagent_test.go`, extend it with a `session/load` that replays and a switch to refuse or crash)

**Interfaces:**
- Consumes: Task 1 fields, Task 7 `dialed`.
- Produces:

```go
type ResumeSpec struct {
	Mode         string // routing.AgentResume*
	ResumedFrom  string
	ACPSessionID string // state only
	WorktreeKey  string
	Transcript   string
}
// StartRequest gains: Resume ResumeSpec
```

`Launch` writes `ResumedFrom`, `ResumeMode`, `WorktreeKey`, `StateDir = tpl.StateDir` and, for state, `ACPSessionID` on the new row. `setup` after `handshake`: mode state → `session/load` (or resume, per `recoverMethod`) with `{SessionID, CWD: workspaceCWD, MCPServers}` under `replaying`, then the start model as today, `becomeReady(prev acp id, cfg)`; an **error answer** or no load capability → `session/new` as today and `ResumeMode = transcript` (`none` if `Transcript == ""`), Warn log `agents: resume load refused; resuming from the chat text` (`session_id`, `template_id`, `error`); a **connection end** during the load → `ResumeMode = load_failed`, end `agent_error` with detail `the agent could not load its earlier conversation`. `Dial` answering `ErrStateAreaLeased` while mode is state → retry with the existing backoff until 45 s from the first refusal, then today's end. The session keeps `pendingContext` (the transcript as one text block) when the final mode is `transcript`; the **first** `prompt` sends `[pendingContext] + blocks` to the agent and clears it, while the chat sink's `AppendTurn` and the echo get `blocks` only.

- [ ] **Step 1: Failing tests** `TestResumeStateLoadsThread` (fake records `session/load` with the old id, no `session/new`; the replayed updates do not reach the chat sink or an attached frontend; row ready with the old `ACPSessionID`), `TestResumeLoadRefusedFallsBack` (error answer → `session/new`, mode transcript, first prompt to the agent starts with the transcript block), `TestResumeLoadCrashEndsLoadFailed`, `TestTranscriptOnlyToAgent` (chat sink and echo carry only the user's blocks; second prompt has no transcript), `TestResumeAreaLeasedRetries` (two `ErrStateAreaLeased` then success → ready), `TestResumeChainLoadsSameThread` (s2 resumes s1, ends idle cleanly, s3 resumes s2 and loads the same acp id).
- [ ] **Step 2: Run** `go test ./internal/acphub/ -run 'TestResume|TestTranscript'` — FAIL.
- [ ] **Step 3: Implement.** Confirm (and test, `TestRecoverStartingResume`) that a gateway restart with a `starting` resume row that has an `ACPSessionID` recovers through `session/load`.
- [ ] **Step 4: Run** the whole acphub package with `-race` — PASS.
- [ ] **Step 5: Commit** `feat(agents): resume an ended session's thread with session/load (#593)`.

## Phase 4 — Gateway wiring

### Task 9: The run endpoint

**Files:**
- Modify: `gateway/backend/internal/gateway/agent_chat_endpoints.go` (`startAgentChatRun`, `launchAgentSession`, `agentFirstTurn`)
- Test: `gateway/backend/internal/gateway/agent_chat_endpoints_test.go`

**Interfaces:**
- Consumes: Task 4 `PlanAgentResume`, Task 6 `MarkAgentResume`, Task 8 `StartRequest.Resume`.

Behaviour: when the chat's bound session exists and is not live and `new_session` is set, after `PrepareAgentStart` call `PlanAgentResume(ctx, token, chatID, sess, plan)` and pass it as `Resume` to `Launch`. A first run (no bound session) passes no resume. `agentFirstTurn` after `wait` succeeds calls `MarkAgentResume(ctx, owner, chatID, row.ID, row.ResumeMode)` when `row.ResumeMode != ""` before `Prompt` (a failure is a Warn log, the prompt still goes). Info log `agents: session resumes` (`session_id`, `from`, `mode`).

- [ ] **Step 1: Failing tests** `TestNewSessionRunResumesState` (ended idle session with a state area → Launch receives mode state; divider gets `agent_resume: "state"`), `TestNewSessionRunResumesFromTranscript` (no `state_dir`), `TestFirstRunHasNoResume`.
- [ ] **Step 2–4:** FAIL → implement → `go test ./internal/gateway/ -run 'TestNewSessionRun|TestFirstRun|Agent'` PASS.
- [ ] **Step 5: Commit** `feat(agents): a new prompt in an ended agent chat resumes it (#593)`.

## Phase 5 — Image, portal, docs

### Task 10: Portal divider and banner

**Files:**
- Modify: `gateway/frontend/src/components/chat/agentDoc.ts` (parse `agent_resume` into `msg.resume?: 'state' | 'transcript' | 'none'`), `AgentBlocks.tsx` (text by mode), `AgentChatView.tsx` (banner hint), `gateway/frontend/src/i18n.ts`
- Tests: `agentDoc.test.ts`, `AgentChatView.test.tsx` (or `AgentBlocks` test)

Keys (de / en): `agentSessionDividerState` 'Neue Sitzung · mit Gedächtnis fortgesetzt' / 'New session · resumed with its memory'; `agentSessionDividerTranscript` 'Neue Sitzung · aus dem Chatverlauf fortgesetzt, ohne eigenes Gedächtnis' / 'New session · resumed from the chat text, without its own memory'; `agentSessionDividerNone` 'Neue Sitzung · ohne Gedächtnis gestartet' / 'New session · started without memory'; `agentEndedResumeHint` 'Wenn du weiterschreibst, setzt eine neue Sitzung das Gespräch fort.' / 'Write on and a new session continues the conversation.' Absent `agent_resume` keeps `agentSessionDivider`.

- [ ] **Step 1: Failing tests**: parse of the three modes and of an unknown value (ignored); each divider text rendered; absent → 'New session'; banner shows the hint.
- [ ] **Step 2–4:** `cd gateway/frontend && npx vitest run src/components/chat` FAIL → implement → PASS; then `npm run build && npm run lint && npm run format:check`.
- [ ] **Step 5: Commit** `feat(portal): say whether an agent chat resumed with its memory (#593)`.

### Task 11: Entrypoint keeps an existing branch; livecheck resume case

**Files:**
- Modify: `images/agent-codex/entrypoint.sh` (the `git worktree add -B` block, ~line 246)
- Test: `images/agent-codex/entrypoint_test.sh`
- Modify: `images/agent-codex/livecheck/drive.py` or a new `livecheck/resume.py` + `run.sh` case `resume`

Entrypoint: when `$OP_WORKTREE_DIR` is missing and `git -C "$repo_dir" show-ref --verify --quiet "refs/heads/$OP_BRANCH"` succeeds → `git worktree add "$OP_WORKTREE_DIR" "$OP_BRANCH"`; else today's `-B` from the start point. Livecheck `resume` case (spike at `/tmp/spike593/spike.py` is the model): container A with a host `CODEX_HOME` dir mounted at `/home/node/.codex`, prompt with a marker, container removed; container B with the same dir and another token: `loadSession` true, `session/load` ok, the next `/v1/responses` input contains the marker, requests carry B's token.

- [ ] **Step 1: Failing shell test** `existing branch, missing worktree dir keeps the branch's commits` in `entrypoint_test.sh`.
- [ ] **Step 2: Run** `sh images/agent-codex/entrypoint_test.sh` — FAIL.
- [ ] **Step 3: Implement** the entrypoint change and the livecheck case.
- [ ] **Step 4: Run** the shell test — PASS; build the image (`docker build -f images/agent-codex/Dockerfile -t op-agent-codex:spike593 .`) and `sh images/agent-codex/livecheck/run.sh op-agent-codex:spike593` — all cases OK.
- [ ] **Step 5: Commit** `feat(agent-codex): keep an existing session branch and live-check a resume (#593)`.

### Task 12: Architecture docs

**Files:**
- Modify: `docs/architecture/cross-cutting/agent-workloads.md` (§4 session row fields, §4.1, §4.5 rewrite of "no history for the agent", a new subsection "4.9 Resume after an end", §5 divider, §3.1 entrypoint branch rule and livecheck), `docs/architecture/cross-cutting/file-areas.md` (§17 lifetime and hand-over, §10 sweep rule), `docs/architecture/09-architecture-decisions.md` (new ADR, next free number), `docs/architecture/11-risks-and-technical-debt.md` (§11.1: the area-sync path of a resume not run on real hardware; token deletion drops memory), `docs/architecture/reference/` (data model columns, API DTO fields), `docs/architecture/06-runtime-view.md` if it has the agent chat scenario.

- [ ] **Step 1:** Write the docs from the spec (decisions, rules, limits); no branch-local references.
- [ ] **Step 2: Run** `make lint-docs` — PASS.
- [ ] **Step 3: Commit** `docs: agent chats resume after an end (#593)`.

## Finish

- Full verification: `cd gateway/backend && go test ./...` (two vendor-cost tests fail on clean main since 2027-01-01 — not this change), Postgres leg, `golangci-lint fmt --diff` + `run` per module incl. build tags, archtest, frontend test/build/lint/format:check, `make lint-docs`, `make sonar-scan` + branch findings.
- Re-check migration and ADR numbers against `origin/main`; remove `docs/superpowers/`; PR closing #593; enable Auto-fix.
