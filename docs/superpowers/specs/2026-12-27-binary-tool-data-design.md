# Binary data between tools — design

Date: 2026-12-27. Status: approved direction (conversation), design for review.

## Intent

Tools in the portal chat can only pass text to each other. A model cannot download a PDF and hand it to a
text extractor, cannot take an image from the file area and give it to `edit_image`, cannot pass an audio
file to speech-to-text, and cannot keep the audio a text-to-speech tool produced. The user wants one
**type-agnostic** way to move any binary data (images, audio, PDF, archives, …) between tools, so that
tools can be chained: "download this", "transcribe that", "turn this text into a PDF / into speech".

Images were only the user's first example; the mechanism must not be tied to a media type.

## Goals

- Any tool result that carries binary data in a portal chat is kept, bound to that chat, and the model gets
  a reference (`blob_…`) with name, media type and size instead of the bytes.
- Every built-in tool that takes a file accepts the same set of source forms: a chat reference, a file-area
  path, or the data itself.
- When a tool is called from outside the portal chat (an API client using the gateway's MCP endpoint), it
  sends and accepts the binary data itself, not a reference.
- With a file area, a result can be saved there directly and an area file can be used as a source.
- The user can download (or play, for audio) every file a tool produced in the chat.

## Non-goals (this project)

- External and container MCP servers getting a chat reference translated into the data on their inputs
  (step 2, later). Their *outputs* in the portal chat are covered: the chat keeps any MCP's binary result.
- Composer attachments of any type (a PDF or audio file the user attaches gets a reference): a later phase.
- A blob store for API callers outside a chat (they pass data inline or use the file area).
- New built-in speech-to-text, text-to-speech or PDF tools.

## Anti-goals (would make it a failure even if it works)

- Binary bytes running through the model's context (base64 in a prompt) in the portal chat.
- A reference readable by another user or from another chat.
- A stored file served so that the browser runs it (HTML, SVG, scripts) in the portal's origin.
- A second, parallel store next to `chat_blobs` for the same purpose.

## Today (facts the design builds on)

- `chat_blobs` (`internal/portal/service_chats_blobs.go`, table in `migrate.go`): sealed per-chat blobs
  `blob_…`, cascade-deleted with the chat, read through `ChatBlobBytes(owner, id)`, served by
  `GET /api/portal/chat-blobs/{id}` with nosniff, `default-src 'none'` CSP and `Content-Disposition: inline`.
  A media-type allow-list (`chatBlobMediaTypes`: png/jpeg/webp/gif and five audio types) limits what can be
  stored; cap `DefaultMaxChatBlobBytes` = 20 MiB. Data URLs in the transcript are extracted into blobs at the
  tool-round checkpoint (`extractChatBlobs`, `CheckpointToolAssistant`).
- The chat tool loop turns MCP result content into message parts (`storedToolResult`,
  `internal/gateway/chat_runs_tools.go`): `image` becomes an `image_url` data URL; a binary `resource` becomes
  "[binary resource omitted]"; `audio` becomes "[audio omitted]". Vision models see tool images through a
  synthetic user message (`ToolImagesMessage`).
- The MCP layer already carries `image`, `audio` and `resource` (with blob bytes and mime type) content
  (`internal/mcpgw/handler.go`).
- `ChatBlobBytes` authorizes on the blob's own chat (`chatAccess`: every reader of that chat, project members
  of a shared chat included) and refuses types off the allow-list; it does not check the run's chat. Blobs are
  saved only together with the transcript (`commitChatRun`, `service_chats.go`).
