# Binary Data Between Tools Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Any binary tool result in a portal chat (and in an agent session of a chat) becomes a chat-bound file reference, and the built-in tools accept and produce files as chat references, file-area paths or inline data.

**Architecture:** Binary MCP content becomes a new `file` content part with a data URL; the existing per-round checkpoint (`CheckpointToolAssistant` → `extractChatBlobURLs` → `commitChatRun`) seals it into `chat_blobs` and rewrites the URL, exactly as tool images are handled today, so no staging store is needed and no schema change (name, type and size live in the part). The model sees one text line per file. A shared resolver (`internal/mcpgw/filesrc` + a gateway implementation) turns `blob_…`, area paths and `data:` URLs into bytes for the built-in tools; a saver writes `save_to` targets under the files server's rules or, per admin setting, area rights.

**Tech Stack:** Go (backend, `internal/portal`, `internal/gateway`, `internal/mcpgw/*`, `internal/store`), React + MUI + Vitest (portal), Markdown docs.

**Spec:** `docs/superpowers/specs/2026-12-27-binary-tool-data-design.md` (phases 1 and 2 of it; phases 3 and 4 are out of scope).

## Global Constraints

- Paths below are relative to `gateway/backend/` for Go and `gateway/frontend/src/` (FE) for the portal unless they start with `docs/`.
- Chat blob cap: `DefaultMaxChatBlobBytes` = 20 MiB (`internal/portal/service_chats.go:92`) bounds a stored file and an inline/area source; `web_fetch` stays within `FetchMaxBytes`; `edit_image` within `MaxSourceBytes` (production: `OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES`, default 32 MiB).
- The model-facing line for a stored file is exactly: `[file blob_<id> "<name>" <mime> <n> bytes]`; over the cap: `[file omitted: too large]`; a file reference outside a chat: refused with detail `a chat reference only works inside its chat`.
- Content part shape: `{"type":"file","file":{"url":"<data: or /api/portal/chat-blobs/blob_…>","name":"…","mime_type":"…","size":<int>}}`.
- `img_` ids, `image_url` and `audio_url` parts and their allow-lists keep working unchanged.
- A blob is served inline only when its type is on `chatBlobMediaTypes`; every other type is served `Content-Disposition: attachment`; nosniff and `default-src 'none'` stay for all.
- `save_to` never overwrites (`areas.WriteOptions{BaseVersion: ""}` → `files.exists`).
- Repo rules: English in code, commits and docs; no Claude co-author trailer; commit bodies substantive; `docs/architecture/` updated in the task that changes the behaviour; run `go test ./internal/archtest` after adding a package or a new import edge (the allowlist is frozen and must be extended deliberately); frontend: `npm run format:check`, `lint`, `build` (TS lib predates ES2023: no `findLast`), `vitest`.
- Go: `golangci-lint fmt --diff` and `golangci-lint run` on touched packages; postgres subtests need the DSN like CI for store changes (Task 1 touches no schema, so only if a store file changes).

## Review Focus

1. A `blob_…` of another chat of the same user passed to a tool → refused as not found, never resolved (test in Task 7).
2. A binary tool result over 20 MiB → `[file omitted: too large]`, the run continues, no blob row (test in Task 2).
3. An HTML or SVG file fetched by `web_fetch` and opened from the chip → served as `attachment`, never inline (test in Task 3).
4. A blob kept for an agent session (not referenced by the transcript) survives the chat's next commit and an audio prune (test in Task 6).
5. A transcript written before this change (`[binary resource omitted]`, `[audio omitted]` text parts) loads, renders and replays unchanged (test in Task 2).

---

## Phase 1 — the chat keeps every binary tool result

### Task 1: `file` blob part kind in the portal

**Files:**
- Modify: `internal/portal/service_chats_blobs.go` (`blobPartKind` :74-112, `blobExtraction.message` :216, `ChatBlobBytes` :462-483)
- Test: `internal/portal/service_chats_blobs_test.go`, `internal/portal/service_chat_blob_bytes_test.go`

