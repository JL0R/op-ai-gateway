# File Areas: Encrypted Files on Storage Servers

A **file area** is an encrypted, deduplicated, versioned file store that lives on a storage server. The
gateway owns the keys and decides who may use an area; the storage server holds only ciphertext and
cannot read a name or a byte of content. This chapter describes the storage-side store and its routes, the key
scheme, the gateway's area client with conflict copies, compaction and garbage collection, the module switch,
placement and quotas, deletion, and the rule that portal chats are never captured; and what is built on that
foundation: the chat file tools and the file panel, file projects with members and shared chats, working
copies that agents sync live, the exclusive leases and snapshot marks that make an area single-writer, the
agent state area, persistent volumes for workload containers, and the admin restore of a volume.

Decision records:
[ADR-180](../09-architecture-decisions.md#adr-180--file-areas-are-an-encrypted-chunk-store-with-a-compare-and-swap-journal-on-storage-servers)
(the chunk store and journal),
[ADR-181](../09-architecture-decisions.md#adr-181--per-area-data-keys-derived-with-hkdf-storage-sees-ids-sizes-and-timing-only)
(keys and what storage sees),
[ADR-182](../09-architecture-decisions.md#adr-182--concurrent-writes-become-conflict-copies)
(conflict copies),
[ADR-183](../09-architecture-decisions.md#adr-183--portal-chats-are-never-captured)
(portal chats are never captured),
[ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)
(the mount policy: one bind mount of a directory the ServerAgent created),
[ADR-187](../09-architecture-decisions.md#adr-187--agent-working-copies-sync-in-four-modes-and-auto-picks-the-path-by-round-trip-time)
(sync modes and path selection),
[ADR-188](../09-architecture-decisions.md#adr-188--an-exclusive-area-has-one-writer-a-lease-with-a-fencing-epoch-and-snapshot-marks)
(exclusive leases with fencing epochs and snapshot marks),
[ADR-189](../09-architecture-decisions.md#adr-189--file-projects-are-separate-from-usage-projects)
(file projects) and
[ADR-190](../09-architecture-decisions.md#adr-190--agent-sessions-survive-a-serveragent-restart-through-a-state-area-and-session-load)
(agent sessions surviving a ServerAgent restart).

**How the chapter is laid out.** Sections 1 to 11 are the foundation (what phase 1 built and what still
holds for everything above it); sections 12 to 19 describe the layers on top; section 20 lists operator
notes and the limits that remain.

| Layer | Sections |
|---|---|
| Foundation: store, keys, wire protocol, conflict copies, compaction, placement, module switch, deletion, captures | [§1](#1-intent) to [§11](#11-captures) |
| Chat file tools, roots and the file panel | [§12](#12-roots-and-the-chat-file-tools), [§13](#13-the-file-panel) |
| File projects, shared chats and read-along | [§14](#14-file-projects) |
| Leases, fencing epochs and snapshot marks | [§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks) |
| Agent working copies, the relay, the repository and the state area | [§16](#16-agent-working-copies), [§17](#17-the-agent-state-area-and-surviving-a-serveragent-restart) |
| Workload volumes, restore, lease break and moving | [§18](#18-workload-volumes), [§19](#19-restore-lease-break-and-moving-a-container) |
| Operator notes and known limits | [§20](#20-operator-notes-and-known-limits) |

## 1. Intent

Portal chats, projects and workload agents get files that live on a storage server, encrypted:

- a portal chat works with files on its own, without an agent;
- agents work live on the same files;
- workload containers get persistent volumes (#509, [§18](#18-workload-volumes)).

Whatever is added, three promises must keep holding, and they shaped every choice below:

- **The gateway stores no file content.** It chunks, encrypts and streams; it keeps keys and rows, and a
  bounded in-memory cache. It writes nothing of a file to its own disk or database.
- **A storage server cannot read content or file names.** It sees opaque ids, sizes and timing
  ([§3](#3-keys-and-what-storage-sees)).
- **A writer's change is never silently lost.** A write that loses a race is kept next to the file as a
  conflict copy ([§6](#6-compare-and-swap-and-conflict-copies)).

**Approaches considered.**

- **A, chosen: an own encrypted chunk store plus a compare-and-swap change journal on the storage server.**
  One model for chat tools, later agent sync and later volumes, with conflict copies and snapshots following
  from the journal. It is the largest build.
- **B, Syncthing for agents.** Live LAN sync, conflict copies and untrusted devices come for free, but the
  gateway cannot read single files out of Syncthing's encrypted folders, so a chat would need a second access
  path to the same data. Rejected: two systems for one data set.
- **C, a network drive (S3 or WebDAV with an rclone crypt mount).** Quickest to build, but there is no live
  multi-writer sync and no conflict copies, and builds over a mount are slow. Rejected.

## 2. The model: areas, scopes, roots and chat groups

An **area** is one store with one data key, one quota and one home storage server. It has an **owner**
(`owner_kind` and `owner_id`, no foreign key), a **scope** inside that owner and a **mode**:

| Owner kind | `owner_id` | Scopes | Mode | Who reaches it |
|---|---|---|---|---|
| `user` | the user's id | `all`, `group`, `chat` | shared | the user, through chats, the panel and agent sessions ([§12](#12-roots-and-the-chat-file-tools)) |
| `project` | the file project's id | `all`, `group`, `chat` | shared | the project's members by role ([§14](#14-file-projects)) |
| `session` | an agent session's id | `state` | exclusive | the session's own run, never a user ([§17](#17-the-agent-state-area-and-surviving-a-serveragent-restart)) |
| `workload` | `<container id>` or `<container id>/<user id>` | `volume` (the scope reference is the volume's name) | exclusive | the container's ServerAgent, and an admin for restore ([§18](#18-workload-volumes)) |

| Scope | `scope_ref` | Meaning | Root in a chat's file tree |
|---|---|---|---|
| `all` | empty | the whole files of the owner (a user's own files, or a project's), visible to all its chats | `/me`, `/project/<name>` |
| `group` | a chat group id (`cgr_…`) | the files of one chat group | `/me/groups/<name>`, `/project/<name>/groups/<name>` |
| `chat` | a chat id | the scratch area of exactly one chat | `/chat`, `/project/<name>/chat` |
| `state` | empty | the hidden state of an agent session | none (never listed) |
| `volume` | the volume's name | one persistent volume of a workload container | none |

The mode is `shared` (the default: any number of writers, conflict copies resolve races) or `exclusive` (one
writer at a time, fenced by a lease, [§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)); an
exclusive area's grant in the storage document carries `exclusive: true`.

There is at most one **live** area per owner, scope and reference (a partial unique index on the rows that are
not soft-deleted). An area id is `far_` plus 32 lowercase hex characters. `file_areas` and
`file_area_secrets` hold the bookkeeping and the sealed key material, `chat_groups` and `chat_group_members`
the groups, `file_projects`, `file_project_members` and `file_project_invites` the projects
([Data Model](../reference/data-model.md#file-areas)). The rows carry a generic name ("User files", "Group
files", "Chat files", "Agent state", "Workload volume"), never a chat title or a group name.

**Roots.** The portal computes the roots a caller sees for a call (`Service.FileRoots`, [§12](#12-roots-and-the-chat-file-tools)).
A group name becomes a path segment with `/` and control characters replaced by `_` (a name of only dots
becomes underscores), and two groups or projects that would collide get a ` (2)`, ` (3)` suffix in name order.
A model never sees an area id.

**Chat groups** are a user's own named sets of chats that share one group area. A chat can be in several
groups; a group may hold only chats of its owner. The name is trimmed, 1 to 80 characters without control
characters, unique per user. Group endpoints answer a group of another user exactly like an unknown id
(`404 chat_groups.not_found`), and a chat that is not the caller's like an unknown one
(`404 chat_groups.chat_not_found`), so nothing leaks about other users' ids. Deleting a group deletes the
group first and soft-deletes its area after it; a failure between the two leaves an orphan that the sweep
catches ([§10](#10-deletion-and-purge)). A **project group** (`owner_kind` `project`) is created by a writer or
the owner of the project (`POST /api/portal/chat-groups` with `project_id`, listed with `?project_id=`); it
holds chats of the project that the caller may see, and its area is **project-wide**: every member reaches it
by role, whatever chats the group holds ([§14](#14-file-projects)). A reader's create, rename, membership change
or delete of a project group is `403 portal.principal_forbidden`. A chat removed from a group keeps, in an agent
session already running for it, the key and the working copy of that group area until the session ends: the keys
are minted at the session start and revoked at its end, and the chat's next session no longer gets the group root.

**Project chats** belong to a file project; their access rules, turn lock and read-along are in
[§14](#14-file-projects).

**Readiness.** Every chat-group operation, and every area creation, needs the same three things: the files
module on, a capture key present, and a non-volatile store (`Service.areasReady`). Without the key or on the
memory driver the answer is `409 files.key_required`: a data key sealed on a volatile store would vanish at
a restart while the storage server kept the ciphertext, so files refuse such a store outright.

## 3. Keys and what storage sees

**Data key (DEK).** Each area has a random 256-bit key. It is stored only as
`capture.SealSecret(cipher, false, hex(dek))` in `file_areas.dek_sealed`, with `key_version =
capture.KeyVersion`, so it is sealed with the capture cipher ([Persistence §8](persistence.md#8-secrets-are-never-written-unencrypted-to-disk)).
**If the capture key is lost, every area is unreadable**, exactly as with the vault: the ciphertext stays on
the storage server, nothing can open it, and the only remedy is the purge window. The key must be backed up
with the same care as the database ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**Derived keys.** `areacrypt.Derive` uses HKDF-SHA256 with the DEK as the secret, the area id as the salt, and
one `info` string per purpose:

| Info | Key | Used for |
|---|---|---|
| `op-area-v1 content` | AES-256-GCM key | chunks, entry payloads, checkpoints |
| `op-area-v1 id` | HMAC-SHA256 key | chunk ids and file ids |
| `op-area-v1 name` | AES-256-GCM key | the path inside an entry payload |
| `op-area-v1 gear` | 2048 bytes | the chunker's gear table (256 big-endian `uint64`) |

**Ids.** `ChunkID = hex(HMAC-SHA256(idKey, "chunk\x00" || plaintext))` and `FileID = hex(HMAC-SHA256(idKey,
"file\x00" || cleanPath))`: 64 lowercase hex characters each. A version id is 32 random lowercase hex
characters. Equal content in one area gets one chunk id, which is the deduplication; the storage server
cannot test a guess about content against an id, because it lacks the id key. Nothing deduplicates across
areas, since the keys differ.

**Seals.** AES-256-GCM, output `nonce(12) || ciphertext || tag(16)` with a random nonce. The additional data
binds a ciphertext to its place:

| Sealed thing | Key | AAD |
|---|---|---|
| chunk | content | `op-area-v1/chunk/<area>/<chunk id>` |
| entry payload | content | `op-area-v1/entry/<area>/<file id>/<version id>` |
| path in the payload | name | `op-area-v1/path/<area>/<file id>` |
| checkpoint | content | `op-area-v1/checkpoint/<area>/<seq in decimal>` |

The path is sealed with the name key *inside* the payload, and on opening it must be a clean path that hashes
back to the entry's file id, so a storage server cannot move an entry to another name. Chunks are not
compressed (no new dependency); checkpoints are gzipped before sealing.

**The chunker.** FastCDC with normalized chunking: minimum 256 KiB, average 1 MiB, maximum 4 MiB, masks
`maskS` (22 one-bits, below the average) and `maskL` (18 one-bits, from the average on), spread as in the
FastCDC paper, with the per-area gear table, so boundaries do not leak across areas. An empty file has zero
chunks; a file under 256 KiB is one chunk. The format is part of the contract: a later agent-side copy must
cut at the same boundaries, and `internal/areacrypt/testdata/vectors.json` pins every derivation, id, seal and
boundary of the current behaviour so that copy can be checked against it.

**The area secret.** Access to an area on the storage server is by a bearer secret. The gateway generates one
secret per area (32 random bytes, 64 lowercase hex), principal `gateway`, access `admin`, stores it sealed in
`file_area_secrets.secret_sealed` and hands the storage server only its SHA-256. The ServerAgent never
receives a DEK or a secret.

**What the storage server sees.**

| It sees | It does not see |
|---|---|
| the area id, the secret hashes and their access level, the quota | which user, chat or group an area belongs to |
| opaque chunk ids, sealed chunk sizes, the number of chunks, chunk mtimes | chunk content or any file name or path |
| per entry: the file id (HMAC of the path), the new and base version ids, `put` or `delete`, the sealed payload size | the path, the file size, the chunk list, the writer, the mtime (all inside the payload) |
| the journal sequence and each record's server time | what changed: a rename is a delete and a put with different file ids |
| the sealed checkpoint and its size, usage and journal positions | the tree inside it |

The metadata that remains is a leak and is documented as one ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)):
a storage operator learns how many files an area has, roughly how large they are and how they chunk, when
and how often they change, and which files change together. It never learns what they are called or what they
contain.

## 4. The on-disk store

The storage agent holds the areas under `storage_areas_dir` (`OP_AGENT_STORAGE_AREAS_DIR`, no flag form;
[Configuration](../reference/config-env.md)). Setting it makes the agent declare the `area_store` feature
(`Since` 0.40.0), report a disk of kind `storage_areas`, and count as storage-configured; it must not overlap
a storage, install or mirror directory. `mirror_dir` still needs a binaries or models directory: an areas
directory alone does not serve a mirror. One directory per area (`internal/areastore`):

```
<storage_areas_dir>/<area id>/
  meta.json                         area id, creation time, truncation point
  heads.json                        per-file head versions as of a journal seq
  chunks/<id[0:2]>/<id>             sealed chunks, addressed by id
  journal/<20-digit first seq>.jsonl  gapless record log, one record per line
  checkpoints/<20-digit seq>.ckpt   sealed full-tree states
```

- **Chunks** are written to a dot-temp file, fsynced, stamped with the store's clock and renamed into place.
  Putting a chunk that exists only refreshes its mtime. The mtime is what garbage collection reads
  ([§7](#7-compaction-retention-and-garbage-collection)).
- **The journal** is a gapless sequence of records, seq 1, 2, 3, …, in segment files that rotate at 64 MiB.
  A record is one append and carries one to 1000 entries, which apply atomically (a move is a delete plus a
  put in one record). An append is fsynced before it is acknowledged; one that fails is truncated off again,
  and if even that fails the store refuses appends until it is reopened. `Open` removes stray temp files and
  truncates a torn final line.
- **Compare and swap.** The store keeps, per file id, the head version and whether it is a delete (the heads
  index, snapshotted to `heads.json` every 1000 appends and at every compaction; `Open` replays the records
  after it). An entry is accepted when its `base_version_id` equals the head, or when the base is empty and
  the file has no head or a deleted one. If any entry of an append is refused, nothing is stored and the answer
  lists the conflicts ([§5](#5-the-wire-protocol)).
- **Checkpoints** are sealed full-tree states "the area as of seq N", written by a key holder. The store keeps
  the newest one for reads (`checkpoints/latest`) and removes older ones only when a compaction truncates
  past them. A checkpoint's seq must lie in the retained journal.
- **Quota and disk.** An area's stored bytes are its chunk, journal segment and checkpoint files
  (`meta.json` and `heads.json` are not counted). A new chunk or checkpoint that would pass the quota is
  `507 area.quota_exceeded`; one the volume has no room for (free space less a safety margin) is
  `507 area.no_space`. **Appends are never refused for quota**, so a full area can still record a delete
  and be compacted; an admin key's checkpoint is not bound by the quota for the same reason.
- **Grants.** `Apply` swaps in the area section of the transfer document ([§8](#8-placement-quotas-and-the-admin-view)).
  An area that leaves the document is refused (`401`) and its open store is closed, but **nothing is
  deleted**; re-adding it makes the old data readable again. Only a purge removes data.

The store never decrypts anything. It reads the plaintext metadata it needs for compare and swap (file and
version ids, the kind) and for garbage collection (chunk ids and mtimes).

## 5. The wire protocol

The routes sit on the existing storage listener under `/v1/areas/{area}` (the TLS and plaintext rules of
[Storage Servers §9](storage-servers.md#9-the-storage-listener) are unchanged); `{area}` must be a valid area
id. A key's access is `ro`, `rw` or `admin`, and each includes the one before.

| Method and path | Access | Answer |
|---|---|---|
| `POST /chunks/missing` `{"ids":[…]}` | ro | `{"missing":[…]}`; **refreshes the mtime of every id it finds** |
| `HEAD`, `GET`, `PUT /chunks/{id}` | GET and HEAD ro, PUT rw | the sealed chunk; PUT `204` |
| `POST /chunks/batch-get` `{"ids":[…]}` | ro | framed stream |
| `POST /chunks/batch-put` (framed body) | rw | `{"stored":n}` |
| `GET /chunks?after=&limit=` | admin | `{"chunks":[{"id","size","mtime"}],"next":""}`, at most 1000 per page |
| `POST /chunks/delete` `{"ids":[…],"grace_seconds":N}` | admin | `{"deleted":n,"kept_recent":m}` |
| `POST /journal` `{"entries":[…],"epoch":N}` | rw | `200 {"seq","time"}`, or `409 {"code":"area.conflict","conflicts":[{"file_id","head_version_id","deleted"?}]}`; on an exclusive area the epoch must be the live lease's (`409 area.fenced`), elsewhere it is ignored ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)) |
| `GET /journal?from=&limit=` | ro | `{"records":[…],"head_seq":H,"oldest_seq":O}`; `410 area.journal_truncated` for a `from` before the oldest record |
| `GET /journal/stream?from=` | ro | NDJSON: every record from `from` on, then each new record; `{"heartbeat":true}` every 15 s; a final `{"code":"area.journal_truncated"}` line if compaction passes the reader |
| `PUT /checkpoints/{seq}` | rw | `204`; on an exclusive area a rw key needs `?epoch=` (the admin key, used by compaction, does not) |
| `GET /checkpoints/latest` | ro | the sealed body and the header `X-OP-Area-Checkpoint-Seq`; `404 area.checkpoint_not_found` |
| `POST /compact` `{"truncate_through_seq":N,"drop":[{"seq","file_id","version_id"}],"marks_generation":G,"planned_head":H}` | admin | `204`; `409 area.no_checkpoint` when no checkpoint exists at N, `409 area.drop_head` for an entry that is a file's current head, `409 area.marks_changed` when a mark below H was put, re-put or promoted after generation G ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)) |
| `GET /usage` | ro | stored bytes, chunk count, head seq, oldest seq, checkpoint seq, entries since the checkpoint |
| `DELETE /` | admin | `204`, the purge |
| `POST /lease/acquire` `{"holder","ttl_seconds"}` | rw | `200 {"epoch","expires_at"}`; `409 {"code":"area.leased","holder","expires_in_seconds"}` while another holder's lease is live |
| `POST /lease/renew` `{"epoch"}` | rw | `200 {"expires_at"}`; `409 area.fenced` for an epoch that is not the live lease's |
| `POST /lease/release` `{"epoch"}` | rw | `204` (idempotent: another epoch changes nothing) |
| `POST /lease/break` `{"epoch":N}`? | admin | `200 {"epoch","broken"}`: without a body it breaks unconditionally; with one only while the lease's epoch is still N, else `broken:false` and the current epoch |
| `GET /lease` | ro | `{"holder","epoch","expires_at"}`: holder and expiry are empty while no lease is live; the epoch is the current one either way |
| `POST /snapshots` `{"seq","kind","state","label_sealed","epoch"}` | rw | `204`; marks exist on exclusive areas only (`409 area.not_exclusive`), fenced like an append; a new mark past 10,000 marks thins one auto mark instead ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)), and is `409 area.snapshot_limit` only when every mark is named, the newest restore's or the head mark; `410 area.journal_truncated` for a seq below the newest checkpoint or the truncation |
| `GET /snapshots` | ro | `{"snapshots":[{"seq","time","kind","state","label_sealed","gen"}],"generation"}`, ascending by seq |
| `DELETE /snapshots/{seq}[?kind=&time=]` | admin | `204`; with kind and time only while the mark still has them |

**Framing** of a batch (both directions): repeated `uint32` big-endian `n`, then the 64 ASCII hex chunk id, then
`n - 64` sealed bytes. A body that ends inside a frame is `400`. A batch-get answers `404`/`413` before its
header; a chunk that vanishes mid-answer ends the answer short, which the client sees as a truncated body.

**Limits.** A sealed chunk body at most 4 MiB + 64 bytes; a batch body or answer at most 32 MiB; an append at
most 1000 entries and 16 MiB, one sealed payload at most 1 MiB; a checkpoint at most 256 MiB; an id list (a
missing check, batch-get or delete) at most 1024 ids; a journal page at most 1000 records; the other JSON
bodies at most 256 KiB, and a compact request at most 16 MiB. A request body that stops flowing is cut after 60
s, as on the rest of the listener.

**Authentication.** Every request carries `Authorization: Bearer <area secret>`. The agent compares its
SHA-256 in constant time with every key digest of the area in its document and takes the most privileged
match. The order is: authenticate (`401 area.unauthorized` with `WWW-Authenticate: Bearer`, **identical for an
unknown area and a wrong key**, so ids cannot be probed), then the access level (`403 area.forbidden`), then
the store. A subscribe stream ends when its key or its area leaves the grant.

**Listener error codes.** Every error body is `{"code":…}`:

| Code | Status | Meaning |
|---|---|---|
| `area.unauthorized` | 401 | no, a wrong, or an unknown-area key |
| `area.forbidden` | 403 | the key's access is too low for the route |
| `area.invalid_request` | 400 | a bad body, id or parameter |
| `area.too_large` | 413 | over a limit above |
| `area.timeout` | 408 | a body stopped flowing |
| `area.quota_exceeded`, `area.no_space` | 507 | the area's quota or the volume |
| `area.conflict` | 409 | a compare-and-swap refusal (with the conflicts) |
| `area.no_checkpoint`, `area.drop_head`, `area.marks_changed` | 409 | a refused compaction |
| `area.leased`, `area.fenced` | 409 | another holder's live lease; an epoch that is not the live lease's |
| `area.not_exclusive`, `area.snapshot_limit` | 409 | a snapshot mark on a shared area; a mark past 10,000 that no mark may be thinned for |
| `area.journal_truncated` | 410 | a read, or a snapshot mark, from before the oldest record or the newest checkpoint |
| `area.purged` | 410 | the area was purged and stays refused until it leaves the grant |
| `area.checkpoint_not_found`, `area.chunk_not_found`, `area.not_found` | 404 | the thing, or the route, does not exist |
| `area.method_not_allowed` | 405 | another method would match |
| `area.corrupt`, `area.internal` | 500 | a damaged store, or any other failure (logged without a path) |
| `area.unavailable` | 503 | the store is closed |

**The gateway client** maps them to its own codes ([§6](#6-compare-and-swap-and-conflict-copies)): `403` is
`files.read_only`, `507` is `files.quota_exceeded`, `413` is `files.too_large`, and everything else that
means "cannot serve this area right now" (a `401`, a purged area, a timeout, any `5xx`, an unreadable answer,
a stalled or unreachable server) is `files.storage_unavailable`. A request that makes no progress for 60 s is
cut. The one `401` the client waits out is that of an area it just created: the portal only signals the storage
agent to fetch the transfer document again, so until the agent holds the new grant the listener refuses the area.
After `EnsureArea` created the area of a root that had none (the panel's first upload or mkdir, the file tools'
first write), the gateway's file service calls `AwaitArea`, which loads the area's tree (so a success leaves it
cached) and retries **only the listener's `401`**, with pauses from 50 ms doubling up to 1 s, for up to 5 s
(both fields of the client options, not settings). The 5 s bound when retries stop, not the whole call: the last
attempt still runs, and an attempt may wait for the area's load gate or a slow answer. A load that succeeds after a
refusal also wakes the area's subscription, which was refused the same way, out of its 1 s+ backoff. When the
retries run out the write fails with the load's own `files.storage_unavailable`. Any other failure (a `5xx`, a timeout) is returned at once, and a root that already
has its area never waits. The client dials with the listener's transports and trust model (TLS verified against the system roots
plus the gateway CA bundle for the server's certificate domain, plaintext only over the mesh or loopback), no
proxy and no redirects.

## 6. Compare and swap and conflict copies

`internal/areas` is the gateway's client. It keeps a **live tree** per area in use: the newest checkpoint plus
the journal after it, kept current by a subscription (reconnecting with a 1 s to 30 s backoff, ending a stream
that is silent for 45 s). A tree that cannot follow (the journal was compacted past it, or a record fails to
open) is dropped, and readers wait for a reload from the newest checkpoint instead of seeing a stale or
partial one. The cache is **in memory only**: at most 32 trees (the least recently used goes), idle trees leave
after 10 minutes, and a 64 MiB LRU of opened chunks. It writes nothing to disk.

**Every operation is authorized for its caller.** The client resolves the area on **every call**, for the
caller carried in the call's context (`AreaCaller`: a user, or the system), never once per cached tree. The
portal's resolver (`Service.AreaAccessFor`) answers a user only for a live area they own, or a live area of a
live project they are a member of (writable for a writer or the owner, read-only for a reader; a chat area of a
project only for a chat they may see), and answers anything else, a soft-deleted area included,
`files.not_found`, so the answer does not tell whether the area exists. A call without a caller fails closed
before the portal is asked. Only the files loop (compaction, sweep, purge) runs as the system, which resolves
every area, soft-deleted ones included. A removed member's very next call is therefore `files.not_found`, and
a reader's write is `files.read_only`, without waiting for any cache.

**A tree that cannot be shown to be current is not served.** Each tree remembers when it was last known to be at
the head (a load, a successful refresh, any record or heartbeat of the subscription). A read (`Stat`, `List`,
`Open`, `ReadRange`) of a tree older than 45 s first tries one synchronous refresh from the journal; if that fails
the read is `files.storage_unavailable` rather than a stale answer, and the error text keeps the refresh's cause
(e.g. the storage server's `401`). Refreshes of one area run one at a time (a one-slot gate, like loads) and a
caller queued behind a refresh takes its outcome, failure included, instead of running its own: a burst of reads of
a stale tree sends one journal read and all of them get its result, so a stalled storage server is not asked once
per reader in turn; a reader whose tree a heartbeat made current while it waited reads it instead of taking a
failure. A write's best-effort refresh after an append takes only a refresh that *started after* it queued (one
running already may have read the journal before the append). Each caller is therefore bounded by the refresh in
flight plus one, except when an intervening refresh ends by the cancellation of its own caller's context: that
outcome is not shared. A refresh also detects a storage server whose head is **below** the tree's seq (an area
directory restored from a backup or replaced) and reloads from the newest checkpoint; the subscription runs the
same refresh on every reconnect. The check compares seqs only (see [§20](#20-operator-notes-and-known-limits)).

**Sizes.** A put payload records the size of each chunk (`sizes`). `ReadRange` takes its chunk offsets from them,
so reading the tail of a multi-GiB file costs no per-chunk HEAD; an entry written without sizes (an older writer)
falls back to the HEAD path, and every fetched chunk is checked against its recorded size.

**Modes and owners.** A put payload of a workload volume's file or directory also records its mode (`mode`: the
permission bits with setuid `04000`, setgid `02000` and sticky `01000`) and, where the writing agent may chown,
its numeric owner (`uid`, `gid`); all three are omitted otherwise, so every other entry is unchanged
([ADR-191](../09-architecture-decisions.md#adr-191--area-entries-carry-an-optional-file-mode-and-owner-for-volumes)).
A reader drops bits above `07777` and an owner id outside `0` to `2^32-2`. A present `mode` of `0` is a mode (a
`0000` file comes back `0000`); an absent one means none. Older readers ignore the fields; checkpoints carry
each entry's payload unchanged, so compaction keeps them.

**Paths.** A path is absolute and `/`-separated, valid UTF-8 without control characters, with no `.`, `..` or
empty segment and no trailing `/`; each segment is at most 255 bytes and the whole at most 4096. Names are
case-sensitive and kept byte-exact, nothing is normalized. A violation is `files.invalid_path`. **Composed
paths are validated too, before any journal entry is appended**: a conflict copy's name and every destination
of a move go through the same check, so a name that would grow past the limits is refused instead of written.
A file whose sealed entry payload could exceed 1 MiB (about 13 GiB of content: each chunk costs its id and its size in the payload) is refused
before its first chunk is uploaded: `files.too_large`.

**Writing.** The client chunks, seals and uploads only the chunks the server lacks (a missing check, then
batch-puts of at most 16 MiB, four in flight), then appends one record with the file's put entry and the puts
of any missing parent directories. `BaseVersion` says what the write replaces:

| `BaseVersion` | Meaning | If the append is refused |
|---|---|---|
| `""` | the path must not exist; an existing path is `files.exists` before any upload | a race made the path appear: a conflict copy |
| `"*"` | overwrite whatever is there (the head is taken from the tree) | reload once and retry, then a conflict copy |
| a version id | must still be the head | a conflict copy |

A directory where a file should go, or a file where a parent directory should be, is `files.exists`. An
append that fails in transit is retried up to three times; a retry that meets its own earlier append (stored,
though the answer was lost) counts as success.

**Conflict copies.** A write whose compare-and-swap was refused is not lost. It is stored in the same
directory under the first free name

```
<stem> (conflict <writer> <YYYY-MM-DD HHMMSS> UTC)<ext>        then … UTC) 2<ext>, 3, …
```

where the writer (the user, later an agent) is sanitized (`/` and control characters become `_`, at most 64
bytes) and the stem is shortened to keep the segment within 255 bytes. The result carries `ConflictPath`, so the
caller tells the user (a tool result in the chat; a notice for an agent). The winner keeps the original name.
Up to 100 names are tried, then the write fails as `files.stale`. One copy can be surplus: when an append landed
but its answer was lost, and another writer overwrote the file before the retry, the retry meets a head that is
not its own, cannot tell that its write landed, and stores a conflict copy of content that is already in the
history. Nothing is lost; the copy is clutter.

**Move and delete.** A move is one append of a put at the new path and a delete of the old one. A directory
moves with everything below it, in records of at most 1000 entries (puts first, then deletes, children before
their directories), so an **interrupted move duplicates and never loses**. Because a file id is derived from
the path, a moved file is a new file to the journal. An existing destination is `files.exists`; moving a
directory into itself is `files.invalid_path`. A delete takes the expected head, a mismatch is `files.stale`,
and a directory goes with everything below it.

**History and restore** (`internal/areas/history.go`). A history call rebuilds a past state from the newest
checkpoint plus the journal up to a seq, in a tree local to the call that never enters the cache. `Snapshots`
lists the retained states (the checkpoint's, and every journal record), newest first, at most 1000; `ListAt` and
`OpenAt` read a directory or a file as of a seq; `Versions` lists every retained put or delete of one path, newest
first, each opened and its sealed path verified against the file id. `RestoreAt(seq, path, to)` brings a file
or folder back: in place it re-puts every node that differs from the state at `seq` (with the old node's chunks,
sizes, exec bit and a volume entry's file mode and owner; a node whose mode or owner alone differs counts as
different) and deletes what was added below the path since; to a new `to` path it copies the subtree there
(`to` must not exist). A chunk the state needs and the server no longer has fails the restore as
`files.storage_unavailable` before anything is appended, and the appends run in records of at most 1000 entries.
It skips nodes that are unchanged; a node a concurrent writer changed meanwhile is not overwritten: a refused file
put becomes a conflict copy (listed in `conflict_paths`), a refused directory put or delete yields to the other
writer. Restoring over a file that was concurrently deleted can leave one surplus conflict copy as clutter, and
nothing is ever lost.

**Gateway error codes.** The client's errors are mapped in the gateway's shared error map, one status each:

| Code | Status | Meaning |
|---|---|---|
| `files.invalid_path`, `files.invalid_range` | 400 | a path that fails the rules above; a negative offset or length |
| `files.read_only` | 403 | the caller's access to the area is read-only |
| `files.not_found` | 404 | no such file or folder, or no such area, group or chat for this user |
| `files.exists`, `files.stale` | 409 | the path is taken; the base version is no longer the head |
| `files.leased` | 409 | the area has one writer at a time and another holds it ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)) |
| `files.conflict` | 409 | the area's settings (retention, quota) changed concurrently; read them and try again; also a restore into a volume name that is taken |
| `files.edit_ambiguous`, `files.edit_no_match` | 409 | a file tool's `edit` whose text occurs more than once, or not at all |
| `files.retention_invalid` | 400 | a retention band that is not whole seconds of 0 or more, or hourly below all, or daily below hourly |
| `files.too_large` | 413 | beyond the payload limit, or refused by the server as too large |
| `files.quota_exceeded` | 507 | the area's quota is used up; reads keep working |
| `files.storage_unavailable` | 503 | the storage server cannot serve the area now |
| `files.module_disabled`, `files.key_required`, `files.no_storage_server`, `files.server_in_use` | 409 | the module is off; no capture key or a volatile store; no eligible default server; the server still holds areas |
| `files.server_lacks_area_store` | 409 | ticking **files allowed** on a server whose agent does not declare `area_store` ([§8](#8-placement-quotas-and-the-admin-view)) |
| `files.default_server_not_allowed`, `files.quota_invalid` | 400 | a settings value that is refused ([§8](#8-placement-quotas-and-the-admin-view), [§9](#9-the-module-switch)) |
| `chat_groups.not_found`, `chat_groups.chat_not_found` | 404 | not the caller's, or unknown |
| `chat_groups.name_taken` | 409 | the user already has a group of this name |
| `chat_groups.name_invalid` | 400 | not 1 to 80 characters without control characters |

The file tools and the panel ([§12](#12-roots-and-the-chat-file-tools), [§13](#13-the-file-panel)) answer with
these codes, one status per code, and add `files.cross_root` (400: a move or restore destination in another
root), `files.invalid_request` (400: a malformed panel parameter) and the tool-only codes listed in §12.

## 7. Compaction, retention and garbage collection

Only a key holder can tell which chunks a tree still uses, so the gateway runs this as a job
(`areas.Client.Compact`), on the files loop ([§9](#9-the-module-switch)).

**Checkpoint document.** A checkpoint's plaintext is the gzip of `{"seq", "time", "entries"}`: `entries` are
the live put payloads of the tree at `seq`, and **`time` is the RFC 3339 nano UTC time of record `seq`**, as
the storage server stamped it. The time is needed because the storage server keeps the journal only from the
newest checkpoint on and serves one checkpoint: without it, the checkpoint's own state could not take part in
retention once its record is truncated. A reader accepts a checkpoint without `time` (a tree at seq 0 has
none); **compaction does not**: it fails closed and changes nothing.

**Retention.** The states of an area that compaction keeps, "R", are:

- the head;
- every state in the last 24 hours;
- the newest state of each UTC hour, back to 7 days;
- the newest state of each UTC day, back to the UTC day that holds `now - 30 d`;
- the **base state**: the newest state before that day, the one that was current when the daily band starts.
  A file written 40 days ago and overwritten a minute ago keeps its previous version this way, although no
  record of it lies inside the bands.

The edge between the hourly and the daily band is **aligned to whole UTC hours**: an hour belongs wholly to one
band, by its start against the start of the hour that holds `now - 7 d`. The edge at 30 days is **aligned to
whole UTC days** in the same way. Cutting through an hour or a day would let a dropped state come back into R
at a later pass, and the "retained" history would then be unfaithful. Aligned, R is monotone: a state that has
left it never returns (when the daily band's first day leaves it, the new base state is that day's newest
state, which R already held). The checkpoint's state `c0` is a **candidate** at its
own time like any record.

**Per-area retention.** The three bands (24 hours of every state, hourly to 7 days, daily to 30 days) are the
defaults. An admin can set each band per area (`retention_all_seconds`, `retention_hourly_seconds`,
`retention_daily_seconds` on `file_areas`, [migration 167](../reference/data-model.md#4-migration-history-177-migrations);
NULL is the default); the bands are whole seconds from 0 to 100 years, hourly at least all and daily at least
hourly, checked on the merged triple (`400 files.retention_invalid`). A `PATCH` merges its fields into the stored
settings and stores them conditionally on what it read; one that loses twice to a concurrent patch is
`409 files.conflict`. The next compaction of the area uses the new bands.

**Areas with snapshot marks.** An exclusive area ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks))
can carry snapshot marks, and there R is computed over the marks instead of the record times: the head, every
**named** mark, and the **auto** marks the bands keep by their mark times (a mark is stamped at its put, so
the bands are monotone), without a base state. An hourly or daily slot keeps its **cleanest** auto mark (clean,
then restored, then paused, then torn), the newest among equals: one total order, so a day keeps one of its
hours' marks and R stays monotone. Marks outside the checkpoint-to-head range are not candidates. The
plan reads the marks **after** the head, so a mark put meanwhile is at or above the planned head. The compaction
request and the checkpoint upload then carry `{marks_generation, planned_head}`: the storage server refuses
(`409 area.marks_changed`) only when a mark **below the planned head** was put, re-put or promoted since the
listing, because only such a mark can need a state the plan drops; the interval marks at or past the head, which a
volume's keeper puts every tick, do not refuse it. The job plans again, at most 3 plans per run, then ends with
`files.storage_unavailable` and the area stays due. Only after the compaction succeeded does it delete the auto
marks outside R, each conditionally (still the same kind and time), so a mark promoted to named meanwhile
survives. A shared area has no marks; the gateway would not switch it to mark retention even if one were there.

**The job** (never holding the journal; it reads it twice):

1. Load the latest checkpoint `c0` and read the journal to its head `H` (an area with neither has nothing to
   do). Compute R over the record times, with `c0` at its checkpoint time; `r0 = min(R)`.
2. **While `c0` is retained (`r0 = c0`) there is no new checkpoint and no truncation**; drops above it still
   apply. When `r0 > c0`, store the checkpoint of the tree at `r0` and truncate the journal through it.
   **`r0 < c0` is refused**: the server serves only its newest checkpoint, so a retained state below it could
   not be rebuilt. This happens only when another writer stored a checkpoint, or an earlier compaction died
   after its checkpoint; nothing changes and the next pass tries again.
3. An entry at seq `s` of a file whose next entry is at `n` is **retained** iff some `r` in R has `s <= r < n`,
   so every retained state replays to the same tree after compaction. The other entries above `r0` are
   dropped (by identity: seq, file id and version id, so a retried drop is harmless; the server refuses to drop
   a file's current head). Entries whose payload does not open abort the job.
4. Send the truncation and the drops (at most 50,000 drops per request, the first request carrying the
   truncation), then, **only after the compaction succeeded**, collect garbage.

**Memory.** The job holds the trees, the keep set (chunk ids), the record times, a map of each file's last
entry (about the size of the tree at the head), the drop list and the sealed checkpoint. It never holds the
journal. The **plaintext of a checkpoint lives in gateway memory** while it is built, sealed and uploaded:
this is the one place where a whole area's file list is in the gateway's RAM at once
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**Garbage collection.** The keep set is every chunk of the tree at `r0` and of every retained entry above it.
The job pages through the chunks the server lists and asks it to delete those outside the keep set, **that
the server has not seen touched within the grace of 1 hour**:

- The storage server takes `grace_seconds` and computes the cutoff on **its own clock**, the one that stamped
  the chunks, so clock skew with the gateway does not matter. A chunk is deleted only when its mtime is before
  the cutoff, checked under the area lock, so a refresh is never lost to a concurrent delete.
- The client sends `3600` plus the seconds elapsed since the job started, rounded up, with each request, so
  the cutoff stays **at or before the job's start minus one hour** however long the job runs.
- A chunk's mtime is refreshed by uploading it and by **`chunks/missing`**, for every chunk it finds. So a
  writer's chunks that are not yet in any entry are safe for an hour after its last missing check.
- Chunk deletion runs only after compaction succeeded: a failed compaction deletes no chunk.

**The 30-minute re-check.** A writer's chunks are not referenced by any entry until its append lands, and a
large file can take long to upload. Before the append, if more than 30 minutes have passed since the oldest
missing check, the writer re-runs `chunks/missing` over every chunk it has checked and uploads again what has
vanished. **Known limit:** only the last upload group (up to four batches, 64 MiB, the part still in memory)
can be uploaded again. An earlier chunk that vanished fails the write as `files.storage_unavailable`, and the
caller retries it. This needs a collection to start inside a single very long write, so it is rare, and a
retry is always safe.

**The files loop** (`cmd/gateway/files_loops.go`) runs hourly, with no pass at startup, and does nothing
while the module is off. A pass runs the sweep ([§10](#10-deletion-and-purge)), then compacts every live area
that is **due**: 24 hours since its last compaction (since its creation when it never compacted), or at least
10,000 entries since its checkpoint as the storage server last reported. A failure is logged with the area id
and counts only, never a name or a path, and the area stays due for the next pass.

## 8. Placement, quotas and the admin view

**Placement.** New areas go to the **default storage server** (`files_default_storage_server`). The setting can
dangle after an opt-out, a role removal or a delete, so every use re-checks it (`placementServer`): the server
exists, has the storage role, has `files_allowed`, and its agent declares `area_store`; otherwise
`409 files.no_storage_server`. Saving the settings checks the default against the same four conditions
(`400 files.default_server_not_allowed`) only when the default changes or files is being switched on, so a
default that dangles never blocks switching files off or changing the quota. A server is eligible only after an
admin ticks **files allowed** on it (`ai_servers.files_allowed`, storage servers only).

**Eligibility needs `area_store` now.** Every `area_store` check is strict: it counts only an agent that
*currently* declares the feature (it declares it only with `storage_areas_dir` configured,
[§4](#4-the-on-disk-store), since ServerAgent 0.40.0). The gateway keeps an agent's last declared set until
the gateway restarts (a disconnect does not clear it); the declaration is not known only after a gateway restart
before the agent's first sample, or after a sample whose capabilities could not be read, and an unknown
declaration counts as not declaring it. It is known again with the agent's next readable sample. Ticking **files allowed** (`files_allowed` false to true in
`PATCH /api/portal/servers/{id}`) on a server whose agent does not declare `area_store` is refused with
`409 files.server_lacks_area_store` (the message names the causes: `storage_areas_dir` not configured, an agent
older than 0.40.0, or no telemetry since the gateway started), so the setting cannot promise a server that
refuses every new area.
Unticking is unchanged (`files.server_in_use` while it holds areas), and sending `true` for a server that is
already allowed is no change and is not refused, so an agent that lost the feature later does not block
unrelated edits of the server. Every server DTO carries `files_area_store` (whether it is a storage server whose
agent currently declares `area_store`; false for a server without the storage role and for an unknown
declaration) so the portal can show the state: the server form disables the
unticked **files allowed** checkbox with a caption naming `storage_areas_dir` (an already ticked one stays usable
so it can be unticked), and the files settings offer as the default only servers with `files_allowed` and
`files_area_store`, with a warning when the stored default is not eligible (unknown, opted out, or its agent
without `area_store`): new areas cannot be created until another server is chosen. The warning joins the
select's accessible description while it is shown.

**Moving an area to another storage server is not in phase 1.** Because of that, a server that holds areas
(live or soft-deleted) refuses to be opted out of files, to lose its storage role, or to be deleted:
`409 files.server_in_use`. Moving becomes its own follow-up; until then an admin cannot drain such a server.

**Quotas.** `files_user_area_quota_bytes` (default 10 GiB, `0` is unlimited) is the quota of **each new user
area** and `files_project_area_quota_bytes` (same default) that of **each new project area**, not a total per user or project: a total would need the gateway to split a quota across areas on several servers.
An agent's state area and a workload volume take their owner's default (the user quota) like any area. An admin
can change one area's quota and retention (`PATCH /api/admin/files/areas/{id}`, `files.quota_invalid` for a
negative value or a body that changes nothing); the new limit reaches the storage server in the next document. The storage server enforces it on stored
bytes after deduplication ([§4](#4-the-on-disk-store)); over quota, writes are refused and reads keep working.

**The transfer document and the reports.** The `storage` section of a storage agent's
[transfer document](storage-servers.md#8-the-transfer-document-and-reports) gains `areas`: for every area on the
server, soft-deleted ones included (so a purge can still authenticate), `{area_id, quota_bytes, keys:[{secret_sha256,
access}]}`. It is sent only to an agent that declares `area_store`, and is empty while the module is off. The
document carries no DEK, no secret and no plaintext. The agent's report carries `areas`: per area stored bytes,
chunk count, head, oldest and checkpoint seq, entries since the checkpoint, or a stable error code. The gateway
records the figures as `used_bytes`, `head_seq`, `entries_since_checkpoint` and `usage_at`.

**What admins see.** `GET /api/admin/files/areas` lists every area, soft-deleted included, as owner id and
display name, scope, storage server, used bytes, quota, the three retention bands, `usage_at` and `deleted_at`:
**owners, servers and sizes only, never a group or chat title or a file name**, and never content. For a
workload volume area only, the row also carries `scope_ref` (the volume's name) and `owner_name` (the container's
name, with `/<user id>` for a per-user volume). An admin's other actions on areas are the volume routes of
[§19](#19-restore-lease-break-and-moving-a-container), which reach workload volume areas and no other area. It is not gated on the module, so areas
stay visible while files are switched off. The portal shows it in the system settings, beside the
files settings and a note that portal chats are never recorded.

## 9. The module switch

Files are a **sub-switch of the storage module**: `files_enabled` (default off) takes effect only while
`storage_enabled` is on, and stays writable while storage is off, like `mirror_enabled`
([Storage Servers §25](storage-servers.md#25-the-module-switch)). The effective state is read by the portal
service through a 5 s cache that every settings write drops; an unreadable switch reads as off.

**What off does.** It pauses, it deletes nothing.

- The portal's files and chat-group routes answer `409 storage.module_disabled` (storage off, answered first) or
  `409 files.module_disabled`. `GET /api/portal/files/enabled` still answers, with the effective state, for any
  caller with `gateway:use`, so the portal can show or hide the surfaces.
- The transfer document carries no areas, so the storage agents refuse every area (`401`) and keep their data.
- The files loop does nothing: no sweep, no compaction, no purge. The purge waits, but a soft-delete window
  keeps counting from detection: the first pass after files is switched on again purges every area whose
  7 days have already passed.
- The admin area list and quota endpoints keep working.

`GET /api/portal/files/areas` (the caller's live areas) needs only the module. Chat-group operations and area
creation additionally need a capture key and a non-volatile store ([§2](#2-the-model-areas-scopes-roots-and-chat-groups)).

The settings are `files_enabled`, `files_default_storage_server`, `files_user_area_quota_bytes` and
`files_project_area_quota_bytes`, four ordinary `system_settings` rows ([API Surface](../reference/api-surface.md)). A write that changes the effective
files state republishes every server's transfer document at once, as a storage switch flip does; the agents'
60 s poll is only the backstop. The placement settings are not in the document and push nothing.

## 10. Deletion and purge

Deletion is found by an **orphan sweep**, not by hooks in chat, group and user deletion. That is simpler, and
it also catches cascades. Each pass of the files loop soft-deletes the live areas whose owner or scope no longer
exists: a user's areas when the user or the chat or group is gone; a project's areas when the project is
soft-deleted (or gone) or its chat or group is; a session's state area when the session row is gone, has no chat,
or its chat is gone, or the session ended (or failed) and its area-key hold settled, so it holds no area secrets
any more (a live or recovering session, and an ended one whose keys are still held, keep it), unless its chat keeps
the session as its resume point: the chat binds the session and it is a resume source with an agent session id, or
the chat binds a session that resumes it from its state ([§17](#17-the-agent-state-area-and-surviving-a-serveragent-restart),
[Agent Workloads §4.9](agent-workloads.md#49-resume-after-an-end)); a workload volume
area when its container is deleted, or, for a per-user volume
(`<container id>/<user id>`), when its user is (one container read and one user read per area; switching the
container's type or identity mode orphans nothing). Deleting a chat group through the API soft-deletes its area at
once. A failed read is an error,
never "gone". A pass decides on one listing of the areas, so each soft-delete holds only while the area is still
live and owned by the owner it was listed under (`SoftDeleteFileAreaOwnedBy`): a state area handed over to a
resuming session after the listing stays. The sweep runs only while files are ready (the module on, a capture key, a
non-volatile store): without the key the chats fall back to an empty in-memory store, and every chat would look
gone. A soft-deleted area is no longer a live area: it is invisible to its former owner, and a new area may take its
slot.

The **soft-delete window is 7 days**, counted from detection, so at most one pass later than the deletion
itself. A soft-deleted area is not restored. After the window the sweep purges: it resolves the area (a soft-deleted
one still resolves), asks the storage server to delete it (`DELETE /v1/areas/{area}` with the admin key), then
deletes the row and pushes the document. A failing purge keeps the row, and the pass carries on with the next
area and returns the errors together. The purged area answers `410 area.purged` until it leaves the document,
and its in-memory cache on the gateway is dropped.

A **file project** soft-deleted for 7 days is hard-deleted by the same pass, with its project chat groups (they
name no foreign key); the store's cascades drop its members, invites and chats, and with the chats their agent
sessions, so the next pass finds those sessions' state areas orphaned. A failure on one project leaves it for the
next pass. The project's own areas went the soft-delete way when the project was soft-deleted.

## 11. Captures

Payload capture ([ADR-008](../09-architecture-decisions.md#adr-008--payload-capture-opt-in-encrypted-or-volatile-redacted),
[Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)) stores request and response
bodies of an exchange for later review. Once a model can read files, a capture would copy those files into an
admin-readable store, so portal chats must never be captured
([ADR-183](../09-architecture-decisions.md#adr-183--portal-chats-are-never-captured)). The one decision,
`Server.capturingEnabled`, returns "no capture" for a principal marked `PortalChat` **before** it looks at the
global switch, the token's flag or `capture_override`.

**Who is `PortalChat`.** The caller is a **portal session**, or an **agent run token of a session started from the
portal** (the run token resolves to its parent token with the mark set from the session's origin), or the run token
of any agent session (ACP or task) whose instance may carry working copies of file areas: the session is bound to
a chat, the gateway keeps file areas and its workload server declares `area_sync`. Its model reads those files, so
a capture would copy them into the admin-readable store; the check errs on the side of "carries" (the files
module may be switched off after the instance opened its copies). The marker
is a privacy flag only: it grants nothing, no authorisation check reads it, and it is never stored on a token
record. The same rule holds on every path where the gateway calls itself for a portal user:

- chat-run loopback turns (`X-OP-Portal-Chat: 1`, set when the run's owner is a portal session, or a portal-origin
  run token, and carried through a run-as token);
- live transcription and voice chat (the ticket records who asked: a ticket with neither a token id nor a
  service id came from a session);
- the MCP image relay, for the image calls a portal chat's tools make.

**What stays capturable.** A caller that arrives with a bearer or API token, including a bearer calling the
same endpoints, is API traffic and keeps its capture rules; **API-key captures are unchanged**. "Portal chat"
means the portal chat endpoints (chat runs and their loopbacks, live transcription and voice tickets) with a
session caller: a portal cookie session that calls `/v1/chat/completions` directly is not marked, and is
captured under `capture_override`. The portal UI never makes that call. A service token
keeps its `log_communication`. **Usage metadata** (time, model, tokens, status, error) is recorded as before.

**The header.** `X-OP-Portal-Chat` is honoured only together with the internal secret, like the other loopback
markers; from anyone else it is read as absent. The bundled nginx blanks it from client requests in every
location, and the generated edge configuration does the same ([Deployment View](../07-deployment-view.md)).

**The per-user chat option is gone.** The `log_communication` option of the token-less chat session
(`PUT /api/portal/chat-settings`) is **ignored**, though an old client may still send it. Migration 161 resets
`users.chat_log_communication` to 0 for every user, so no stored opt-in survives, and the portal shows
"Portal chats are never recorded" instead of a checkbox.

## 12. Roots and the chat file tools

**Roots.** The roots a caller sees depend on where the call comes from (`Service.FileRoots`, `ChatAreaRoots`).
The paths are what a model, the panel and an agent's `/workspace` all share:

| Context | Roots |
|---|---|
| A personal chat | `/me` (writable), `/me/groups/<group>` for each group the chat is in, `/chat` |
| A project chat the caller may see | `/me` (the caller's own, never another member's), `/project/<name>` (the project's files), `/project/<name>/chat` (this chat's area), `/project/<name>/groups/<group>` for each project group that holds the chat; the three project roots are writable for a writer or the owner and read-only for a reader |
| No chat (an external `/mcp` client, the panel without a chat) | `/me`, every `/me/groups/<group>`, and for every live project the caller belongs to `/project/<name>` and each of its `/project/<name>/groups/<group>`; no `/chat` |
| A principal without a user (a service key) | none: it reaches no area |

A project's group areas are **project-wide**: every member reaches them by role, independent of which chats the
group holds. A reader of a project sees its roots read-only. A root whose area does not exist yet is listed
anyway (a writable one is created by the first write: `EnsureArea` recomputes the caller's roots for the call, so
the scope is the caller's own, never taken from the model, and retries the storage server's `401` for up to 5 s
until it serves the new area, [§5](#5-the-wire-protocol)); a reader's root that has no area yet shows as an empty
read-only root. **Admins reach no chat or file that was not shared with them**, and a tool call or a panel route
never resolves an area by an id the model supplies: every path is split against the roots computed for that
call (`files.Split`, longest root first).

**The built-in files server.** The MCP kind `builtin_files` (`internal/mcpgw/files`, [MCP Gateway
§20](mcp-gateway.md#20-the-built-in-files-server)) serves nine tools over those roots: `list`, `stat`, `read`,
`search` (read-only) and `write`, `edit`, `mkdir`, `move`, `delete`. Every call runs **as the caller**: the
gateway's file service puts the caller into the context of each area-client call, so a removed member's next call
is `files.not_found` and a reader's write is `files.read_only`. Read tools run without asking; the write tools
need approval until the user allows tools for the chat ([ADR-172](../09-architecture-decisions.md#adr-172--chat-tool-approval-is-set-per-server-with-a-per-chat-override-waiting-is-not-a-run)).
The chat run puts the chat's id into the call; an agent's run token resolves the chat of its session (a session
of another user or one that is gone is `files.not_found`); an external client has none. A chat gets the tools only
once an admin has created a **Files** server on the portal's MCP servers page and linked it to the user's resource
groups; switching the files module on shows the panel but grants no tools.

| Limit | Value |
|---|---|
| bytes one `read` returns | 256 KiB of text |
| a binary file a `read` returns (one with a NUL in its first 8 KiB) | 20 MiB, as metadata and an embedded `resource` with the bytes; a larger one returns metadata and a download path instead |
| lines of a `read` | 2000 by default; a line over the byte cap sets `truncated` and points to `offset_byte` |
| `content` of a `write`, and the file an `edit` works on | 1 MiB |
| `source` of a `write` | 20 MiB |
| `list` | depth 1 by default, at most 5; at most 1000 entries (`truncated`) |
| `search` | 100 results by default, at most 200; files over 1 MiB are skipped; 32 MiB scanned in total (`scan_limit_reached`) |

**Binary files and sources.** A binary file a model reads comes back as a file, not as text: in a chat the chat
loop keeps it as a file of the chat the model names as `blob_<id>`, and an external client gets the bytes ([MCP
Gateway §20](mcp-gateway.md#20-the-built-in-files-server)). `write` takes either `content` (text) or a `source`
(a chat file reference, another area path or a base64 `data:` URL), never both; a source is read as the caller,
with the same rights and refusals as `read`, and its bytes are stored as they are.

**Writes never overwrite silently.** `write` and `edit` name the version they replace (`expected_version`):
omitted on an existing path it is a tool error that tells the model to read the file first; a stale version
stores the model's content as a conflict copy and the result names it; `*` overwrites whatever is there. An
`edit` whose `expected_version` differs from the head is `files.stale` (it never edits content the model did not
see), `old_string` must occur exactly once unless `replace_all` is set (`files.edit_ambiguous`,
`files.edit_no_match`, both 409), and a binary file is `files.binary`. A `delete` without a version removes the
current one; `move` stays inside one root and the target must not exist (`files.cross_root`). The writer name
recorded on a change is the session's display name for a portal session or chat run, else the user id.

**Tool errors.** The codes the tools add to [§6](#6-compare-and-swap-and-conflict-copies) are `files.invalid_pattern`
(an unusable regular expression), `files.binary`, `files.too_large`, `files.cross_root` and `invalid_arguments`;
the module-off and no-storage-server refusals (`files.module_disabled`, `files.no_storage_server`) are tool errors
the model can read, not HTTP errors. The file panel answers the same refusals as `409` with that code and the
refusal's own message, which the model also reads as the tool error's detail: for the default placement "the
default storage server is not set or cannot hold file areas now (it needs the storage role, files allowed and an
agent that declares area_store)", for a project the project's storage server by name. A tool round is never captured (portal chats are not,
[§11](#11-captures)).

## 13. The file panel

The portal chat has a file panel (the `FilePanel`, shown when the files module is on and not in agent mode;
360 px beside the chat on wide screens, an overlay below 900 px). Its routes run as the session user and
need the files module (`409 storage.module_disabled` or `files.module_disabled`); `...` below stands for
`/api/portal/files` and `chat_id` selects the chat whose roots apply:

| Route | Purpose |
|---|---|
| `GET /api/portal/files/roots[?chat_id=]` | the roots above: `{"data":[{path, writable, scope, seq}]}`; `seq` is the journal seq of the root's area (0 without an area), absent while the gateway holds no current tree of it (never listed, evicted, or its subscription silent) |
| `GET .../list?path=&depth=[&seq=]`, `.../stat?path=` | the nodes `{path, type, size, mtime, exec, version}`; `seq` reads an earlier state |
| `GET .../content?path=[&seq=][&inline=1]` | the bytes, streamed |
| `PUT .../content?path=[&base_version=]` | an upload: the raw request body is the file, streamed; `base_version` omitted means the path must not exist (`409 files.exists`); the answer carries the node and the `conflict_path` of a lost race |
| `POST .../mkdir`, `.../move`, `.../delete`, `.../restore` | a change in one root (`{path}`, `{from,to}`, `{path,base_version}`, `{path,seq,to?}`) |
| `GET .../snapshots?root=`, `GET .../versions?path=` | the retained states of a root and the retained versions of a file |

A change in a root the caller may not write is `403 files.read_only` before anything else is read; the first write
into a root without an area creates it and waits until the storage server serves it. The content response is always `nosniff` with `Content-Security-Policy:
sandbox`; it is shown **inline** only for sniffed `text/plain` and for images that are not SVG (and never for a
name ending `.svg` or a head containing `<svg`, which the sniffer reports as text), and everything else, HTML and
XML included, is an attachment. The panel lists the tree lazily, drags files in, edits a text file (the editor
remembers the version it opened and the one a save returned, so a later save or delete carries the right base; a
lost race shows a toast naming both files), shows earlier versions of a file and the snapshots of a root, restores
a file or a folder from one, attaches a text file to the composer, and attaches an image only to a model with
vision. A restore says which files it brought back, which it deleted and which conflict copies it made.

**Changes by other writers.** The chat's file tools, an agent's working copy, another project member and another
tab change the tree too. The panel polls the roots every 10 s while the page is visible, at once when it becomes
visible again, after every tool result in the chat and on its refresh button, and lists the open folders of a root
again when that root's `seq` moved or went missing (the refresh button lists every open folder). `seq` is a peek
at the gateway's cached tree (`areas.Client.Seq`), which its journal subscription keeps current: the poll sends no
request to a storage server and neither loads a tree nor keeps one from eviction. A root with no current cached
tree has no `seq`, and the panel's next listing loads or refreshes the tree. A root's new `seq` is taken in only
once its open folders were listed, so a listing that failed is tried again by the next poll; background listings
show no error. A poll asked for while one runs (the refresh button, a tool result) runs after it. A folder another
writer removed is dropped from the tree without an error; a selected file stays selected, since its editor may
hold unsaved text. A root the chat no longer sees (it left a group) takes its folders with it.

**Look.** The tree is drawn like a file browser: a header row (name, size, modified), rows of one height with the
names left-aligned and indented one step per level, folder and file-type icons, the size and the modification
time (the time for today, else the date) in right-aligned columns, and a lock on a read-only root (every row of
it is described as read-only to assistive technology).

## 14. File projects

A **file project** is a named workspace owned by one user and shared with members under a role. It is a
different thing from the **usage projects** of [Accounting](telemetry-usage-observability.md) (`projects`,
`project_members`, resource governance), which are untouched ([ADR-189](../09-architecture-decisions.md#adr-189--file-projects-are-separate-from-usage-projects)).

**Model.** `file_projects` (`id`, `name`, `owner_user_id`, `storage_server_id`, soft delete),
`file_project_members` (`(project_id, user_id)`, role `owner`, `writer` or `reader`, `joined_at`) and
`file_project_invites` ([Data Model](../reference/data-model.md#file-areas)). A name is 1 to 80 characters
without control characters, unique per owner (`409 file_projects.name_taken`, enforced in the service, which
runs as one replica). The owner may rename the project, choose the storage server its **new** areas are placed on
(`PATCH`, a server that passes the same checks as the default placement, else `400 files.default_server_not_allowed`;
areas that exist keep theirs), add and remove members and change roles; a writer reads and writes; a reader reads.
The project areas are created by the first write, on the project's server or the default one, with the project
quota (`files_project_area_quota_bytes`). A project server that stopped passing the checks (an opt-out, a role
removal, an agent without `area_store`, a deleted server) refuses the new area with `409 files.no_storage_server`
naming that server in the message (its name, or its id once it is gone); there is no fallback to the default
server, and the portal shows the message after its label.

**Membership never reveals whether a user exists.** A non-member's answer is exactly an unknown id's
(`404 file_projects.not_found`). The owner adds a member **at once** only from the **candidates**: the active
users who share an active user-group membership or a live project with the caller (a user who was only invited
to a group does not count), shown by display name, at most 20, never an e-mail; any other id, an unknown one
included, is the same `404 file_projects.user_not_found`. Everyone else is **invited by e-mail**: the owner names
an address and a role (`writer` or `reader`), the gateway stores a hashed one-time token for **every** valid
address and answers `202` with the same body for an address that belongs to a user and for one that does not; a
mail goes out afterwards, from a goroutine, **only when an active user has that address**, with the link
`<PublicURL>/file-project-invite?token=<64 hex>` (`PublicURL` must carry the portal's base path, such as
`/portal`, exactly as it does for set-password links). The invite lasts 7 days, needs working SMTP settings
(`409 file_projects.mail_unavailable`), and is limited to 20 invite requests per hour per inviter across all
projects, counted in memory in a sliding window, so every request counts once whatever happens to its row
(`429 file_projects.invite_rate_limited`; a gateway restart resets the window). Accepting
(`POST /api/portal/file-project-invites/accept`) needs the token to be unexpired and unused **and** the caller's own
address to be the invited one; every other case is the same `404 file_projects.invite_not_found`; a caller who is a member already keeps their role.

**Leaving and deleting.** A member may leave. When the owner leaves, the longest-standing writer (earliest join,
then user id) becomes owner; with no writer the project is soft-deleted. The owner is never demoted
(`409 file_projects.last_owner`). Deleting a project soft-deletes it; its areas become orphans the sweep removes
([§10](#10-deletion-and-purge)). A change of a member's access ends that member's agent sessions in the project
(`member_removed` after a removal, a leave or the project's deletion, for every member; `role_changed` after any
role change, an heir of a leaving owner included, [Agent Workloads §10.1](agent-workloads.md#101-area-working-copies)), so the
keys minted with the old access are revoked by the normal stop. Because a failed session lookup or a gateway
restart can miss that hook, the agent hub also re-checks every 60 s which active sessions bound to a project chat
lost their access: `member_removed` when the user may not read the chat any more (no member of the live project,
or the project is gone), `role_changed` when the user is a reader while the session still holds a writable key of
one of the project's areas; a failed check ends nothing. **Disabling a user** runs the owner-leaves succession for
every live project the user owns, next to the group owner succession: the longest-standing writer takes it over,
or a project without a writer is soft-deleted; enabling the user again restores no ownership. A deleted project
is hard-deleted after the 7-day window ([§10](#10-deletion-and-purge)).

**Project chats.** A chat belongs to a project through `chats.project_id`, with `shared` and `creator_user_id`
([migration 165](../reference/data-model.md#4-migration-history-177-migrations)); `user_id` stays the creator. A
writer or the owner starts one, private or shared (a reader is `403 portal.principal_forbidden`).

- **One access check.** `Service.ChatAccess` is the one check every chat operation goes through, and it needs a
  **current membership of the live project**: a private chat is its creator's alone, a shared chat is read by
  every member and written by writers and the owner, a creator who leaves loses their private chats (they stay
  invisible until the project is deleted) while their shared chats stay with the project. **No admin bypass
  exists**: an admin reads a project chat only as one of its members.
- **A turn runs as the member who writes it.** The roots, tools and grants of a turn are that member's: a shared
  chat's tool result or panel listing never shows another member's `/me`. The member is stored server-side as
  `settings.turn_user_id` in the chat document (the client cannot set it, nor `run_as_token_id`, whatever the
  JSON key's case); the chat's run-as token is used only on the creator's turns. **Tool approvals** of a turn are
  its writer's; another writer or a reader answering is `403`, and another writer's new message denies a
  waiting approval rather than leaving the chat blocked.
- **"Always allow" is each member's own.** A project chat keeps, server-owned, the members who allowed its tools
  (`settings.tools_always_allow_users`); a turn auto-approves only when its member is in that set. A member's send,
  save or approval answer that names `tools_always_allow` adds or removes that member only (a project save without
  it removes the saver), any submitted set is dropped and the chat-wide flag is never stored; one member's allow
  never runs another member's calls unasked. A personal chat keeps the chat-wide `tools_always_allow`.
- **One turn at a time.** The run registry is keyed by chat id, so a second member's run in the same chat is
  refused (`409`) until the first ends.
- **No lost saves.** Every `PUT` of a shared chat needs `base_updated_at`, the `updated_at` the caller loaded;
  a missing or older one is `409 chat.stale` (an unparseable one `400 request.invalid`), so one member's change,
  a rename included, never silently overwrites another's or a run's commit.
- **Read-along.** Members follow a running turn they did not start: `GET .../events` and the active-run list
  accept any member with read access, checked on every attach, so a removed member stops seeing a run at once.
  Only the run's starter cancels it, and only the creator, while they may still write, deletes a shared chat.
- **Agent chats.** A shared agent chat takes prompts only from its creator (`403 chat.agent_creator_only`); the
  other members read the transcript, not the live agent stream. An agent session in a project chat mounts the
  creator's `/me`, and its tool output reaches the shared transcript, so what the agent read from there is visible
  to every member.

The project's own areas and their usage are listed to any member by `GET /api/portal/file-projects/{id}/areas`.
The files loop never needs a project member: it runs as the system.

## 15. Exclusive areas: leases, fencing epochs and snapshot marks

A **shared** area tolerates any number of writers because a lost race becomes a conflict copy
([§6](#6-compare-and-swap-and-conflict-copies)). Two kinds of area cannot: a workload volume holds a database's
files, and an agent's state area holds a thread the agent reads back. They are **exclusive**
([ADR-188](../09-architecture-decisions.md#adr-188--an-exclusive-area-has-one-writer-a-lease-with-a-fencing-epoch-and-snapshot-marks)):
the area row's `mode` is `exclusive`, its grant in the storage document carries `exclusive: true`, and every
write needs the epoch of the area's live lease.

**The lease.** One holder at a time. `POST /lease/acquire {holder, ttl_seconds}` (1 s to 1 h, the holder an
opaque string of at most 256 bytes) returns a fresh **epoch** and an expiry on the storage server's clock;
another holder's live lease is `409 area.leased` with the holder and the seconds left. The holder renews
(`/lease/renew`) and releases (`/lease/release`). The ServerAgent's timing is a **renew every 10 s with a TTL of
30 s**. **A re-acquire by the same holder string replaces its own live lease with a new epoch**, which fences the
holder's earlier run: a restarted holder takes its area back under the old name without waiting out the TTL, so a
holder string must be one only a single writer uses (`<server id>/<owner id>` for a ServerAgent, `gateway-restore/<job id>`
for the gateway).

**Fencing epochs.** Epochs are **strictly increasing, across storage-agent restarts**: `lease.json` keeps the lease
and the epoch high-water mark, is written through a fsynced temp file, a rename and a directory fsync before
anything is answered, and a crash that left a temp file raises the mark to the epoch it carried, so an epoch that
may have reached the disk is never issued again. An append (`POST /journal` with `epoch`), a checkpoint upload by
a rw key (`?epoch=`) and a snapshot mark put are accepted only while the epoch is the live lease's, checked under
the same lock as the write; anything else is `409 area.fenced` (`files.leased` at the gateway). A late write from
an old holder is therefore refused **even when the storage agent restarted between the break and the write**. A
release leaves the epoch current until the next acquire or break, so nothing is accepted from a released holder.

**Break.** `POST /lease/break` (admin key) ends any lease: it issues a new epoch with no holder, so the old
holder's appends and renewals are fenced from then on. The gateway's client allows it only for a **system**
caller (the gateway's own jobs, and an admin's explicit action routed through them); any other caller is
`files.read_only`. A body `{"epoch": N}` makes it a **compare-and-break**: the lease ends only while its epoch is
still N, else nothing changes and the answer is `{"epoch": <current>, "broken": false}`, so a break judged on an
old read never ends a run that took the area meanwhile (an old storage listener ignores the body and breaks
unconditionally, answering without `broken`, which the client reads as true). `GET /lease` reports the holder,
epoch and expiry.

**Snapshot marks.** A holder that wants an earlier state back marks it: `POST /snapshots {seq, kind, state,
label_sealed, epoch}` records that the journal state at `seq` is to be kept for a restore. A mark has a **kind**:
`auto` (follows the area's retention bands) or `named` (kept until deleted), and a **state** that says how
consistent the copied files were: `clean` (taken after a stop and a final push), `paused` (taken with the
container paused: crash-consistent), `torn` (taken while it kept writing, or after a failed pause) and `restored`
(put by an admin restore at the restored head, [§19](#19-restore-lease-break-and-moving-a-container)). The label
is sealed by the key holders and never opened by the storage server; **admin routes never carry it**. Rules the
storage server enforces:

- Marks exist only on exclusive areas (`409 area.not_exclusive` otherwise): on a shared area a mark would switch
  retention from every record to the marks and collapse history.
- The put is fenced like an append, and the seq must be a state the area can still serve: not above the head, and
  not below the newest checkpoint or the truncation point (`410 area.journal_truncated`).
- A put at an already marked seq replaces the mark, except that **a put never lowers a mark**: an `auto` mark at
  a named one's seq keeps its kind, label, time and generation and only updates the state; an `auto` mark at an
  auto one's seq (the next start's tick at the stop's unchanged head) keeps the better state (`clean`, then
  `paused`, then `torn`) and its label and takes the new time and a new generation; and a `restored` state is
  never replaced by another state at its seq. A restore that appended nothing marks a head that may hold a mark
  already: a named one keeps its kind, label and time and takes the `restored` state with a new generation, an
  auto one (usually the stop's clean mark) becomes the named `restored` mark, so a kept working copy still sees
  the restore.
- **Only the newest restore stays named.** A newer `restored` mark demotes every older restored mark to an `auto`
  mark that keeps its `restored` state, generation and time (its label is dropped). The older restore points stay
  restorable while retention keeps them and are pruned like any auto mark, so they do not pile up as named marks;
  a kept working copy compares the highest generation of a `restored` mark, which is the newest restore's.
- At most 10,000 marks per area. At the limit a new mark of any kind **thins** the marks: of the auto marks,
  except the newest restored mark (the highest generation in the `restored` state) and the mark with the highest
  seq, the one whose neighbours (by seq) are closest in time goes, a mark at the low end measured by its one
  neighbour, ties to the older. The store does not know the area's retention (the gateway does), so it thins
  the densest recent run and keeps the sparse older marks, the hourly and daily representatives. Only when no
  mark may go is the new one refused (`409 area.snapshot_limit`). The limit is reached with a lengthened
  retention (an all band of 7 days at the default 60 s interval is 10,080 marks), a short interval or a
  compaction that keeps failing; the default retention stays far below it.
- Each mark carries a **generation** (`gen`): the marks generation at which the mark at that seq last needed a
  state it did not before, that is, when it was put new, re-put or promoted to named; a state-only update keeps
  it. A fresh area starts at generation 1, the generation is stored before the area serves after a restart, and
  `GET /snapshots` returns every mark's `gen` and the area's current generation.

**Compaction keeps marks** ([§7](#7-compaction-retention-and-garbage-collection)): a compaction planned at a
generation and head is refused (`409 area.marks_changed`) only when a mark **below the planned head** changed since
the plan; the job plans again, at most 3 plans per run. A holder therefore marks a pushed seq before it starts the
next append. The admin's own compaction key is not fenced by the lease.

## 16. Agent working copies

An agent in a workload container works on files, not on a network drive: **a ServerAgent keeps a plaintext
working copy of an area on its own disk and syncs it** with the storage server
([ADR-187](../09-architecture-decisions.md#adr-187--agent-working-copies-sync-in-four-modes-and-auto-picks-the-path-by-round-trip-time)).
Agents never build over a network file system. The container sees the working copy as a bind mount at
`/workspace<root>` (so `/me` is `/workspace/me`), mounted read-only for a reader's root, owned by the template's
`workspace_uid` and `workspace_gid`; roots nested in another root are excluded from the parent copy.
([Agent Workloads §10.1](agent-workloads.md#101-area-working-copies) describes the container side.)

**What the gateway hands over.** For a session started from a chat (a session with no bound chat gets no areas
and runs as before), the gateway computes the creator's roots for the chat (`FileRoots`), ensures their areas,
mints **one secret per area per session** with principal `agent_session:<session id>` (access `rw`, `ro` for a
read-only root), pushes the storage servers' documents and sends the list in the header **`X-OP-Instance-Areas`**
with the instance environment, at most **256 KiB**, and only on the `instance_env_required` retry (so a router
that already has the instance never receives keys). Each entry is the root, the area id, the access, the area's
**DEK**, the secret, the direct targets (mesh address first, then LAN), the relay URL, the sync mode and interval,
the writer name (`agent <first 8 of the session id>`) and the workspace owner; at most 64 roots. DEKs reach a
workload ServerAgent **only while one of its instances needs the area, and in memory only**; storage ServerAgents
never get a DEK. The session's secrets are revoked after a **confirmed** stop and an area-key sweep of the hub
(or, at the latest, 75 minutes after the end when no stop was ever confirmed), never before the final push.

**Four modes.** `live`, `interval`, `start_end` and `auto`, set per template (`sync_mode`, `sync_interval_seconds`,
migration 166, [Agent Workloads §3](agent-workloads.md#3-agent-templates)):

| Mode | Behaviour |
|---|---|
| `live` | a journal subscription applies remote records as they arrive and a file watcher pushes local changes after a **200 ms debounce**; a rescan push every 60 s is the safety net (on Linux the watcher is inotify; **darwin has no watcher**, so a local edit reaches the area only with the 60 s rescan). The watcher ignores the events for the names the engine itself placed or removed while applying a remote record (set before the apply touches them, kept for 500 ms after it), so a remote apply does not trigger a no-op push. The suppression is verified, not assumed: the suppressed names are compared with their index base like a scan does, and a name that differs (a local edit inside the window) arms the push; any other event still arms it too |
| `interval` | push and pull every `sync_interval_seconds` (5 to 86400, default 30) |
| `start_end` | pull when the instance starts, push when it stops |
| `auto` | **`live` when a direct path to the storage server has a round-trip time of 10 ms or less, otherwise `interval` at 30 s**; the RTT is the median of 3 TCP connects to the first direct target, remeasured every 5 minutes, and the engine switches in place without touching the index or pending work; no direct target or no majority of connects reads as `interval` |

**Path selection.** The agent tries the direct targets in order and then the **gateway relay**. A path is `direct`
or `relay` according to the target that answered (`State.Path`, shown on the sync chip), and a copy whose every
target is unavailable is **paused**: local work continues and a live copy pushes at once when the pause ends.
The relay is `/api/agent/v1/area-relay/{area}/{rest...}` (both agent muxes, the same NetBird gate as every agent
route). It is authenticated **by the area bearer alone, not a ServerAgent token**: the bearer must be the secret of
an `agent_session:` or `workload:` grant of the area, read on every request, so a revocation takes effect on the
next call (a stream already open is not cut). The gateway forwards to the storage listener's `/v1/areas/<area>/<rest>`
with the same bearer, **stores and buffers nothing** (streams both ways, flushing as data arrives, no retry, no
read or write deadline of its own) and strips the gateway's own credentials and the client-address headers. Every
refusal before the upstream is the storage listener's own `401 area.unauthorized` byte for byte: an unknown or
soft-deleted area, a wrong bearer, the gateway's own secret and a path that tries to leave the area's routes look
alike. The relay is load on the gateway ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**What the engine guarantees** (`server-agent/internal/areasync`, which holds its own copy of `areacrypt`, checked
against `testdata/vectors.json`):

- **Never outside the copy.** Every host-side file operation goes through `os.Root`; a remote symlink is
  materialized as a symlink and never followed for a write, chmod or delete (`TestApplyRemoteNeverFollowsSymlinkOutOfRoot`);
  remote content is staged beside its destination (`.opsync-<hex>.tmp`) and placed without replacing
  (`RENAME_NOREPLACE`/`RENAME_EXCL`), so a file the workload wrote meanwhile is kept, a moved-aside original is
  compared after a 50 ms settle, and a leftover staging file is swept at the next open.
- **No lost writer.** A remote delete of a locally changed file keeps the file and pushes it back as a new version;
  a remote put over a local change becomes a conflict copy named like the gateway's, `<stem> (conflict agent <8 hex>
  <YYYY-MM-DD HHMMSS> UTC)<ext>`; a conflict **inside `.git/`** is dropped rather than copied (`sync.git_conflict_dropped`).
  A change detected by size, mtime and exec bit (like rsync); a workload volume's copy also compares the mode and
  owner of files and directories ([§18](#18-workload-volumes)).
- **Ignore rules.** A gitignore-subset `.opignore` plus the defaults `node_modules/`, `.venv/`, `target/`, `dist/`,
  `__pycache__/`, `.cache/` and the engine's own `.opclone-*`: ignored paths are never pushed, never
  materialized and never deleted by a pull.
- **Case-insensitive hosts** (APFS by default on darwin, and Docker Desktop bind mounts inherit it). The area is
  case-sensitive, a working tree there is not: it can hold only one of `/A.txt` and `/a.txt`, and placing both used
  to make the next push delete one of them from the area. The engine probes the working tree when a copy opens (a
  `.opsync-<hex>.tmp` file looked up under its upper-case name; a failed probe is tried once more, and when that
  fails too the copy is taken as case-folding, the safe side, until it opens again and probes anew) and on a
  folding host keeps a case-folded view of the placed remote paths (each segment lower-cased). A remote path whose
  folded spelling, or that of a directory above it, belongs to a placed path spelled differently is a **case
  twin**: it is skipped (`sync.entry_skipped`, counted in `Skipped`), never materialized and never indexed, so no
  push deletes it and no conflict copy is made. The first spelling placed keeps its place (within one pass the
  first in byte order of the full path, so `/A.txt` before `/a.txt` and `/Src/...` before `/src/...`); when it goes
  remotely, the next pull places the other one (a directory twin one pull later, since the old directory goes at
  the end of the pass that deletes it). A remote rename between spellings is applied, since the delete goes first.
  A path in the index is never a twin: an index an older agent (0.41.0) wrote can hold both spellings, and the copy
  keeps the one on disk when it opens and drops the other from the index without a delete push, so the next pull
  skips it as a twin (a spelling that is on disk as spelled is never dropped: two of them mean the host does not
  fold, and all are kept). Children of a dropped directory spelling that are on disk under the kept spelling are
  put once as new paths below it; nothing is deleted or overwritten. A local entry without a base is never taken as
  the base of a remote path spelled differently: its real name is read from its directory, the remote path is
  skipped and the local one is pushed under its own name. Because the host folds case, a workload's write to the
  **skipped** spelling lands on the placed file and is pushed as a change of it; and a local case-only rename
  (`a.txt` to `A.txt`) is pushed as a delete of the old spelling plus a put of the new one
  (`TestCaseTwinSkippedOnFoldingHost`, `TestCaseTwinDirectories`, `TestCaseTwinResolvedWhenOneGoes`,
  `TestCaseTwinDirectoryResolvedWhenOneGoes`, `TestCaseRenameBetweenSpellingsRemotely`,
  `TestIndexedCaseTwinsFromAnOlderAgent`, `TestLocalCaseOnlyRename`, `TestCaseTwinOfLocalFileIsNotItsBase`,
  `TestFoldsCaseProbeFailureLastsOneOpen`).
- **Read-only copies never push** (0555 directories; the grace delete changes the mode first when it is not root, by directory descriptor like the engine's own chmod, so a link swapped in cannot redirect it).
- **Sync state codes** reported per copy: `sync.storage_unavailable`, `sync.read_only`, `sync.quota_exceeded`,
  `sync.too_large`, `sync.stale` (a push that kept losing races, or a mark whose seq fell below a checkpoint
  before the put, `410 area.journal_truncated`), `sync.entry_skipped`, `sync.watch_limited` (a live copy on Linux whose inotify watches ran out, `max_user_watches`, or whose watcher could not start, `max_user_instances`; logged once per copy, changes in the unwatched directories wait for the 60 s rescan), `sync.local_io`, `sync.git_conflict_dropped`,
  `sync.repo_gc_enabled`, `sync.final_push_failed`, `sync.snapshot_limit` (a mark refused at the area's mark
  limit), `sync.marks_changed` (a request planned against marks that changed since), `sync.area_gone` (the area
  was purged on the storage server, `410 area.purged`), `lease_lost`. Only an unreachable server
  (`sync.storage_unavailable`) pauses a copy: the mark limit, changed marks and a purged area are answers, so
  the copy is not paused for them.

**The repository inside the area.** With a repository and a writable owner root (`/me`, or `/project/<name>` for
a project chat), the session's `OP_GIT_URL` repository is cloned **once** to `<owner root>/repos/<name>` and every
session works in its own **git worktree on its own branch**: `OP_REPO_DIR`, `OP_WORKTREE_DIR`
(`<repo>/.worktrees/<key>`) and `OP_BRANCH` (`op/<key>`). The key is the session id, or, for a session that resumes
an ended one on the same repository and ref whose area keys are revoked, the ended session's key, so the resumed
session continues on the same worktree and branch ([Agent Workloads §4.9](agent-workloads.md#49-resume-after-an-end));
the reference image checks out an existing branch without resetting it. The clone is made in a `.opclone-*`
directory (ignored by the sync, so it is uploaded once, renamed) and moved into place only if the repository is
still absent. The broker bearer is **not** written into the shared `.git/config`; it is exported to codex-acp
through `GIT_CONFIG_*`, since a token in a synced file would reach every member. `gc.auto` is turned off in the
shared repository and the engine reports `sync.repo_gc_enabled` when a scan sees a `.git/config` without it
(a dropped `.git/config` conflict can re-enable gc until the next session start). **Known limits:** two hosts
that clone the same `repos/<name>` before either has synced produce a mixed `.git` (per-file conflicts of `.git`
are dropped), and a reader's session, which cannot write the owner root, falls back to the old ephemeral
`/workspace/repo` clone.

**The final push.** Stop order is stop (or kill) the container, **then** push, then remove, then revoke. A final
push that fails is retried with backoff within the grace period (`workload_area_grace_seconds`, default 3600) and
the copy is kept; one **still pending when the ServerAgent restarts cannot be retried**, because the area keys live
in memory only, and the shutdown try (after the containers stopped) is the last chance.

## 17. The agent state area and surviving a ServerAgent restart

An agent keeps its thread in its own state directory (Codex: `CODEX_HOME`, `/home/node/.codex`), and a ServerAgent
restart used to drop every instance and end its sessions `instance_lost`
([ADR-190](../09-architecture-decisions.md#adr-190--agent-sessions-survive-a-serveragent-restart-through-a-state-area-and-session-load)).

**The state area.** A template with `state_dir` set (opt-in; the column default is `''`, the editor suggests
`/home/node/.codex`; an absolute clean path that is not `/` and not `/workspace`, `/proc`, `/sys` or `/dev`)
gets, per session, a **hidden, exclusive area**: `owner_kind` `session`, owner id the session id, scope `state`,
display name "Agent state". It has **no root**: no tool, panel, listing or member ever sees it (the sync chip
shows it only while it has a problem). It is mounted at exactly `state_dir`, synced `interval` every 30 s plus a
final push, carries no snapshot marks, counts against the user's quota, and is soft-deleted by the sweep with the
session's chat, or once the session ended and its area keys were revoked and its chat does not keep it for a resume
([§10](#10-deletion-and-purge) and the lifetime rule below). The mount policy ([ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself))
still refuses every mount that is not a directory the ServerAgent created under `workload_areas_dir`; the state
area's source may mount at exactly its `state_dir`.

**The lease keeper.** The state area is written under a lease held as `<workload server id>/<agent session id>`
(`lease_holder` in the entry). The keeper renews every 10 s with a TTL of 30 s; a lapse **regains** the lease
under the same holder, with a backoff (the renew period, doubling, capped at twice the TTL), pulls first, then
pushes again, **only if the lease merely ran out (the epoch is unchanged)**. When the epoch moved (a break,
another holder's acquire or release, a later run of the same holder) the keeper gives up for good: the copy shows
`lease_lost`, pushes stop, the final push fails and the copy is kept for the grace period. A session that starts
while the area is leased by another run is refused with `503 area_leased` (the hub ends it `agent_error`, "the
agent state is held by another run of this session").

**Survival.** A session whose template has `state_dir`, whose current template still has the same `state_dir`,
with the files module and `area_sync` on its server, and that has a live state area, is **re-dialled** with the
same environment and areas after a ServerAgent restart (a new boot id) or after a change of the container definition
(the drop hook now carries `deleted`: a changed definition marks its sessions, a deleted one still ends them
`instance_lost`; the mark expires after 5 minutes), and runs ACP `session/load`. A session without a state area, or
whose conditions do not hold, ends `instance_lost` as before. A live-recovery redial that reaches a new agent
process recovers through the state area too.

**Lifetime and hand-over.** An ended agent chat resumes in a new session from the agent's state by **handing the
state area over** ([ADR-204](../09-architecture-decisions.md#adr-204--an-ended-agent-session-resumes-by-handing-its-state-area-to-the-next-session),
[Agent Workloads §4.9](agent-workloads.md#49-resume-after-an-end)). When the instance's areas are built for a session
with `resume_mode` `state`, the gateway moves the source session's live state area to the new session before it
ensures the area: one conditional update of `owner_id` (`ReassignLiveFileAreaOwner`, owner kind `session`, scope
`state`, the live row only; in every store driver). It reports whether a row moved, so a retry (the
`instance_env_required` path) moves nothing and finds the area already owned; a new owner that already holds a live
state area is a conflict and keeps its own. The area keeps its id, data key, content, quota accounting and
storage server; only the owner changes, so the lease holder (`<workload server id>/<new session id>`), the area
secret, the survival check, the sync chip and the sweep key on the new session with no further change. The
previous holder has released the lease after its final push, or it runs out within the 30 s TTL; the new session's
dial retries `area_leased` for up to 45 s.

The sweep keeps a terminal session's state area while its chat keeps that session as its resume point: the chat
binds the session and the session is a resume source (ended `idle`, `max_duration` or `user_stopped`, or a failed
state resume) with an agent session id, or the chat binds a session whose `resumed_from` is this one with
`resume_mode` `state` (the gap between binding and the hand-over, and a resume that failed before it). So kept state
lives **as long as the chat binds it**; a deleted chat, a deleted session row (its template or its parent token
deleted: `parent_token_id` cascades, so deleting the token deletes the chat's agent memory) or a new session that
did not take the area over releases it to the sweep, and the 7-day purge follows. There is no chat archiving yet.
The resume's path through the real area sync (interval sync and final push of the state directory, then a pull
into a new instance) has not run on real hardware
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**The sync chip.** `GET /api/portal/chats/{id}/sync` returns one entry per root of the chat's live session
(`{root, kind?, mode, path, rtt_ms, pending_local, last_push, last_pull, conflicts, paused, error}`), read from the
agent router (`GET /c/<id>/u/<key>/areas`) for any reader of the chat, empty without a live session or when the
router cannot be asked, needing the agents module. The session owner's own `/me` roots are hidden from other
readers of a shared project chat. The portal polls it every 10 s while the session is live and shows a chip per
root (mode, direct or relay, RTT, pending, conflicts, paused, error) and an **"Agent state"** chip when the state
area has an error or is paused. **Not yet run for real:** survival has never been exercised end to end with a real
ServerAgent restart and a real codex `session/load` ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

## 18. Workload volumes

A workload container (an MCP server, a web UI, anything on a workload server) can declare **persistent
volumes**: directories that survive a restart, a recreate and a move to another server, kept in an exclusive area
on a storage server (#509; the definition, API and document are in
[Workload Containers §13](workload-containers.md#13-persistent-volumes)). The ServerAgent keeps a working copy on
its disk and bind-mounts it into the container; it never builds over a network file system, and a volume's
content is not readable by the gateway except for an admin restore ([§19](#19-restore-lease-break-and-moving-a-container)).

**Areas.** A volume's area has `owner_kind` `workload`, owner id `<container id>` for a single-instance
container or **`<container id>/<user id>`** for a per-user MCP server (the volume follows the user, not the
instance key: a credentials-version, e-mail, display-name, group or identity-mode change gives the user a new
instance but the same volume), scope `volume` with the volume's name as scope reference, mode `exclusive`,
display name "Workload volume", on the default storage server with the user quota. A secret with principal
`workload:<owner id>` (rw) is minted for it. The area is created when the volume first runs and **outlives restarts
and spec changes**: a volume removed from the definition keeps its area until the container is deleted, and
re-adding the name finds it again. The sweep ([§10](#10-deletion-and-purge)) soft-deletes it when the container is
gone or, for a per-user volume, when its user is.

**Holders and leases.** The lease holder is `<workload server id>/<owner id>` for a single-instance container and
`<workload server id>/<container id>/<user id>/<instance key>` for a per-user instance, composed by the gateway so
it is stable across a ServerAgent restart. A single-instance container's volume entries (with the DEK, the area id,
the secret, the targets, the relay URL and the lease holder) are in the **workload document**; a per-user
container's definition carries settings only, and each instance gets `kind: "volume"` entries in
`X-OP-Instance-Areas` (built lazily, only on the `instance_env_required` retry, writer `volume <name>`). A DEK of a
declared single-instance volume is therefore **on disk** in the agent's document cache (the DEK and the bearer
sealed by an agent-key subkey, the key on the same host) and in its memory, not in memory only. An
**admin-stopped** container (`admin_state` `force_stopped`, or mode `manual` without `force_running`, the cases
the agent cannot start from by itself) is sent **without** the DEK, secret, targets and lease holder; its entries keep
the area id, so the spec hash and the retained copy do not change. The agent refuses a start from such an entry as
`volume_unavailable`; the admin start changes the admin state, which pushes a new document with the keys, and a
set that is already open (a stop in progress) keeps the keys it opened with, so a final push is not cut. An
`always`, `pinned` or `on_demand` container that is merely down restarts without a gateway round trip and keeps its
keys ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

**Start.** The ServerAgent acquires the lease **before** it creates the container. A lease held by another run
refuses the start as `volume_leased` (retried with the usual backoff within twice the lease TTL, since a moved
container's old server may still be doing its final push, then surfaced); an unreachable storage server or a
document volume without an area is `volume_unavailable`; an agent without `workload_areas_dir` is refused
`volumes_unsupported` (`not_permitted`). It restores the area into
`<workload_areas_dir>/<container or instance id>/<area id>/vol`, bind-mounted read-write at the volume's
`mount_path`, with a staging copy beside it in `work/`: a **reflink copy via `FICLONE` on Linux** where the file
system supports it, else a plain copy; never inside the mount.

**Modes and owners** ([ADR-191](../09-architecture-decisions.md#adr-191--area-entries-carry-an-optional-file-mode-and-owner-for-volumes)).
A volume's copy keeps the mode of every file and directory (permission bits with setuid, setgid and sticky) in its
area entries, and its numeric owner when the agent may chown (root or `CAP_CHOWN`): a chmod or chown alone is a
change that is pushed, and a restore, a move or a new working copy materializes them (a directory's mode is set at
the end of the pull, so a `0500` directory is still filled). The staging copy carries both in each direction, and a
file whose content is unchanged gets a new mode or owner in place. A local change of the mode or owner alone counts
as a local change: with a remote content change of the same file the pull makes a conflict copy (it holds the base
content with the local mode or owner), and a remote delete keeps the file, which is pushed back. A pulled owner is
applied best effort: where chown fails although the agent may chown (root-squashed NFS, some FUSE file systems),
the next scan sees the local owner differ from the recorded one and pushes the agent's owner over it, once per
entry (a degradation, not a loop). At **every start** each entry whose area entry has **no** owner is chowned to
the image's numeric `User` (`uid` or `uid:gid`), else left as it is (a named user in the image resolves to root);
an entry with an owner keeps it. An entry is written with an owner the first time the volume pushes it, so a change
of the image's user later reaches only entries without one. A kept working copy whose index adopted the old user as
the owner of such entries is the exception: the start chowns them to the new user, the next scan sees them differ
from the index, and each is pushed once, metadata-only; from then on it carries an owner and no longer follows a
later change of the user. **Upgrade (a bounded backfill):** a working copy whose index predates this records no
modes or owners. Its first scan takes an entry whose local mode and owner are what a materialization would give
anyway (`0644`, `0755` with the exec bit, `0755` for a directory, owned by the image's numeric `User` or, without
one, the agent's own user) into the index without a push; every other entry (a `0600` key, a `0700` directory, a
file the entrypoint chowned, every entry of a container that runs with umask `002` and so makes `0664` files and
`0775` directories) is pushed once, as a metadata-only put that reuses the entry's chunks and reads no content. A
pulled entry without them (an older writer's) is materialized with those defaults and adopted the same way, so the
image's user given after the pull is not pushed back. The owner half waits for the image's user: a push before the
start learns it (a start that fails between the pull and the container create still pushes when it closes the
volume) neither adopts nor pushes the owner of an entry that records none, and settles only its mode. A directory
the copy makes gets `0755` (or its own mode) whatever the agent's umask, as a file gets its mode, so a host's umask
never reaches the area. **The volume's root directory** (the mount point itself) keeps no mode or owner: the area
has no entry for `/`, the mirror skips it, a new `vol/` is made `0755` whatever the agent's umask (an existing one
keeps the mode the container gave it) and the start chowns it to the image's numeric `User` like any entry without
an owner. The ServerAgent must run as root or hold `CAP_CHOWN`, `CAP_DAC_READ_SEARCH`, `CAP_DAC_OVERRIDE` and
`CAP_FOWNER`; without them it does not declare `workload_volumes` (it still declares `area_sync`) and refuses a
container with volumes.

**The snapshot cycle.** Every `sync_interval_seconds` (default **60**, 10 to 86400): run the volume's
`pre_snapshot` command in the container (its non-zero exit is logged and the cycle goes on; it is bounded by the
smaller of 10 minutes and the interval, and one that outlives the bound keeps running while Docker reports it
running, so no second one starts: sync state `volume.pre_snapshot_running`; one whose state Docker cannot report
counts as still running), **`docker pause` the container** (unless `pause` is false), copy the changed files into
the staging tree, **unpause**, push from the staging tree, then put an auto mark at the pushed head with state
`paused` (`torn` when `pause` is false or the pause failed). A failed mark is retried at the next interval; a
container that stays paused after the retries is stopped as a crash with reason `volume_unpause_failed` (the backoff
restarts it). A stage that fails (a directory or file the agent cannot read is kept in the staging tree, never
pruned) **never pushes**: neither the interval push nor the final push, the set stays pending and is retried, and the
sync state shows `volume.stage_failed`. Other codes: `volume.pre_snapshot_failed`, `volume.pause_failed`,
`lease_lost`. Volumes sync every file (no default ignore list).

**Stop.** The loops stop, `docker stop`, the final push, an auto mark `clean`, release, remove.

**Never adopted.** After an agent restart a container with volumes is **not adopted**: the restarted agent holds
no lease for it, so it unpauses it (a snapshot may have left it paused), stops it and removes it, and the next start
acquires the lease and opens the working copy again. A container that crashed while its copies' final push is
still pending is reported `stopping` (not `crashed`) until the copies are closed, so the gateway's instance-lost
hook does not break the lease of a push in flight.

**A lost lease is never taken back.** When the renewals fail for the whole TTL the run's epoch is gone: the
container stops with reason `volume_lease_lost` (counted as a crash, so the backoff may restart it) and the
working copy is **kept** and continues from the working tree at the next start.

**Retained copies.** A volume's area directory carries a marker `.opvol-retained` **from the moment its copy
opens**: the open writes it, every interval of the snapshot loop refreshes it (one synced write per interval), and
**only a clean final close removes it** (a successful final push with nothing pending). So a **crash** of the agent
or the host keeps everything written to the volume, changes after the last interval push included. A final close
that cannot push (lease lost, grace over, given up for a new instance key, a final push that failed at an agent
shutdown) keeps the marker when the copy holds changes the area lacks (a stage brought something new, `work/` has
unpushed changes, or the stage failed) and removes it otherwise. The marker is written to a temporary file,
synced, renamed and its directory synced. The copy is then kept past the grace
period as long as the definition and its area stay in the workload document, and the next start (or another
instance key of the same definition with the same area) moves it over and pushes it. Retention is **bounded**:
the document's container entry lists `volume_area_ids` for **every** container once file areas are usable (`[]`
for none, also after all volumes were removed or the last area was discarded; omitted past 256, without usable
file areas, or when the areas cannot be read, then the agent keeps by age only). The gateway reads all workload
volume areas once per document and groups them by container, and a read error is logged and does not fail the
document. The agent deletes a retained directory whose area is no longer listed, whose definition left the
document, or whose marker was last refreshed more than **7 days** ago, checked at every document, when a
definition is forgotten and hourly. The marker holds the generation of the newest `restored` mark the copy saw;
at start a kept copy is dropped (warning log and volume problem `volume.retained_dropped`) only when the area
has a `restored` mark with a **higher** generation, so a copy never undoes an admin restore, while a copy opened
after a restore keeps its changes. The marks are compared **after the lease is acquired** (a restore holds the
lease while it runs), so a restore that finishes while the start waits for the lease is seen: the kept copy is
then dropped and the working copy opened again from the restored area.

**Per-user instances and the same volume.** An instance start whose volume area another local instance of the same
definition still holds stops the old one first (stop, final push, clean mark, release) and answers
`503 instance_stopping` so the gateway retries; an old instance on **another server** keeps the lease, so the new
start fails `volume_leased` until the old instance idles out (accepted limit), and a lost per-user instance waits
out the lease TTL while its siblings keep the container active.

**Moving a container.** The old server releases (or its lease is broken, [§19](#19-restore-lease-break-and-moving-a-container))
and then the new server acquires; the old server's late appends and renewals are `files.leased`
(`TestMovedContainerFencesOldServer`). A remote takeover waits as `volume_leased` meanwhile.

**A failing final push is shown.** While a container's own set has a failed final push, its report entry carries
`sync: "sync.final_push_failed"` next to state `stopping` and the reason (for example `image_not_allowed` of a
container blocked while it ran); a container removed from the document (moved or deleted) and still closing carries
it too. Only a final push that was made and failed counts: a set still pending because its container could be
neither stopped nor removed (nothing may push past it) reads `stopping` without the code until the container is
gone and its push is made. A start refused `volume_leased` reports `lease_holder_server`: only the part of the
holder before its first slash, the holding server's id, never the container, user or instance key behind it (the
storage server's `409 area.leased` body names the holder; the agent cuts it, so a gateway restore's
`gateway-restore/<job>` reads `gateway-restore`). The portal shows the server's name in the container row to a
caller who may see that server, a neutral holder to anyone else, and an admin restore as such
([Workload Containers §13](workload-containers.md#13-persistent-volumes)). For a **moved** container a failed final
push on the old server is retried until the area grace (1 h), and the new server stays `volume_leased` meanwhile;
the old host's definition has left its document, so the grace delete keeps nothing and **the unpushed changes are
deleted there**. `break-lease` ([§19](#19-restore-lease-break-and-moving-a-container)) gives the same outcome at
once: the old push is fenced and the new server starts from the area's last pushed state.

**Document budget.** The workload document counts a per-user definition's volumes as settings only. It reserves
256 volume area ids for a per-user definition and, for a single-instance one, one per declared volume (or its live
volume areas, when a renamed volume's old area is still live).

## 19. Restore, lease break and moving a container

An admin restores a volume without ever reading a file: the routes work **on workload volume areas only** (any
other area, a soft-deleted or an unknown id is `404 files.not_found`; a non-admin is `403`), run as the system, and
never carry a mark's label. They sit below `/api/admin/files/areas/{id}`:

| Route | Meaning |
|---|---|
| `GET .../snapshots` | the marks, newest first: `{"data":[{seq, time, kind, state}]}` |
| `POST .../restore` `{seq, into, accept_torn}` | restore the area, or copy it into a new volume |
| `POST .../break-lease` | end any lease and answer `{"epoch"}` |

**Choosing the state.** Restore picks the newest mark with a seq at or below the requested one and **uses that
mark's seq** (the answer carries it as `seq`); no such mark is `404 files.not_found`. A mark whose state is `torn`
is not restored unless `accept_torn` is true: the answer is `200 {"restored": false, "warning": "may_be_torn",
"suggested_seq": <newest clean or paused mark at or below seq, omitted if none>}`; with `accept_torn` it runs and
still carries the warning.

**In place** (`into` empty). Refused `409 files.leased` while any holder holds the lease **or** the agents' last
reports show the container (or any per-user instance) starting, running or stopping on any server, even with a
free lease (a holder that lost its lease may still write). Otherwise the gateway acquires the lease itself as
holder **`gateway-restore/<random job id>`**, renews it every 10 s (TTL 30 s), runs `RestoreAt` on `/` fenced by
that epoch and releases; the epoch advances, so a container that starts later gets a newer one. The restored head
is then marked with a **named `restored` mark**; only the newest restore stays named, an older restored mark
becomes an auto mark under retention ([§15](#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)), and
at the mark limit an auto mark is thinned to make room. A mark step that fails
after the restore succeeded answers `200` with `mark_failed: true` (the portal shows a warning toast): the
restore happened, but a working copy kept from an older run might still be merged over it. The mark is retried
once, while the restore's lease is still held, before `mark_failed` is answered.

**Into a new volume** (`into` a volume name, `^[a-z0-9][a-z0-9_-]{0,62}$`, else `400 workload.volume_invalid`). The
gateway creates an empty exclusive area for the same owner (a live duplicate is `409 files.conflict`; the UI notes
that an earlier restore may have finished after the request was lost), leases it as `gateway-restore/<job id>` and
streams the state at the seq into it (`CopyAt`: the tree is built once, then file by file, one file in flight,
**nothing on the gateway's disk**, at most 100,000 entries else `files.too_large`, keeping the exec bit, mtime,
symlinks and the modes and owners of files and directories); a failed copy releases the lease and soft-deletes the new area. The source needs no lease, and **the
container's spec is not changed**: the admin adds the volume. (The 100,000 bound is checked after the tree is
built: a checkpoint is a sealed document with no entry count in a header.)

**The job outlives the request.** A restore runs on its own context (the request's, without its cancellation, a
1 hour bound, the area caller kept) and clears the HTTP write deadline, so a client that disconnects or a slow
restore never cuts an in-place restore in half.

**Break.** `POST .../break-lease` ends any lease (an unconditional break). A running container's next renewal is
refused; it stops as `volume_lease_lost`. The answer is `{"epoch"}`. There are no audit entries (the sibling area
routes write none); the gateway logs the admin id, the area and the seq at info level.

**Instance lost.** When a workload server's report shows a container that had been active there now `crashed`,
`start_failed` or `not_permitted`, or missing from a **complete** report (one that dropped no entries), the gateway
breaks the volume leases that instance held, so the restart elsewhere does not wait out the TTL. The hook reads
each volume area's lease and **breaks only a lease held by that server's own holder**
(`<serverID>/<owner id>`, or `<serverID>/<container>/<user>/` for per-user), and only with a **compare-and-break**
on the epoch it read, after re-reading the server's current report. It needs the container to be **still listed on
that server**: a moved or deleted container leaves the old server's document, the old agent stops reporting it at
once, and its old run makes the final push under its own lease; a break would fence that push, so the hand-over
of a moved container is the old server's release, or the lease TTL. A clean stop never fires it (the run released
its volumes). An agent keeps reporting a container removed from the document, whose areas are still open, as
`stopping` until the areas are closed.

## 20. Operator notes and known limits

- **Back up the capture key.** Losing it loses every area ([§3](#3-keys-and-what-storage-sees)); the storage
  server cannot help, because it never had a key.
- **Files refuse a volatile store.** Without a capture key, or on the memory driver, `409 files.key_required`.
- **One areas directory per storage agent** (`storage_areas_dir`); a server without it declares no `area_store`
  and receives no areas. With it, a ServerAgent 0.41.0 or later also declares **`area_exclusive`** (its store
  takes exclusive areas: leases, fencing epochs, snapshot marks, the lease break). Volumes and state areas are
  placed only on a default storage server that declares it: without it a definition with volumes is refused
  (`409 workload.volumes_unavailable`) and an agent session starts without its state area (logged), because an
  older store ignores the exclusive flag and would not fence a second writer. A workload server needs
  `workload_areas_dir` for `area_sync` (agent sessions) and `workload_volumes` (volumes, which also need root or
  the four capabilities of [§18](#18-workload-volumes)).
- **Plaintext working copies.** A working copy on a workload server's disk is **plaintext** (a session's roots, a
  volume's files, a retained copy of up to 7 days) and its DEK is in the agent's memory while an instance needs
  it; a single-instance volume's DEK and bearer are also in the agent's on-disk document cache (sealed by an
  agent-key subkey on the same host) unless the container is admin-stopped ([§18](#18-workload-volumes)). The
  areas directory should be owned by the agent and on an encrypted volume where that matters
  ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- **A compaction holds the area lock** of the storage server for its segment rewrites, so appends and reads of
  that area wait; it runs at most hourly per area and rewrites only the segments that hold a truncation edge or
  a dropped entry, each at most 64 MiB.
- **The 30-minute re-check can fail a write** whose earlier chunks vanished ([§7](#7-compaction-retention-and-garbage-collection)).
- **A soft-deleted area is not restored**, and an area **cannot be moved to another storage server** yet
  (issue #544): a server that holds areas cannot be opted out, lose its role or be deleted
  (`409 files.server_in_use`).

**Known limits that remain.**

- **The transfer document and the report can exceed the 1 MiB frame** at about **5,000 areas per storage server**
  (about 170 bytes per grant, 200 per report row); neither list is paged yet. Session state areas and volume areas
  now count against this, so the number of agent sessions and volumes sets it too.
- **Moving an area between storage servers** is not built (#544).
- **Group conversations and sub-chats** are later work that this model must not block.
- **A tree ahead of the server is detected by seq alone.** A storage server rolled back to an older state that then
  grows past the cached tree's seq is not noticed; the compare and swap still prevents a silent loss, because a
  write against a head the client does not see is refused.
- **Two hosts cloning the same repository** into one shared area before either has synced produce a mixed `.git`
  ([§16](#16-agent-working-copies)).
- **Darwin ServerAgents have no change watcher** in live mode: a local edit reaches the area with the 60 s rescan.
- **A case-insensitive working copy holds one of two case twins** ([§16](#16-agent-working-copies)): the other is
  skipped (`sync.entry_skipped`) and is not visible to the workload until the placed one goes. The folded view
  lower-cases each segment (`strings.ToLower`); it is not full Unicode case folding, and darwin's Unicode
  normalization (NFC and NFD spellings name one file) is not folded at all. A pair the file system folds and
  `strings.ToLower` does not is caught only by the real-name check, that is while the placed spelling is on disk
  (`TestNormalizationTwinCaughtByRealName`).
- **inotify limits are shared by every process of the agent's user** (`max_user_watches`, `max_user_instances`, 128 by
  default, one instance per live copy). When they run out, live copies report `sync.watch_limited` and fall back to
  the 60 s rescan for the unwatched directories; raise the sysctl to restore the 200 ms latency.
- **A final push still pending when a ServerAgent restarts cannot be retried** for an agent session's copies (the
  area keys live in memory only); a volume keeps its retained marker and data and pushes them at the next start.
- **A volume's root directory keeps no mode or owner** ([§18](#18-workload-volumes)): the mount point comes back
  `0755`, owned by the image's numeric `User` (else the agent's user), whatever the container set on it. An image
  that needs another mode or owner on the mount point itself sets it in its entrypoint. An **older gateway's
  restore** drops the modes and owners of the entries it restores (they fall back to `0644`, `0755` and the
  image's user).
- **A storage-agent outage longer than the lease TTL (30 s) stops every volume container** of that storage server
  with `volume_lease_lost`: a lapsed lease ends the run (the backoff restarts the container once the storage
  server answers again).
- **Not yet run on real hardware** ([#562](https://github.com/JL0R/op-ai-gateway/issues/562)): `FICLONE` on
  btrfs/XFS, the real Docker pause, unpause and exec of the snapshot cycle, survival across a real ServerAgent
  restart with a real codex `session/load`, and the resume of an ended agent chat through a handed-over state
  area ([§17](#17-the-agent-state-area-and-surviving-a-serveragent-restart)). The tests drive a fake engine and the cross-process contract tests of
  build tag `e2e_area`.
- **A moved container's failing final push costs up to an hour and then the data.** The old server keeps
  retrying it until the area grace (1 h) while the new server is `volume_leased`; at the grace the old host deletes
  the unpushed copy. The portal row names the holding server; the old server's own report carries
  `sync.final_push_failed`, but the gateway has no container row for a container that left that server's document,
  so no portal screen shows it, only the agent log ([§18](#18-workload-volumes)); `break-lease` ends the wait at
  once with the same loss.
  A push that cannot heal (an unreadable file, quota) is not given up earlier.
