# Chat tool rounds duplicated by checkpoints — short design

## Problem

A portal chat that runs a slow tool (the built-in `generate_image`, ~30 s) shows the same tool call about ten
times, and only the last one has a result. The stored chat document of a real case holds ten assistant
messages carrying the **same** gateway call id (`call_…`), the same arguments and the same reasoning. They
are followed by one tool message and the final answer. Their ids grow by one `_final` per copy
(`msg_x`, `msg_x_final`, `msg_x_final_final`, …). The model called the tool once.

## Cause

While a round's calls run, the tool loop writes a checkpoint every `runCheckpointInterval` (3 s):
`CheckpointToolAssistant` → `writeAssistant` → `dropTrailingTurn` → `trailingTurnStart`, then
`appendTurnMessages`.

The checkpoint writes the round's assistant message (calls, no results yet) plus the pending final
message (`<id>_final`). `trailingTurnStart` extends the trailing block back over an earlier round only
when **tool messages** follow that round. A round whose calls are still running has none, so the next
checkpoint drops only the `_final` message. It keeps that message's id as the block id and appends the
round again. That is one more copy per checkpoint, and an id that gains `_final` each time.

## Goals

- **The writer never duplicates.** A round whose calls have no results yet belongs to the trailing turn
  and is replaced with it. The block keeps its first id, as the "Writer." bullet of `docs/architecture/cross-cutting/mcp-gateway.md` already states.
- **Documents already damaged are repaired on read.** That covers the transcript the portal shows, the
  history sent to the model, and the approval continuation. A stale copy is an assistant message with
  tool calls whose call ids all appear again in a later assistant message's tool calls. Gateway call ids
  are minted per call (`call_` + 12 random bytes hex), so a repeat can only come from this bug. The
  repair drops such copies.

## Non-goals

- No frontend change. The portal reads the repaired document from `GET /api/portal/chats/{id}`.
- No migration job. Damaged chats are repaired when they are read or written.
- The download feature is a separate PR.

## Approaches

1. **Writer fix only.** Damaged chats stay broken, and the next turn replays ten tool-call messages to
   the model. Rejected.
2. **Writer fix plus repair in the frontend.** The model history would still be damaged. Rejected.
3. **Writer fix plus one backend repair applied where the document is parsed and served (chosen).** It
   gives one rule in one place, and the frontend and the model both see the repaired document.

## Decisions

- `trailingTurnStart` also extends back over an assistant message with tool calls that directly
  precedes the block. This matches the existing "every earlier round back to the user's message" rule.
- Repair helper: `dropStaleToolRounds(messages []json.RawMessage) []json.RawMessage`. It drops every
  assistant message with tool calls whose call ids are all contained in the tool calls of a later
  assistant message, and returns the input unchanged (same slice) when nothing is stale.
  - `parseChatDoc` applies it, so every read-modify-write and every history build sees the repaired
    messages, and a write persists them.
  - `GetChat` applies it to the content it serves. It re-marshals only when something was dropped;
    otherwise it returns the stored bytes as they are.
- Docs: the "Writer." bullet of `docs/architecture/cross-cutting/mcp-gateway.md` gains one sentence: a round whose calls are still running is part
  of the block, and stale copies left by older versions are dropped when the document is read.

Calls left to the builder: test names, helper placement in the file, exact doc wording.