**Interfaces:**
- Produces: `filePartKind blobPartKind` (member `"file"`); `func InlineChatBlobType(mediaType string) bool` (true only for `chatBlobMediaTypes`); `ChatBlobBytes` returns any stored type.

- [ ] **Step 1: Write the failing tests**
  - `TestPrepareChatRunExtractsInlineFileIntoChatBlobs`: a user message with a `file` part (`data:application/pdf;base64,…`, name `a.pdf`, size 4) → one `store.ChatBlob{ContentType: "application/pdf", ByteLen: 4}`; the stored part's `file.url` starts with `/api/portal/chat-blobs/blob_`, and `name`, `mime_type`, `size` are kept.
  - `TestFilePartRefusesMalformedMediaType`: `data:not a type;base64,…` → the part is refused like an image with a bad type today.
  - `TestChatBlobBytesServesAStoredFile`: a stored `application/pdf` blob → bytes and `application/pdf`.
  - `TestInlineChatBlobType`: `image/png` true, `audio/wav` true, `text/html` false, `image/svg+xml` false, `application/pdf` false.
- [ ] **Step 2: Run** `go test ./internal/portal -run 'File|InlineChatBlobType' -count=1` → FAIL (undefined / part dropped).
- [ ] **Step 3: Implement** `filePartKind` (third bit), `blobPartKindOf("file")`, `accepts` for files: any syntactically valid media type (`mime.ParseMediaType`), lowercased without parameters; extraction and `rewriteBlobPart` handle the `file` member and keep its sibling fields; `ChatBlobBytes` drops the allow-list gate (the type was vetted at insert); add `InlineChatBlobType`.
- [ ] **Step 4: Run** the same command → PASS; then `go test ./internal/portal -count=1` → PASS.
- [ ] **Step 5: Commit** `feat(portal): store file parts of any media type as chat blobs`.

### Task 2: tool results carry file parts; the model sees a reference line

**Files:**
- Modify: `internal/portal/service_chats_tools.go` (`toolContentPart` :129, `rawToolPart` :135, `normalizedToolParts` :163-194, `toolPartsJSON` :196, `vetToolImages` :239-264, `ToolResultForModel` :293, `StoredBlobRounds` :555, `toolBinaryResourceNote` :48)
- Modify: `internal/gateway/chat_runs_tools.go` (`storedToolResult` :609-630, `toolResultText` :651)
- Create: `internal/mcpgw/filename.go` (+ `filename_test.go`)
- Test: `internal/portal/service_chats_tools_test.go`, `internal/gateway/chat_runs_tools_test.go`

**Interfaces:**
- Consumes: `filePartKind` (Task 1).
- Produces: `func mcpgw.FileName(c mcpgw.Content) string` (last path segment of `c.URI` when it is a clean base name, else `file` + the first extension `mime.ExtensionsByType` gives, else `file`); `func portal.FileRefLine(id, name, mimeType string, size int64) string`; `toolContentPart.File *toolFilePart` with `URL, Name, MimeType string; Size int64`.

- [ ] **Step 1: Write the failing tests**
  - `TestFileNameOf` (mcpgw): `{URI:"https://x/a/report.pdf"}` → `report.pdf`; `{URI:"op://x/", MimeType:"audio/wav"}` → `file.wav`; `{URI:"../..", MimeType:""}` → `file`.
  - `TestStoredToolResultKeepsBinaryAsFile` (gateway): a result with `{Type:"resource", Data: pdf, MimeType:"application/pdf", URI:"https://x/r.pdf"}` and `{Type:"audio", Data: wav, MimeType:"audio/wav"}` → two `file` parts with data URLs and names `r.pdf`, `file.wav`; no `[binary resource omitted]`, no `[audio omitted]`.
  - `TestChatToolFileResultStoredOnceAndReferenced` (gateway, model on `TestChatToolImageResultStoredOnce` :603): after the round, one blob row of type `application/pdf`; the next model request's tool message contains `[file blob_` + `"r.pdf" application/pdf 5 bytes]`.
  - `TestToolResultForModelFileLine` (portal): a stored file part → the exact line; a vision model gets the same line (files never go to the model as media).
  - `TestOversizedToolFileBecomesNote` (portal, model on `TestUnstorableToolImagesBecomeNotes` :392): a file part over the cap → `[file omitted: too large]`, no blob.
  - `TestOldBinaryPlaceholdersStillReplay` (portal): a stored transcript with `[binary resource omitted]` and `[audio omitted]` text parts → `ToolResultForModel` unchanged.
