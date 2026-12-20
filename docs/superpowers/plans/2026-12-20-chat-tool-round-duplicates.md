# Chat tool round duplicates Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Checkpoints of a running tool round must not append the round again. Chat documents damaged this way must be repaired when read.

**Architecture:** Two changes in `gateway/backend/internal/portal/service_chats.go`:
- `trailingTurnStart` treats an assistant message with tool calls directly before the block as part of the trailing turn.
- A repair helper `dropStaleToolRounds`, applied in `parseChatDoc` and in `GetChat`, drops stale copies.

**Tech Stack:** Go (module `op-ai-gateway`, `gateway/backend`).

**Spec:** `docs/superpowers/specs/2026-12-20-chat-tool-round-duplicates-design.md`

## Global Constraints

- A stale copy is an assistant message with a non-empty `tool_calls` whose every call `id` also appears in the `tool_calls` of a later assistant message. Only such messages are dropped; everything else keeps its order and bytes.
- `dropStaleToolRounds` returns the input slice itself when nothing is stale.
- `GetChat` re-marshals only when something was dropped.
- The trailing block keeps its first message id across checkpoints and the commit (`<id>`, `<id>_r1`, …, `<id>_final`). No `_final_final` may ever appear.
- The approval path (`service_chats_approval.go`, `trailingTurnStart` + `trailingRounds`) keeps working: a turn awaiting approval is a round message carrying `pending_approval` and no final message.
- Go passes `golangci-lint fmt --diff` and `golangci-lint run` (gofumpt, gocritic). No function above cognitive complexity 15 and no more than 7 parameters (Sonar).
- Commits are in English with a substantive body and no mention of Claude or AI.

## Review Focus

- **Two checkpoints while a call runs, then the commit:** exactly one round message, one tool message and one final message, with ids `<id>`, `<id>_final`.
- **Multi-round turns** (round 1 answered, round 2 running): checkpoints keep rounds 1 and 2 once each.
- **Awaiting approval, then the continuation:** no duplicated round.
- **A damaged document with N copies, read through GET, history build and the next write:** a single round. An undamaged document is served byte-identical.
- **Two different turns with distinct call ids:** never merged or dropped.

---

### Task 1: Writer fix and read-side repair

**Files:**
- Modify: `gateway/backend/internal/portal/service_chats.go` (`trailingTurnStart` ~1462; `parseChatDoc` ~700; `GetChat` ~198; the new helper `dropStaleToolRounds` next to `trailingTurnStart`)
- Test: `gateway/backend/internal/portal/service_chats_test.go` (or a new `service_chats_rounds_test.go`)
- Docs: `docs/architecture/cross-cutting/mcp-gateway.md`, the "**Writer.**" bullet (~line 1119)

**Interfaces:**
- Consumes:
  - `CheckpointToolAssistant(ctx, owner, chatID, AssistantTurn) (map[string]string, error)`;
  - `CommitAssistant(ctx, owner, chatID, AssistantTurn, status) error`;
  - `AssistantTurn.Rounds []ToolRound` (`ToolCalls []StoredToolCall`, `ToolResults []StoredToolResult`);
  - `GetChat`;
  - `store.NewMemoryChatStore(0)`, as `TestCheckpointThenCommitAssistant` uses it.
- Produces: `func dropStaleToolRounds(messages []json.RawMessage) []json.RawMessage`.

- [ ] **Step 1: Write the failing tests.**
  - `TestToolCheckpointWhileCallRunsKeepsOneRound`:
    1. Create a chat with one user message.
    2. Call `CheckpointToolAssistant` three times with one round (one call `call_a`, no results) and empty final text.
    3. Call `CommitAssistant` (`"complete"`) with that round plus a result for `call_a` and final text `done`.
    4. Assert, via `GetChat`:
       - roles in order `user, assistant, tool, assistant`;
       - the round message id equals the first checkpoint's round id;
       - the final id is that id + `_final`;
       - no id contains `_final_final`.
  - `TestToolCheckpointKeepsEarlierRoundsOnce`:
    1. Write a checkpoint with round 1 answered (call `call_a` with a result) and round 2 running (call `call_b`, no result).
    2. Write it again.
    3. Assert one assistant message per round: `call_a` once, `call_b` once.
  - `TestDropStaleToolRounds` (table):
    - **Nothing stale:** returns the same slice. Check `&out[0] == &in[0]` and that the lengths are equal.
    - **Three copies of `call_a`, then a tool message, then a final assistant:** keeps the last copy, the tool message and the final message.
    - **A copy with calls `{a}` before a round with calls `{a, b}`:** the copy is dropped.
    - **A round `{a, b}` before a round `{a}`:** both are kept. Not every id of the earlier round recurs.
    - **Two turns separated by a user message with distinct ids:** untouched.
  - `TestGetChatRepairsDamagedDocument`:
    1. Seed a chat whose content holds the damaged shape (user, 3 assistant copies with `call_a`, tool, final).
    2. Assert that `GetChat` serves 1 copy.
    3. Assert that an undamaged chat's content is served byte-identical to what was stored.
- [ ] **Step 2: Run them; they fail.** `cd gateway/backend && go test ./internal/portal/ -run 'TestToolCheckpoint|TestDropStaleToolRounds|TestGetChatRepairsDamagedDocument' -count=1`
- [ ] **Step 3: Implement.**
  - `trailingTurnStart`: after reaching an assistant message, keep extending while the message before it is a `tool` message (existing) **or an assistant message with tool calls**.
  - `dropStaleToolRounds`, applied in `parseChatDoc` and in `GetChat`. GET re-marshals through `chatDoc` only when the result is shorter.
  - Update the `trailingTurnStart` doc comment.
- [ ] **Step 4: Run the focused tests, then the package and the module.**
  - `go test ./internal/portal/... ./internal/gateway/... -count=1`.
  - `go test ./...` from `gateway/backend` once.
  - `TestResolveEmitsSpan` fails only at `-count>=2`; that is known.
- [ ] **Step 5: Lint.** `golangci-lint fmt --diff ./...` (empty) and `golangci-lint run ./...` (0 issues), then archtest (`go test ./internal/archtest/...`).
- [ ] **Step 6: Docs.** Add one sentence to the "**Writer.**" bullet: a round whose calls are still running belongs to the block, and stale copies of a round left by older versions are dropped whenever the document is read. Run `bash scripts/check-docs.sh`. Only the known docs/superpowers reference failure is acceptable.
- [ ] **Step 7: Commit** as `fix(chat): stop checkpoints from duplicating a running tool round`, with a body that states the cause and the repair.
