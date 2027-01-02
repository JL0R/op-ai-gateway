# Agent chats resume after an end (#593) — design

Branch-local working document (removed before the PR; the durable content goes to
`docs/architecture/cross-cutting/agent-workloads.md`, `file-areas.md`, the ADR log and the reference docs).

## 1. Intent

An agent session ends on its idle timer (or max duration, or the user's "Stop session"). The user writes
again in the same portal chat. Today that starts a brand-new session that knows nothing, while the chat
shows the whole old conversation right above it (Agent Workloads §4.5). The user experiences this as the
agent "forgetting" silently.

**Goal.** Continuing an agent chat continues the agent's conversation:

1. **Resume from the agent's own state** when the template has `state_dir`: the new session takes over the
   previous session's hidden state area and runs ACP `session/load` with the stored `acp_session_id`. The
   agent has its full thread (tool calls, reasoning, everything Codex stored).
2. **Fallback from the chat text** when (1) is not possible: the prior user and agent messages are sent to the
   agent as context with the first prompt.
3. **Say which it was.** The divider in the chat says plainly: resumed with its memory / resumed from the chat
   text / started without memory.
4. The agent finds its **working tree and branch** as it left them when the repository is the same.

**Non-goals.** External ACP clients (`/acp` `session/new` stays a fresh start; `session/load` over `/acp`
of an ended session is not added). Task runs (`POST /api/portal/agents/{slug}/tasks`) are unchanged. No LLM
summary of the transcript. No chat archiving (the user notes it will be needed some day; out of scope).

**Anti-goals.** A resume must never let a session act with rights the new start would not have: every check of
`PrepareAgentStart` runs unchanged for a resuming start. Two instances must never write one state area.
Nothing the old session wrote may be lost silently; when the state cannot be used the divider says so.

## 2. Decisions taken with the user

| Question | Decision |
|---|---|
| How long kept state lives | **As long as the chat exists** (and stays bound to that session). No new template setting. Kept state counts against its area quota like today. |
| Which ends allow a state resume | `idle`, `max_duration`, **`user_stopped`**. Every other end (and a `failed` start) gets the chat-text fallback. |
| May token, model or template change | **Token and model may change** (spike: both work after `session/load`). **Template or repository change → no state resume**, chat-text fallback. |
| Fallback | **Text only**: user and agent message text, no tool content, newest kept first, capped at **32 KiB**; no LLM summary. The same fallback applies when `session/load` fails. |
| How the state reaches the new session | **Hand-over**: the new session becomes the owner of the previous session's state area (approach A below). |

## 3. Verified facts the design rests on

**Spike (2027-01-01, real `images/agent-codex`, codex-acp 2.16.1 / Codex 0.178.0, livecheck stub as model
upstream).** Container A: `initialize`, `authenticate`, `session/new`, one prompt containing a marker word;
container removed. Container B, a **new container** with only the same `CODEX_HOME` directory mounted and a
**different run token**: `initialize` reports `loadSession: true`; `session/load` with A's session id
succeeds; its replay carries the old `user_message_chunk` and `agent_message_chunk` (10 notifications); the
next prompt's `/v1/responses` request carries the old conversation including the marker (9 input items vs 5
for a fresh thread) and the new bearer. A second run switched the model (`session/set_config_option` to
`local-qwen`) after the load: the request went to the new model with the history (14 input items). cwd was
`/workspace/repo` in both runs, as the hub sends. The spike did **not** go through the area sync; the
state directory was a shared bind mount. `CODEX_HOME` holds SQLite files (`state_5.sqlite`,
`thread_history_1.sqlite`, with WAL/SHM), which the sync copies as files after the container stopped.

**Code (main at 3253ae75).**

- The state area: owner_kind `session`, owner id = session id, scope `state`, one live row per owner/scope
  (unique partial index). Ensured in `AgentSessionAreas` → `addStateArea` → `ensureExclusiveArea`
  (`gateway/backend/internal/portal/service_agent_areas.go`, `service_workload_volumes.go`). Lease holder
  `<workload server id>/<session id>`; area key principal `agent_session:<session id>`.
- The sweep (`service_file_area_sweep.go`, `agentSessionGone`) soft-deletes it once the session is
  `ended`/`failed` and holds no area keys, or its chat is gone. Soft delete is final (no undelete); the purge
  follows 7 days later.