- [ ] **Step 2: Run** `go test ./internal/mcpgw ./internal/portal ./internal/gateway -run 'FileName|ToolFile|ToolResultForModelFile|OldBinary|StoredToolResultKeepsBinary' -count=1` → FAIL.
- [ ] **Step 3: Implement**: `storedToolResult` maps `audio` and binary `resource` (Data set) to a `file` part (`url` = data URL, `name` = `mcpgw.FileName(c)`, `mime_type` = `c.MimeType` or `application/octet-stream`, `size` = len); a text `resource` stays text. `normalizedToolParts`/`rawToolPart`/`toolPartsJSON` keep `file`. Vetting: a file part over `s.maxChatBlobBytes` becomes the too-large note (generalise `vetToolImages` to `vetToolMedia`). `ToolResultForModel` renders a stored file part (chat-blob URL) as `FileRefLine` (id = URL minus `chatBlobURLPrefix`). `StoredBlobRounds` rewrites `filePartKind` too. `toolResultText` labels a file `[file <name>]`. Remove `toolBinaryResourceNote` and its use in both producers; old transcripts carry the text literally and need no constant.
- [ ] **Step 4: Run** the Step 2 command → PASS; then `go test ./internal/portal ./internal/gateway ./internal/mcpgw -count=1` → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` §15 "Stored cut" and §16.2 (binary content → file part → chat blob; the model line), `docs/architecture/12-glossary.md` "Chat blob".
- [ ] **Step 6: Commit** `feat(chat): keep binary tool results as chat-bound file references`.

### Task 3: hardened serving for any type

**Files:**
- Modify: `internal/gateway/portal_chat_blob_endpoint.go` (headers :50-57)
- Test: `internal/gateway/portal_chat_blob_endpoint_test.go`

**Interfaces:**
- Consumes: `portal.InlineChatBlobType` (Task 1).

- [ ] **Step 1: Write the failing tests**
  - `TestChatBlobEndpointServesFilesAsAttachment`: stored `text/html` and `image/svg+xml` blobs → 200, `Content-Disposition: attachment`, `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'`, `Content-Type` as stored.
  - Adjust `TestChatBlobEndpointNeverServesAnUnlistedType` (:243): an unlisted type is now served, but only as attachment (rename to `TestChatBlobEndpointServesUnlistedTypesOnlyAsAttachment`).
  - `TestChatBlobEndpointServesTheOwnersImageHardened` (:143) still passes with `inline`.
