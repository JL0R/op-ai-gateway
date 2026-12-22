# File areas: encrypted shared files for portal chats, projects and agents (#509 and extensions)

Status: draft for approval. Part of #504; covers #509 and extends it.

## 1. Intent

Portal chats, projects and workload agents get files that live on a **storage server, encrypted**. The same
data is used in three ways:

- **A portal chat works with files on its own, without an agent.** It reads, searches, creates, edits, moves
  and deletes files and folders through new chat tools. A file view next to the chat lets the user do the
  same by hand.
- **Agents work live on the same files.** An agent started from a chat gets a local working copy of the
  files that chat can see. Changes flow both ways: live when the storage server is close (same LAN or a
  direct mesh path), otherwise at intervals or at start and end.
- **Workload containers get persistent volumes (#509).** A container that needs a consistent state, a
  database for example, gets an exclusive volume with one writer, snapshots and restore on another
  workload server.

The gateway stores no file content. It holds the keys, decides who may see what, and streams. Storage
servers hold only ciphertext.

## 2. What the user decided

These points came from the user and are fixed:

- **One data set.** The chat file area and the agents' files are the same data. Agents work live on the
  project files, and a portal chat without any agent can still have and work with files. New chat tools
  are expected.
- **Concurrent writers.** Several writers may write at the same time. The newest change of a file wins,
  and a change that collides with another one is kept beside it as a **conflict copy** (Dropbox and
  Syncthing style). There is also an **exclusive mode** with one writer, for containers that need a
  consistent state.
- **Visibility scopes, for users and for projects alike:**
  - an area for **all chats** of the owner (the user, or the project);
  - an area for **a group of chats** (a chat can be in several groups);
  - an area for **exactly one chat**.
- **Projects.**
  - A project has members. One or more chat sessions belong to a project.
  - A project chat is either **private** to its creator or **shared** with the project.
  - "Shared" means **read along and continue in turn**: one writer at a time, with a history that belongs
    to all members. A live group conversation, where several people write at once, is later work.
  - **Each turn runs as the member who writes it**: their model access, budget and MCP approvals, and
    their own `/me` areas, visible in their turns only. A shared **agent** chat is prompted only by its
    creator; the agent runs on that person's identity and secrets, and the other members read along.
- **Chats are not shared** outside projects.
- **Admins see no content.** They see neither chats nor files that were not explicitly shared with them.
  This includes payload captures: portal chats and file tools are never captured; admins see only
  metadata (time, model, tokens, errors). Captures of API-key traffic stay as today.
- **Approach A** (below). It is delivered in five phases, in the order given in §9.
- **Later work, not in this design:**
  - group conversations;
  - **sub-chats**: a chat creates sub-chats and talks to them, and sub-chats can also be workload agents.

  The model must not block either.

## 3. Goals, non-goals, anti-goals

**Goals**

- one encrypted, deduplicated, versioned store per area on a storage server;
- chat file tools and a file view;
- user, group and chat areas; projects with members and roles; shared project chats (read along);
- agent working copies synced live, at intervals, or at start and end;
- conflict copies;
- exclusive volumes for any workload container, with a lease, snapshots and restore on another server
  (#509).

**Non-goals (now)**

- live group conversations;
- sub-chats;
- end-to-end encryption with user-held secrets: chat tools and agents need plaintext;
- dedup across areas, which different keys rule out;
- full POSIX semantics: hard links, ACLs, xattrs and device files are not kept;
- mounting areas on users' desktops (WebDAV for people). The gateway could add that later on top of the
  same store;
- areas far beyond the expected size (see §4).

**Anti-goals.** Any of these makes the work a failure, even if it technically runs:

- the gateway writes file content to its disk or database;
- a storage server can read file content or file names (the anti-goal on the gateway covers the file
  store: what a chat turn showed the model, such as a tool result or an attached file, stays in the sealed
  chat transcript as today);
- an admin reads a chat or a file that was not shared with them, including through a payload capture;
- agents run builds over a network file system;
- a writer's change is silently lost.

## 4. Constraints and assumptions

- **Expected size:** up to a few GB and tens of thousands of files per area. The content is code, documents
  and data sets.
- **Existing parts to build on:**
  - the storage server's own TLS HTTP listener (storage-servers §9);
  - gateway-brokered secrets in per-agent documents;
  - NetBird policy families for direct paths;
  - the effective LAN address;
  - the in-process MCP gateway with built-in kinds;
  - the capture cipher with `key_version`;
  - the workload router and ADR-161 (the ServerAgent builds the whole container config itself).
- **No new third-party services.** Go libraries are fine, for example a content-defined chunker such as
  restic's `chunker` (BSD-2) and `quic-go` if needed.
- **Module switch.** Files sit behind a new module switch, `files_enabled` (default off), which requires
  `storage_enabled`. Agent sync and volumes also require `workload_enabled`.
- **ServerAgent features** follow the usual `{Name, Since}` pattern: `area_store` on storage servers,
  `area_sync` and `workload_volumes` on workload servers.

## 5. Approaches considered

- **A — own encrypted chunk store plus a change journal and a sync protocol (chosen).**
  - Each area is a content-addressed store of encrypted chunks plus an append-only, encrypted change journal
    on the storage server.
  - The gateway reads and writes through the journal for chat tools.
  - Workload ServerAgents keep a working copy that subscribes to the journal.
  - Conflict copies, exclusive leases and snapshots all follow from the journal.
  - One model serves chat, agents and volumes. It is the largest build.
- **B — Syncthing for agents.** Syncthing has live LAN sync, conflict copies and untrusted (encrypted)
  devices. But the gateway cannot read single files from Syncthing's encrypted folders, so the chat would
  need a second access path to the same data. Rejected: two systems for one data set.
- **C — network drive (S3 or WebDAV plus an rclone crypt mount).** Quickest to build, but there is no live
  multi-writer sync, no conflict copies, and builds over a mount are slow. Rejected.

## 6. Design

### 6.1 Model (gateway database)

**Projects (new).** The existing `projects` table is a usage-attribution grouping that admins manage. My
call: the new concept gets its own tables, and both are left alone.

- **Tables:** `file_projects` (id, name, owner) and `file_project_members` (project, user, role
  `owner|writer|reader`).
  - Any user may create a project. The owner invites other portal users. The UI label is "Project".
  - Linking a file project to a usage project for attribution is possible later.
- **Chats:** `chats` gains `project_id` (nullable) and `shared` (bool, only with a project).
  - A shared project chat is visible to every member.
  - Writers may continue it.
  - Readers may only read it.
  - One turn runs at a time, through a per-chat turn lock in the gateway.
  - A turn runs as the member who writes it: vendor access, budget, usage attribution and MCP approvals
    are theirs, and of the user areas only that member's `/me` areas are mounted for the turn. Other
    members' `/me` areas are never visible in a shared chat.
  - A shared agent chat (one backed by a workload agent session) accepts prompts only from its creator.
    The agent session, its run token and its broker secrets belong to the creator; other members read
    along. Writers can fork it into an agent chat of their own (later work, not phase 3).
  - The transcript stays sealed with the capture key, as today.
  - Membership decides access. An admin has none unless they are a member.
- **Groups:** `chat_groups` (id, owner user or project, name) and `chat_group_members` (group, chat). A chat
  may be in several groups. A project group may hold only chats of that project. A user group may hold only
  chats of that user.
- **Areas:** `file_areas` with these columns:
  - `id`, `name`;
  - `owner_kind` `user|project` and `owner_id`;
  - `scope` `all|group|chat` and `scope_ref` (the group id or chat id);
  - `storage_server_id`;
  - `mode` `shared|exclusive`;
  - `quota_bytes`;
  - `dek_sealed`: the area's data key, sealed with the capture cipher;
  - `key_version`;
  - timestamps.

  An exclusive area can also be a workload volume (§6.6); its owner is then a workload template or
  container, under `owner_kind` `workload`.
- **What a chat sees:**
  - every area owned by its owner (the user, or the project) with scope `all`;
  - areas of every group it belongs to;
  - its own chat area.

  A project chat also sees its user's own `all` areas, so personal files can be brought into the project.
  Write access follows the project role. A user's own areas are always writable by that user.
  - A future sub-chat inherits its parent's view.
- **Paths in tools and in the UI:** areas form a root, such as `/me`, `/me/groups/<group>`, `/chat`,
  `/project/<name>`, `/project/<name>/groups/<group>` and `/project/<name>/chat`. The tools resolve those
  roots to area ids, so the model never sees area ids.

### 6.2 Keys and encryption

- **Data key.** Each area has a random 256-bit data key (DEK). It is stored only sealed with the capture
  cipher (KEK). The gateway unseals it on use. If the capture key is lost, all areas are lost, as with the
  vault; the docs must say that plainly.
- **Derived keys.** HKDF-SHA256 derives three subkeys from the DEK:
  - a **content key**, for AES-256-GCM over chunks and journal records;
  - an **id key**, for HMAC-SHA256 chunk ids and file ids;
  - a **name key**, which is used inside journal records only.
- **Chunks.** A chunk's id is `HMAC(id key, plaintext)`. This gives dedup within an area without letting the
  storage server confirm guesses about content. Chunk bytes are sealed with a random nonce.
- **What the storage server sees.** It sees opaque chunk ids, chunk sizes, the journal sequence, per-entry
  file ids (HMAC of the path), version ids and timing. It never sees names, paths or content. This metadata
  leak is documented.
- **Key delivery to workload ServerAgents.** The DEK reaches an agent only while one of its instances or
  volumes needs that area. It travels in the agent's sealed per-agent document or on the control
  WebSocket, the same way other brokered secrets travel today. The agent keeps it in memory only and gets
  it again after a restart.
- **Storage ServerAgents never get a DEK.**

### 6.3 Area store on the storage server (`area_store`)

There is one directory per area under a new storage setting `storage_areas_dir`. It holds:

- **`chunks/`**: encrypted chunk objects, addressed by id. The builder may group small chunks into pack
  files; at tens of thousands of small files, plain objects are acceptable at first.
- **`journal/`**: an append-only log of encrypted records. The storage server assigns each record a gapless
  sequence number. One append may carry several entries atomically; a rename, for example, is a delete plus
  a put.
- **`checkpoints/`**: encrypted full-tree states, each "the area as of seq N", written by a key holder.
- **`lease`**: the exclusive-mode lease (§6.6).

**Entries.** Each journal entry carries plaintext metadata for the storage server: `file_id`,
`new_version_id`, `base_version_id`, and the kind `put|delete`. It also carries an encrypted payload:
path, type (file, dir or symlink), size, mode (executable bit), mtime, symlink target and the ordered list
of chunk ids.

**Compare-and-swap writes.** The storage server keeps, per `file_id`, the current head version. It accepts
an entry only when `base_version_id` equals that head, or when the file is new. Otherwise it rejects the
entry as a conflict. Accepted appends are fsynced before the answer.

**Conflict copies.** The writer whose entry was rejected writes its content as a new file beside the
original. The name is `<name> (conflict <user or agent> <UTC time>).<ext>`. The writer then tells its user:
the tool result for the chat, a notice for an agent. Nothing is lost.

**Listener routes.** These are new routes on the existing storage listener:

- chunk `HEAD`, `GET` and `PUT`, with batch variants;
- journal append, read from a sequence number, and **subscribe**: a long-lived stream that pushes new
  records;
- checkpoint `GET` and `PUT`;
- lease operations;
- usage.

The TLS and plaintext rules of the listener stay as they are. The storage server enforces the quota on
stored bytes.

**Authorization.** Area access is authorized with bearer secrets the gateway brokers, per area and per
principal (the gateway itself, or a workload agent). Every secret is read+write or read-only, matching the
role.

**Compaction and garbage collection.** Only key holders can tell which chunks a tree still uses, so the
gateway runs this as a job:

1. it streams the journal;
2. it writes a checkpoint;
3. it computes the chunk set that the retained snapshots still use;
4. it tells the storage server which journal ranges and chunks to delete.

The gateway holds all of this in memory only, as a streamed set. The builder decides the cadence;
default: daily, and after every 10,000 entries.

### 6.4 Gateway: chat tools and the file view

**Area client.** A gateway-side area client reads trees, reads files and ranges, writes files, and handles
conflict copies.

- **Cache.** For speed it keeps a bounded **in-memory** cache of tree states and hot chunks, invalidated by
  journal subscription. It writes nothing to disk; this is the "the gateway has no storage" rule.
- **Uploads and downloads** stream through the gateway. It chunks, encrypts and forwards on the fly, the way
  storage uploads already work.

**Built-in MCP kind `builtin_files`.** The tools work on paths under the chat's visible roots (§6.1):

- `list` (with depth);
- `stat`;
- `read` (text, with line or byte ranges; binary files return metadata and a download reference);
- `search` (by name glob, and by content grep within a size cap);
- `write` (create or overwrite; it takes the expected version, so a stale model write becomes a conflict
  copy, not a silent overwrite);
- `edit` (exact string replacement, like the editor tools agents already know);
- `mkdir`;
- `move`;
- `delete`.

Tool approval follows the existing per-server, per-chat approval (ADR-172). My call for the default: read
tools run without asking, and write tools ask until the user allows them for the chat. External `/mcp`
clients see the user's `all` and group areas and their projects. They have no chat area.

**File view in the portal chat.** A panel beside the chat offers:

- a tree per root;
- upload, including drag and drop, and download;
- preview of text and images;
- a text editor with save, conflict-aware like the tools;
- new folder, rename, move and delete;
- "attach to message", which references a file in the prompt.

Projects get a project page with members, roles, groups, areas, and shared chats with a read-along view.

### 6.5 Agents: working copies with live sync (`area_sync`)

**Setup.** When an agent session starts, the gateway puts into the instance spec the areas the starting
chat sees: each one's root path, its access mode (read-only for a reader role) and its DEK reference.

- The workload ServerAgent's **sync engine** materializes each area as a local plaintext working copy.
- The working copy lives under the agent's own data directory.
- It is bind-mounted into the container at `/workspace/<root>`. The agent's cwd becomes `/workspace`.

**Mount policy.** ADR-161 stays intact. The policy allows exactly one kind of mount: a directory that the
ServerAgent itself created for an area or volume. It still refuses arbitrary host paths, and
`policy_test.go` is updated to that rule.

**Sync engine.**

- **Local changes:** detected with filesystem notifications (inotify or fsevents) plus a periodic rescan as a
  safety net, debounced (default 200 ms).
- **Push:** a changed file is chunked, only missing chunks are uploaded, and then a CAS journal entry is
  appended.
- **Remote changes:** arrive through the journal subscription and are applied atomically (write a temp
  file, then rename) unless the local file changed since its base version. In that case the local edit
  becomes the conflict copy, so the incoming version takes the original name.
- **Ignore rules:** an optional `.opignore` file per area, gitignore syntax, keeps build outputs and caches
  local. The builder picks a short default list (for example `node_modules/`, `.venv/`, `target/`,
  `dist/`).

**Sync modes (per agent template):**

- `live`: subscribe and push continuously;
- `interval`: push and pull every N seconds;
- `start_end`: pull at start, push at end.

- **Default `auto`:** `live` when there is a direct path to the storage server, otherwise `interval` 30 s.
- **Direct path:** the existing `copyNetworkPath` order, mesh then LAN (with TLS). It must also have a
  measured RTT of at most 10 ms; the agent measures it on connect and re-measures periodically.
- **No direct path:** sync is relayed through the gateway as a stream, and nothing is stored there.

**Gateway visibility.** The gateway shows the sync state per session: mode, path, lag and conflicts. A
session end triggers a final push before the instance is removed.

**Repositories (my call).** The git clone moves into an area, and concurrent sessions never share a working
tree:

- the repository lives in the owner's `all` area (the project's, or the user's for a chat without a project),
  at `/repos/<name>`; the first session clones it once through the git broker;
- every agent session gets its **own branch and its own `git worktree`** (`/repos/<name>/.worktrees/<session>`),
  so the index and HEAD are per session; ref files differ per branch, and objects are content-addressed, so
  live sync of `.git` sees no colliding writes;
- the sync engine sets `gc.auto=0` (and no `pack-refs`) in synced repositories, because a repack or a
  `packed-refs` rewrite is the one whole-file write two sessions could collide on; the gateway's maintenance
  job may run `git gc` while no session holds the repository;
- if a conflict copy still appears inside `.git`, the sync engine drops it and reports it instead of
  leaving it in the repository;
- `OP_GIT_URL` keeps working for templates without areas.

**Lifetime of the working copy.** It is deleted after the session ends, plus a grace period (default 1 h,
configurable), so a quick restart of the same chat's agent re-syncs only the differences. The docs note
that a working copy is plaintext on the workload server's disk while it exists.

**Survival (my call).** Sessions now outlive a ServerAgent restart and a spec change. The working files are
in the areas, and the **agent's own state directory** (its home, for example `CODEX_HOME`, where the agent
keeps the thread that `session/load` reads) is persisted in a hidden, exclusive **state area** owned by the
chat session, not visible in the file view or to other members. A recovery mounts it again, so `session/load`
finds its thread exactly as after a gateway restart today. The "accepted until #509" notes in agent-workloads, ADR-178 and the risks file change
accordingly.

### 6.6 Exclusive mode and persistent volumes (#509)

**Lease.** An exclusive area allows one writer at a time.

- A writer acquires a lease and gets back a **fencing epoch** that increases monotonically.
- Every append carries the epoch, and the storage server rejects stale epochs.
- The holder renews the lease (default every 10 s, TTL 30 s).

**Dead runs.** A lapsed lease ends the run. The gateway can also break a lease when the holder's
ServerAgent reports the container gone, or after an admin action. A broken lease's late writes are
rejected by the fencing epoch.

**Volumes.** A workload container spec may declare volumes as `{name, mount_path}`, backed by exclusive
areas of `owner_kind` `workload`. My call: a volume belongs to an **instance**, keyed like the instance
(definition plus instance key), so a `per_user` MCP container gets one volume per user and a single-instance
definition gets one volume; one lease per volume then never blocks a sibling instance. The ServerAgent:

- acquires the lease;
- restores the working copy from the latest checkpoint plus the journal;
- mounts it;
- syncs it by the container's sync mode (default `interval` 60 s);
- does a final push on stop.

**Consistency (my call).** Reading a file while the container writes it gives a torn copy, so an interval
snapshot of an exclusive volume briefly **pauses the container** (Docker pause), copies the files changed
since the last snapshot to a local staging directory (reflink where the file system supports it), unpauses,
and only then chunks and uploads from the staging copy. That gives a real crash-consistent state at every
interval; the pause lasts as long as the local copy of the changed files. A stop gives a clean state. An
optional `pre_snapshot` command (for example a database dump) runs before the pause for an
application-consistent state. A volume can opt out of pausing (`pause: false`); its interval states are then
marked "may be torn", and restore prefers the last clean or paused state.

**Snapshots.** A snapshot is a named journal sequence, protected from compaction. The ServerAgent marks one
at every stop and at every interval push.

- **Retention:** keep everything for 24 h, then hourly for 7 days, then daily for 30 days. This is
  configurable per area.
- **Restore:** either "restore this area to snapshot S", which appends entries that reproduce S, so live
  readers follow, or "restore into a new area".

**Moving.** "Restore on another workload server" means scheduling the container elsewhere. The lease
guarantees that the old server cannot write any more.

**Shared areas.** Non-exclusive areas get the same snapshots and retention, so chat users can bring back an
earlier version of a file or folder.

### 6.7 Quotas, placement and admin

**Placement.**

- An admin sets the default storage server for new areas.
- A project owner can choose among the storage servers that the admin allows for files.
- Moving an area to another storage server is an admin job: it copies ciphertext only, then switches over.

**Quotas.**

- An admin sets default quotas per user and per project, and quotas per area.
- Usage counts stored bytes after dedup.
- Over quota, writes are refused with a clear error, and reads keep working.

**What admins see.** Admins see areas only as metadata: owner, size, server and quota. They never see
content or names (§3).

**Payload captures.** Payload captures (the capture switch and the capture override) never record portal
chat traffic or file tool calls: the capture decision in `internal/gateway/capture.go` returns "no
capture" for every request that the portal chat makes on a user's behalf, including the built-in tools'
rounds, whatever the switch says. The usage event (time, model, tokens, status, error) is still written.
Captures of API-key traffic are unchanged. This lands in phase 1, before any file content can reach a
model; the admin capture page says that portal chats are never captured.

**Deleting.**

- Deleting a project, chat or user deletes its areas: first a soft-delete window (default 7 days), then
  garbage collection.
- A chat area goes with its chat.

**Members leaving (my call).**

- A shared project chat belongs to the project, not to its creator: deleting the creator keeps the chat and
  its areas (the creator is shown as "former member"). A private project chat goes with its user.
- When the project owner is deleted or leaves, ownership passes to the longest-standing writer; a project
  with no writer left is soft-deleted.
- Removing a member revokes their broker secrets at once and ends their running agent sessions in the
  project; their working copies are deleted. Data keys are not rotated: the member could read the plaintext
  anyway, and without a broker secret they can no longer reach the store.

## 7. Behaviour a user will notice (edge cases)

- **Two writers on one file:** one keeps the name, the other becomes a conflict copy, and the losing writer
  is told.
- **Chat edit while an agent is live:** the agent's working copy gets the change within about a second on
  a LAN.
- **The agent and the storage server lose their path:** the working copy keeps working locally, the agent
  shows "sync paused", and it catches up when the path returns. On reconnect, conflicts become conflict
  copies.
- **A reader role or a read-only area:** tools refuse writes, and the working copy is mounted read-only.
- **The storage server is down:**
  - chat tools return a clear error;
  - agents keep working locally;
  - exclusive volumes can't be acquired, so containers needing them don't start, with a clear reason.
- **Lost capture key:** areas are unreadable. This is documented next to the vault's identical risk.

## 8. Docs and ADRs (with each phase)

- **New cross-cutting doc:** `file-areas.md`.
- **ADRs (next free numbers from ADR-180):**
  - the store and journal design;
  - key derivation and what storage sees;
  - conflict copies;
  - the mount policy amendment to ADR-161;
  - sync modes and path selection;
  - the exclusive lease with fencing;
  - projects separate from usage projects.
- **Updates:** storage-servers, workload-containers, agent-workloads, mcp-gateway, security-auth-rbac,
  data-model, openapi, the risks file and the glossary.

## 9. Phases (one PR each, in this order)

1. **Store, keys and areas.**
   - the storage-side `area_store` (chunks, journal, CAS, subscribe, checkpoints, quota);
   - the key scheme;
   - the gateway area client, compaction and GC;
   - user areas (`all`, group, chat) and chat groups;
   - portal chats and file tools exempt from payload captures (§6.7);
   - admin placement and quotas;
   - the module switch.
2. **Chat file tools and file view.** `builtin_files`, the file panel, upload and download, conflict
   copies in the UI, and snapshot browse and restore of files.
3. **Projects and read-along.** Projects, members and roles; project areas and groups; shared project
   chats with the turn lock; project chats seeing user areas.
4. **Agent working copies with sync.**
   - `area_sync`: the engine, ignore rules, the `live`/`interval`/`start_end`/`auto` modes, path selection
     with RTT, and the gateway relay;
   - the mount policy;
   - the repo moving into the area;
   - sessions surviving a ServerAgent restart.
5. **Exclusive volumes (#509).** Leases with fencing, volumes on any workload container, `pre_snapshot`,
   retention, restore, and moving between servers.

## 10. Left to the builder

- chunker parameters (suggested: average 1 MiB, minimum 256 KiB, maximum 4 MiB) and whether to use pack
  files;
- the wire framing of the subscribe stream (HTTP/2 stream, or WebSocket on the listener), and whether QUIC
  is worth adding for LAN;
- the exact tool schemas and limits (read sizes, grep caps);
- cache sizes;
- the default ignore list;
- UI layout details within §6.4;
- migration numbering, feature `Since` versions, and the ServerAgent version bumps per phase.