- Keys are revoked after a confirmed instance stop (`session.stopInstanceAndRevoke`, `acphub/areakeys.go`).
  The ServerAgent releases the lease after the final push; after a failed final push the lease runs out
  (TTL 30 s). A live lease of another holder refuses the start with `503 area_leased`.
- `session/load` with replay suppression exists in `acphub/recover.go` (`reattach`, `s.replaying`).
- The worktree: `OP_WORKTREE_DIR=<repo>/.worktrees/<session id>`, `OP_BRANCH=op/<session id>`
  (`agentRepoEnv`, `service_agent_sessions.go`). The entrypoint `cd`s into an existing worktree dir; a
  missing one is created with `git worktree add -B`, which **resets** an existing branch of that name.
- `BindAgentChat` (`service_agent_chats.go`) appends the divider `{"agent_session_divider": <new id>}`
  when the chat switches sessions; the portal renders it (`AgentBlocks.tsx`, i18n `agentSessionDivider`).

## 4. Approaches considered

| | Approach | Trade-off |
|---|---|---|
| **A (chosen)** | **Hand the state area over**: on a state resume the area row's `owner_id` moves from the old session to the new one. | Lease holder, area keys, restart survival, the sync chip and the sweep all key on the *current* session and keep working unchanged. One new store operation, one sweep rule. |
| B | The state area belongs to the chat (new owner kind). | Conceptually "memory per chat", but every session-keyed path (lease, survival check, sweep, sync chip) changes, and live areas need a migration. Much churn for the same behaviour. |
| C | Copy the old state into a fresh area at start. | Clean separation, but the storage server has no server-side copy; up to the quota would stream through the gateway. Slow, new machinery. |

## 5. Design

### 5.1 The resume plan

A portal run with `new_session` on a chat whose bound session has ended (the only entry point) computes a
**resume plan** before launching, in the gateway (`startAgentChatRun` → a new `portal` function next to
`PrepareAgentStart`). Input: the previous session row (the chat's bound `agent_session_id`, already read via
`boundAgentSession`), the new start plan, the chat document.

| Mode | When |
|---|---|
| `state` | all hold for the **resume source** (below): it has an `acp_session_id`; its stop was **clean** (`state_clean`, §5.8: the instance stop answered `204`, which the ServerAgent sends only after a successful final push); the new start uses the **same template id**, the **same repository URL and ref**, and a vault selection that **contains every entry of the source's** (a thread may hold tool output from those entries; `PrepareAgentStart` still checks each one is usable); the current template's `state_dir` is set and **equals the source's** (`state_dir` stored on the row at start, as recovery compares it); files module and storage on and the template's workload server declares `area_sync`; the source owns a **live state area** |
| `transcript` | not `state`, and the chat has at least one earlier user or agent message with text |
| `none` | neither (an empty chat) |

**The resume source** is the chat's bound session when it ended with `idle`, `max_duration` or
`user_stopped`, **or** when it is a `failed` start of a state resume (`resume_mode = state`, it never reached
`ready`): a resume that failed for a transient reason (a clone failure, a refused handshake, `area_leased`
after its retries, a gateway restart during its start) must not cost the memory. Such a failed session owns
the handed-over area (or its `resumed_from` still does, when it failed before the hand-over) and carries the
thread's `acp_session_id` (§5.2); the plan follows `resumed_from` while the bound session did not take the area
over. A session whose load itself failed (`resume_mode = load_failed`, §5.3) is not a source.

The plan also fixes the **worktree key** (§5.5) and, for `transcript` (and for `state`, as the fallback if the
load fails), the **transcript text** (§5.4).

A stop that was not clean (unconfirmed, a `404`, `503 final_push_failed`, keys revoked only at the 75-minute
deadline) means the storage may hold a state up to 30 s old whose SQLite and WAL files were copied at
different moments: the start resumes from the transcript and the divider says so. It does not wait for a later
confirmation.

### 5.2 The hand-over

The new session row carries `resumed_from` (the resume source's id), `resume_mode` (the plan's mode,
later corrected to the outcome, §5.3) and, for `state`, the source's `acp_session_id` **from the launch on**, so a
resume that fails before `ready` still names the thread, and a gateway restart during its start recovers it
through `session/load` like any session with an `acp_session_id` (builder: confirm `recover` treats such a
`starting` row that way). When the instance environment is built for a session with
`resume_mode = state` (`AgentSessionAreas`, before the state area is ensured), the gateway moves the previous
session's live state area to the new session: one conditional store update
`owner_id = <new> where owner_kind = session and owner_id = <old> and scope = state and deleted_at is null`.
It is idempotent: on a retry (the `instance_env_required` path) the new session already owns it and
`ensureExclusiveArea` finds it. If nothing was moved (the area vanished meanwhile), the session continues
without state: the hub sees no state to load and falls back (§5.3).