- [ ] **Step 2: Run** `go test ./internal/gateway -run ChatBlobEndpoint -count=1` → FAIL.
- [ ] **Step 3: Implement**: `Content-Disposition` = `inline` when `portal.InlineChatBlobType(ct)`, else `attachment`.
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/security-auth-rbac.md` §13.1 (any type stored, inline only for the allow-list), `docs/architecture/reference/api-surface.md` chat-blobs row, `docs/architecture/reference/openapi.yaml`, `docs/architecture/reference/data-model.md` `chat_blobs` row and Portal chat notes.
- [ ] **Step 6: Commit** `feat(portal): serve chat blobs of any type, inline only for images and audio`.

### Task 4: file chips in the chat

**Files:**
- Modify: `FE/components/shared/chatContent.ts` (union + `filePartsOf`), `FE/components/ToolCallBlocks.tsx` (`ToolCallBlock`: render files after images), `FE/components/shared/downloadBinary.ts` (`extensionFor` / naming: use the part's name when present), `FE/i18n.ts` (de + en)
- Create: `FE/components/ToolResultFiles.tsx`
- Test: `FE/components/chat/ChatTools.test.tsx`, `FE/components/shared/chatContent.test.ts`

**Interfaces:**
- Produces: `ChatContentPart` member `{ type: 'file'; file: { url: string; name?: string; mime_type?: string; size?: number } }`; `filePartsOf(content: ChatContent): FilePart[]`; `ToolResultFiles({ t, files }: { t: Translation; files: FilePart[] })`.
- i18n keys: `chatToolFileDownload` (de "Herunterladen", en "Download"), `chatToolFileDownloadError` (de "Download fehlgeschlagen.", en "Download failed.").

- [ ] **Step 1: Write the failing tests**
  - `chatContent.test.ts` › `filePartsOf returns the file parts in order` (text + file + image → one file part).
  - `ChatTools.test.tsx` › `shows the files of a tool result as chips with name, type and size`: a tool result with a file part (`report.pdf`, `application/pdf`, 2048) → a chip with `report.pdf`, `application/pdf`, `2.0 KiB` (from `formatBytes`) and a button named `t.chatToolFileDownload`; clicking it calls `downloadBinary` with name `report.pdf` and the blob URL.
  - `… a failed file download shows an inline alert` → `role="alert"` with `t.chatToolFileDownloadError`.
- [ ] **Step 2: Run** `npx vitest run src/components/chat/ChatTools.test.tsx src/components/shared/chatContent.test.ts` → FAIL.
- [ ] **Step 3: Implement** the union member, `filePartsOf`, `ToolResultFiles` (MUI `Chip` with a file icon from lucide, label `name · mime · size`, download `IconButton`; audio files get the chip too, no inline player in this project), the i18n keys, and the name passthrough in `downloadBinary`.
- [ ] **Step 4: Run** the Step 2 command → PASS; then `npm run format:check && npm run lint && npm run build`.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` §16.5 (file chips).
- [ ] **Step 6: Commit** `feat(portal): show files from tool results as download chips`.

### Task 5: agent sessions are calls inside their chat

**Files:**
- Modify: `internal/gateway/mcp_endpoints.go` (`handleMCP` :147-153), `internal/gateway/file_service.go` (`chatFor` :31-46 → shared helper)
- Create: `internal/gateway/agent_session_chat.go`
- Test: `internal/gateway/file_service_test.go`, new `internal/gateway/agent_session_chat_test.go`

**Interfaces:**
- Produces: `func (s *Server) agentSessionChat(ctx context.Context, tok auth.Token) (string, error)` — "" for a token without `AgentSessionID`; `areas.ErrNotFound`-like refusal when the session is missing, belongs to another user, or its chat is not readable by that user; `handleMCP` sets `mcpgw.WithChatID` for agent-session calls.

- [ ] **Step 1: Write the failing tests**
  - `TestAgentSessionCallCarriesItsChat`: a run-token `/mcp` call reaches a counting builtin whose `mcpgw.ChatIDFrom(ctx)` is the session's chat.
  - `TestAgentSessionOfAnotherUserGetsNoChat`: session of user B, token of user A → no chat id.
  - `TestAgentRunTokenUsesItsSessionsChat` (:221) and `TestExternalMCPCallerHasNoChatRoot` (:190) still pass.
