# File Areas Phases 2–5 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Chat file tools and a file panel (phase 2), projects with shared read-along chats (phase 3), live-synced agent working copies (phase 4) and exclusive persistent volumes for workload containers (phase 5, #509), on top of the merged phase-1 area store.

**Architecture:** The gateway stays storage-free: every file operation goes through the phase-1 `internal/areas` client, now authorized per caller. A new built-in MCP kind `builtin_files` and new `/api/portal/files/*` routes share one gateway-side file service that maps chat roots (`/me`, `/chat`, `/project/<name>/…`) to areas. Workload ServerAgents get their own copy of `areacrypt`, a small area client and a sync engine that materializes areas under a new `workload_areas_dir`, bind-mounts only those agent-created directories, and adds leases with fencing epochs on the storage side for exclusive volumes.

**Tech Stack:** Go 1.26 (gateway module `op-ai-gateway`, ServerAgent module `op-ai-server-agent`, `golang.org/x/sys/unix` for inotify and FICLONE, no new third-party module), SQLite + Postgres via `internal/store`, React/MUI portal with vitest, arc42 docs checked by `scripts/check-docs.sh`.

**Spec:** `docs/superpowers/specs/2026-12-22-file-areas-design.md` (§6.1, §6.4–§6.7, §7, §9 items 2–5). As-built phase 1: `docs/architecture/cross-cutting/file-areas.md`, ADR-180–183.

## Global Constraints

- One PR for phases 2–5 on branch `feat/file-areas-tools-sync`; never commit to `main`.
- Migrations: **162** `file_projects`, **163** `chats_project`, **164** `agent_templates_sync`, **165** `file_area_retention`, **166** `workload_container_volumes`; each one renames the data-model migration-count anchor everywhere. ADRs **ADR-184–188** (ADR-183 is the highest).
- ServerAgent `Version` 0.40.0 → **0.41.0**; new features `area_sync` and `workload_volumes`, both `Since: "0.41.0"`, declared only when `workload_areas_dir` is set (new capability bit 16).
- Anti-goals (spec §3): the gateway writes no file content to its disk or database; a storage server never sees names, paths or content; an admin reads no chat or file not shared with them, including via captures; agents never build over a network file system; a writer's change is never silently lost.
- Every tool call and every portal file route runs **as the caller**: the area resolver refuses a caller without access and refuses soft-deleted areas; only the files loop (compaction, sweep, purge) runs as the system.
- Read tools run without asking; write tools (`write`, `edit`, `mkdir`, `move`, `delete`) need approval until the user allows tools for the chat (ADR-172).
- Visible roots (spec §6.1): `/me`, `/me/groups/<group>`, `/chat`, `/project/<name>`, `/project/<name>/groups/<group>`, `/project/<name>/chat`. The model never sees an area id.
- Conflict copy name stays `<stem> (conflict <writer> <YYYY-MM-DD HHMMSS> UTC)<ext>` (phase 1); agents use writer `agent <session id prefix 8>`.
- Project membership never reveals whether a user exists: names are shown only for users who share an active user group or a live project with the caller; everyone else is invited by email, the answer to an invite is identical for known and unknown addresses, and a mail goes out only when the address belongs to a user.
- Project roles `owner|writer|reader`; new tables `file_projects`, `file_project_members`; the existing usage `projects` tables are untouched.
- Sync modes `live`, `interval`, `start_end`, `auto`; `auto` = `live` when a direct path has RTT ≤ **10 ms**, otherwise `interval` **30 s**; debounce **200 ms**; working-copy grace **1 h** (configurable).
- Lease renew every **10 s**, TTL **30 s**, epochs strictly increasing across storage-agent restarts; volume default sync `interval` **60 s**.
- Retention default: all for 24 h, hourly back to 7 d, daily back to 30 d (phase-1 `areas.Retention`), configurable per area.
- Mount policy (ADR-161 amendment): the only mount the ServerAgent ever adds is a bind mount whose source is a directory it created itself under `workload_areas_dir`; Binds, Volumes, Tmpfs, devices and privileges stay refused.
- DEKs reach a workload ServerAgent only while one of its instances or volumes needs the area, in memory only; storage ServerAgents never get a DEK.
- No `findLast`/`toSorted` in the frontend (TS lib predates ES2023); every new i18n key in both `de` and `en`.
- Commits name no AI tool and carry no Co-Authored-By trailer; commit bodies are substantive; repo text is English and carries no LAN host names.
- Gates per task as touched: `go test ./...` in the module, `golangci-lint` **v2.15.0** `fmt --diff` and `run` per module (backend also with `--build-tags e2e_agent,e2e_area`), `go test ./internal/archtest/` in both modules, frontend `npm run format:check && npm run lint && npm run build && npx vitest run`, `scripts/check-docs.sh`; store and migration tasks also with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set.

## Review Focus

1. **A path that escapes on the workload host** (a symlink in an area pointing at `/etc`, then a file below it, or `..` in a remote entry): the sync engine must never write, chmod or delete outside the working copy; every host-side file operation goes through `os.Root`. Test owned by Task 13 (`TestApplyRemoteNeverFollowsSymlinkOutOfRoot`).
2. **A project reader or a removed member keeps a cached grant**: the caller-checked resolver runs on every operation, not once per cached tree; a reader's write tool, panel upload or agent push is refused with `files.read_only`, and a removed member's very next call is `files.not_found`. Tests owned by Task 1 (`TestResolveIsCalledPerOperation`) and Task 9 (`TestRemovedMemberLosesAccessImmediately`).
3. **A stale fencing epoch after a lease break or a storage-agent restart**: a late append from the old holder is refused even when the storage agent restarted between break and append. Test owned by Task 18 (`TestEpochSurvivesRestartAndFencesOldHolder`).
4. **Model writes with no or a stale version** to an existing file: never a silent overwrite; an omitted `expected_version` on an existing path is a tool error that tells the model to read first, a stale one is a conflict copy named in the result. Test owned by Task 3 (`TestWriteToolNeverOverwritesSilently`).
5. **A tool result or panel listing for a shared project chat showing another member's `/me`**: roots of a turn are computed for the member who writes that turn, never for the chat's creator. Test owned by Task 10 (`TestSharedChatTurnSeesOnlyWritersMe`).

---

## File Structure

**Gateway (`gateway/backend`)**

| Path | Responsibility |
|---|---|
| `internal/areas/client.go`, `cache.go` | per-operation resolve, stale-tree refusal, tree-ahead detection |
| `internal/areas/history.go` (new) | snapshots, list-at-seq, versions, restore |
| `internal/areas/wire.go`, `upload.go`, `client.go` | optional per-chunk `sizes` in entry payloads |
| `internal/mcpgw/files/` (new) | `builtin_files` tools, root resolution, limits |
| `internal/gateway/file_service.go` (new) | the one gateway file layer used by tools and routes |
| `internal/gateway/files_endpoints.go` | panel routes |
| `internal/portal/service_file_roots.go` (new) | roots per caller and chat, caller-checked `AreaAccessFor` |
| `internal/portal/service_file_projects.go` (new) | projects, members, roles, leaving |
| `internal/portal/service_chats*.go` | project/shared chats, read-along access |
| `internal/gateway/chat_runs*.go` | chat-keyed turn lock, per-writer principal, chat id in tool ctx |
| `internal/portal/service_agent_areas.go` (new) | per-session area grants, instance area specs, state area |
| `internal/gateway/area_relay.go` (new) | storage relay for agents without a direct path |
| `internal/portal/service_workload_volumes.go` (new) | volume areas, leases, snapshots, restore |
| `internal/store/` | migrations 162–165, project/area/volume rows |

**ServerAgent (`server-agent`)**

| Path | Responsibility |
|---|---|
| `internal/areacrypt/` (new, copy) | keys, seals, ids, chunker; vectors test |
| `internal/areaclient/` (new) | wire client: chunks, journal, stream, checkpoint, lease, snapshots |
| `internal/areasync/` (new) | working copy, index, watcher, ignore rules, push/pull, conflicts, modes, RTT |
| `internal/areastore/lease.go`, `snapshots.go` (new) | leases with fencing, snapshot marks |
| `internal/wlrt/` | mounts in the create config, instance areas header, volumes, pause/exec, stop-time push |
| `internal/wlrt/docker/client.go` | `Mounts`, `Pause`, `Unpause`, `Exec` |
| `internal/config/config.go` | `workload_areas_dir`, `workload_area_grace_seconds` |

**Frontend (`gateway/frontend/src`)**: `api/files.ts` (extend), `api/fileProjects.ts` (new), `components/files/` (new: `FilePanel.tsx`, `FileTree.tsx`, `FileEditor.tsx`, `FileVersionsDialog.tsx`), `components/projects/FileProjectView.tsx` (new), `components/Chat.tsx`, `chat/ChatSidebar.tsx`, `chat/ChatStore.tsx`, `chat/AgentStatusBar.tsx`, `components/views.tsx`, `App.tsx`, `i18n.ts`.

**Images:** `images/agent-codex/entrypoint.sh`.

---

## Phase 2 — Chat file tools and file view

### Task 1: Caller-checked resolver and the phase-1 known limits

**Files:**
- Modify: `gateway/backend/internal/areas/client.go`, `internal/areas/cache.go`, `internal/areas/wire.go`, `internal/areas/upload.go`
- Create: `gateway/backend/internal/portal/service_file_roots.go`
- Modify: `gateway/backend/internal/gateway/area_transport.go`, `cmd/gateway/files_loops.go`, `internal/portal/api.go` (+ regenerate `api_tracing_gen.go`)
- Test: `internal/areas/client_test.go`, `internal/areas/cache_test.go`, `internal/portal/service_file_roots_test.go`, `internal/gateway/area_transport_test.go`

**Interfaces:**
- Produces (portal): `type AreaCaller struct { UserID string; System bool }`; `func (s *Service) AreaAccessFor(ctx context.Context, caller AreaCaller, areaID string) (AreaAccess, bool /*writable*/, error)` — `System` resolves like phase-1 `AreaAccess`; a user caller gets the area only when it is live and `owner_kind=user` with `owner_id=caller.UserID` (Task 9 adds project roles and Task 14 agent sessions), else `ErrFilesNotFound`.
- Produces (gateway): `func withAreaCaller(ctx context.Context, c portal.AreaCaller) context.Context`; `resolveArea` reads it and **fails closed** with `files.not_found` when ctx has no caller; the files loop and `PurgeFileArea` use `withAreaCaller(ctx, portal.AreaCaller{System: true})`.
- Produces (areas): `Node.Sizes []int64` (plaintext size per chunk, may be nil for old entries); `ErrUnavailable` from `Stat`/`List`/`Open` when the subscription has had no record or heartbeat for more than **45 s** and a synchronous journal refresh fails.

