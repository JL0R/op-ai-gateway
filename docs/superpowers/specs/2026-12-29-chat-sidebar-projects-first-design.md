# Chat sidebar: projects first, collapsible — short design

Branch-local working file (removed before the pull request).

**Intent.** In the portal chat sidebar the user wants the projects and their chats on top, each project
collapsible with the state remembered, and the chats without a project below a small separator. Today the
personal chats come first (heading "Meine Chats / My chats" when projects exist), then the project sections,
none collapsible ([ChatSidebar.tsx](../../../gateway/frontend/src/components/chat/ChatSidebar.tsx)).

**Goals.** Projects first, in today's order (listed projects, then the fallback sections for chats whose project
is not listed). A project heading toggles its chat list; the state survives a reload. A thin separator, no text,
between the projects and the chats without a project; no separator when either side is empty. The
"My chats" heading goes away (and its i18n key with it).

**Non-goals.** Server-side storage of the collapsed state; reordering projects; collapsing the chats without a
project; any change to the unified-projects work on `feat/unified-projects`.

**Anti-goals.** A collapsed project must not hide that one of its chats awaits an approval or is running.

**Approaches.** (a) Per-project flag in `localStorage`, like the sidebar's own collapsed flag
(`op.chat.sidebarCollapsed`) — chosen: same mechanism already in use, no API change, per browser. (b) Server-side
per-user preference — rejected: needs an API and storage for a cosmetic state. (c) One stored JSON set of
collapsed ids — rejected: one key per project reuses `readStoredFlag`/`writeStoredFlag` as they are.

**Decided.**
- Key `op.chat.projectCollapsed.<projectId>`, `'1'` collapsed; missing means expanded (new projects start open).
- The project name in the heading is a button with a chevron and `aria-expanded`; the new-chat buttons stay to
  its right.
- A collapsed heading shows the approval dot when any of its chats has `pending_approval`, and the running pulse
  when any of its chats runs.
- Starting a new chat in a collapsed project expands it first.

**Left to the builder.** Exact spacing and the chevron icon; the separator is an MUI `Divider`.
