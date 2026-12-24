# File Areas: Encrypted Files on Storage Servers

A **file area** is an encrypted, deduplicated, versioned file store that lives on a storage server. The
gateway owns the keys and decides who may use an area; the storage server holds only ciphertext and
cannot read a name or a byte of content. This chapter describes what phase 1 of the file areas
builds: the storage-side store and its routes, the key scheme, the gateway's area client with conflict
copies, compaction and garbage collection, the module switch, placement and quotas, deletion, and the
rule that portal chats are never captured.

Decision records:
[ADR-180](../09-architecture-decisions.md#adr-180--file-areas-are-an-encrypted-chunk-store-with-a-compare-and-swap-journal-on-storage-servers)
(the chunk store and journal),
[ADR-181](../09-architecture-decisions.md#adr-181--per-area-data-keys-derived-with-hkdf-storage-sees-ids-sizes-and-timing-only)
(keys and what storage sees),
[ADR-182](../09-architecture-decisions.md#adr-182--concurrent-writes-become-conflict-copies)
(conflict copies) and
[ADR-183](../09-architecture-decisions.md#adr-183--portal-chats-are-never-captured)
(portal chats are never captured).

**What phase 1 is, and is not.** Phase 1 ships the foundation and the rules that must hold before any file
content can reach a model: the storage listener's area routes (ServerAgent 0.40.0, feature `area_store`), the
`areacrypt` and `areas` packages, the tables, the module switch and placement settings, the admin area
list, the files loop (sweep, compaction, GC, purge) and the capture exemption. It ships **no way for a user
to read or write a file**: there are no chat tools, no file panel and no upload or download endpoints, and
nothing in production code creates an area yet (`EnsureUserArea` has no caller outside its tests; the first
callers are the phase-2 file tools). The area client is exercised in production only by compaction and
purge, and by a contract test that runs it against the real ServerAgent store. Users see chat groups
through the API only, and the admin sees the settings and the area list ([§13](#13-phases-2-to-5-not-yet)).

## 1. Intent

Portal chats, projects and workload agents are to get files that live on a storage server, encrypted:

- a portal chat works with files on its own, without an agent;
- agents work live on the same files;
- workload containers get persistent volumes (#509).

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

An **area** is one store with one data key, one quota and one home storage server. In phase 1 every area is
owned by a user (`owner_kind` `user`; the owner id is the user's id) and has one of three **scopes**:

| Scope | `scope_ref` | Meaning | Root in a chat's file tree |
|---|---|---|---|
| `all` | empty | the user's own files, visible to all their chats | `/me` |
| `group` | a chat group id (`cgr_…`) | the files of one chat group | `/me/groups/<group name>` |
| `chat` | a chat id | the scratch area of exactly one chat | `/chat` |

There is at most one **live** area per owner, scope and reference (a partial unique index on the rows that are
not soft-deleted). An area id is `far_` plus 32 lowercase hex characters. `file_areas` and
`file_area_secrets` hold the bookkeeping and the sealed key material, `chat_groups` and `chat_group_members`
the groups ([Data Model](../reference/data-model.md#file-areas)). The rows carry a generic name ("User
files", "Group files", "Chat files"), never a chat title or a group name.

**Roots.** A chat sees `/me`, one `/me/groups/<name>` for each group it belongs to, and `/chat`
(`Service.ChatAreaRoots`). A group name becomes a path segment with `/` and control characters replaced by
`_` (a name of only dots becomes underscores), and two groups that would collide get a ` (2)`, ` (3)` suffix in
name order. The tools of phase 2 resolve roots to area ids, so a model never sees an id.

**Chat groups** are a user's own named sets of chats that share one group area. A chat can be in several
groups; a group may hold only chats of its owner. The name is trimmed, 1 to 80 characters without control
characters, unique per user. Group endpoints answer a group of another user exactly like an unknown id
(`404 chat_groups.not_found`), and a chat that is not the caller's like an unknown one
(`404 chat_groups.chat_not_found`), so nothing leaks about other users' ids. Deleting a group deletes the
group first and soft-deletes its area after it; a failure between the two leaves an orphan that the sweep
catches ([§10](#10-deletion-and-purge)).

**Project chats** (phase 3) belong to a file project: `chats.project_id`, `shared` and `creator_user_id`, with
`user_id` staying the creator. A writer or the owner starts one, private or shared. Every project chat needs a
current membership of its live project (`Service.chatAccess`, the one check every chat operation goes
through): a private chat is its creator's alone, a shared one is read by every member and written by writers
and the owner, and a creator who leaves loses their private chats while their shared ones stay with the
project. No admin bypass exists. A shared chat runs one turn at a time (the run registry is keyed by chat id);
each turn runs as the member who writes it, with that member's roots (their own `/me`), tools and grants, and
the chat's run-as token only on the creator's turns. The tool approvals of a turn are its writer's. A save
needs the `updated_at` it was based on, so one member's change is never silently overwritten (`409
chat.stale`). A shared agent chat takes prompts from its creator only ([API Surface](../reference/api-surface.md)).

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
| `POST /journal` `{"entries":[…]}` | rw | `200 {"seq","time"}`, or `409 {"code":"area.conflict","conflicts":[{"file_id","head_version_id","deleted"?}]}` |
| `GET /journal?from=&limit=` | ro | `{"records":[…],"head_seq":H,"oldest_seq":O}`; `410 area.journal_truncated` for a `from` before the oldest record |
| `GET /journal/stream?from=` | ro | NDJSON: every record from `from` on, then each new record; `{"heartbeat":true}` every 15 s; a final `{"code":"area.journal_truncated"}` line if compaction passes the reader |
| `PUT /checkpoints/{seq}` | rw | `204` |
| `GET /checkpoints/latest` | ro | the sealed body and the header `X-OP-Area-Checkpoint-Seq`; `404 area.checkpoint_not_found` |
| `POST /compact` `{"truncate_through_seq":N,"drop":[{"seq","file_id","version_id"}]}` | admin | `204`; `409 area.no_checkpoint` when no checkpoint exists at N, `409 area.drop_head` for an entry that is a file's current head |
| `GET /usage` | ro | stored bytes, chunk count, head seq, oldest seq, checkpoint seq, entries since the checkpoint |
| `DELETE /` | admin | `204`, the purge |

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
| `area.no_checkpoint`, `area.drop_head` | 409 | a refused compaction |
| `area.journal_truncated` | 410 | a read from before the oldest record |
| `area.purged` | 410 | the area was purged and stays refused until it leaves the grant |
| `area.checkpoint_not_found`, `area.chunk_not_found`, `area.not_found` | 404 | the thing, or the route, does not exist |
| `area.method_not_allowed` | 405 | another method would match |
| `area.corrupt`, `area.internal` | 500 | a damaged store, or any other failure (logged without a path) |
| `area.unavailable` | 503 | the store is closed |

**The gateway client** maps them to its own codes ([§6](#6-compare-and-swap-and-conflict-copies)): `403` is
`files.read_only`, `507` is `files.quota_exceeded`, `413` is `files.too_large`, and everything else that
means "cannot serve this area right now" (a `401`, a purged area, a timeout, any `5xx`, an unreadable answer,
a stalled or unreachable server) is `files.storage_unavailable`. A request that makes no progress for 60 s is
cut. The client dials with the listener's transports and trust model (TLS verified against the system roots
plus the gateway CA bundle for the server's certificate domain, plaintext only over the mesh or loopback), no
proxy and no redirects.

## 6. Compare and swap and conflict copies

`internal/areas` is the gateway's client. It keeps a **live tree** per area in use: the newest checkpoint plus
the journal after it, kept current by a subscription (reconnecting with a 1 s to 30 s backoff, ending a stream
that is silent for 45 s). A tree that cannot follow (the journal was compacted past it, or a record fails to
open) is dropped, and readers wait for a reload from the newest checkpoint instead of seeing a stale or
partial one. The cache is **in memory only**: at most 32 trees (the least recently used goes), idle trees leave
after 10 minutes, and a 64 MiB LRU of opened chunks. It writes nothing to disk.

**Paths.** A path is absolute and `/`-separated, valid UTF-8 without control characters, with no `.`, `..` or
empty segment and no trailing `/`; each segment is at most 255 bytes and the whole at most 4096. Names are
case-sensitive and kept byte-exact, nothing is normalized. A violation is `files.invalid_path`. **Composed
paths are validated too, before any journal entry is appended**: a conflict copy's name and every destination
of a move go through the same check, so a name that would grow past the limits is refused instead of written.
A file whose sealed entry payload could exceed 1 MiB (about 15 GiB of content, that many chunk ids) is refused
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

**Gateway error codes.** The client's errors are mapped in the gateway's shared error map, one status each:

| Code | Status | Meaning |
|---|---|---|
| `files.invalid_path`, `files.invalid_range` | 400 | a path that fails the rules above; a negative offset or length |
| `files.read_only` | 403 | the caller's access to the area is read-only |
| `files.not_found` | 404 | no such file or folder, or no such area, group or chat for this user |
| `files.exists`, `files.stale` | 409 | the path is taken; the base version is no longer the head |
| `files.too_large` | 413 | beyond the payload limit, or refused by the server as too large |
| `files.quota_exceeded` | 507 | the area's quota is used up; reads keep working |
| `files.storage_unavailable` | 503 | the storage server cannot serve the area now |
| `files.module_disabled`, `files.key_required`, `files.no_storage_server`, `files.server_in_use` | 409 | the module is off; no capture key or a volatile store; no eligible default server; the server still holds areas |
| `files.default_server_not_allowed`, `files.quota_invalid` | 400 | a settings value that is refused ([§9](#9-the-module-switch)) |
| `chat_groups.not_found`, `chat_groups.chat_not_found` | 404 | not the caller's, or unknown |
| `chat_groups.name_taken` | 409 | the user already has a group of this name |
| `chat_groups.name_invalid` | 400 | not 1 to 80 characters without control characters |

In phase 1 no endpoint returns the client's own codes (`invalid_path`, `invalid_range`, `exists`, `stale`,
`read_only`, `quota_exceeded`, `too_large`, `storage_unavailable`) yet; they are mapped now so the phase-2 file tools answer with one
status per code.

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
`409 files.no_storage_server`. Saving the settings checks the default (it exists, has the storage role and
`files_allowed`; `400 files.default_server_not_allowed`) only when the default changes or files is being
switched on, so a default that dangles never blocks switching files off or changing the quota. A server is
eligible only after an admin ticks **files allowed** on it (`ai_servers.files_allowed`, storage servers only).

**Moving an area to another storage server is not in phase 1.** Because of that, a server that holds areas
(live or soft-deleted) refuses to be opted out of files, to lose its storage role, or to be deleted:
`409 files.server_in_use`. Moving becomes its own follow-up; until then an admin cannot drain such a server.

**Quotas.** `files_user_area_quota_bytes` (default 10 GiB, `0` is unlimited) is the quota of **each new user
area** and `files_project_area_quota_bytes` (same default) that of **each new project area**, not a total per user or project: a total would need the gateway to split a quota across areas on several servers.
An admin can change one area's quota (`PATCH /api/admin/files/areas/{id}`, `files.quota_invalid` for a negative
value); the new limit reaches the storage server in the next document. The storage server enforces it on stored
bytes after deduplication ([§4](#4-the-on-disk-store)); over quota, writes are refused and reads keep working.

**The transfer document and the reports.** The `storage` section of a storage agent's
[transfer document](storage-servers.md#8-the-transfer-document-and-reports) gains `areas`: for every area on the
server, soft-deleted ones included (so a purge can still authenticate), `{area_id, quota_bytes, keys:[{secret_sha256,
access}]}`. It is sent only to an agent that declares `area_store`, and is empty while the module is off. The
document carries no DEK, no secret and no plaintext. The agent's report carries `areas`: per area stored bytes,
chunk count, head, oldest and checkpoint seq, entries since the checkpoint, or a stable error code. The gateway
records the figures as `used_bytes`, `head_seq`, `entries_since_checkpoint` and `usage_at`.

**What admins see.** `GET /api/admin/files/areas` lists every area, soft-deleted included, as owner id and
display name, scope, storage server, used bytes, quota, `usage_at` and `deleted_at`: **owners, servers and sizes
only, never a group or chat title or a file name**, and never content. It is not gated on the module, so areas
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
it also catches cascades. Each pass of the files loop soft-deletes the live areas whose user, chat or group no
longer exists; deleting a chat group through the API soft-deletes its area at once. A failed read is an error,
never "gone". The sweep runs only while files are ready (the module on, a capture key, a non-volatile store):
without the key the chats fall back to an empty in-memory store, and every chat would look gone. A soft-deleted
area is no longer a live area: it is invisible to its former owner, and a new area
may take its slot.

The **soft-delete window is 7 days**, counted from detection, so at most one pass later than the deletion
itself. There is no restore in phase 1. After the window the sweep purges: it resolves the area (a soft-deleted
one still resolves), asks the storage server to delete it (`DELETE /v1/areas/{area}` with the admin key), then
deletes the row and pushes the document. A failing purge keeps the row, and the pass carries on with the next
area and returns the errors together. The purged area answers `410 area.purged` until it leaves the document,
and its in-memory cache on the gateway is dropped.

## 11. Captures

Payload capture ([ADR-008](../09-architecture-decisions.md#adr-008--payload-capture-opt-in-encrypted-or-volatile-redacted),
[Security §14](security-auth-rbac.md#14-capture-redaction-of-sensitive-headers)) stores request and response
bodies of an exchange for later review. Once a model can read files, a capture would copy those files into an
admin-readable store, so portal chats must never be captured
([ADR-183](../09-architecture-decisions.md#adr-183--portal-chats-are-never-captured)). The one decision,
`Server.capturingEnabled`, returns "no capture" for a principal marked `PortalChat` **before** it looks at the
global switch, the token's flag or `capture_override`.

**Who is `PortalChat`.** The caller is a **portal session**, or an **agent run token of a session started from the
portal** (the run token resolves to its parent token with the mark set from the session's origin). The marker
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

## 12. Operator notes and known limits

- **Back up the capture key.** Losing it loses every area ([§3](#3-keys-and-what-storage-sees)); the storage
  server cannot help, because it never had a key.
- **Files refuse a volatile store.** Without a capture key, or on the memory driver, `409 files.key_required`.
- **One areas directory per storage agent** (`storage_areas_dir`); a server without it declares no `area_store`
  and receives no areas.
- **A compaction holds the area lock** of the storage server for its segment rewrites, so appends and reads of
  that area wait; it runs at most hourly per area and rewrites only the segments that hold a truncation edge or
  a dropped entry, each at most 64 MiB.
- **The 30-minute re-check can fail a write** whose earlier chunks vanished ([§7](#7-compaction-retention-and-garbage-collection)).
- **A working copy of the future agent sync is plaintext on a workload server's disk**; phase 1 has none.
- **Not in phase 1:** moving an area between storage servers ([§8](#8-placement-quotas-and-the-admin-view)), a
  restore of a soft-deleted area, and any user-facing file operation.

**Known limits (phase 1).** Nothing in phase 1 reads trees or calls the client on a user's behalf, so these are
latent; phase 2 must close them before its file tools use the client.

- **A stale tree is served while the subscription is down.** `Stat` and `List` answer from the last tree
  however long the stream has been failing (storage server down, grants revoked).
- **The resolver ignores the caller.** The gateway's area resolver is system-level: it resolves any area id,
  soft-deleted ones included, as writable with the gateway's admin key, with no ownership check. Phase 1 uses it
  only for compaction and purge.
- **A tree ahead of the server is not detected.** When the server's head is below the cached tree's seq (an area
  directory restored from a backup or replaced), the client neither reloads nor reports it, and later writes
  compare against heads it does not see.
- **The transfer document and the report can exceed the 1 MiB frame** at about 5,000 areas per storage server
  (about 170 bytes per grant, 200 per report row); neither list is paged yet.
- **`ReadRange` costs one HEAD per leading chunk not yet cached**, so reading the tail of a multi-GiB file takes on
  the order of a thousand round trips.

## 13. Phases 2 to 5: not yet

Each phase is one pull request, in this order. None of it exists in phase 1.

| Phase | Adds |
|---|---|
| 2. Chat file tools and file view | The built-in MCP kind `builtin_files` (list, stat, read, search, write, edit, mkdir, move, delete), the file panel, upload and download, conflict copies in the UI, browse and restore of earlier file versions. |
| 3. Projects and read-along | Projects with members and roles, project areas and groups, shared project chats with a turn lock, project chats seeing the user's areas. |
| 4. Agent working copies | A sync engine in the workload ServerAgent (`area_sync`): live, interval and start/end modes, ignore rules, path selection by round-trip time, a gateway relay, the mount policy, the git repository inside an area, sessions surviving a ServerAgent restart. The ServerAgent gets a copy of `areacrypt`, checked against `vectors.json`; it must accept the checkpoint `time` field. |
| 5. Exclusive volumes (#509) | Leases with fencing epochs, volumes for any workload container, `pre_snapshot`, retention per area, restore, and moving between servers. |

Group conversations and sub-chats are later work that this model must not block.