- [ ] **Step 1: Write the failing tests**

```go
func TestResolveIsCalledPerOperation(t *testing.T)      // Resolve counter increments on every Stat/List/Write/Delete of a cached area; a Resolve that flips Writable=false makes the next Write return ErrReadOnly
func TestStaleTreeRefusedWhileStreamDown(t *testing.T)  // stop the fake server's stream for >45 s (fake clock) and make journal GET fail: Stat returns an error with Code()=="files.storage_unavailable"
func TestTreeAheadOfServerReloads(t *testing.T)         // server head_seq < cached seq on refresh: tree is dropped and reloaded; a later Write CASes against the server's head
func TestReadRangeUsesPayloadSizes(t *testing.T)        // file written by this client: ReadRange of the last 10 bytes of a 5-chunk file issues zero chunk HEADs
func TestAreaAccessForRefusesOtherUsersAndDeleted(t *testing.T) // other user's area → ErrFilesNotFound; own soft-deleted → ErrFilesNotFound; System → resolves both
func TestResolveAreaWithoutCallerFailsClosed(t *testing.T)      // gateway resolveArea(ctx without caller) → files.not_found
```

- [ ] **Step 2: Run them and see them fail**

Run: `cd gateway/backend && go test ./internal/areas/ ./internal/portal/ ./internal/gateway/ -run 'ResolveIsCalled|StaleTree|TreeAhead|ReadRangeUsesPayload|AreaAccessFor|WithoutCaller'`
Expected: FAIL (undefined `AreaAccessFor`, `Node.Sizes`; assertions).

- [ ] **Step 3: Implement**

The payload gains `"sizes":[…]` (omitted when empty); readers accept payloads without it and fall back to the HEAD path. The tree-ahead check runs on every journal page and stream reconnect (`head_seq < tree.seq`). Writable comes from each call's `Access`, never from the cached state.

- [ ] **Step 4: Run the tests, the package suites and archtest**

Run: `go test ./internal/areas/ ./internal/portal/ ./internal/gateway/ ./internal/archtest/ && go test -tags e2e_area ./internal/areas/`
Expected: PASS.

- [ ] **Step 5: Commit** — `fix(areas): authorize every area operation per caller and close the phase-1 read limits`

### Task 2: Snapshots, versions and restore in the area client

**Files:**
- Create: `gateway/backend/internal/areas/history.go`, `internal/areas/history_test.go`

**Interfaces:**
- Consumes: Task 1 client.
- Produces:
  - `type Snapshot struct { Seq uint64; Time time.Time }`
  - `func (c *Client) Snapshots(ctx context.Context, areaID string) ([]Snapshot, error)` — the checkpoint state plus every journal record seq still stored, newest first, capped at **1000**.
  - `func (c *Client) ListAt(ctx context.Context, areaID string, seq uint64, dir string, depth int) ([]Node, error)` — replays checkpoint + journal up to `seq` in memory; `seq` outside the stored range → `files.not_found`.
  - `type Version struct { VersionID string; Seq uint64; Time time.Time; Size int64; Writer string; Deleted bool }`
  - `func (c *Client) Versions(ctx context.Context, areaID, path string) ([]Version, error)`
  - `func (c *Client) OpenAt(ctx context.Context, areaID string, seq uint64, path string) (io.ReadCloser, Node, error)`
  - `func (c *Client) RestoreAt(ctx context.Context, areaID string, seq uint64, path, to, writer string) (RestoreResult, error)` — restores the file or subtree at `path` as of `seq` to `to` (`to == ""` means in place). In place it appends puts that reuse the old chunk ids (no re-upload, after a `chunks/missing` check; a missing chunk is `files.storage_unavailable`) and deletes for paths that exist now but not at `seq`. Records hold at most 1000 entries. `type RestoreResult struct { Restored, Deleted int; ConflictPaths []string }`.

- [ ] **Step 1: Write the failing tests**

```go
func TestVersionsListsRetainedEntriesNewestFirst(t *testing.T) // write v1,v2,v3: Versions returns 3, [0].VersionID==head, Writer set
func TestListAtShowsTreeAsOfSeq(t *testing.T)                  // mkdir+write at s1, delete at s2: ListAt(s1) has the file, ListAt(s2) not
func TestRestoreFolderInPlace(t *testing.T)                    // restore /docs at s1 after edits+adds: content equals s1, the added file is deleted, no chunk PUT on the fake server
func TestRestoreToNewPath(t *testing.T)                        // to="/docs (restored)": original untouched, copy equals s1
func TestRestoreConflictBecomesConflictCopy(t *testing.T)      // concurrent writer changes the head during restore: ConflictPaths has one entry, nothing lost
```

- [ ] **Step 2: Run and see them fail** — `go test ./internal/areas/ -run 'Versions|ListAt|Restore'` → FAIL (undefined).
- [ ] **Step 3: Implement** in `history.go`; replay reuses `tree.apply`.
- [ ] **Step 4: Run** — `go test ./internal/areas/ && go test -tags e2e_area ./internal/areas/` → PASS.
- [ ] **Step 5: Commit** — `feat(areas): browse retained states and restore files and folders`

### Task 3: The `builtin_files` MCP kind

**Files:**
- Create: `gateway/backend/internal/mcpgw/files/{server.go,roots.go,tools.go,limits.go,server_test.go,roots_test.go}`
- Modify: `internal/mcpconf/kinds.go` (`KindFiles = "builtin_files"`, `BuiltinKind`), `internal/mcpgw/principal.go` (chat id context), `internal/mcpgw/inprocess.go` (per-tool approval for this kind), portal MCP create/validate path for built-in kinds (`internal/portal/service_mcp*.go`), `internal/archtest/arch_test.go`

**Interfaces:**
- Produces (mcpgw): `func WithChatID(ctx context.Context, chatID string) context.Context`; `func ChatIDFrom(ctx context.Context) string`.
- Produces (files):
  - `type Root struct { Path, AreaID string; Writable bool }` (`AreaID` may be `""` until first write)
  - `type Backend interface { Roots(ctx context.Context, p mcpgw.Principal, chatID string) ([]Root, error); EnsureArea(ctx context.Context, p mcpgw.Principal, chatID string, root Root) (string, error); FS(ctx context.Context, p mcpgw.Principal) FS }`
  - `type FS interface` = the `areas.Client` method set used: `Stat, List, ReadRange, Open, Write, Mkdir, Move, Delete` (same signatures as `internal/areas`).
  - `func Split(roots []Root, p string) (Root, string, error)` — longest matching root prefix; `/` and unknown prefixes are `files.not_found`; the inner path is `/` for the root itself.
  - `func New(b Backend) *Server` implementing `mcpgw.Builtin`.
- Tools (names, required args → result): `list {path, depth=1 (max 5)}` (at `/` it lists the roots); `stat {path}`; `read {path, offset_line?, limit_lines=2000, offset_byte?, limit_bytes?}` (at most **256 KiB** per call; binary = a NUL in the first 8 KiB → metadata plus `download: "/api/portal/files/content?path=…"`); `search {path="/", name_glob?, content?, max_results=100 (max 200)}` (content grep only in files ≤ **1 MiB**, at most **32 MiB** scanned per call, regexp RE2); `write {path, content, expected_version?}` (content ≤ **1 MiB**); `edit {path, old_string, new_string, replace_all=false, expected_version?}`; `mkdir {path}`; `move {from, to}`; `delete {path, expected_version?}`. Every result carries `version` (the new head) and, on a lost race, `conflict_path` and a sentence saying where the content went.
- Approval: tools carry `ReadOnly` for list/stat/read/search; for `builtin_files` the in-process gateway gives read-only tools `ApprovalAuto` whatever the server setting, write tools the server setting (default `required` for a new `builtin_files` instance).
- archtest: `"internal/mcpgw/files": {"internal/areas", "internal/mcpconf", "internal/mcpgw", "internal/routing"}`.

- [ ] **Step 1: Write the failing tests** (fake `Backend` over a fake `FS`)

```go
func TestWriteToolNeverOverwritesSilently(t *testing.T) // existing file, no expected_version → IsError, ErrorCode "files.exists", text mentions "read"; stale version → not an error, conflict_path set, original content unchanged
func TestEditRequiresUniqueMatch(t *testing.T)           // old_string twice without replace_all → files.edit_ambiguous; zero matches → files.edit_no_match
func TestReadCapsAndBinary(t *testing.T)                 // 300 KiB text → 256 KiB + truncated:true; NUL byte → no content, download reference
func TestSearchCaps(t *testing.T)                        // 250 matches → 200 + truncated:true; a 2 MiB file is skipped and counted in skipped_large
func TestSplitLongestRoot(t *testing.T)                  // roots /me and /me/groups/a: "/me/groups/a/x" → group root, "/x"; "/other" → files.not_found
func TestReadOnlyRootRefusesWrites(t *testing.T)         // root Writable=false: write → ErrorCode "files.read_only", backend FS.Write never called
func TestFilesReadToolsNeedNoApproval(t *testing.T)      // inprocess: server approval "required": read → Approval auto, write → required
```

- [ ] **Step 2: Run and see them fail** — `go test ./internal/mcpgw/... ./internal/mcpconf/` → FAIL.
- [ ] **Step 3: Implement** the package; the tool list is static, and `list /` shows the roots. Areas are created only on the first write to a root (`EnsureArea`); reads of a root without an area are empty, not an error.
- [ ] **Step 4: Run** — `go test ./internal/mcpgw/... ./internal/mcpconf/ ./internal/portal/ ./internal/archtest/` → PASS.
- [ ] **Step 5: Commit** — `feat(mcp): add the builtin_files tools for chat file areas`

### Task 4: Gateway file service and its wiring into chat runs and `/mcp`