- No history path sends an `audio_url` part to a model; tool-message parts know only text and `image_url`
  (`normalizedToolParts`). The audio retention (#281, `chat_audio_retention.go`) prunes `audio_url` parts and
  their blobs. Only images have a "too large" line (`[image omitted: too large]`); the binary-resource
  placeholder is produced in two places (`gateway/chat_runs_tools.go` and `portal/service_chats_tools.go`).
- `img_` ids (`internal/mcpgw/images/ids.go`, table `mcp_images`): per principal, 24 h, only `edit_image` reads
  them. `edit_image` sources: `img_` id, `data:` URL, https URL; file paths refused (`sources.go`).
- `web_fetch` (`internal/mcpgw/websearch/fetch.go`) refuses non-text types (`unsupported_content_type`) after
  reading up to `FetchMaxBytes` (default 5 MiB, max 20 MiB).
- `builtin_files` (`internal/mcpgw/files/`): `read` ≤ 256 KiB text, a binary file answers metadata plus a
  download path; `write` ≤ 1 MiB text. The chat id reaches tools via `mcpgw.ChatIDFrom(ctx)`.

## Approaches considered

1. **File paths only** (the file area as the shared currency). No new store, but nothing works without a
   file area, and nothing reaches API callers. Kept as one source form, not the mechanism.
2. **Base64 through the model.** Generic and trivial, but costs ~1.3 tokens per byte, models corrupt base64,
   and it only works for tiny files. Rejected (anti-goal).
3. **References.** A store hands out ids, tools exchange ids. Chosen, with the user's decisions:
   - the store is **bound to the chat** (lives as long as the chat; the existing `chat_blobs`), not a
     per-user short-lived buffer;
   - tools also speak **binary data itself** when called from outside a chat;
   - file-area paths are a further source and target form.

## Design

### Forms of a file

A tool input that takes a file (call it a *file source*) accepts, as one string argument:

| Form | Example | Where it works |
|---|---|---|
| chat reference | `blob_3f…` | in a portal chat, same chat and same user only |
| file-area path | `/me/docs/a.pdf` | wherever the caller has a file area and read access |
| data URL | `data:application/pdf;base64,…` | everywhere (the inline form for API callers) |
| legacy image id | `img_…` | `edit_image` only, as today |
| https URL | `https://…` | only where the tool accepts it today (`edit_image`) |

A tool output that produces a file returns it as MCP content: `image` for images, `audio` for audio, and an
embedded `resource` (blob bytes, `mimeType`, and the file name in its URI) for anything else. Tools that
produce files also take an optional `save_to` area path: the file is written there as well and the result
names the path.

### The portal chat keeps every binary tool result

In `storedToolResult`, an `image`, `audio` or binary `resource` block of *any* MCP server (built-in or
external) becomes a stored chat blob of the run's chat, and the model's tool message gets one text line per
file instead of the bytes, e.g. `[file blob_3f… "report.pdf" application/pdf 1.2 MB]`. Images additionally go
to vision models as today. Every other type, audio included, becomes a new *file* part: it is never sent to a
model, is not an `audio_url` part, and so is not touched by the audio retention; it lives as long as the chat.

- The blob must be readable by the next tool round of the same run (the model may chain immediately). It is
  staged with the run (held by the run, resolvable by its later tool rounds) and saved with the transcript in
  the run's commit, as blobs are today; a cancelled or failed run drops what it staged, so no unreferenced
  rows remain. The staged bytes of one run are bounded (builder's call, in line with the blob cap).
  *(Builder's call, recorded: run-local staging instead of saving at intake.)*
- `chatBlobMediaTypes` no longer limits what a tool result may store: any media type is accepted for the new
  file part. The image and audio part families keep their allow-lists. A type outside them is served as
  `Content-Disposition: attachment` (with the file name); the existing nosniff and CSP stay for all.
- A result over the cap gets a "too large" line like images have today (`[file omitted: too large]`), for
  every type. Both places that produce the binary-resource placeholder change.

### Agent sessions in a chat get references too

An agent session (Codex, Claude Code over ACP) runs inside a portal chat but calls `/mcp` with its run token
and no chat id (`mcpgw.WithChatID` is set only by the portal tool loop, `chat_runs_tools.go`). *Decided by the
user:* such a call is mapped from its run token through the agent session to that session's chat, and is then
treated as inside that chat: binary results become chat blobs of that chat and the agent gets references;
references of that chat resolve for it. Only a caller with no chat behind it (an API client) gets and sends the
data itself. The mapping must not widen access: the run acts as the session's user, and the chat must be one
that user may read.

### One shared source resolver

A small package used by every built-in tool turns a file-source string into `(bytes, media type, name)` with a
size limit:

- `blob_…` through the chat id in the context: the blob must belong to *that* chat (a check on top of
  `ChatBlobBytes`, which alone would resolve a blob of any chat the caller can read) and is readable by
  whoever may read that chat (in a shared project chat every member, as the download in the portal already
  is). The type gate of `ChatBlobBytes` widens for file parts. Outside a chat a reference is refused with a
  clear message ("a chat reference only works inside its chat"). *(Builder's call, recorded: "same chat"
  means the chat's readers, no producer column.)*
- an area path through the file service as the calling user (rights and modules as for the file tools; no
  area → `files.module_disabled` / `files.no_storage_server` as today).
- a `data:` URL of any media type.

`edit_image` keeps its own `img_` and https handling on top and still checks that the source is an image.

### Writing into the file area from other tools

*Decided by the user:* `save_to` (and `files write` with `source`) follows the files server's rules by default:
the caller needs a grant on a `builtin_files` server, and the write goes through the same approval as
`files write` (approval `required` by default), so a `web_fetch` or `edit_image` call with `save_to` shows the
approval card. An admin can switch this to "area rights suffice": then a tool with `save_to` writes as long as
the user may write to the target area, without the files grant or approval. Overwriting stays refused either
way. *(Builder's call, recorded: the switch is one admin setting in the MCP settings, default "files rules";
the docs name what the other setting exposes.)*

### Built-in tools in this project

- **web_fetch:** text types keep today's behaviour. Any other type is returned as a file (in the chat: a
  reference) instead of `unsupported_content_type`, within `FetchMaxBytes`. Optional `save_to`.
- **generate_image / edit_image:** `image` and `mask` accept every file-source form (plus `img_` and https);
  optional `save_to`. `img_` ids stay as they are.
- **files:** `read` of a binary file returns the file as content (in the chat: a reference) up to the chat
  blob cap, instead of only the download path; `write` takes either `content` (text, as today) or `source`
  (a file source), so a reference or a data URL can be saved into the area.

### Portal

Tool-result files render in the chat as a chip with name, type, size and a download link (images and audio
keep their inline display). Nothing else in the composer changes in this project.

## Phases

1. **Chat keeps any binary tool result** (including agent sessions mapped to their chat): generic blob type in `chat_blobs` and its serving rule, the
   conversion in the tool loop, the text line for the model, the download chip in the portal.
2. **Shared source resolver and the built-in tools:** resolver package, `edit_image` sources and `save_to`,
   files `read`/`write` for binary data, `web_fetch` for binary data and `save_to`.
3. *(later, separate)* External and container MCP inputs: translate a chat reference into the data before
   the call, based on a marker in the tool's input schema.
4. *(later, separate)* Composer attachments of any type become references.

## Constraints

- Size: the chat blob cap (20 MiB, `DefaultMaxChatBlobBytes`) bounds a stored file and an inline source;
  `web_fetch` stays within `FetchMaxBytes`; `edit_image` within its edit budget
  (`OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES`, default 32 MiB).
- Security: references resolve only within their chat, for its readers; area paths use the user's own rights;
  `web_fetch`'s address guard is unchanged; nothing stored is served inline unless it is an allow-listed
  image or audio type.
- Docs: `docs/architecture/cross-cutting/mcp-gateway.md` (tool contracts), `file-areas.md` (files tools),
  the chat/persistence docs for `chat_blobs`, API reference for the serving endpoint.

## Left to the builder

- Argument names beyond `save_to` and `source`, the exact text line format, error codes, package layout.
- Whether the blob table needs a name column or the name lives in the sealed payload.
- `save_to` on an existing path: refused (`files.exists`), as `files write` never overwrites without the
  version the model last saw. *(Builder's call, recorded.)*
- How the stored blob is linked into the transcript so the checkpoint does not store it twice.