After the move everything else is the existing machinery: the state area entry carries the new lease holder
`<server>/<new session id>`, the new session's area secret is minted, the old session's secrets were already
revoked (a plan condition), the sweep now judges the area by the new session.

**The lease.** The old holder released it after its final push, or it runs out within the 30 s TTL. A start
refused with `area_leased` while `resume_mode = state` is retried by the hub's dial for up to 45 s (the TTL
plus margin) before it ends `agent_error` as today.

### 5.3 The hub: load instead of new

`acphub.StartRequest` gains the resume (previous `acp_session_id`, mode, transcript). In `session.setup`,
after `handshake`:

- **mode `state` and the agent advertises `loadSession`** (or `session/resume`, as `recoverMethod` picks):
  `session/load {sessionId: <previous acp_session_id>, cwd, mcpServers}` with the replay suppressed exactly
  as in recovery (`replaying`; config option updates are still taken). The chat already shows the history,
  so nothing of the replay is written or fanned out. Then the start model, as on a new session. The row's
  `acp_session_id` is the loaded id.
- **the load is refused** (an error answer, the agent has no load capability, or the state area was not handed
  over): `session/new` on the same connection, as today, and the mode becomes `transcript` (or `none` with an
  empty transcript). The refusal is logged at Warn with the agent's message; it does not fail the start.
- **the agent process dies or the relay breaks during the load** (a corrupt state can crash it, and
  `session/new` on the same state would likely crash again): the row's `resume_mode` becomes `load_failed` and
  the session ends `agent_error` ("the agent could not load its earlier conversation"), as a failed start does
  today. It is no resume source (§5.1), so the next prompt resumes from the transcript in a fresh state area and
  the broken one goes to the sweep. No second instance is started inside one start.
- The outcome is stored on the row (`resume_mode`) before `ready`.

A resumed session is a normal session from then on: it idles, stops, survives a ServerAgent restart
(its own state area) and can itself be resumed later. The chain `s1 → s2 → s3` is a sequence of hand-overs.

### 5.4 The transcript fallback

For `transcript` the **first prompt** sent to the agent gets one extra text block **before** the user's own
blocks. The block goes to the agent only: the chat document stores the user's message as typed, and the
echo to other frontends carries the user's blocks only.

Content: a short framing sentence (English; the agent reads it, the user never sees it), then the prior
messages oldest first as `User:` / `Agent:` paragraphs, then an end marker. Sources: every message of the
chat document before the new divider with `role` user or assistant and non-empty `content` (the user's text,
the agent's Markdown answer); dividers, thoughts (`reasoning`), tool calls, plans and error-only messages
are left out. **Cap 32 KiB** (bytes of the assembled block): messages are taken newest first until the next one
would not fit; when something was left out, the block says "earlier messages omitted". A single message
larger than the cap is cut at a rune boundary with the same mark.

### 5.5 The working tree and branch

A session row gains `worktree_key` (empty means its own id). A new session whose previous session had the
**same repository URL and ref** (as for `state`), and that **holds no area keys
any more** (no instance of it can still sync into the shared owner root, which has no lease), inherits the
previous session's effective worktree key, **in every mode** (memory and branch are independent: even a
transcript resume should continue on its branch). A previous session that still holds keys gives the new one its
own key, as today. `agentRepoEnv` uses the key for `OP_WORKTREE_DIR`
(`.worktrees/<key>`) and `OP_BRANCH` (`op/<key>`).

The entrypoint already enters an existing worktree directory. It must also not reset an existing branch: when
the worktree directory is missing but `refs/heads/$OP_BRANCH` exists, it runs
`git worktree add "$OP_WORKTREE_DIR" "$OP_BRANCH"` (no `-B`), else today's `-B` from the start point. This is an
image change (`images/agent-codex/entrypoint.sh` and its shell test).

### 5.6 The divider and the portal