- [ ] **Step 2: Run** `go test ./internal/gateway -run 'AgentSession|AgentRunToken|ExternalMCPCaller' -count=1` → FAIL.
- [ ] **Step 3: Implement** `agentSessionChat` (from `chatFor`, plus a read-access check through the portal's chat access), call it in `handleMCP` after the principal is built; `chatFor` uses it.
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Commit** `feat(mcp): agent-session calls run inside their session's chat`.

### Task 6: agent sessions get references for binary results

**Files:**
- Modify: `internal/mcpgw/gateway.go` (`Options`), `internal/mcpgw/handler.go` (`callMiddleware` :298, after the call returns)
- Modify: `internal/portal/service_chats_blobs.go` (new `KeepToolFile`), `internal/portal/service.go` (store interface: expose `PutChatBlob`), `internal/store/sqlite_chat_blobs.go` / `internal/store/memory_chats.go` only if `PutChatBlob` needs an exported signature change
- Modify: `internal/gateway/mcp_endpoints.go` (wire `KeepFile`)
- Test: `internal/mcpgw/handler_test.go`, `internal/portal/service_chats_blobs_test.go`, `internal/gateway/mcp_agent_files_test.go` (new)

**Interfaces:**
- Consumes: chat id from Task 5; `FileRefLine` (Task 2); `mcpgw.FileName` (Task 2).
- Produces: `mcpgw.Options.KeepFile func(ctx context.Context, p Principal, chatID string, c Content) (Content, error)` (returns the replacement text content); `func (s *Service) KeepToolFile(ctx context.Context, owner auth.Token, chatID, name, mimeType string, raw []byte) (id string, err error)` (chat write access as for posting a message; cap → `ErrChatBlobTooLarge`).
- Rule: applied only when `p.Token.AgentSessionID != ""` and `ChatIDFrom(ctx) != ""`. `audio` and binary `resource` are replaced by the reference line; `image` stays inline and gets the reference line appended (agent models view images); `ErrChatBlobTooLarge` → `[file omitted: too large]`.

- [ ] **Step 1: Write the failing tests**
  - `TestAgentBinaryResultBecomesReference` (gateway): a builtin returning a 5-byte PDF resource to a run-token call → the agent receives one text block matching `[file blob_… "r.pdf" application/pdf 5 bytes]`, no resource block; `ChatBlobBytes` by the owner returns the bytes.
  - `TestAgentImageResultStaysInlineWithReference`.
  - `TestNonAgentCallerGetsBinaryInline`: an API token call → the resource block unchanged.
  - `TestKeptToolFileSurvivesCommitAndAudioPrune` (portal): `KeepToolFile`, then a chat commit and an audio retention prune → the blob is still readable.
- [ ] **Step 2: Run** `go test ./internal/mcpgw ./internal/portal ./internal/gateway -run 'AgentBinary|AgentImageResult|NonAgentCaller|KeptToolFile' -count=1` → FAIL.
- [ ] **Step 3: Implement** as in Interfaces; if the prune deletes unreferenced blobs, restrict it to the audio blobs it pruned (and say so in the commit).
- [ ] **Step 4: Run** the same → PASS; `go test ./internal/archtest -count=1` → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` (agent sessions: chat mapping, references; blobs not in the transcript live until the chat is deleted).
- [ ] **Step 6: Commit** `feat(mcp): agent sessions receive chat references for binary results`.

## Phase 2 — file sources and `save_to` for the built-in tools

### Task 7: the shared file-source resolver

**Files:**
- Create: `internal/mcpgw/filesrc/filesrc.go`, `filesrc_test.go`
- Create: `internal/gateway/file_sources.go`, `file_sources_test.go`
- Modify: `internal/portal/service_chats_blobs.go` (new `ChatBlobForChat`)
- Modify: `internal/archtest` allowlist if the new import edges require it

**Interfaces:**
- Produces (package `filesrc`):
  ```go
  type File struct{ Data []byte; MimeType, Name string }
  type Resolver interface {
      Resolve(ctx context.Context, p mcpgw.Principal, ref string, limit int64) (File, error)
  }
  func IsChatRef(ref string) bool        // "blob_" prefix
  func IsAreaPath(ref string) bool       // leading "/"
  func FromDataURL(ref string, limit int64) (File, error) // any media type, base64 only
  var ErrNotInChat, ErrTooLarge, ErrInvalid error          // mapped to tool errors by callers
  ```
- Produces (portal): `func (s *Service) ChatBlobForChat(ctx context.Context, owner auth.Token, chatID, id string) ([]byte, string, error)` — `ChatBlobBytes` plus `row.ChatID == chatID`, else `ErrChatBlobNotFound`.
- Produces (gateway): `type fileSources struct{...}` implementing `filesrc.Resolver`: `blob_` → `ChatBlobForChat` with `mcpgw.ChatIDFrom(ctx)` (none → `ErrNotInChat`); area path → `fileService` roots + `FS.Open` bounded by `limit` (read rights; module/storage errors as the files tools map them); `data:` → `FromDataURL`. Name: area base name, the part's name is unknown for blobs → `file` + extension.

- [ ] **Step 1: Write the failing tests**
  - `TestFromDataURLAnyType` (pdf ok; missing `;base64` → `ErrInvalid`; over limit → `ErrTooLarge`).
  - `TestResolveChatRefOnlyInItsChat`: blob of chat A resolves with chat id A; with chat id B (same owner) → not found; without chat → `ErrNotInChat`.
  - `TestResolveAreaPath`: `/me/a.bin` → bytes, `application/octet-stream` or sniffed type, name `a.bin`; a path without rights → the files tools' not-found.
- [ ] **Step 2: Run** `go test ./internal/mcpgw/filesrc ./internal/gateway ./internal/portal -run 'FromDataURL|ResolveChatRef|ResolveAreaPath|ChatBlobForChat' -count=1` → FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same → PASS; `go test ./internal/archtest -count=1` → PASS.
- [ ] **Step 5: Commit** `feat(mcp): resolve chat references, area paths and data URLs as tool file sources`.

### Task 8: `save_to` saver and its policy setting

**Files:**
- Modify: `internal/mcpconf/settings.go` (`WebSearchSettings`, `ImagesSettings`: `SaveTo string` json `save_to`; values `SaveToFilesRules = "files_rules"` (default) and `SaveToAreaRights = "area_rights"`; normalizers :342, :371)
- Modify: `internal/mcpgw/filesrc/filesrc.go` (Saver)
- Modify: `internal/gateway/file_sources.go` (Saver impl), `internal/gateway/chat_runs_tools.go` (`needsApproval` use :496), `internal/mcpgw/gateway.go` (`approve` :248)
- Modify: FE `components/McpServerEditor.tsx` (select for web search and images kinds), `FE/i18n.ts`
- Test: `internal/mcpconf/settings_test.go`, `internal/gateway/file_sources_test.go`, `internal/gateway/chat_runs_tools_test.go`, `internal/gateway/mcp_agent_approval_test.go`, FE `components/McpServersView.test.tsx`

**Interfaces:**
- Produces:
  ```go
  type Saver interface {
      // Save writes f to path, never overwriting; policy is the calling
      // server's SaveTo setting.
      Save(ctx context.Context, p mcpgw.Principal, policy, path string, f File) (saved string, err error)
  }
  func mcpconf.SaveToOf(kind string, stored json.RawMessage) string
  func mcpgw.SaveToApproval(args json.RawMessage, policy string, tools []NamedTool) string // "" when args has no save_to
  ```
- Rules: `files_rules` → the principal must have an effective, enabled `builtin_files` server (via `Directory.McpEffectiveServers`), else refuse `files.not_granted` (detail: "saving needs access to a files server"); the call needs approval when that server's `write` tool needs it (chat loop: from its tool list; agent `/mcp`: same in `approve`). `area_rights` → only the area's write right. Both: `BaseVersion: ""`, `Writer` as the files tools set it, `files.exists` / `files.read_only` passed through.
- i18n: `mcpSaveToLabel` (de "Speichern in den Dateibereich (save_to)", en "Saving into the file area (save_to)"), `mcpSaveToFilesRules` (de "wie Datei-Schreiben: Freigabe und Bestätigung", en "like file writes: grant and approval"), `mcpSaveToAreaRights` (de "Schreibrecht im Bereich reicht", en "area write rights suffice").

- [ ] **Step 1: Write the failing tests**
  - `TestSaveToSettingDefaultsToFilesRules` / `…AcceptsAreaRights` / `…RefusesUnknown`.
  - `TestSaveNeverOverwrites` (existing path → `files.exists`), `TestSaveIntoReadOnlyRoot` (→ `files.read_only`).
  - `TestSaveUnderFilesRulesNeedsFilesGrant` (no files server → `files.not_granted`; with one → saved).
  - `TestSaveUnderAreaRightsNeedsNoFilesGrant`.
  - `TestChatToolWithSaveToWaitsForApproval` (files rules, files write approval required → the chat loop asks; without `save_to` → auto).
  - `TestRunTokenSaveToWaitsForApproval` (agent `/mcp`, model on `TestRunTokenToolCallWaitsForApproval` :253).
  - FE `McpServersView.test.tsx` › `edits the save_to policy of a web search server`.
- [ ] **Step 2: Run** `go test ./internal/mcpconf ./internal/gateway -run 'SaveTo|Save' -count=1` and the FE test → FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same → PASS; FE format/lint/build.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` "Server instances and who manages them" (the `save_to` setting and what `area_rights` exposes), §16 approval.
- [ ] **Step 6: Commit** `feat(mcp): save_to writes into the file area under the files rules or area rights`.

### Task 9: `web_fetch` returns binary content and saves it

**Files:**
- Modify: `internal/mcpgw/websearch/fetch.go` (args :102-106 + `save_to`, schema `webFetchSchema` :88-96, `documentText` :240-243, result :143), the websearch server options (Saver)
- Test: `internal/mcpgw/websearch/fetch_test.go`

**Interfaces:**
- Consumes: `filesrc.Saver`, `mcpconf.SaveToOf` (Task 8).
- Behaviour: text kinds unchanged. Any other type → result = one text block (`url`, `content_type`, `bytes`, and the saved path when `save_to` is set) + one `resource` block `{Data, MimeType: ct without params, URI: final URL}`. `save_to` with any type saves the raw body and the result text names the path; on a save error the fetch result is still returned with the error line. Name for the resource URI: `Content-Disposition` filename when present (sanitised to a base name), else the URL path.

- [ ] **Step 1: Write the failing tests**
  - Update `TestWebFetchContentTypes` (:278): `application/pdf` and `image/png` → resource blocks with the bytes (was `unsupported_content_type`).
  - `TestWebFetchSaveTo`: `save_to: "/me/x.pdf"` → saver called with the raw body, result names `/me/x.pdf`; saver error `files.exists` → result still carries the content plus the error line.
  - `TestWebFetchBinaryStaysWithinFetchMaxBytes` (over the cap → today's size error).
- [ ] **Step 2: Run** `go test ./internal/mcpgw/websearch -count=1` → FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` §8.5.
- [ ] **Step 6: Commit** `feat(mcp): web_fetch returns and saves binary content`.

### Task 10: image tools take any file source and save results

**Files:**
- Modify: `internal/mcpgw/images/sources.go` (`resolveSource` :50-67), `internal/mcpgw/images/server.go` (`Options` :72-88 + `Files filesrc.Resolver`, `Saver filesrc.Saver`; edit args :358-362 and generate args :314-317 + `SaveTo string json:"save_to"`; `schemaOf` :129-154; `result` :411-455), `internal/gateway/mcp_image_relay.go` (wiring)
- Test: `internal/mcpgw/images/server_test.go`

**Interfaces:**
- Consumes: `filesrc.Resolver` (Task 7), `filesrc.Saver` (Task 8).
- Behaviour: `resolveSource` order: `img_` id, `blob_`/area path via `Files` (result type must be in `sourceTypes`, else `invalid("the file is not a png, jpeg or webp image")`), `data:`, `https://`. The refusal text for anything else becomes "an image is an image id, a chat file reference, a file-area path, a data: URL or an https URL". `save_to` saves image 1 at the path and image k≥2 at the path with `-k` before the extension; the result text adds `saved: <paths>`.

- [ ] **Step 1: Write the failing tests**
  - `TestEditImageFromChatRefAndAreaPath` (both resolve through a fake `Files`).
  - `TestEditImageRefusesNonImageFile` (a PDF ref → the invalid message).
  - `TestEditSourcesShareOneByteBudget` (:663) still passes with a ref source.
  - `TestGenerateSaveToNamesEveryImage` (n=2, `/me/a.png` → `/me/a.png`, `/me/a-2.png`).
- [ ] **Step 2: Run** `go test ./internal/mcpgw/images -count=1` → FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` §9.3, §9.4, §9.5.
- [ ] **Step 6: Commit** `feat(mcp): image tools take chat references and area paths and save results`.

### Task 11: files tools read and write binary data

**Files:**
- Modify: `internal/mcpgw/files/tools.go` (read binary answer :150-155; write args :505-509 + `Source *string json:"source"`), `internal/mcpgw/files/limits.go` (`maxBinaryReadBytes = 20 << 20`, `maxSourceWriteBytes = 20 << 20`), `internal/mcpgw/files/server.go` (Options: `Files filesrc.Resolver`)
- Test: `internal/mcpgw/files/server_test.go`

**Interfaces:**
- Consumes: `filesrc.Resolver` (Task 7).
- Behaviour: `read` of a binary file ≤ `maxBinaryReadBytes` → a text block with the metadata (path, type, size, version, `binary: true`) + one `resource` block (`Data`, sniffed `MimeType`, `URI` = `file://` + path) ; above → today's metadata + download answer with a "too large to read" message. `write`: exactly one of `content` and `source`, else invalid; `source` goes through the resolver (limit `maxSourceWriteBytes`) and then the same version rules as `content`.

- [ ] **Step 1: Write the failing tests**
  - Update `TestReadCapsAndBinary` (:340): a small binary → resource block with the bytes; one over 20 MiB (fake FS size) → download answer.
  - `TestWriteFromSource` (data URL → file written with those bytes; `blob_` via fake resolver).
  - `TestWriteNeedsContentOrSource` (both / neither → invalid).
  - `TestWriteToolNeverOverwritesSilently` (:281) still passes for `source`.
- [ ] **Step 2: Run** `go test ./internal/mcpgw/files -count=1` → FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Docs** `docs/architecture/cross-cutting/mcp-gateway.md` §20, `docs/architecture/cross-cutting/file-areas.md` (files tools).
- [ ] **Step 6: Commit** `feat(mcp): files tools read and write binary data`.

### Task 12: decision record and full verification

**Files:**
- Modify: `docs/architecture/09-architecture-decisions.md` (new ADR — the next free number after the highest on `origin/main` at that time, 192 today), `docs/architecture/cross-cutting/security-auth-rbac.md` §13.1 cross-link

- [ ] **Step 1: Write the ADR**: "Binary tool data travels as chat-bound file references": context (text-only tools), decision (file parts → `chat_blobs`, the model line, file sources, `save_to` policy, agent sessions mapped to their chat, inline data for chat-less callers), alternatives (paths only, base64 through the model, per-user TTL store), consequences (any type stored, attachment serving, agent blobs outside the transcript live with the chat).
- [ ] **Step 2: Run** `make lint-docs` → exit 0.
- [ ] **Step 3: Full verification**: `cd gateway/backend && go test ./... -count=1`, `golangci-lint fmt --diff ./...`, `golangci-lint run ./...`; postgres leg for `internal/store` if a store file changed; `cd gateway/frontend && npm run format:check && npm run lint && npm run build && npx vitest run`; the local Sonar gate (`make sonar-gate`, judged by new-code findings).
- [ ] **Step 4: Commit** `docs: record the binary tool data decision`.