**Files:**
- Create: `gateway/backend/internal/gateway/file_service.go`, `file_service_test.go`
- Modify: `internal/gateway/mcp_builtins.go`, `internal/gateway/server.go`, `internal/gateway/chat_runs_tools.go` (`toolLoop.callTool` sets `mcpgw.WithChatID(ctx, l.run.ChatID)`), `internal/portal/service_file_roots.go`

**Interfaces:**
- Consumes: Task 1 `AreaAccessFor`, `withAreaCaller`; Task 3 `files.Backend`.
- Produces (portal): `func (s *Service) FileRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error)`. With `chatID == ""` (an external `/mcp` client) it gives `/me` and every `/me/groups/<group>` of the user. Task 9 adds `/project/…`. With a chat it gives phase-1 `ChatAreaRoots`. A run token (`Token.AgentSessionID != ""`) uses the session's chat.
- Produces (gateway): `type fileService struct{ s *Server }` implementing `files.Backend`. `Roots` calls `FileRoots`; `EnsureArea` maps the root to `EnsureUserArea(scope, scopeRef)` and returns the area id; `FS` returns the `*areas.Client` bound to `withAreaCaller(ctx, AreaCaller{UserID: p.Token.UserID})` through a thin adapter. Also `func (f *fileService) splitPath(ctx context.Context, userID, chatID, p string) (files.Root, string, error)`, used by the HTTP routes in Task 5.
- Capture: a `builtin_files` call from a portal chat run happens in-process (no loopback request), so phase-1 capture rules already leave it uncaptured. The test pins that.

- [ ] **Step 1: Write the failing tests**

```go
func TestChatRunPassesChatIDToFileTools(t *testing.T)   // fake run with ChatID "chat_x": the files builtin sees ChatIDFrom(ctx)=="chat_x" and /chat resolves to that chat's area
func TestExternalMCPCallerHasNoChatRoot(t *testing.T)   // principal without chat: list "/" shows /me and groups, no /chat
func TestFileToolRoundIsNotCaptured(t *testing.T)       // capture switch + override on: a chat run's files write records a usage event and no capture row
func TestFirstWriteCreatesArea(t *testing.T)            // no area yet: write /me/a.txt creates exactly one user area (EnsureUserArea) and stores the file
```

- [ ] **Step 2: Run and see them fail** — `go test ./internal/gateway/ -run 'PassesChatID|ExternalMCPCaller|FileToolRound|FirstWriteCreates'` → FAIL.
- [ ] **Step 3: Implement**, then register `mcpconf.KindFiles: files.New(&fileService{s})` in `newMCPBuiltins`. The kind refuses with `files.module_disabled` when files is off.
- [ ] **Step 4: Run** — `go test ./internal/gateway/ ./internal/portal/ ./internal/archtest/` → PASS.
- [ ] **Step 5: Commit** — `feat(gateway): serve file tools from chat roots as the calling user`

### Task 5: Portal file routes (panel API)

**Files:**
- Modify: `gateway/backend/internal/gateway/files_endpoints.go`, `internal/gateway/server.go` (routes), `internal/gateway/error_map.go` (new codes)
- Test: `internal/gateway/files_endpoints_test.go`

**Interfaces:**
- Consumes: Task 4 `fileService.splitPath`, Task 2 history API.
- Routes. All need `gateway:use` and the files module. `chat_id` is optional, and every `path` is a root path such as `/me/a.txt`.
  - `GET /api/portal/files/roots?chat_id=` → `{"data":[{"path","writable","scope"}]}`
  - `GET /api/portal/files/list?chat_id=&path=&depth=` → `{"data":[node]}`. A node is `{path,type,size,mtime,exec,version}`.
  - `GET /api/portal/files/stat?…` → node
  - `GET /api/portal/files/content?chat_id=&path=&seq=` streams the file.
    - Headers: `Content-Type` sniffed (`text/plain; charset=utf-8` for text), `X-Content-Type-Options: nosniff`, `Content-Security-Policy: sandbox`.
    - `Content-Disposition: attachment` unless `inline=1` and the type is an image or text.
  - `PUT /api/portal/files/content?chat_id=&path=&base_version=` with a raw streamed body (no size cap beyond the quota) → `{"node":…, "conflict_path":""}`. `base_version` uses the `""`/`*`/id semantics of phase 1.
  - `POST /api/portal/files/mkdir {chat_id,path}`, `POST /api/portal/files/move {chat_id,from,to}`, `POST /api/portal/files/delete {chat_id,path,base_version}`
  - `GET /api/portal/files/snapshots?chat_id=&root=` → `{"data":[{"seq","time"}]}`
  - `GET /api/portal/files/versions?chat_id=&path=` → `{"data":[version]}`
  - `POST /api/portal/files/restore {chat_id,path,seq,to}` → RestoreResult JSON
- New error codes: `files.edit_ambiguous`, `files.edit_no_match` (both 409). The phase-1 client codes now answer with their mapped statuses.

- [ ] **Step 1: Write the failing tests**

```go
func TestFilesRoutesRoundTrip(t *testing.T)            // PUT /me/a.txt, list /me, GET content equals body, delete with version → 204/200 as specified
func TestUploadStreamsWithoutBuffering(t *testing.T)   // 64 MiB body through an io.Pipe: peak heap growth < 32 MiB (runtime.ReadMemStats), file size matches
func TestContentHeadersAreSafe(t *testing.T)           // text/html file served with nosniff, CSP sandbox and attachment even with inline=1
func TestFilesRoutesForeignChatIs404(t *testing.T)     // chat_id of another user → 404 files.not_found, identical body to unknown chat
func TestStalePutReturnsConflictPath(t *testing.T)     // PUT with an old base_version → 200 with conflict_path non-empty
```

- [ ] **Step 2: Run and see them fail** — `go test ./internal/gateway/ -run 'FilesRoutes|UploadStreams|ContentHeaders|StalePut'` → FAIL.
- [ ] **Step 3: Implement** the handlers. Item routes are split by hand like the existing portal routes.
- [ ] **Step 4: Run** — `go test ./internal/gateway/` → PASS.
- [ ] **Step 5: Commit** — `feat(portal): add file routes for the chat file panel`

### Task 6: File panel in the portal chat

**Files:**
- Modify: `gateway/frontend/src/api/files.ts`, `App.tsx` (files probe `filesEnabled`), `components/views.tsx` (ctx flag), `components/Chat.tsx` (panel beside the chat Paper at the `:553` row, toggle button in the toolbar), `chat/ChatStore.tsx` (attach), `i18n.ts`
- Create: `components/files/{FilePanel.tsx,FileTree.tsx,FileEditor.tsx,FileVersionsDialog.tsx}` and their `.test.tsx`

**Interfaces:**
- Consumes: Task 5 routes.
- Produces (api/files.ts): `listRoots(chatId?)`, `listFiles(path, {chatId, depth})`, `statFile`, `fileContentUrl(path, {chatId, seq, inline})`, `readText(path, {chatId}) → {text, version}`, `uploadFile(path, body: Blob, {chatId, baseVersion}) → {node, conflict_path}`, `makeDir`, `moveFile`, `deleteFile`, `listSnapshots`, `listVersions`, `restoreFiles`.
- UI:
  - A tree per root, lazily loaded at depth 1.
  - Upload from a button and by dropping files on a folder (HTML5 `onDrop`, no new dependency). Download is a link to `fileContentUrl`.
  - Preview of images (`inline=1`) and text up to 1 MiB.
  - A plain `<textarea>` editor (no new dependency) whose save PUTs with `baseVersion`. A `conflict_path` shows a warning toast naming both files and reloads the tree.
  - New folder, rename (= move), move and delete.
  - A versions dialog with list and restore for a file, a snapshot picker and restore for a folder.
  - "Attach to message" inlines text files of at most **256 KiB** into the composer as a text part (header ``File <path> (version <v>):`` then a fenced block). An image goes as an image part (data URL) when the model has vision. Anything else becomes the line `Attached file <path> (<size>); use the files tools to read it.`
- Panel open state persisted as `op.chat.filesPanelOpen`. The panel shows only when `filesEnabled`.

- [ ] **Step 1: Write the failing tests** (vitest + testing-library, both locales like `FilesSettingsSection.test.tsx`)

```tsx
it('shows the roots and lazily lists a folder')            // listRoots → /me,/chat; clicking /me calls listFiles('/me',{depth:1})
it('saves with the loaded version and reports a conflict') // uploadFile called with baseVersion 'v1'; response conflict_path → toast text contains both names
it('uploads a dropped file into the folder')               // fireEvent.drop with a File → uploadFile('/me/docs/x.txt', …, {baseVersion:''})
it('attaches a text file as a text part')                  // attach → composer content part text starts with 'File /me/a.md (version v1):'
it('restores a folder from a snapshot')                    // pick seq 7 → restoreFiles({path:'/me/docs',seq:7,to:''})
it('is hidden while files is off')                          // filesEnabled false → no toggle button
```

- [ ] **Step 2: Run and see them fail** — `cd gateway/frontend && npx vitest run src/components/files` → FAIL.
- [ ] **Step 3: Implement** the components and the probe.
- [ ] **Step 4: Run the gates** — `npm run format:check && npm run lint && npm run build && npx vitest run` → PASS.
- [ ] **Step 5: Commit** — `feat(portal): add the file panel beside the chat`

---

## Phase 3 — Projects and read-along

### Task 7: Store — projects, members, project chats

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (162 `file_projects`, 163 `chats_project`), `internal/store/sqlite_file_projects.go` (new), `internal/store/memory_file_projects.go` (new), `internal/store/sqlite_chats.go`, `memory_chats.go`
- Test: `internal/store/migration162_file_projects_test.go`, `migration163_chats_project_test.go`, `file_projects_conformance_test.go`, `schema_column_coverage_test.go`

**Interfaces:**
- Schema 162:
  - `file_projects(id text pk /* fpr_+32hex */, name text not null, owner_user_id text not null, storage_server_id text null /* the owner's placement choice */, created_at, updated_at, deleted_at nullable)`
  - `file_project_members(project_id text references file_projects(id) on delete cascade, user_id text references users(id) on delete cascade, role text not null check in ('owner','writer','reader'), joined_at, primary key(project_id,user_id))` with index on `user_id`.
  - `file_project_invites(id text pk /* fpi_+32hex */, project_id text references file_projects(id) on delete cascade, email_norm text not null /* lower-cased */, role text not null check in ('writer','reader'), token_sha256 text not null unique, invited_by text not null, created_at, expires_at, unique(project_id, email_norm))`. Store methods: `UpsertFileProjectInvite`, `FileProjectInvites(ctx, projectID)`, `FileProjectInviteByTokenHash`, `DeleteFileProjectInvite`, `CountFileProjectInvitesBy(ctx, userID, since time.Time) (int, error)`. The invite row holds no user id, so the table itself does not record whether the address belongs to a user.