The divider message gains **`agent_resume`**: `state`, `transcript` or `none`. `BindAgentChat` writes the
divider as today (the outcome is not known yet; without `agent_resume` the portal shows the old generic text).
When the session is ready (or has fallen back), the gateway's first-turn path (`agentFirstTurn`, after
`wait`) sets `agent_resume` on the divider whose `agent_session_divider` is the new session id, **before** the
prompt is sent. A failed start leaves the divider as it is.

Portal texts (German and English together, `i18n.ts`):

- `state`: "New session · resumed with its memory" / "Neue Session · mit Gedächtnis fortgesetzt"
- `transcript`: "New session · resumed from the chat text, without its own memory" / "Neue Session · aus dem
  Chatverlauf fortgesetzt, ohne eigenes Gedächtnis"
- `none`: "New session · started without memory" / "Neue Session · ohne Gedächtnis gestartet"
- absent: the existing `agentSessionDivider` text (old chats, a start in flight).

The ended banner's text says that writing continues the conversation (exact wording builder's call); the
button `agentNewSession` stays.

### 5.7 The sweep

`agentSessionGone` keeps a session's state area while its chat exists and the session is that chat's
**resume source or about to hand over to it**: the chat is bound to the session and it qualifies as a source
(§5.1), or the chat is bound to a session whose `resumed_from` is this one with `resume_mode = state` (the gap
between binding the new session and the hand-over, and a resume that failed before it). Otherwise the current rule applies unchanged. So the area lives as
long as the chat keeps that session as its resume point: a chat deletion, a session row deletion (template
deleted), or a new session that did not take the area over (a template switch, a failed plan) releases it to the
sweep, and the 7-day purge follows as today.

### 5.8 Schema and API

- **Migration** (next free number at implementation time, checked against `origin/main` and the open #591
  branch; do not fix it in docs before): `agent_sessions` gains `resumed_from text not null default ''`,
  `resume_mode text not null default ''` (`''`, `state`, `transcript`, `none`, `load_failed`), `worktree_key
  text not null default ''`, `state_dir text not null default ''` (the template's at start) and `state_clean`
  (boolean, default false: set when the session's instance stop answered `204`). All three drivers; Postgres leg provisioned like CI.
- `routing.AgentSession` gains the three fields; the store reads and writes them; the file-area store gains the
  owner hand-over update (memory, SQLite, Postgres; the tracing wrapper is generated).
- The session DTO of `GET /api/portal/agents/sessions…` gains `resumed_from` and `resume_mode` (diagnosis).
- No new error codes. No template field. No ServerAgent change (no version bump: the lease holder is an opaque
  string to it). The image changes (entrypoint) — the reference image's docs and the livecheck.

### 5.9 Verification

- Unit/integration tests per layer: the plan's decision table (every condition false on its own), the hand-over
  (idempotent, refuses a deleted area, all three drivers), the hub (load path, load failure → new + transcript,
  replay not written to the chat, the transcript block only to the agent, `area_leased` retry), the sweep rule,
  `agentRepoEnv` with an inherited key, the divider update, the portal texts.
- **Livecheck extension** (`images/agent-codex/livecheck/`): a resume case like the spike (new container, same
  `CODEX_HOME`, new token, `session/load`, the next request carries the old marker), plus the entrypoint's
  "existing branch, missing worktree dir" path in `entrypoint_test.sh`. CI runs the livecheck already.
- Not covered without real hardware: the area-sync path of `CODEX_HOME` (interval sync plus final push, then a
  pull into a new instance) end to end. It stays on the #562 list; the docs say so (Risks §11.1).

### 5.10 Known limits (accepted with the user)

- **Deleting the parent token deletes the memory.** `agent_sessions.parent_token_id` cascades on the token's
  deletion (a security property of run tokens, unchanged). The resume source's row goes, the sweep then takes
  its state area, and the chat resumes from the transcript only. Documented, not changed.
- Kept state lives as long as the chat binds its session; there is no chat archiving yet.

## 6. Left to the builder

- Package placement of the plan function and names of types/fields (beyond the column and JSON names above).
- The exact framing sentence of the transcript block and the banner wording.
- Whether a short bounded wait for the key revocation is worth it (§5.1).
- How the hub carries the transcript to the first prompt (a start-request field consumed by the first
  `Prompt`, or a prompt option) as long as it is sent once, to the agent only.
- ADR: one new ADR "an ended agent session resumes by handing its state area to the next session"
  (next free number at implementation time).
