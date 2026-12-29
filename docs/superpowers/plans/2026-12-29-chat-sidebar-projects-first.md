# Chat sidebar projects first — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Projects (collapsible, state remembered per browser) on top of the chat sidebar, chats without a project below a thin divider.

**Architecture:** Only `ChatSidebar.tsx` changes its rendering; the collapsed state per project lives in `localStorage` through the existing `readStoredFlag`/`writeStoredFlag` helpers, wrapped in a small hook.

**Tech Stack:** React 19, MUI, vitest + Testing Library.

**Spec:** `docs/superpowers/specs/2026-12-29-chat-sidebar-projects-first-design.md`

## Global Constraints

- Storage key `op.chat.projectCollapsed.<projectId>`, value `'1'` = collapsed; missing = expanded.
- No heading for the chats without a project; i18n key `chatPersonalSection` removed (de + en).
- Divider only when both project sections and chats without a project exist.

## Review Focus

- Storage that throws (private mode): sidebar still renders and toggles for the page — covered by the helpers; test toggling works with a throwing `setItem`.
- Collapsed project holding a chat awaiting approval: the heading carries the approval dot (test).
- Collapsed project holding a running chat: the heading carries the running pulse (test).
- New chat in a collapsed project: the project expands (test).
- Fallback section (chat whose project is not listed) is collapsible like the others (covered by the shared render path).

---

### Task 1: Projects first, collapsible, divider

**Files:**
- Create: `gateway/frontend/src/components/chat/useCollapsedProjects.ts`
- Modify: `gateway/frontend/src/components/chat/ChatSidebar.tsx` (section rendering, list body)
- Modify: `gateway/frontend/src/i18n.ts` (drop `chatPersonalSection` from type, de, en)
- Test: `gateway/frontend/src/components/chat/ChatSidebar.test.tsx` (`project chats` block)

**Interfaces:**
- Produces: `useCollapsedProjects(): { isCollapsed(id: string): boolean; toggle(id: string): void; expand(id: string): void }`, `projectCollapsedKey(id: string): string`.

- [ ] **Step 1: Failing tests** in `describe('project chats')`, `localStorage.clear()` in `afterEach`:
  - `lists the projects before the chats without a project, below a divider`: `chat-project-fp_1` precedes `Mine` in document order (`compareDocumentPosition`); `getByRole('separator')` exists; `t.chatPersonalSection` text absent.
  - `collapses a project and remembers it across a reload`: click button named `Apollo` → `aria-expanded="false"`, `Launch plan` gone, `localStorage['op.chat.projectCollapsed.fp_1'] === '1'`; cleanup + re-render → still collapsed; click again → expanded, stored `'0'`.
  - `shows a collapsed project's approval and running state on its heading`: chat p1 `pending_approval: true`, `isChatRunning: id => id === 'p1'`, project collapsed via storage → `chat-project-approval-fp_1` and `chat-project-running-fp_1` present.
  - `opens a collapsed project when a new chat is started in it`: collapsed fp_1, click new shared chat → `aria-expanded="true"` and `newProjectChat('fp_1', true)`.
  - `renders no divider without projects` (no fileProjects, no project chats).
- [ ] **Step 2:** `npx vitest run src/components/chat/ChatSidebar.test.tsx` → new tests FAIL.
- [ ] **Step 3:** Implement the hook (state `Record<string, boolean>` overriding the stored flag) and the rendering: project sections first; heading = `ButtonBase`-style button with `ExpandMore`/`ChevronRight` icon, name, `aria-expanded`, `aria-controls` the list id; dots on the heading only while collapsed; new-chat buttons call `expand` before `newProjectChat`; `Divider` then the personal list; remove `chatPersonalSection`.
- [ ] **Step 4:** Same vitest command → PASS; then `npm run lint`, `npm run format:check`, `npm run build`, full `npx vitest run`.
- [ ] **Step 5:** Commit `feat: show chat projects first and let them collapse`.