- Schema 163: `chats` gains `project_id text null references file_projects(id) on delete cascade`, `shared boolean not null default false` and `creator_user_id text null` (no FK), with index `(project_id, updated_at)`. `chat_groups.owner_kind` and `file_areas.owner_kind` accept `project` (no schema change; the values are validated in portal).
- Produces (store):
  - `type FileProject struct{ ID, Name, OwnerUserID, StorageServerID string; CreatedAt, UpdatedAt time.Time; DeletedAt *time.Time }`
  - `type FileProjectMember struct{ ProjectID, UserID, Role string; JoinedAt time.Time }`
  - Methods on `SQLStore` and the memory store: `CreateFileProject(ctx, p, owner FileProjectMember) error`, `FileProjectByID`, `FileProjectsOfUser(ctx, userID) ([]FileProject, error)` (live ones only), `RenameFileProject`, `SoftDeleteFileProject`, `DeleteFileProject`, `SetFileProjectMember(ctx, m) error` (upsert), `RemoveFileProjectMember`, `FileProjectMembers(ctx, projectID) ([]FileProjectMember, error)` (ordered by `joined_at`), `FileProjectRole(ctx, projectID, userID) (string, error)` (`""` when not a member), `SetFileProjectOwner(ctx, projectID, userID) error` (in one transaction: the old owner row becomes `writer` when still a member).
  - `store.Chat` gains `ProjectID string; Shared bool; CreatorUserID string`.
  - `ChatsOfProject(ctx, projectID string, sharedOnly bool) ([]ChatSummary, error)`.

- [ ] **Step 1: Write the failing tests** — the migration up and idempotence for 162/163 on both dialects, `TestFileProjectConformance` (CRUD, role upsert, owner transfer in one tx, cascade on project delete, invite upsert replaces the token, lookup by token hash), `TestChatProjectColumnsRoundTrip`, and the column coverage.
- [ ] **Step 2: Run them and see them fail** — `go test ./internal/store/ -run 'Migration16[23]|FileProject|ChatProjectColumns|ColumnCoverage'`. Expected: FAIL.
- [ ] **Step 3: Implement** the migrations and both stores.
- [ ] **Step 4: Run** `go test ./internal/store/` both without and with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` (start your own Postgres container and remove it afterwards). Expected: PASS on both dialects.
- [ ] **Step 5: Commit** — `feat(store): add file projects, members and project chats`

### Task 8: Projects service and API

**Files:**
- Create: `gateway/backend/internal/portal/service_file_projects.go`, `service_file_project_invites.go` and their `_test.go`, and `internal/gateway/file_project_endpoints.go` and `_test.go`
- Modify: `internal/portal/api.go` and the regenerated tracing file, `internal/gateway/server.go`, `error_map.go`, `internal/mail/` (new template `mail.ProjectInvite(lang, inviterName, projectName, url string) Message`, de and en, beside `mail.Invite`), `internal/gateway/smtp.go` (a project-invite sender like `sendInviteEmail`)

**Interfaces:**
- Consumes: Task 7 store.
- Produces the portal methods:
  - `CreateFileProject(ctx, userID, name)`
  - `ListFileProjects(ctx, userID) ([]FileProjectDTO, error)`
  - `GetFileProject(ctx, userID, id)`
  - `RenameFileProject`
  - `DeleteFileProject(ctx, userID, id)` (owner only; soft-delete)
  - `FileProjectCandidates(ctx, userID, id, query string) ([]UserRefDTO, error)`, with `UserRefDTO{ID, Name string}` (display name only, never the email). Candidates are the users who share an **active** user-group membership or a **live** file project with the caller, minus the current members. The query matches the display name as a case-insensitive substring; at most 20 results. This is the only place a project shows names of users that are not yet members.
  - `AddFileProjectMember(ctx, userID, id, memberUserID, role)`. `memberUserID` must be in the caller's candidate set at call time, else `404 file_projects.user_not_found` (the same answer for an unknown id). The member is added at once.
  - Everyone else is invited by email (`service_file_project_invites.go`):
    - `InviteToFileProject(ctx, userID, id, email, role) (FileProjectInviteDTO, error)`. The answer is **identical whether or not a user has that address**: `202` with `FileProjectInviteDTO{ID, Email, Role string; ExpiresAt time.Time}`. An invite row is stored for every syntactically valid address. **An email is sent only when an active user has that address** (case-insensitive match). The send runs in a goroutine after the answer, so neither the status nor the timing tells the caller whether the user exists. A send failure is logged without the address.
    - Preconditions answered before anything is stored: SMTP disabled → `409 file_projects.mail_unavailable` (system state, reveals nothing about users); more than 20 invites by this caller in the last hour → `429 file_projects.invite_rate_limited`; invalid address → `400 file_projects.email_invalid`.
    - Re-inviting the same address to the same project replaces the old token. An invite expires after **7 days**.
    - `ListFileProjectInvites(ctx, userID, id)` (owner) lists the pending invites, the ones for unknown addresses included, so the list leaks nothing either. `RevokeFileProjectInvite(ctx, userID, id, inviteID)`.
    - The mail carries a portal link built like the existing activation link, with a random 32-byte token; only its SHA-256 is stored.
    - `AcceptFileProjectInvite(ctx, userID, token)`: the token must be unexpired and unused, and the caller's own email must equal the invited address (case-insensitive). Otherwise `404 file_projects.invite_not_found`, one answer for all of these cases. Accepting adds the membership with the invited role and deletes the invite.
  - `SetFileProjectMemberRole`
  - `RemoveFileProjectMember(ctx, userID, id, memberID)` (owner, or the member themself = leave)
  - `FileProjectDTO{ID, Name string; Role string; Members []FileProjectMemberDTO{UserID, Name, Role string; JoinedAt time.Time}}`
- Name rule: 1 to 80 characters with no control characters, unique per owner. A violation is `file_projects.name_invalid` or `file_projects.name_taken`.
- A non-member gets `404 file_projects.not_found` for every route, identical to an unknown id. A writer or reader calling an owner-only route gets `403 file_projects.forbidden`.
- Leaving and ownership:
  - When the owner leaves, the longest-standing writer becomes owner. With no writer, the project is soft-deleted.
  - The last owner cannot demote themself.
  - The sweep (Task 9) treats a soft-deleted project's areas as orphans.
- Placement (spec §6.7): `PATCH /{id}` also takes `storage_server_id` (owner only). The server must pass the phase-1 `placementServer` checks, else `400 files.default_server_not_allowed`; it applies to new areas only. `GET /api/portal/file-projects/storage-servers` lists the eligible servers as `{id,name}` only.
- Routes: `/api/portal/file-projects` (GET, POST), `/{id}` (GET, PATCH, DELETE), `/{id}/candidates?q=` (GET, owner), `/{id}/members` (POST `{user_id, role}`, owner), `/{id}/members/{user_id}` (PATCH, DELETE), `/{id}/invites` (GET, POST `{email, role}`, owner), `/{id}/invites/{invite_id}` (DELETE, owner), and `POST /api/portal/file-project-invites/accept {token}`. All need `gateway:use` and the files module.
- Produces `func (s *Service) SetFileProjectMemberRemovedHook(func(ctx context.Context, projectID, userID string))`. Task 15 uses it to end that member's agent sessions.

- [ ] **Step 1: Write the failing tests**

```go
func TestOwnerLeavesPassesToLongestWriter(t *testing.T) // members: owner, writer A (joined first), writer B, reader → owner leaves → A is owner
func TestLastMemberLeavingSoftDeletes(t *testing.T)     // owner + reader only → owner leaves → project deleted_at set, reader sees 404
func TestNonMemberSees404(t *testing.T)                 // GET/PATCH/DELETE/members by a stranger → 404 identical body to unknown id
func TestReaderCannotManage(t *testing.T)               // reader POST members → 403 file_projects.forbidden
func TestRemoveMemberFiresHook(t *testing.T)            // hook called once with (projectID, userID)
func TestCandidatesOnlyShareGroupOrProject(t *testing.T) // users: G (shares an active user group), P (shares another project), S (stranger), I (only an invited, not active, group membership): candidates == [G, P]; no email field in the JSON
func TestAddMemberOutsideCandidatesIs404(t *testing.T)   // add S by id → 404 file_projects.user_not_found, body identical to an unknown id
func TestInviteAnswerIdenticalForUnknownEmail(t *testing.T) // invite existing@x and nobody@x: same status, same body shape; recording mailer got exactly one message, to existing@x
func TestInviteAcceptNeedsMatchingEmail(t *testing.T)    // other user with the token → 404 file_projects.invite_not_found; invited user → member with the role; second accept → 404
func TestInviteExpiresAfterSevenDays(t *testing.T)       // fake clock +7d+1s → 404
func TestInviteRateLimited(t *testing.T)                 // 21st invite within an hour → 429
func TestInviteNeedsSMTP(t *testing.T)                   // SMTP off → 409 file_projects.mail_unavailable, no row stored
```

- [ ] **Step 2: Run and see them fail.** Command: `go test ./internal/portal/ ./internal/gateway/ ./internal/mail/ -run 'FileProject|OwnerLeaves|LastMember|NonMemberSees|ReaderCannot|RemoveMemberFires|Candidates|AddMemberOutside|Invite'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Command: `go test ./internal/portal/ ./internal/gateway/ ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(portal): projects with members and roles for shared files`

### Task 9: Project areas, groups and roots

**Files:**
- Modify: `gateway/backend/internal/portal/service_file_areas.go`, `service_file_roots.go`, `service_chat_groups.go`, `service_file_area_sweep.go`, `service_files_module.go`
- Test: `service_file_roots_test.go`, `service_chat_groups_test.go`, `service_file_area_sweep_test.go`

