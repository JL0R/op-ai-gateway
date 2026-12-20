# Chat tool-result downloads Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Images and text in a tool result in the portal chat can be downloaded.

**Architecture:**
- Download controls in `ToolCallBlocks.tsx`.
- Pure name/type helpers in `components/shared/toolResultFile.ts`.
- The existing `downloadBinary` (images) and `downloadText` (text) do the saving.

**Tech Stack:** React/TS, MUI, vitest (`gateway/frontend`).

**Spec:** `docs/superpowers/specs/2026-12-20-chat-tool-result-downloads-design.md`

## Global Constraints

- File name: `tool-<server>-<tool>-<callId>[-<n>].<ext>`. Each component is filtered to `[A-Za-z0-9._-]` (other characters become `-`), and `n` is 1-based for images.
- Text type: `.json` + `application/json` only when `JSON.parse(text)` gives an object or an array. Everything else is `.txt` + `text/plain`. The text is saved as is.
- A failed image download shows an inline error (`role="alert"`) under that image, never silently.
- Buttons appear only when a result exists.
- All UI text goes through i18n with DE and EN parity (`i18n.test.ts`).
- No ES2023 lib methods (`findLast`, `toSorted`, …): `npm run build` fails with TS2550 where vitest passes.
- `npm run lint` (0 errors, no new warnings), `npm run format:check`, `npm run build`.
- Sonar: no function above cognitive complexity 15.
- Commits are in English with a substantive body and no mention of Claude or AI.

## Review Focus

- A result with both text and images: one text button, one button per image, and distinct names.
- Text that is a JSON number or string (`"42"`, `"\"hi\""`): `.txt`.
- A server slug or tool name with characters like `/` or spaces: the name is filtered.
- An image url that fails to download (a non-fetchable url): the inline error shows.
- The result is still running: no buttons.

---

### Task 1: Download controls for tool results

**Files:**
- Create:
  - `gateway/frontend/src/components/shared/toolResultFile.ts`
  - `gateway/frontend/src/components/shared/toolResultFile.test.ts`
- Modify:
  - `gateway/frontend/src/components/ToolCallBlocks.tsx` (`ToolCallBlock`, the images box and the result `<details>`)
  - `gateway/frontend/src/i18n.ts` (DE + EN)
- Test: the existing tool-block test file. Find it with `grep -ln 'tool-result-images\|ToolCallBlocks' src/components/**/*.test.tsx src/components/*.test.tsx`.

**Interfaces:**
- Consumes:
  - `downloadBinary(name: DownloadName, url): Promise<boolean>` and `type DownloadName` (`shared/downloadBinary.ts`);
  - `downloadText(filename, content, mime)` (`shared/download.ts`);
  - `imageUrlsOf`, `textOf` in `ToolCallBlocks.tsx`;
  - `ChatToolCall {id, serverSlug, tool, arguments}`.
- Produces:
  - `toolResultFile(text: string): { extension: 'json' | 'txt'; mime: 'application/json' | 'text/plain' }`;
  - `toolDownloadName(serverSlug: string, tool: string, callId: string, index: number | null, extension: string): string`.

- [ ] **Step 1: Write the failing helper tests.** In `toolResultFile.test.ts`:
  - `toolResultFile`:
    - `'{"a":1}'` → json;
    - `'[1,2]'` → json;
    - `'42'` → txt;
    - `'"hi"'` → txt;
    - `'model: sd\ncount: 1'` → txt;
    - `''` → txt.
  - `toolDownloadName`:
    - `('image','generate_image','call_ab12',null,'json')` → `'tool-image-generate_image-call_ab12.json'`;
    - with index 0 and `'png'` → `'tool-image-generate_image-call_ab12-1.png'`;
    - `('my server','a/b','c d',null,'txt')` → `'tool-my-server-a-b-c-d.txt'`.
- [ ] **Step 2: Run them and see them fail.** `cd gateway/frontend && npx vitest run src/components/shared/toolResultFile.test.ts`
- [ ] **Step 3: Implement the helpers.**
- [ ] **Step 4: Write the failing component tests** in the tool-block test file. Mock `downloadBinary` and `downloadText` with `vi.mock` on their modules.
  - **Text plus one image:** the text button (`aria-label` `t.chatDownloadToolResult`) calls `downloadText` with `'tool-<slug>-<tool>-<id>.txt'`, the text and `'text/plain'`. The image button (`aria-label` `t.chatDownloadImage`) calls `downloadBinary` with a name function that maps `'png'` to `'tool-<slug>-<tool>-<id>-1.png'`.
  - **JSON text** → `.json` + `application/json`.
  - **`downloadBinary` resolves false** → an element with `role="alert"` shows the error text.
  - **A call without a result** (running) → no download buttons.
- [ ] **Step 5: Implement it in `ToolCallBlocks.tsx`.**
  - Extract a `ToolResultImages` component (images plus per-image button plus failed index state, like `ImageTurn`).
  - Add a text download `IconButton` with `DownloadIcon` inside the result block, next to its summary or above the `<pre>`, shown only when `resultText !== ''`.
  - Keep `ToolCallBlock` under complexity 15.
- [ ] **Step 6: i18n.**
  - Add `chatDownloadToolResult` (DE "Ergebnis herunterladen", EN "Download result").
  - Reuse `chatDownloadImage` and `chatImageDownloadError`.
- [ ] **Step 7: Run the gates**, from `gateway/frontend`:
  - focused vitest, plus `src/i18n.test.ts` and `src/arch.test.ts`;
  - the full `npx vitest run --retry=2` once;
  - `npm run build`, `npm run lint`, `npm run format:check`;
  - `bash scripts/check-docs.sh` from the repo root. Only the known docs/superpowers reference failure is acceptable.
- [ ] **Step 8: Docs.** If `docs/architecture` describes the chat's tool blocks (grep `tool-result-images\|tool block\|ToolCallBlock`), add one sentence there about the downloads. Otherwise skip.
- [ ] **Step 9: Commit** as `feat(portal): download images and data from chat tool results`, with a body.