**Interfaces:**
- Consumes: Task 7 store, Task 8 roles, Task 1 `AreaAccessFor`.
- Produces:
  - `func (s *Service) EnsureArea(ctx context.Context, caller AreaCaller, ownerKind, ownerID, scope, scopeRef string) (store.FileArea, error)`, which generalizes `EnsureUserArea` (kept as a wrapper). A project area needs `writer` or `owner`. Placement uses the project's `storage_server_id` when set; otherwise the default. Project areas get a new setting `files_project_area_quota_bytes` (default 10 GiB, `0` unlimited; a `system_settings` row next to `files_user_area_quota_bytes`, shown in `FilesSettingsSection`).
  - Project chat groups: `CreateChatGroup` takes an owner `(kind, id)`. A project group holds only chats of that project.
  - Roots for a project chat are `/me` (the caller's) and `/project/<name>`.
  - Roots of the user's project memberships for `FileRoots(chatID == "")`: `/project/<name>` and `/project/<name>/groups/<group>` for every project of the user.
  - Name segment: the project name runs through `safeGroupPathName`, and collisions get a ` (n)` suffix in name order.
  - `AreaAccessFor` for `owner_kind=project`: writable iff the role is `writer|owner`, readable for `reader`, else `ErrFilesNotFound`. It is checked on every call (Task 1).
- The sweep orphans areas whose project row is gone or soft-deleted.

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectChatRootsForWriter(t *testing.T)            // shared project chat, caller writer: roots == [/me, /project/P, /project/P/chat, /project/P/groups/G] with Writable true except none
func TestReaderRootsAreReadOnly(t *testing.T)               // same chat, caller reader: project roots Writable=false, /me Writable=true
func TestRemovedMemberLosesAccessImmediately(t *testing.T)  // AreaAccessFor succeeds, member removed, next AreaAccessFor → ErrFilesNotFound (no cache)
func TestProjectGroupRefusesForeignChat(t *testing.T)       // add a user's private chat to a project group → chat_groups.chat_not_found
func TestSweepOrphansDeletedProjectAreas(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.** Command: `go test ./internal/portal/ -run 'ProjectChatRoots|ReaderRoots|RemovedMember|ProjectGroup|SweepOrphansDeletedProject'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Commands: `go test ./internal/portal/ ./internal/gateway/` and the e2e build tags compile (`go vet -tags e2e_area,e2e_agent ./...`). Expected: PASS.
- [ ] **Step 5: Commit** — `feat(portal): project areas, project groups and their roots`

### Task 10: Shared project chats — read-along, turn lock, per-writer turns

**Files:**
- Modify: `gateway/backend/internal/portal/service_chats.go` (create/list/get/update authorization), `service_chats_approval.go`, `internal/gateway/chat_runs.go` (registry key), `chat_runs_tools.go` (`chatPrincipal`), `portal_chat_endpoints.go`, `agent_chat_endpoints.go`
- Test: `internal/portal/service_chats_project_test.go`, `internal/gateway/chat_runs_project_test.go`

**Interfaces:**
- Consumes: Tasks 7–9.
- Chat creation and listing:
  - `CreateChatRequest` gains `ProjectID string` and `Shared bool`. Creating needs `writer|owner`.
  - `ChatSummary` DTO gains `project_id`, `shared`, `can_write` and `creator_name`. When the creator is no longer a member, `creator_name` is `""` and the summary carries `former_member: true`.
  - `ListChats` returns the caller's own chats plus the shared chats of each of their projects.
- Access to a shared chat:
  - Every member may get the transcript and follow the run events (`/runs/{id}/events`, `/runs/active`).
  - Writers may start runs, answer approvals and save the content.
  - A content save of a shared chat needs `base_updated_at` (RFC 3339 nano) equal to the row's `updated_at`; otherwise `409 chat.stale`.
- Turns in a shared chat:
  - The run registry key is the chat id. A second run while one is active is `409 portal.chat_run_active` for every member.
  - The principal is the writing member's session token. The chat's `RunAsTokenID` applies only when the caller is the creator.
  - The tool roots are computed for the writing member.
- A shared agent chat accepts prompts only from its creator. Everyone else gets `403 chat.agent_creator_only` and may read.
- A private project chat is visible only to its creator.

- [ ] **Step 1: Write the failing tests**

```go
func TestSharedChatTurnSeesOnlyWritersMe(t *testing.T)   // creator A and writer B each have /me/a.txt with different content: B's turn read("/me/a.txt") returns B's content
func TestTurnLockIsPerChat(t *testing.T)                 // A's run active → B start → 409 portal.chat_run_active
func TestReaderCanFollowButNotWrite(t *testing.T)        // reader GET chat 200, run events 200, POST runs 403, approvals 403
func TestSharedSaveNeedsCurrentBase(t *testing.T)        // stale base_updated_at → 409 chat.stale
func TestSharedAgentChatCreatorOnly(t *testing.T)        // writer prompts agent chat → 403 chat.agent_creator_only
func TestPrivateProjectChatInvisibleToMembers(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.** Command: `go test ./internal/portal/ ./internal/gateway/ -run 'SharedChat|TurnLock|ReaderCanFollow|SharedSave|SharedAgentChat|PrivateProjectChat'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Every `row.UserID != owner.UserID` check in `service_chats*.go` goes through one helper, `chatAccess(ctx, userID, row) (read, write bool, err error)`.
- [ ] **Step 4: Run.** Command: `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(chat): shared project chats with read-along and one turn at a time`

### Task 11: Project page and project chats in the portal

**Files:**
- Create: `gateway/frontend/src/api/fileProjects.ts`, `components/projects/FileProjectView.tsx` (+ test)
- Modify: `api.ts`, `components/shared/types.ts` (view union), `components/views.tsx` (view `file-projects`, gated on `filesEnabled`), `chat/ChatSidebar.tsx` (project sections, shared badge, read-only marker), `chat/ChatStore.tsx` (create in project, `base_updated_at` on saves, `chat.stale` → reload, read-along polling of `/runs/active` every 3 s for chats the caller cannot write), `components/Chat.tsx` (composer disabled for readers with a note), `i18n.ts`

**Interfaces:**
- Consumes: the Task 8 routes and the Task 10 summary fields.
- Labels:
  - The new view's label is "Projects" / "Projekte".
  - The existing usage view (`projects`) is relabelled "Usage projects" / "Nutzungsprojekte". The view id is unchanged.
- The project page lists members with roles (the owner adds members from a name picker fed by `/candidates`, which shows only users from shared groups and projects, or invites anyone else by email; pending invites are listed with revoke; the owner changes roles and removes members; anyone can leave). After an email invite the page shows the same confirmation in every case: \"If this address belongs to a portal user, they will get an invitation.\" The invite link opens an accept page (`file-projects` view with the token) that calls `accept` and then opens the project, the project's storage server (the owner picks from the eligible list), its groups (create, rename, delete, assign project chats) and its areas (used and quota). Its shared chats open in the chat view.

- [ ] **Step 1: Write the failing tests** — `it('adds a member from the candidate picker and shows the role')`, `it('shows the same confirmation after any email invite')`, `it('accepts an invite from the link')`, `it('leaving as owner warns that ownership passes on')`, `it('lists shared project chats under the project in the sidebar')`, `it('disables the composer for a reader')`, `it('reloads on chat.stale')`.
- [ ] **Step 2: Run them and see them fail.** Command: `npx vitest run src/components/projects src/chat/ChatSidebar.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run the frontend gates.** Expected: PASS.
- [ ] **Step 5: Commit** — `feat(portal): project page and shared project chats`

---

## Phase 4 — Agent working copies with sync

### Task 12: ServerAgent `areacrypt` copy and area client

**Files:**
- Create: `server-agent/internal/areacrypt/` (copied from `gateway/backend/internal/areacrypt`, same API, its own `testdata/vectors.json` byte-identical) and `server-agent/internal/areaclient/{client.go,tree.go,client_test.go}`
- Create: `gateway/backend/internal/areacrypt/vectors_parity_test.go`
- Modify: `server-agent/internal/archtest/arch_test.go`

**Interfaces:**
- `areaclient.Target{BaseURL, ServerName, Secret string; TLS bool; CA []byte}`. The client is `func New(t Target, keys *areacrypt.Keys, hc *http.Client) *Client` with these methods (wire as in file-areas.md §5):
  - `Missing`, `PutBatch`, `GetBatch`
  - `Append(ctx, entries []Entry, epoch uint64) (seq uint64, conflicts []Conflict, err error)`
  - `Read(ctx, from uint64) (Page, error)`
  - `Stream(ctx, from uint64, fn func(Record) error) error`
  - `LatestCheckpoint(ctx) (Checkpoint, error)` (accepts the `time` field and its absence)
  - `Usage(ctx)`
  - lease and snapshot calls (Task 18)
- `Tree` is a materialized map `path → Node{Type, Size, Exec, MTime, Target, VersionID, FileID, Chunks []string, Sizes []int64}` built from checkpoint plus records. Entry payloads use the gateway's JSON field names exactly. A pushed payload carries `sizes`.
- archtest: `"internal/areacrypt": {}` and `"internal/areaclient": {"internal/areacrypt"}`.

- [ ] **Step 1: Write the failing tests**
  - `TestVectors` in the agent copy.
  - `TestAgentVectorsAreIdentical` in the gateway: it reads `../../../../server-agent/internal/areacrypt/testdata/vectors.json` and asserts byte equality with its own file.
  - `TestTreeFromGatewayWrittenArea`: an `httptest` server replays a fixture recorded from the gateway client, and the tree matches the expected paths and versions.
- [ ] **Step 2: Run them and see them fail.** Command: `cd server-agent && go test ./internal/areacrypt/ ./internal/areaclient/`. Expected: FAIL.
- [ ] **Step 3: Implement.** The copy must not diverge, so the gateway parity test also compares the exported Go API names: it parses both packages with `go/parser` and compares the sorted exported identifiers.
- [ ] **Step 4: Run.** Command: `go test ./... && go test ./internal/archtest/` in both modules. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(agent): area crypto and area client for working copies`

### Task 13: Sync engine core (`areasync`)

**Files:**
- Create: `server-agent/internal/areasync/{copy.go,index.go,ignore.go,push.go,pull.go,conflict.go,watch_linux.go,watch_other.go,engine.go}` and tests
- Modify: `server-agent/internal/archtest/arch_test.go` (`"internal/areasync": {"internal/areaclient", "internal/areacrypt", "internal/fsx"}`)

**Interfaces:**
- `type Spec struct { AreaID, Root string; ReadOnly bool; Keys *areacrypt.Keys; Targets []areaclient.Target /* direct first, relay last */; Mode string; IntervalSeconds int; Writer string; Epoch func() uint64 /* nil for shared areas */ }`
- `func Open(dir string, s Spec, now func() time.Time) (*Copy, error)`. `dir` holds `work/` (the working tree), `index.json` (path → `{file_id, version_id, size, mtime_ns, chunks}`) and `tmp/`.
- `(*Copy).Pull(ctx) error` and `(*Copy).Push(ctx) (PushResult, error)`, where `PushResult{Pushed, Conflicts int; ConflictPaths []string}`.
- `(*Copy).Run(ctx)` runs the chosen mode (Task 14 adds mode selection; here `live` and `interval`).
- `(*Copy).State() State{Mode, Path string; RTTMillis int; PendingLocal int; LastPush, LastPull time.Time; Conflicts int; Paused bool; Error string}`
- `(*Copy).Close(ctx) error` does the final push.
- Rules:
  - All host file I/O goes through `os.Root` opened on `work/`.
  - A remote entry whose path fails phase-1 `CleanPath` rules is skipped and counted.
  - Remote apply: write the file to `tmp/`, then rename into place, unless the local file changed since its indexed base. In that case the local file is renamed to the conflict name, pushed, and the incoming version takes the original name.
  - Push conflict: the local content is stored as a conflict copy (local and remote), then the remote head is pulled.
  - A conflict copy under any `.git/` is deleted locally, never pushed, and reported in `State.Error` as `sync.git_conflict_dropped`.
  - `.opignore` (gitignore subset: `#` comments, `!` negation, a leading `/` anchors, a trailing `/` matches directories, `*`, `?`, `**`). It is read from the area root and combined with the defaults `node_modules/`, `.venv/`, `target/`, `dist/`, `__pycache__/`, `.cache/`. Ignored paths are neither pushed nor deleted by a pull.
  - Watcher: inotify (`golang.org/x/sys/unix`) on Linux, recursive, re-arming on new directories, with a debounce of **200 ms**. A rescan runs every **60 s** in live mode, and before every push in other modes. Other platforms rescan only.
  - Read-only spec: files are materialized with mode 0444, directories 0555, and nothing is pushed.

- [ ] **Step 1: Write the failing tests** (fake storage listener built on `areastore` via `httptest`, same as phase-1 `areastoretest`)

```go
func TestApplyRemoteNeverFollowsSymlinkOutOfRoot(t *testing.T) // remote: symlink "x"→"/tmp/outside", then file "x/f": outside dir unchanged, error counted
func TestLocalEditDuringRemoteChangeBecomesConflictCopy(t *testing.T) // both changed: original name = remote content, conflict copy = local content, both in the area after Push
func TestPushUploadsOnlyMissingChunks(t *testing.T)    // 10 MiB file, change last byte: ≤2 chunk PUTs
func TestOpignoreKeepsBuildOutputLocal(t *testing.T)   // node_modules/x and a "!keep.log" negation: only keep.log pushed; pull never deletes node_modules
func TestGitConflictCopyDropped(t *testing.T)          // conflict inside .git/refs → no copy on disk or remote, State.Error=="sync.git_conflict_dropped"
func TestDebounceCoalescesBursts(t *testing.T)         // 50 writes within 100 ms → one push record (linux-tagged, run in the golang:1.26 container from the Mac)
func TestReadOnlyCopyNeverPushes(t *testing.T)
```

- [ ] **Step 2: Run them and see them fail.** Command: `go test ./internal/areasync/`. Expected: FAIL. Also run the Linux leg in the local `golang:1.26` image with the module cache mounted and `GOPROXY=off`.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Commands: `go test ./internal/areasync/ ./internal/archtest/`, the Linux leg, and `golangci-lint` for the module. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(agent): sync engine for area working copies`

### Task 14: Modes, path selection and the gateway relay

**Files:**
- Modify: `server-agent/internal/areasync/engine.go` (modes, RTT)
- Create: `gateway/backend/internal/gateway/area_relay.go` and `area_relay_test.go`
- Modify: `internal/gateway/server.go` (route)

**Interfaces:**
- Agent modes:
  - `live` subscribes and pushes on change.
  - `interval` pushes and pulls every `IntervalSeconds` (default 30).
  - `start_end` pulls in `Open` and pushes in `Close`.
  - `auto` measures the TCP-connect RTT to the first direct target, taking the median of 3, on connect and every **5 min**. RTT ≤ 10 ms gives `live`; otherwise `interval` 30 s. When no direct target connects, it falls back to the relay target with `interval` 30 s.
  - `State.Path` is `direct` or `relay`.
  - Losing every target sets `Paused=true`. Work continues locally, and the copy catches up on return.
- Gateway relay: `/api/agent/v1/area-relay/{area}/{rest...}` forwards method, query and body as a stream to the area's storage listener (`/v1/areas/{area}/{rest}`), with the **same bearer**.
  - The gateway accepts only a bearer whose SHA-256 matches a `file_area_secrets` row of principal kind `agent_session:` or `workload:` for that area.
  - It stores nothing and buffers no body: `httputil.ReverseProxy` with `FlushInterval: -1`, no retries, and response bodies streamed.
  - Unknown or wrong pairs answer `401 area.unauthorized`, identical to the storage listener.

- [ ] **Step 1: Write the failing tests**
  - `TestAutoPicksLiveUnder10ms`, with a fake dialer reporting 3 ms.
  - `TestAutoFallsBackToRelayInterval`, where the direct target refuses.
  - `TestPausedWhileNoTargetCatchesUp`.
  - `TestRelayForwardsStreamWithoutBuffering`, where the journal stream heartbeat arrives through the relay within 1 s.
  - `TestRelayRefusesGatewayAdminSecret`, where the gateway's own admin secret gets 401: only agent principals use the relay.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** both modules' suites. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(sync): sync modes, path selection by RTT and the gateway relay`

### Task 15: Areas for agent sessions — grants, instance spec, mounts, final push

**Files:**
- Create: `gateway/backend/internal/portal/service_agent_areas.go` and `_test.go`
- Modify:
  - gateway: `internal/portal/service_agent_sessions.go` (`AgentInstanceEnv` gets `OP_WORKSPACE_DIR=/workspace`), `internal/acphub/hub.go` (end-of-session hook), `internal/gateway/agent_relay.go` and `internal/mcpgw/router_relay.go` (send `X-OP-Instance-Areas`), `internal/portal/service_file_area_document.go` (agent keys in the grants)
  - server-agent: `internal/wlrt/router.go` (parse, strip and keep the header in memory), `internal/wlrt/instances.go`, `internal/wlrt/policy.go`, `internal/wlrt/policy_test.go`, `internal/wlrt/docker/client.go` (`HostConfig.Mounts`), `internal/wlrt/lifecycle.go` (stop → final push → remove; grace delete), `internal/config/config.go` (`workload_areas_dir`, `workload_area_grace_seconds` default 3600, env `OP_AGENT_WORKLOAD_AREAS_DIR`, `OP_AGENT_WORKLOAD_AREA_GRACE_SECONDS`; README, the golden `server-agent.config.jsonc` via `-update-agent-config-golden`, and the `config-env.md` agent table), `internal/agent/features.go` (`area_sync`; bit 16), `internal/agent/agent.go` (`Version = "0.41.0"`), every test pin of `0.40.0`
  - `internal/archtest/arch_test.go` (`internal/wlrt` gains `internal/areasync`, `internal/areaclient`, `internal/areacrypt`)

**Interfaces:**
- Portal: `func (s *Service) AgentSessionAreas(ctx context.Context, sess routing.AgentSession) ([]InstanceAreaDTO, error)` gives the areas the session's chat sees for its creator (same roots as a chat turn of the creator).
  - It ensures each area exists.
  - It mints one secret per area under principal `agent_session:<session id>` with access `rw`, or `ro` for read-only roots.
  - It pushes the storage document.
  - DTO: `InstanceAreaDTO{Root, AreaID, Access string; DEK string /* base64, plaintext only in this header */; Targets []AreaTargetDTO{BaseURL, ServerName string; TLS bool}; RelayURL, Secret, Mode string; IntervalSeconds int}`.
  - Targets come from the workload server → storage server path, in the `copyNetworkPath` order.
- Portal: `func (s *Service) RevokeAgentSessionAreas(ctx context.Context, sessionID string) error` deletes those secret rows and pushes the document. The hub calls it after the instance stop returned (that is, after the final push).
- Template columns (migration **164** `agent_templates_sync`, both dialects; `routing.AgentTemplate`, the template API and the template editor): `sync_mode` text default `auto` (`auto|live|interval|start_end`), `sync_interval_seconds` int default 30, `workspace_uid` and `workspace_gid` int default 1000, `state_dir` text default `''` (used by Task 17).
- Member removal: register `SetFileProjectMemberRemovedHook` (Task 8). It ends that member's running agent sessions whose chat is in the project, with end reason `member_removed`; the normal stop then revokes their area keys and deletes their working copies after the grace.
- ServerAgent:
  - Header `X-OP-Instance-Areas`: base64 JSON `[]InstanceArea`, at most 256 KiB, parsed like `X-OP-Instance-Env` and stripped before forwarding.
  - Working copy dir: `<workload_areas_dir>/<instance id>/<area id>/`.
  - Before `Create`, the engine opens and pulls every area, then the create config mounts `work/` at `/workspace<root>`, read-only for `ro`.
  - On stop: Docker stop, then `Copy.Close` (final push), then remove. The dir is deleted after the grace unless the same instance id comes back.
  - Without `workload_areas_dir`, the agent declares no `area_sync`. The gateway then sends no header and the session runs as before (`OP_GIT_URL` unchanged).
- Ownership: the agent chowns `work/` recursively to the template's `workspace_uid:gid` (default `1000:1000`). When chown fails (the agent is not root), it keeps its own uid and logs `sync.chown_failed` once.
- Mount policy: `BuildCreateConfig(spec, network, pidsLimit, mounts []docker.Mount)`. `policyMounts` refuses any source that is not inside `workload_areas_dir`, or that was not created by this runtime (an in-memory set). Binds, Volumes and Tmpfs stay absent.

- [ ] **Step 1: Write the failing tests**

```go
// gateway
func TestAgentSessionAreasMintsPerSessionKeys(t *testing.T) // two roots → two secret rows principal agent_session:<id>, ro for a reader's project root; document has their sha256 only
func TestRevokeAfterStopRemovesGrant(t *testing.T)
func TestNoHeaderWithoutAreaSyncFeature(t *testing.T)
// server-agent
func TestBuildCreateConfigHardRefusals(t *testing.T)       // updated: Binds/Volumes/Tmpfs still absent; Mounts present only with agent-created sources
func TestPolicyRefusesForeignMountSource(t *testing.T)     // source "/etc" or a dir under workload_areas_dir not created by the runtime → error, no Create call
func TestStopPushesBeforeRemove(t *testing.T)              // fake docker: call order Stop, push (fake listener append), Remove
func TestWorkingCopyKeptForGraceThenDeleted(t *testing.T)  // fake clock: present at +59m, gone at +61m
func TestAreaSyncFeatureNeedsAreasDir(t *testing.T)        // features_test: declared iff workload_areas_dir set; capabilities template count 32
```

- [ ] **Step 2: Run them and see them fail** in both modules.
- [ ] **Step 3: Implement.** After any `buildAgentConfigJSON` change, regenerate the golden file.
- [ ] **Step 4: Run** `go test ./...` and archtest in both modules, plus the backend lint with the e2e tags. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(agents): live-synced area working copies for agent sessions`

### Task 16: Repository inside the area

**Files:**
- Modify: `images/agent-codex/entrypoint.sh`, `gateway/backend/internal/portal/service_agent_sessions.go` (env)
- Test: `images/agent-codex/entrypoint_test.sh` (new; it runs in the existing image test job if one exists, otherwise as a plain `bash` test using a local bare repository) and `internal/portal/service_agent_sessions_test.go`

**Interfaces:**
- When the session has areas and a repo, the gateway sets these variables:
  - `OP_REPO_DIR=/workspace<owner all root>/repos/<name>`. `<owner all root>` is `/project/<name>` for a project chat and `/me` otherwise. `<name>` is the last path segment of the repo URL without `.git`, sanitized like a group name.
  - `OP_WORKTREE_DIR=$OP_REPO_DIR/.worktrees/<session id>`
  - `OP_BRANCH=op/<session id>`
- `OP_GIT_URL` and `OP_GIT_REF` stay as they are.
- The entrypoint does the following when `OP_REPO_DIR` is set:
  0. With areas but no repo, it runs `cd "$OP_WORKSPACE_DIR"` (`/workspace`) before `exec codex-acp` (spec §6.5: the agent's cwd is `/workspace`).
  1. If `$OP_REPO_DIR/.git` is missing, it clones there (full depth unless `OP_GIT_DEPTH`). The tmp-dir-and-move pattern stays.
  2. It runs `git -C "$OP_REPO_DIR" config gc.auto 0`, `config maintenance.auto false` and `config core.fsmonitor false`.
  3. When the worktree is missing, it runs `git worktree add -B "$OP_BRANCH" "$OP_WORKTREE_DIR" "${OP_GIT_REF:-HEAD}"`.
  4. It runs `cd "$OP_WORKTREE_DIR"` and then `exec codex-acp`.
  - Without `OP_REPO_DIR`, behaviour is unchanged.
- Ruling: the container's entrypoint sets `gc.auto=0`, not the host sync engine, because the host may have no git. The engine only reports a synced repo whose `.git/config` lacks `gc.auto = 0`, as `State.Error="sync.repo_gc_enabled"`.

- [ ] **Step 1: Write the failing tests**
  - `entrypoint_test.sh`: two sessions against one local bare repo give two worktrees and two branches, and `git config gc.auto` prints `0`. A second run with an existing repo does not clone again.
  - Go: `TestAgentEnvSetsRepoDirsWithAreas` and `TestAgentEnvUnchangedWithoutAreas`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run.** Commands: `bash images/agent-codex/entrypoint_test.sh` and `go test ./internal/portal/`. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(agent-image): clone once into the area and give every session its own worktree`

### Task 17: Sync state in the portal and session survival across a ServerAgent restart

**Files:**
- Modify:
  - server-agent: `internal/wlrt/router.go` (`GET /c/<id>/u/<key>/areas` → `[]State`)
  - gateway: `internal/gateway/agent_relay.go` (fetch), `internal/gateway/agent_chat_endpoints.go` (`GET /api/portal/chats/{id}/sync`), `internal/acphub/recover.go` and `session.go` (recover with a state area instead of `instance_lost` when the template has one), `internal/portal/service_agent_areas.go` (state area)
  - frontend: `chat/AgentStatusBar.tsx` (sync chip per root: mode, direct/relay, lag, conflicts, paused), `i18n.ts`
- Test: `internal/acphub/recover_test.go`, `internal/gateway/agent_chat_endpoints_test.go`, `chat/AgentStatusBar.test.tsx`

**Interfaces:**
- The state area is an area with `owner_kind=session`, `owner_id=<agent session id>`, `scope=state` and mode `exclusive`.
  - It is hidden: no root, so it never shows in `FileRoots` or the panel.
  - It is mounted at the template's `state_dir` (default `/home/node/.codex`) with the `start_end`-safe exclusive lease of Task 18. A state area syncs as `interval` 30 s plus the final push.
- Recovery: after a ServerAgent restart (new boot id) or a spec-hash change, a session whose template has `state_dir` is re-dialled with the same env and areas, and its ACP `session/load` runs as after a gateway restart. Without `state_dir` the old `instance_lost` behaviour stays.
- The state area is purged with the session's chat (sweep: an owner session whose chat is gone).
- Sync state endpoint: `GET /api/portal/chats/{id}/sync` → `{"data":[{"root","mode","path","rtt_ms","pending_local","last_push","last_pull","conflicts","paused","error"}]}`. Only the chat's readers may call it.

- [ ] **Step 1: Write the failing tests**
  - `TestSessionSurvivesAgentRestartWithStateArea`: with a fake router, a boot-id change makes the hub re-dial and call `session/load`, and the session is not ended.
  - `TestSessionWithoutStateDirStillEndsInstanceLost`.
  - `TestStateAreaHiddenFromRoots`.
  - `it('shows relay and paused sync per root')`.
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.** This task depends on Task 18's lease, so execute it after Task 18. The ordering note is in the ledger.
- [ ] **Step 4: Run** both modules and the frontend gates. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(agents): show sync state and keep sessions across a ServerAgent restart`

---

## Phase 5 — Exclusive volumes (#509)

> **Execution order:** Task 18 runs before Task 17 (the state area needs the lease). Order: 12, 13, 14, 15, 16, 18, 17, 19, 20, 21, 22.

### Task 18: Leases with fencing and snapshot marks on the storage server

**Files:**
- Create: `server-agent/internal/areastore/lease.go`, `snapshots.go` and their tests
- Modify:
  - server-agent: `internal/areastore/handler.go` (routes, append epoch), `internal/transfer/document.go` (`AreaGrant.Exclusive bool json:"exclusive,omitempty"`), `areastoretest/main.go` (`-exclusive`)
  - gateway: `internal/portal/service_file_area_document.go` (DTO mirror), `internal/areas/compact.go` (snapshot marks in R; expired auto marks deleted), `internal/areas/client.go` (epoch on appends to exclusive areas: a gateway write to a leased area is `files.leased`)

**Interfaces:**
- Routes under `/v1/areas/{area}`:
  - `POST /lease/acquire {"holder","ttl_seconds"}` (rw) → `200 {"epoch","expires_at"}` | `409 {"code":"area.leased","holder","expires_in_seconds"}`
  - `POST /lease/renew {"epoch"}` (rw) → `200 {"expires_at"}` | `409 area.fenced`
  - `POST /lease/release {"epoch"}` (rw) → `204`
  - `POST /lease/break` (admin) → `200 {"epoch"}`. It bumps the epoch and clears the holder.
  - `GET /lease` (ro) → `{"holder","epoch","expires_at"}`
  - `POST /snapshots {"seq","kind":"auto"|"named","state":"clean"|"paused"|"torn","label_sealed"}` (rw) → `204`
  - `GET /snapshots` (ro) → `{"snapshots":[{"seq","time","kind","state","label_sealed"}]}`
  - `DELETE /snapshots/{seq}` (admin) → `204`
- Append on an exclusive area: the body carries `"epoch"`. A missing or non-current epoch, or an expired lease, gives `409 area.fenced`.
- Lease clock and persistence:
  - The lease uses the storage clock.
  - `lease.json` is fsynced before the answer.
  - The epoch never decreases, also across `Open` after a restart. It is stored together with a high-water mark.
- Gateway compaction:
  - An area that has snapshot marks (volumes, state areas) uses the marks plus the head as the retention candidates instead of every record.
  - `named` marks are always in R.
  - Auto marks outside the area's retention are deleted after the compaction succeeded.
  - `file_areas` gains `retention_all_seconds`, `retention_hourly_seconds` and `retention_daily_seconds` (nullable means the default), in migration **165** `file_area_retention`. `PATCH /api/admin/files/areas/{id}` also takes them (non-negative, hourly ≥ all, daily ≥ hourly, else `400 files.retention_invalid`).

- [ ] **Step 1: Write the failing tests**

```go
func TestEpochSurvivesRestartAndFencesOldHolder(t *testing.T) // acquire e1, break → e2, close+reopen store, append with e1 → area.fenced; acquire → e3 > e2
func TestLeaseExpiresOnStorageClock(t *testing.T)             // TTL 30 s, fake clock +31 s: renew → area.fenced, acquire by another holder succeeds
func TestAppendWithoutEpochRefusedOnExclusive(t *testing.T)
func TestCompactionKeepsNamedSnapshotsAndPrunesAutoMarks(t *testing.T) // gateway areas test: named mark 40 d old kept, auto mark 40 d old deleted, chunks of named mark kept
func TestGatewayWriteToLeasedAreaIsLeased(t *testing.T)       // files.leased 409
```

- [ ] **Step 2: Run them and see them fail** in both modules.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** both modules, plus `go test -tags e2e_area ./internal/areas/` and the Postgres leg for the migration. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(areastore): exclusive leases with fencing epochs and snapshot marks`

### Task 19: Volumes on workload containers — spec, lease, pause snapshots

**Files:**
- Modify:
  - gateway: `internal/routing/workload_containers.go` (`Volumes []WorkloadVolume`), `internal/store` (migration **166** `workload_container_volumes`: a JSON text column `volumes` default `'[]'` on the workload containers table, plus the memory store), `internal/portal/service_workload_containers.go` (validation), `internal/portal/service_workload_document.go` (`volumes` in the container DTO and in `workloadSpecHash`)
  - gateway (new): `internal/portal/service_workload_volumes.go`
  - server-agent: `internal/wlrt/policy.go`, `instances.go`, `lifecycle.go`, `internal/wlrt/volumes.go` (new), `internal/wlrt/docker/client.go` (`Pause`, `Unpause`, `Exec`), `internal/wlrt/runtime.go` (`dockerAPI`), the test fakes, `internal/agent/features.go` (`workload_volumes`, same bit as `area_sync`)
- Test: `internal/portal/service_workload_volumes_test.go`, `server-agent/internal/wlrt/volumes_test.go`, `docker/client_test.go`

**Interfaces:**
- `routing.WorkloadVolume{Name, MountPath string; Pause bool /* default true */; PreSnapshot []string; SyncIntervalSeconds int /* default 60 */}`.
  - Name rule: `^[a-z0-9][a-z0-9_-]{0,62}$`, unique per container.
  - `MountPath` is absolute, cleaned, not `/` and not under `/proc`, `/sys` or `/dev`.
  - A volume needs `files_enabled` and an `area_sync`-capable server, else `409 workload.volumes_unavailable`.
- Volume area:
  - `owner_kind=workload`, `owner_id=<container id>` (single instance) or `<container id>/<instance key>`, `scope=volume`, `scope_ref=<volume name>`, mode `exclusive`.
  - It gets one secret per volume under principal `workload:<owner_id>` (rw).
  - It is created when the document is built (single instance) or when the instance relay sends `X-OP-Instance-Areas` with `kind: "volume"` entries (per-user).
- Document DTO: `volumes: [{name, mount_path, pause, pre_snapshot, sync_interval_seconds, area_id, dek, secret, targets, relay_url}]`. The plaintext DEK and secret are in the document, like container secrets today, and the document is not cached to disk unsealed (the existing `cacheseal` path).
- ServerAgent start:
  1. acquire the lease (holder `<server id>/<instance id>`); on `area.leased` the start fails with reason `volume_leased`, unreachable gives `volume_unavailable`;
  2. restore the working copy;
  3. mount;
  4. start;
  5. renew every 10 s; a renew that fails until TTL stops the container with reason `volume_lease_lost`.
- Interval snapshot:
  1. `PreSnapshot` exec, if set; a non-zero exit is logged and the snapshot continues as `paused`;
  2. if `Pause`: Docker pause, copy the changed files to `staging/` (FICLONE via `unix.IoctlFileClone`, else a copy), unpause;
  3. push from staging;
  4. mark the snapshot `auto` with `state=paused`, or `torn` when `Pause` is false.
- Stop: Docker stop, final push, mark `auto clean`, release, remove.

- [ ] **Step 1: Write the failing tests**

```go
func TestVolumeStartRefusedWhileLeased(t *testing.T)     // fake listener 409 area.leased → instance state failed, reason volume_leased, no docker Create
func TestIntervalSnapshotPausesAroundCopyOnly(t *testing.T) // fake docker call order: Pause, (staging copy), Unpause, then chunk PUTs; mark state "paused"
func TestPauseFalseMarksTorn(t *testing.T)
func TestLostLeaseStopsContainer(t *testing.T)           // renew fails for 31 s (fake clock) → Stop called, reason volume_lease_lost
func TestVolumeChangesSpecHash(t *testing.T)             // gateway: adding a volume changes spec_hash
func TestVolumeValidation(t *testing.T)                  // "/", "/proc/x", duplicate name, bad name → workload.volume_invalid
func TestPerUserInstancesGetOwnVolume(t *testing.T)      // two instance keys → two areas, owner_id container/key
```

- [ ] **Step 2: Run them and see them fail** in both modules.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** both modules, the Postgres leg, and the Linux leg in the container for FICLONE. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(workloads): exclusive persistent volumes with paused snapshots (#509)`

### Task 20: Restore, lease break and moving between servers

**Files:**
- Modify: `gateway/backend/internal/portal/service_workload_volumes.go`, `internal/gateway/admin_file_area_endpoints.go`, `internal/gateway/agent_instance_lost.go` (break the lease when the holder reports the container gone), and the frontend workload container editor (volumes) plus `components/AdminFileAreasTable.tsx` (snapshots, restore, break lease)
- Test: `internal/portal/service_workload_volumes_test.go`, `internal/gateway/admin_file_area_endpoints_test.go`, frontend tests

**Interfaces:**
- Admin routes (`admin` scope):
  - `GET /api/admin/files/areas/{id}/snapshots` → marks (seq, time, kind, state; the label is shown only to the area owner, never to admins)
  - `POST /api/admin/files/areas/{id}/restore {"seq","into":""|"<new volume name>"}`. In place it needs no lease holder (`409 files.leased` while one holds it). A new volume name creates a new volume area with that state for the same container, and the admin then adds the volume to the spec.
  - `POST /api/admin/files/areas/{id}/break-lease`
  - All of them refuse areas whose `owner_kind` is not `workload` with `404 files.not_found`. Admins never restore user or project areas.
- Restore chooses: when the newest mark before `seq` is `torn`, the answer carries `warning: "may_be_torn"`, and the UI offers the newest `clean`/`paused` mark instead.
- Moving: changing a container's server in the existing editor stops it on the old server. The new server's acquire succeeds after release, or after a break when the old server reports the container gone (`instance_lost` hook → `break-lease`). The old server's late appends are fenced.
- Frontend: the volume list in the container editor (name, mount path, pause, pre-snapshot, interval), and snapshot, restore and break-lease actions in the admin area table for workload areas.

- [ ] **Step 1: Write the failing tests**
  - `TestRestoreInPlaceRefusedWhileLeased`
  - `TestRestoreIntoNewVolume`
  - `TestTornRestoreWarns`
  - `TestAdminCannotRestoreUserArea` (404)
  - `TestInstanceLostBreaksVolumeLease`
  - `TestMovedContainerFencesOldServer`, an e2e_area test with two fake agents on one `areastoretest` listener
  - frontend `it('adds a volume to a container')` and `it('restores a volume snapshot after confirmation')`
- [ ] **Step 2: Run them and see them fail.**
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** all gates. Expected: PASS.
- [ ] **Step 5: Commit** — `feat(workloads): restore volume snapshots, break leases and move containers`

### Task 21: End-to-end contract test across gateway, agent sync and storage

**Files:**
- Create: `gateway/backend/internal/areas/sync_e2e_test.go` (build tag `e2e_area`)

**Interfaces:**
- Uses the phase-1 `areastoretest` binary (built from `server-agent` in the test, as the phase-1 contract test does) and the agent `areasync` engine as a second process. A tiny `server-agent/internal/areasync/areasynctest/main.go` binary with flags `-dir -area -target -secret -dek -mode` drives one working copy.
- Scenarios:
  - A gateway write appears in the working copy within **2 s** in live mode.
  - An agent edit appears in `Stat` within 2 s.
  - A simultaneous edit gives exactly one conflict copy, and both contents exist.
  - A lease is held by the engine binary, the binary is killed, the gateway breaks the lease, and a restarted binary's stale-epoch append is fenced.

- [ ] **Step 1: Write the tests** (`TestE2ELiveSyncBothWays`, `TestE2EConflictCopyAcrossProcesses`, `TestE2EFencedAfterBreak`).
- [ ] **Step 2: Run them.** Command: `go test -tags e2e_area ./internal/areas/ -run E2E`. Expected: FAIL until `areasynctest` exists, then PASS.
- [ ] **Step 3: Add the binary** (archtest entry `"internal/areasync/areasynctest": {"internal/areaclient","internal/areacrypt","internal/areasync"}`).
- [ ] **Step 4: Run** the test and archtest. Expected: PASS.
- [ ] **Step 5: Commit** — `test(areas): end-to-end sync, conflicts and fencing across processes`

### Task 22: Architecture docs, ADRs and API reference

**Files:**
- Modify:
  - `docs/architecture/cross-cutting/file-areas.md`: replace §12 known limits that are closed and §13 "not yet"; add tools, panel, projects, sync, volumes.
  - `docs/architecture/09-architecture-decisions.md`:
    - ADR-184 mount policy amendment to ADR-161 (mark ADR-161 `**Amended by**`)
    - ADR-185 sync modes and path selection
    - ADR-186 exclusive lease with fencing
    - ADR-187 projects separate from usage projects
    - ADR-188 sessions surviving a ServerAgent restart (amends ADR-178)
  - cross-cutting docs: `storage-servers.md`, `workload-containers.md`, `agent-workloads.md` (remove the "accepted until #509" notes), `mcp-gateway.md` (`builtin_files`), `security-auth-rbac.md`
  - reference docs: `data-model.md` (tables, migrations, renamed migration-count anchor everywhere), `openapi.yaml` and `api-surface.md` (all new routes), `config-env.md`
  - `11-risks-and-technical-debt.md` (plaintext working copies, DEK in the workload document, relay load), the glossary (area, root, project, working copy, lease, epoch, snapshot mark)
- Test: `scripts/check-docs.sh`

**Interfaces:**
- ADR format: `## ADR-18N — Title`, then **Context:**, **Decision:** (bulleted bold leads), **Consequence:** and **Rejected:**, ending with → links.
- Known limits that stay:
  - the document size at about 5,000 areas per storage server, now also counting session and volume areas;
  - moving an area between storage servers, which is #544;
  - group conversations and sub-chats, which are later work.

- [ ] **Step 1: Write the docs.**
- [ ] **Step 2: Run** `scripts/check-docs.sh`. Expected: `OK`, with no `docs/superpowers` reference.
- [ ] **Step 3: Commit** — `docs: file tools, projects, agent sync and volumes (ADR-184 to ADR-188)`

---

## Out of scope

- Moving an area to another storage server (#544).
- Live group conversations and sub-chats (spec §2, later work).
- Gateway-run `git gc` on area repositories (the spec says "may"; not needed for correctness).
- WebDAV or desktop mounts (spec non-goal).
