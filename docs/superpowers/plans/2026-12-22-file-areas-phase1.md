# File Areas Phase 1 (store, keys and areas) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Lay the foundation for encrypted file areas.
- Storage ServerAgents serve an encrypted, deduplicated chunk store with a compare-and-swap change journal per area.
- The gateway holds the area keys, places areas, reads and writes them through an area client, compacts them and collects their garbage.
- Users own `all`, group and chat areas and can manage chat groups.
- Portal chats are never captured.

**Architecture:**
- **Storage side.** A new ServerAgent package `internal/areastore` keeps each area on disk:
  - chunks;
  - JSONL journal segments;
  - a heads index;
  - checkpoints.

  It is mounted on the existing storage listener under `/v1/areas/`, and its config arrives in a new `areas` section of the transfer document.
- **Gateway side, crypto and client.**
  - `internal/areacrypt` (leaf, std lib only) derives the keys, ids and seals, and does the keyed FastCDC chunking.
  - `internal/areas` is the area client: tree, read and write, conflict copies, cache, compaction and GC.
- **Gateway side, model.** The portal owns the model (`file_areas`, `file_area_secrets`, `chat_groups`) and the switches. The DEKs are sealed with the capture cipher.

**Tech Stack:** Go 1.25/1.26 (`gateway/backend` module `op-ai-gateway`, `server-agent` module `op-ai-server-agent`), std lib `crypto/hkdf`, `crypto/aes`, `crypto/cipher`, `crypto/hmac`; SQLite/Postgres/memory stores; React + TypeScript + MUI portal (`gateway/frontend`, vitest).

**Spec:** `docs/superpowers/specs/2026-12-22-file-areas-design.md`. Read §2, §3, §6.1–6.4, §6.7 and §9 phase 1 before every task. Section numbers below are the spec's.

**Recon notes** (exact file:line facts, read when a task points there):
- `.superpowers/recon-file-areas-agent.md`, `.superpowers/recon-file-areas-gateway.md` and `.superpowers/recon-file-areas-portal.md`, all in the main checkout `/Users/jlor08/Developer/codex/op-ai-gateway/`.

## Global Constraints

**Repo rules**
- Work only on branch `feat/file-areas` in worktree `.worktrees/workload-mcp`. Never commit to `main`.
- No commit, PR or file names Claude. No `Co-Authored-By` trailer.
- Commit messages are English, Conventional Commits, with a substantive body.
- No LAN host names or personal data in repo text.
- `docs/superpowers/**` is branch-local and is removed before the PR (not your concern per task).

**Gates (per module)**
- Go:
  - `golangci-lint fmt --diff` and `golangci-lint run ./...` (gofumpt, gocritic). In `gateway/backend`, also with `--build-tags e2e_agent,e2e_area`.
  - `go test ./...`.
  - `internal/archtest` (both modules) stays green. `TestAllowlistFrozen` needs every new package and every new edge listed.
- Frontend:
  - `npm run format:check`, `npm run lint`, `npm run build` and `npx vitest run --retry=2`.
  - No ES2023 lib methods (`findLast`, `toSorted`, …).
- Docs: `./scripts/check-docs.sh` passes.

**Strings, errors, docs**
- Every UI string exists in German and English in `src/i18n.ts`.
- Docs, comments, ADRs and error messages are English.
- Error codes are `<area>.<reason>`: gateway codes under `files.` and `chat_groups.`, storage listener codes under `area.`.
- Messages never quote a secret, a file path or file content.

**Store and migrations**
- Migrations are **159, 160 and 161**, as Go functions in `store/migrate.go`, with lowercase SQL.
- Every new table and column is wired through the memory and SQL stores, with conformance tests (`forEachDialect`).
- The Postgres leg runs on a dedicated test DB (`OP_AI_GATEWAY_TEST_POSTGRES_DSN`), created and dropped by the controller.

**Versions and features**
- ServerAgent `Version = "0.40.0"`, new feature `area_store` (`Since "0.40.0"`), declared only when `storage_areas_dir` is configured.
- ADR numbers **180–183**.

**Secrets and keys**
- An area DEK is 32 random bytes, stored only as `capture.SealSecret(cipher, false, hex(dek))` in `file_areas.dek_sealed`, with `key_version = capture.KeyVersion`.
- Files refuse to work without a capture key or on a volatile store: `409 files.key_required`.
- An area secret is 32 random bytes as 64 lowercase hex. The gateway stores it sealed; the transfer document carries only `secret_sha256`.
- No secret, DEK, plaintext path or content appears in logs, DB rows (other than sealed), API responses or the transfer document.

**Ids**
- Area `far_` + 32 lowercase hex. Chat group `cgr_` + 32 lowercase hex.
- File id and chunk id: 64 lowercase hex. Version id: 32 lowercase hex, random.

**Crypto (exact; the phase-4 agent copy must match byte for byte)**
- `K = hkdf.Key(sha256.New, dek, []byte(areaID), info, 32)`, with info `"op-area-v1 content"`, `"op-area-v1 id"`, `"op-area-v1 name"` and `"op-area-v1 gear"` (2048 bytes for the gear table).
- `ChunkID = hex(HMAC-SHA256(idKey, "chunk\x00" || plaintext))`.
- `FileID = hex(HMAC-SHA256(idKey, "file\x00" || cleanPath))`.
- Seal is AES-256-GCM, output `nonce(12) || ciphertext || tag(16)`, random nonce. AADs:
  - chunk: `"op-area-v1/chunk/" + areaID + "/" + chunkID`;
  - entry payload: `"op-area-v1/entry/" + areaID + "/" + fileID + "/" + versionID`;
  - path inside the payload, sealed with the name key: `"op-area-v1/path/" + areaID + "/" + fileID`;
  - checkpoint: `"op-area-v1/checkpoint/" + areaID + "/" + decimal(seq)`.
- Chunker:
  - FastCDC with normalized chunking: min 256 KiB, avg 1 MiB, max 4 MiB;
  - masks `maskS` with 22 one-bits and `maskL` with 18 one-bits, spread like the FastCDC paper;
  - gear table = the 256 big-endian `uint64` values of the gear key.
  - An empty file has zero chunks; a file under 256 KiB is one chunk.

**Storage limits (listener)**
- Chunk body ≤ 4 MiB + 64.
- Batch body ≤ 32 MiB.
- Append ≤ 1000 entries and ≤ 16 MiB; one payload ≤ 1 MiB.
- Checkpoint ≤ 256 MiB.
- Missing-check ≤ 1024 ids.
- Journal page ≤ 1000 records.
- Subscribe heartbeat every 15 s.

**Defaults**
- `files_enabled` false; effective only with `storage_enabled`.
- `files_user_area_quota_bytes` 10737418240 (10 GiB); 0 = unlimited.
- Soft-delete window 7 days.
- Compaction: the loop runs hourly. An area compacts when 24 h have passed since its last compaction, or when it has ≥ 10,000 entries since its checkpoint.
- GC grace 1 h.
- A writer re-runs its missing check when more than 30 min passed since it.
- Retention: everything for 24 h, then hourly for 7 days, then daily for 30 days.

## Review Focus

1. **Two writers change one file at the same time**, through two gateway clients. Exactly one keeps the name. The other ends up as a conflict copy with its full content, and its writer is told. Pinned in Tasks 9 and 12.
2. **The storage ServerAgent dies mid-append** (torn last journal line). After a restart the journal ends at the last complete record. The heads match it, sequences stay gapless, and a client reading from any seq sees no hole. Pinned in Task 4.
3. **GC races a writer.** A chunk deduplicated by a missing check right before GC starts is never deleted, and a write that finished a missing check more than 30 min ago re-checks before appending. Pinned in Tasks 4 and 10.
4. **Hostile or odd paths:**
   - `..`, `.`, `//`, a trailing slash, NUL, control characters, invalid UTF-8;
   - a 256-byte segment, a 4097-byte path;
   - `A.txt` next to `a.txt`.

   Each is refused with `files.invalid_path` or kept distinct; none ever reaches outside the area. Pinned in Task 9.
5. **A subscriber or cached tree falls behind past a truncation.** It gets `410 area.journal_truncated`, reloads from the newest checkpoint, and never serves a stale or partial tree. Pinned in Tasks 5 and 9.

---

## File Structure

**ServerAgent `server-agent/internal`**
- `areastore/` (new):
  - `store.go`: area dir, chunks, usage, quota, purge;
  - `journal.go`: segments, append, CAS heads, torn-tail recovery, page read, compaction rewrite;
  - `checkpoint.go`;
  - `handler.go`: routes, auth, subscribe;
  - `config.go`: `Apply` and `Report` as a `transfer.Consumer`;
  - `areastoretest/main.go`: a test server for the contract test.
- Changes in:
  - `transfer/document.go` (`StorageSection.Areas`, `Report.Areas`);
  - `config/config.go` (`storage_areas_dir`);
  - `storage/server.go` and `storage/listener.go` (`Options.Areas http.Handler`, mounted at `/v1/areas/`);
  - `agent/features.go` and `agent/agent.go`;
  - `cmd`/`main.go` wiring;
  - `archtest`.

**Gateway `gateway/backend/internal`**
- `areacrypt/` (new leaf): `keys.go`, `seal.go`, `ids.go`, `chunker.go`, `testdata/vectors.json`.
- `areas/` (new):
  - `wire.go`: protocol DTOs;
  - `transport.go`: HTTP calls to the listener;
  - `tree.go`: checkpoint plus journal replay;
  - `path.go`: path rules;
  - `client.go`: read, write, mkdir, move, delete;
  - `conflict.go`;
  - `cache.go`;
  - `compact.go`: retention, compaction, GC;
  - `contract_e2e_test.go` (`//go:build e2e_area`).
- `store/`:
  - `migrate.go` (159–161);
  - `sqlite_file_areas.go`, `sqlite_chat_groups.go`;
  - `memory_file_areas.go`, `memory_chat_groups.go`;
  - their tests.
- `portal/`:
  - `service_files_module.go`;
  - `service_file_areas.go`: ensure, placement, roots, admin;
  - `service_chat_groups.go`;
  - `service_file_area_document.go`: transfer document section and report ingest;
  - `service_file_area_sweep.go`: orphan marking and purge;
  - changes in `service_system_settings.go`, `service_storage_document.go`, `service_server_roles.go`, `service.go` (`DeleteServer`), `api.go` plus a regenerated `api_tracing_gen.go`, `service_agent_run_tokens.go`.
- `gateway/`:
  - `files_endpoints.go`, `chat_group_endpoints.go`, `admin_file_area_endpoints.go`;
  - `area_transport.go`: the TLS client for areas, factored with `storage_listener_client.go`;
  - changes in `server.go` (routes), `capture.go`, `auth.go`, `run_as.go`, `chat_runs.go`, `live_transcription_ws.go`, `mcp_image_relay.go`.
- `auth/token_store.go`: `Token.PortalChat`.
- `cmd/gateway/`: `files_loops.go` (the compaction and purge loops), wired in `main.go`.

**Frontend `gateway/frontend/src`**
- `api/files.ts`, `api/chatGroups.ts`.
- `components/FilesSettingsSection.tsx`, `components/AdminFileAreasTable.tsx`.
- Changes in `SystemSettings.tsx`, the storage server editor, `TokenList.tsx` / `ServiceTokensSection.tsx` (the chat capture toggle), the captures view, `api.ts`, `api/system.ts`, `i18n.ts`.

**Docs**
- `docs/architecture/cross-cutting/file-areas.md` (new), ADR-180–183, and updates listed in Task 15.

---

### Task 1: `areacrypt` keys, ids and seals

**Files:**
- Create: `gateway/backend/internal/areacrypt/keys.go`, `seal.go`, `ids.go`, `keys_test.go`, `testdata/vectors.json`
- Modify: `internal/archtest/arch_test.go` (`"internal/areacrypt": {}`)

**Interfaces:**
- Produces:
  - `func NewDEK() ([]byte, error)` (32 bytes).
  - `type Keys struct{ AreaID string; /* unexported content, id, name, gear */ }`
  - `func Derive(areaID string, dek []byte) (*Keys, error)`
  - `func (k *Keys) ChunkID(plain []byte) string`
  - `func (k *Keys) FileID(cleanPath string) string`
  - `func NewVersionID() string`
  - `func (k *Keys) SealChunk(id string, plain []byte) []byte`, `OpenChunk(id string, sealed []byte) ([]byte, error)`
  - `SealEntry(fileID, versionID string, plain []byte) []byte`, `OpenEntry(fileID, versionID string, sealed []byte) ([]byte, error)`
  - `SealPath(fileID, path string) []byte`, `OpenPath(fileID string, sealed []byte) (string, error)`
  - `SealCheckpoint(seq uint64, plain []byte) []byte`, `OpenCheckpoint(seq uint64, sealed []byte) ([]byte, error)`
  - `func (k *Keys) Gear() *[256]uint64`
  - `ErrOpen`: the single error for any failed open, with no detail.
- All constants come from Global Constraints → Crypto.

- [ ] **Step 1: Write failing tests**
  - `TestDeriveIsDeterministicPerArea`: the same DEK and area give the same `ChunkID`; another area id gives a different id for the same plaintext.
  - `TestSealRoundTripAndAADBinding`: each Seal/Open pair round-trips. Opening a chunk under another id, an entry under another version, or a checkpoint under another seq returns `ErrOpen`. A flipped ciphertext byte returns `ErrOpen`.
  - `TestVectors`: reads `testdata/vectors.json`, which holds a fixed DEK, area id, chunk plaintext, path and expected `ChunkID`/`FileID`/`Gear()[0..3]`, and asserts every value. Generate the file once from the implementation, then check it in. It is the contract the phase-4 agent copy runs against.
  - `TestNewVersionIDShape`: 32 lowercase hex, and two calls differ.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/areacrypt/`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** with `crypto/hkdf`, `crypto/hmac`, `crypto/aes` + `cipher.NewGCM`, `crypto/rand`. Std lib only.
- [ ] **Step 4: Run** `go test ./internal/areacrypt/ ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(areacrypt): per-area key derivation, ids and seals`

### Task 2: `areacrypt` keyed FastCDC chunker

**Files:**
- Create: `gateway/backend/internal/areacrypt/chunker.go`, `chunker_test.go`

**Interfaces:**
- Consumes: `(*Keys).Gear()` (Task 1).
- Produces:
  - `type Chunker struct`
  - `func NewChunker(r io.Reader, gear *[256]uint64) *Chunker`
  - `func (c *Chunker) Next(buf []byte) ([]byte, error)`: returns the next chunk, reusing `buf` (cap ≥ 4 MiB), and `io.EOF` after the last one.
  - Consts `MinChunk = 256 << 10`, `AvgChunk = 1 << 20`, `MaxChunk = 4 << 20`.

- [ ] **Step 1: Write failing tests**
  - `TestChunkerBounds`: on 64 MiB of seeded random data, every chunk except the last has `MinChunk ≤ len ≤ MaxChunk`, the mean is within 0.6–1.6 MiB, and the concatenation equals the input.
  - `TestChunkerSmallAndEmpty`: an empty reader gives `io.EOF` at once; 100 KiB gives exactly one chunk.
  - `TestChunkerShiftResistance`: inserting 10 bytes at offset 5 MiB of a 32 MiB input changes at most 3 chunk ids out of the chunks before and after the edit.
  - `TestChunkerKeyed`: two different gear tables give different boundaries on the same input.
- [ ] **Step 2: Run** `go test ./internal/areacrypt/ -run Chunker`. Expected: FAIL.
- [ ] **Step 3: Implement** FastCDC normalized chunking:
  - roll `fp = (fp << 1) + gear[b]`;
  - from `MinChunk` up to `AvgChunk`, cut when `fp & maskS == 0`;
  - from `AvgChunk` up to `MaxChunk`, cut when `fp & maskL == 0`;
  - cut at `MaxChunk`.

  Read through a `bufio.Reader` of 4 MiB.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(areacrypt): keyed content-defined chunking`

### Task 3: ServerAgent 0.40.0: `storage_areas_dir`, `area_store` and the document section

**Files:**
- Modify (server-agent):
  - `internal/config/config.go`: `StorageAreasDir`, fileConfig `storage_areas_dir`, env `OP_AGENT_STORAGE_AREAS_DIR`, absolute-path and overlap validation (role `areas`), `DiskDirs` kind; `StorageConfigured()` also true with only an areas dir.
  - `internal/sample/sample.go`: `DiskKindStorageAreas`.
  - `internal/transfer/document.go`: `StorageSection.Areas []AreaGrant`, normalised in `parseDocument`; `Report.Areas []AreaReport`.
  - `internal/agent/features.go`: `FeatureAreaStore = "area_store"`, `sinceAreaStore = "0.40.0"`, a capabilities bit for "areas dir configured", with `capabilitiesTemplates` growing to `[16]`.
  - `internal/agent/agent.go`: `Version = "0.40.0"` plus a bump comment, and the literal version pins in `features_test.go`.
  - `server-agent/README.md`, `testdata/server-agent.config.jsonc`.
- Modify (gateway): `internal/gateway/agent_binaries.go` (`buildAgentConfigJSON`) and its golden; `frontend/src/components/AgentTokenSection.tsx`; `docs/architecture/reference/config-env.md` (agent table row).
- Test: `config_test.go`, `features_test.go`, `transfer/document_test.go`.

**Interfaces:**
- Produces (server-agent `transfer`):
  - `type AreaGrant struct{ AreaID string "area_id"; QuotaBytes int64 "quota_bytes"; Keys []AreaKey "keys" }`
  - `type AreaKey struct{ SecretSHA256 string "secret_sha256"; Access string "access" }`, with access `admin` | `rw` | `ro`.
  - `type AreaReport struct{ AreaID "area_id"; StoredBytes int64 "stored_bytes"; ChunkCount int64 "chunk_count"; HeadSeq uint64 "head_seq"; OldestSeq uint64 "oldest_seq"; CheckpointSeq uint64 "checkpoint_seq"; EntriesSinceCheckpoint int64 "entries_since_checkpoint"; Error string "error,omitempty" }`
  - JSON names are a byte-for-byte contract. The gateway DTOs in Task 8 copy them.
- The `area_store` feature is declared only when `storage_areas_dir` is set.

- [ ] **Step 1: Write failing tests**
  - `TestStorageAreasDirFromEnvAndFile`, `TestStorageAreasDirMustBeAbsolute`, `TestStorageAreasDirOverlapRefused` (equal to or nested in the binaries, models or mirror dir).
  - `TestAreaStoreFeatureOnlyWithAreasDir`.
  - `TestFeatureRegistry` stays green with 0.40.0.
  - `TestParseDocumentNormalisesAreas`: a missing `areas` becomes an empty non-nil slice, and `keys` likewise.
  - The config golden and README tests pass after regenerating the golden.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/config/ ./internal/agent/ ./internal/transfer/`. Expected: FAIL.
- [ ] **Step 3: Implement** following the `storage_models_dir` and `storage_versions` patterns. Regenerate the golden with `go test ./internal/gateway -run TestBuildAgentConfigJSONMatchesSharedGolden -update-agent-config-golden` in `gateway/backend`.
- [ ] **Step 4: Run** `go test ./...` in `server-agent`, `go test ./internal/gateway/ -run AgentConfig` in `gateway/backend`, and `./scripts/check-docs.sh`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): storage_areas_dir and the area_store feature (0.40.0)`

### Task 4: `areastore` on disk

**Files:**
- Create: `server-agent/internal/areastore/store.go`, `journal.go`, `checkpoint.go`, `store_test.go`, `journal_test.go`
- Modify: `internal/archtest/arch_test.go` (`internal/areastore` → `diskspace`, `fsx`, `transfer`)

**Layout** under `<storage_areas_dir>/<area_id>/`:
- `chunks/<id[0:2]>/<id>`: written to a temp file, fsynced, renamed.
- `journal/<20-digit first seq>.jsonl`: one record per line; rotated at 64 MiB.
- `heads.json`: `{seq, heads: {file_id: {version_id, deleted}}}`, written atomically every 1000 appends and at compaction. On open, replay the journal after its seq.
- `checkpoints/<20-digit seq>.ckpt`.
- `meta.json`.

**Interfaces:**
- Produces, in package `areastore`:
  - `type Entry struct{ FileID "file_id"; NewVersionID "new_version_id"; BaseVersionID "base_version_id"; Kind "kind" /* put|delete */; Payload []byte "payload" /* base64 in JSON */ }`
  - `type Record struct{ Seq uint64 "seq"; Time time.Time "time"; Entries []Entry "entries" }`
  - `type Conflict struct{ FileID "file_id"; HeadVersionID "head_version_id" }`
  - `type Store struct`, `func Open(dir string, areaID string, now func() time.Time) (*Store, error)`
  - Chunks:
    - `PutChunk(id string, sealed io.Reader, size int64, quota int64) error`: idempotent; an existing chunk only gets its mtime refreshed. Errors: `ErrQuota`, `ErrNoSpace`.
    - `Missing(ids []string) ([]string, error)`: refreshes the mtime of every present id.
    - `GetChunk(id string) (*os.File, int64, error)`.
    - `ListChunks(after string, limit int) ([]ChunkInfo{ID, Size, MTime}, string /*next*/, error)`.
    - `DeleteChunks(ids []string, olderThan time.Time) (deleted, keptRecent int, err error)`: checks the mtime per chunk under the area lock.
  - Journal:
    - `Append(entries []Entry) (Record, []Conflict, error)`: all or nothing. An entry is accepted when `base == head.version`, or when `base == ""` and the head is missing or deleted; entries in one append apply in order. On success the record is fsynced before return, then subscribers are woken.
    - `Read(from uint64, limit int) ([]Record, uint64 /*head*/, error)`: `ErrTruncated` when `from` < oldest seq. Seq 0 means "from the start".
    - `Wait(ctx, after uint64) error`: wakes when head > after.
  - Checkpoints:
    - `PutCheckpoint(seq uint64, r io.Reader, size int64) error`: `seq` ≤ head; counts toward the quota.
    - `LatestCheckpoint() (seq uint64, f *os.File, size int64, err error)`: `ErrNotFound` when there is none.
  - `Compact(truncateThrough uint64, drop []EntryRef{Seq, Index}) error`:
    - requires a checkpoint at exactly `truncateThrough` (`ErrNoCheckpoint`);
    - refuses to drop an entry that is a current head (`ErrDropHead`);
    - rewrites the segments atomically and keeps empty records so seqs stay gapless;
    - deletes the records ≤ `truncateThrough` and the checkpoints older than it.
  - `Usage() AreaUsage{StoredBytes, ChunkCount, HeadSeq, OldestSeq, CheckpointSeq, EntriesSinceCheckpoint}`: stored bytes count chunk, journal and checkpoint files.
  - `Purge() error`: removes the area dir.
- `StoredBytes` > `quota` (when quota > 0) refuses chunk and checkpoint writes. Appends are never refused for quota, so a delete is always possible.

- [ ] **Step 1: Write failing tests**
  - `TestAppendCAS`:
    - a new file (base `""`) is accepted;
    - a stale base gives a conflict that lists the head;
    - after a delete, base `""` is accepted again;
    - a mixed append with one conflict stores nothing.
  - `TestAppendGaplessAcrossReopen`: 3 appends, close, reopen; `Read(0,…)` returns seqs 1, 2, 3 and the heads match.
  - `TestTornTailRecovery`: append 3 records, append a half line by hand to the segment, reopen. Head = 3, the next append gets seq 4, and `Read` returns 1–4. (Review Focus 2.)
  - `TestReadTruncated`: after `Compact(2, nil)` with a checkpoint at 2, `Read(1, …)` returns `ErrTruncated` and `Read(3, …)` works.
  - `TestCompactDropsEntriesKeepsSeqs`: dropping a superseded entry keeps its record (empty), `ErrDropHead` refuses a current head, and `ErrNoCheckpoint` comes without a checkpoint.
  - `TestQuotaRefusesChunksNotAppends`: with quota = 1 KiB, a 2 KiB chunk gives `ErrQuota`, and a delete append still succeeds.
  - `TestDeleteChunksHonoursMTimeCutoff`: a chunk refreshed by `Missing` after the cutoff is kept (`keptRecent` = 1). (Review Focus 3.)
  - `TestWaitWakesOnAppend`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/areastore/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Use one mutex per `Store`.
  - Model torn-tail recovery and the fsynced appends on `mirror/store/index.go` (`recoverJournal`, `writeJournal`), and atomic files on `storage.writeFileAtomic`.
  - Check free space with `diskspace.Free` and `SafetyMargin` → `ErrNoSpace`.
- [ ] **Step 4: Run** `go test -race ./internal/areastore/ ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(areastore): encrypted chunk store and CAS journal on disk`

### Task 5: `areastore` routes on the storage listener

**Files:**
- Create: `server-agent/internal/areastore/handler.go`, `config.go`, `handler_test.go`, `areastoretest/main.go`
- Modify:
  - `internal/storage/server.go` and `listener.go`: `Options.Areas http.Handler`, mounted with `mux.Handle("/v1/areas/", …)` like the mirror;
  - `main.go`: build the `areastore.Service` when `storage_areas_dir` is set and add it to the transfer consumers;
  - archtest edges.

**Routes** (all under `/v1/areas/{area}`; `{area}` must match `^far_[0-9a-f]{32}$`):

| Method and path | Access | Answer |
|---|---|---|
| `POST /chunks/missing` `{"ids":[…]}` | ro | `{"missing":[…]}` |
| `HEAD`, `GET`, `PUT /chunks/{id}` | GET/HEAD ro, PUT rw | PUT → 204; quota → 507 `area.quota_exceeded`; disk → 507 `area.no_space` |
| `POST /chunks/batch-get` `{"ids":[…]}` | ro | framed stream |
| `POST /chunks/batch-put` | rw | framed body → `{"stored":n}` |
| `GET /chunks?after=&limit=` | admin | `{"chunks":[{"id","size","mtime"}],"next":""}` |
| `POST /chunks/delete` `{"ids":[…],"older_than":RFC3339}` | admin | `{"deleted":n,"kept_recent":m}` |
| `POST /journal` `{"entries":[…]}` | rw | `200 {"seq","time"}` or `409 {"code":"area.conflict","conflicts":[…]}` |
| `GET /journal?from=&limit=` | ro | `{"records":[…],"head_seq":H,"oldest_seq":O}`; `410 area.journal_truncated` |
| `GET /journal/stream?from=` | ro | NDJSON records, `{"heartbeat":true}` every 15 s; 410 as above |
| `PUT /checkpoints/{seq}` | rw | 204 |
| `GET /checkpoints/latest` | ro | body plus header `X-OP-Area-Checkpoint-Seq`; 404 `area.checkpoint_not_found` |
| `POST /compact` `{"truncate_through_seq":N,"drop":[{"seq","index"}]}` | admin | 204; 409 `area.no_checkpoint` / `area.drop_head` |
| `GET /usage` | ro | `AreaUsage` JSON |
| `DELETE /` | admin | 204 (purge) |

**Rules**
- **Framing for batch:** repeated `uint32 big-endian n`, then 64 ASCII hex id, then `n − 64` sealed bytes.
- **Access:** `admin` ⊃ `rw` ⊃ `ro`.
- **Check order:** authenticate first (401 `area.unauthorized` with `WWW-Authenticate: Bearer`), then the area grant, then the access level (403 `area.forbidden`).
  - An unknown area and a wrong key look the same (401).
  - Bodies over the limits → 413 `area.too_large`.
  - Bad JSON or ids → 400 `area.invalid_request`.
- **Errors:** every error body is `{"code":…}\n` through `writeJSON` (no-store).

**Interfaces:**
- Consumes: Task 3 types, Task 4 `Store`.
- Produces:
  - `type Service struct`
  - `func New(dir string, now func() time.Time) *Service`
  - `func (s *Service) Handler() http.Handler`
  - `Apply(transfer.Document)`: builds an immutable grant map and swaps it atomically; areas missing from the document are refused but never deleted.
  - `Report() transfer.Report` with `Areas` filled for every granted area.
  - `areastoretest`, a main that serves `Handler()` on `127.0.0.1:<port>` with one area and three keys given by flags. Used only by Task 12.

- [ ] **Step 1: Write failing tests** (`httptest` against `Handler()`)
  - `TestAreaAuthOrder`: no key → 401; a key of another area → 401; a ro key on `POST /journal` → 403; an unknown area with a valid-looking key → 401.
  - `TestChunkPutGetMissing`, `TestBatchGetPutFraming` (5 chunks round-trip).
  - `TestJournalAppendConflict409Body`.
  - `TestStreamDeliversAndHeartbeats`: a subscriber from seq 0 receives a record appended after it connected; with the heartbeat set to 50 ms in tests, a heartbeat line arrives.
  - `TestStreamTruncated410`. (Review Focus 5.)
  - `TestReportListsUsagePerArea`.
  - `TestRemovedGrantRefusesButKeepsData`: after `Apply` without the area → 401; re-adding it → the old data is readable.
  - `TestListenerMountsAreas` in `internal/storage`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/areastore/ ./internal/storage/`. Expected: FAIL.
- [ ] **Step 3: Implement** with `ServeMux` patterns and `r.PathValue`. Model the key check on `mirror/serve/auth.go` (sha256 plus constant-time compare against every key of the area), and bodies on `MaxBytesReader` + `idleReader`. Open one `Store` per area lazily, and cache it.
- [ ] **Step 4: Run** `go test -race ./...` in `server-agent`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(areastore): area routes on the storage listener`

### Task 6: Gateway store: areas, secrets, chat groups

**Files:**
- Modify: `store/migrate.go` (159–161), `store/schema_column_coverage_test.go`
- Create:
  - `store/sqlite_file_areas.go`, `store/sqlite_chat_groups.go`;
  - `store/memory_file_areas.go`, `store/memory_chat_groups.go`;
  - `store/migration159_file_areas_test.go`;
  - `store/file_areas_conformance_test.go`.
- Docs: `docs/architecture/reference/data-model.md`:
  - tables under a new "File areas" H3;
  - migrations 159–161;
  - rename the anchor `#4-migration-history-158-migrations` → `#4-migration-history-161-migrations` everywhere it is linked (`grep -rl` over `docs/`).

**Schema**
- **159 `file_areas`:**
  - `id text primary key`, `name text not null default ''`;
  - `owner_kind text not null`, `owner_id text not null`;
  - `scope text not null`, `scope_ref text not null default ''`;
  - `storage_server_id text not null references ai_servers(id)` (no cascade);
  - `mode text not null default 'shared'`;
  - `quota_bytes integer not null default 0`;
  - `used_bytes integer not null default 0`;
  - `head_seq integer not null default 0`;
  - `entries_since_checkpoint integer not null default 0`;
  - `usage_at <ts> null`;
  - `dek_sealed text not null`, `key_version integer not null`;
  - `created_at`, `updated_at`;
  - `deleted_at <ts> null`, `last_compacted_at <ts> null`.

  Unique index `(owner_kind, owner_id, scope, scope_ref) where deleted_at is null`.
- **159 `file_area_secrets`:**
  - `area_id text references file_areas(id) on delete cascade`;
  - `principal text`, `access text`;
  - `secret_sealed text`, `secret_sha256 text`;
  - `created_at`;
  - primary key `(area_id, principal)`.
- **160 `chat_groups`:**
  - `id`, `owner_kind`, `owner_id`, `name`, `created_at`, `updated_at`;
  - unique `(owner_kind, owner_id, name)`.
- **160 `chat_group_members`:**
  - `group_id references chat_groups on delete cascade`;
  - `chat_id references chats on delete cascade`;
  - primary key `(group_id, chat_id)`.
- **161:**
  - `ai_servers.files_allowed integer not null default 0`;
  - `update users set chat_log_communication = 0` (see Task 13).

**Interfaces:**
- Produces, in package `store` (portal-small-interface style, like `ChatStore`):
  - `type FileArea struct{ ID, Name, OwnerKind, OwnerID, Scope, ScopeRef, StorageServerID, Mode string; QuotaBytes, UsedBytes int64; HeadSeq uint64; EntriesSinceCheckpoint int64; UsageAt *time.Time; DEKSealed string; KeyVersion int; CreatedAt, UpdatedAt time.Time; DeletedAt, LastCompactedAt *time.Time }`
  - `type FileAreaSecret struct{ AreaID, Principal, Access, SecretSealed, SecretSHA256 string; CreatedAt time.Time }`
  - `type ChatGroup struct{ ID, OwnerKind, OwnerID, Name string; CreatedAt, UpdatedAt time.Time }`
  - Area methods, on `*SQLStore` and `*MemoryFileAreaStore` (`NewMemoryFileAreaStore()`):
    - `CreateFileArea(ctx, FileArea, FileAreaSecret) error`: one transaction; a duplicate live owner/scope/ref → `ErrConflict`;
    - `FileAreaByID`, `LiveFileAreaFor(ctx, ownerKind, ownerID, scope, scopeRef string) (FileArea, error)`;
    - `FileAreasByOwner(ctx, ownerKind, ownerID string) ([]FileArea, error)` (live only);
    - `FileAreasOnServer(ctx, serverID string) ([]FileArea, error)` (live and soft-deleted);
    - `AllFileAreas(ctx) ([]FileArea, error)`;
    - `UpdateFileAreaQuota(ctx, id string, quota int64) error`;
    - `RecordFileAreaUsage(ctx, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error`;
    - `MarkFileAreaCompacted(ctx, id string, at time.Time) error`;
    - `SoftDeleteFileArea(ctx, id string, at time.Time) error`;
    - `DeleteFileArea(ctx, id string) error`;
    - `FileAreaSecrets(ctx, areaID string) ([]FileAreaSecret, error)`.
  - Chat group methods, on the same stores (`NewMemoryChatGroupStore(chats *MemoryChatStore)`):
    - `CreateChatGroup`, `RenameChatGroup`, `DeleteChatGroup`, `ChatGroupByID`;
    - `ChatGroupsByOwner(ctx, ownerKind, ownerID string) ([]ChatGroup, error)`;
    - `SetChatGroupMembers(ctx, groupID string, chatIDs []string) error`;
    - `ChatGroupMembers(ctx, groupID string) ([]string, error)`;
    - `ChatGroupsOfChat(ctx, chatID string) ([]string, error)`.
  - The `routing` server model gains `FilesAllowed bool`, read and written with the other `ai_servers` columns.
  - Every missing row → `ErrNotFound`.

- [ ] **Step 1: Write failing tests**
  - `TestMigration159To161/{sqlite,postgres}`:
    - tables and columns exist, with the defaults;
    - the partial unique index allows a new live area after a soft delete for the same owner/scope/ref;
    - `chat_log_communication` is 0 for a user that had 1.
  - `TestFileAreaStoreConformance/{memory,sqlite,postgres}`: create with secret, the conflict on a duplicate, usage and quota updates, soft delete hiding the area from `FileAreasByOwner`, and a delete cascading the secret.
  - `TestChatGroupStoreConformance/{memory,sqlite,postgres}`: unique name per owner (`ErrConflict`), member set replace, and deleting a chat removing its memberships (memory store: by hand in `MemoryChatStore.DeleteChat`).
  - Column coverage passes.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/store/ -run 'Migration159|FileArea|ChatGroup|ColumnCoverage'`. Expected: FAIL.
- [ ] **Step 3: Implement** with the dialect helpers (`timestampType`, `execTx`, `addColumnIfMissing`) as `migration155Up` does.
- [ ] **Step 4: Run** the same command with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set, then `./scripts/check-docs.sh`. Expected: PASS for all three backends.
- [ ] **Step 5: Commit** `feat(store): file areas, area secrets and chat groups`

### Task 7: Files module switch, settings and server opt-in

**Files:**
- Create: `portal/service_files_module.go`, `portal/service_files_module_test.go`
- Modify:
  - `portal/service_system_settings.go`: DTO, request (`*bool`, `*string`, `*int64`), validation and persistence;
  - `portal/service.go`: sentinels;
  - `portal/service_server_roles.go`, `service.go` `DeleteServer`, and the storage server update path: `files_allowed` plus guards;
  - `gateway/server.go`: probe route;
  - `gateway/portal_storage_module_endpoints.go`: `requireFilesModule`;
  - `gateway/system_settings_endpoints.go`: error mapping.

**Interfaces:**
- Produces:
  - Settings keys:
    - `files_enabled`;
    - `files_default_storage_server` (server id or `""`);
    - `files_user_area_quota_bytes` (decimal, default 10737418240).
  - `type FilesModuleFlags struct{ Storage, Files bool }`, with `Effective() bool`.
  - `func (s *Service) RequireFilesModule(ctx context.Context) error`: returns `ErrStorageModuleDisabled` first, then `ErrFilesModuleDisabled` (`files.module_disabled`). Uses the 5 s cache like the storage module.
  - `func (s *Service) FilesSettings(ctx) (FilesSettings{DefaultServerID string; UserAreaQuotaBytes int64}, error)`.
  - Validation:
    - the default server must be a storage server with `files_allowed` → `files.default_server_not_allowed`;
    - a negative quota → `files.quota_invalid`.
  - A server with live or soft-deleted areas refuses three changes with `409 files.server_in_use`:
    - `files_allowed=false`;
    - removing the storage role;
    - `DeleteServer`.
  - `GET /api/portal/files/enabled` → `{"files_enabled": effective}` for any `gateway:use` caller.
  - Every new sentinel is mapped in `sharedErrorMap` (409).

- [ ] **Step 1: Write failing tests**
  - `TestFilesModuleNeedsStorage`: (files on, storage off) → not effective, and `RequireFilesModule` returns `storage.module_disabled`; (on, on) → nil.
  - `TestFilesDefaultServerMustBeAllowed`.
  - `TestServerWithAreasRefusesOptOutRoleRemovalAndDelete`: each of the three changes → `files.server_in_use`.
  - `TestFilesSettingsRoundTripInSystemSettings`.
  - `TestFilesProbeEndpoint` in package gateway.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'FilesModule|FilesDefault|ServerWithAreas|FilesSettings' && go test ./internal/gateway/ -run FilesProbe`. Expected: FAIL.
- [ ] **Step 3: Implement** following `service_storage_module.go` (mirror as the sub-switch).
- [ ] **Step 4: Run** the same commands. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): files module switch, placement settings and server opt-in`

### Task 8: Areas service: ensure, roots, chat groups, document, report, sweep

**Files:**
- Create: `portal/service_file_areas.go`, `service_chat_groups.go`, `service_file_area_document.go`, `service_file_area_sweep.go`, and their `_test.go` files
- Modify:
  - `portal/service_storage_document.go`: `AgentStorageSectionDTO.Areas`, built only for servers that declare `area_store`, and only while `RequireFilesModule` passes;
  - `AgentTransferReport.Areas`;
  - `RecordTransferReport`;
  - `portal/service.go` (deps: the two stores);
  - `portal/api.go` plus `go generate` for `api_tracing_gen.go`;
  - `cmd/gateway/main.go` (store wiring for SQL and memory deps).

**Interfaces:**
- Consumes: Task 1 (`areacrypt.NewDEK`), Task 6 stores, Task 7 settings, `storageDialAddress`/`storageListenerEndpoint` (recon gateway §2).
- Produces:
  - Consts:
    - `AreaOwnerUser = "user"`;
    - `AreaScopeAll = "all"`, `AreaScopeGroup = "group"`, `AreaScopeChat = "chat"`;
    - `AreaPrincipalGateway = "gateway"`;
    - `AreaAccessAdmin`, `AreaAccessRW`, `AreaAccessRO`.
  - `func (s *Service) EnsureUserArea(ctx, userID, scope, scopeRef string) (store.FileArea, error)`. It:
    1. checks that the module is on, that the key is present and the store is not volatile (`files.key_required`), and that a group or chat ref belongs to the user (`files.not_found`);
    2. returns the live area if one exists;
    3. otherwise places it on the default server (`files.no_storage_server` when the default is unset or not allowed, or the server lacks `area_store`);
    4. creates the DEK and a gateway secret with access `admin`;
    5. sets the quota from `files_user_area_quota_bytes`;
    6. stores the row and fires `transferDocumentChanged(serverID)`.
  - `type AreaRoot struct{ Path string; Scope string; ScopeRef string; AreaID string /* "" until ensured */; Writable bool }`
  - `func (s *Service) ChatAreaRoots(ctx, userID, chatID string) ([]AreaRoot, error)`: `/me`, `/me/groups/<group name>` for each group of the chat, and `/chat`. Group names are made path-safe: `/` and control characters become `_`.
  - `func (s *Service) AreaAccess(ctx, areaID string) (AreaAccess{Area store.FileArea; Keys *areacrypt.Keys; Target StorageListenerTarget}, error)`: unseals the DEK and the gateway secret and resolves the dial target. This is the area client's resolver.
  - Chat groups:
    - `CreateChatGroup(ctx, userID, name string) (ChatGroupDTO, error)`: name 1–80 runes, trimmed; `chat_groups.name_taken`, `chat_groups.name_invalid`;
    - `RenameChatGroup`, `DeleteChatGroup`: soft-deletes the group's area;
    - `ListChatGroups(ctx, userID) ([]ChatGroupDTO{ID, Name, ChatIDs []string}, error)`;
    - `SetChatGroupChats(ctx, userID, groupID string, chatIDs []string) error`: every chat must be the user's (`chat_groups.chat_not_found`).
  - `func (s *Service) ListMyAreas(ctx, userID) ([]MyAreaDTO{ID, Root, Scope, ScopeRef, UsedBytes, QuotaBytes}, error)`.
  - Admin:
    - `ListFileAreasAdmin(ctx, principal) ([]AdminFileAreaDTO{ID, OwnerKind, OwnerID, OwnerName, Scope, StorageServerID, StorageServerName, UsedBytes, QuotaBytes, UsageAt, DeletedAt}, error)`: no group or chat titles, no file names;
    - `SetFileAreaQuota(ctx, principal, id string, quota int64) error`.
    - Both need the `admin` scope.
  - Document DTO `AgentAreaGrantDTO{AreaID, QuotaBytes, Keys []AgentAreaKeyDTO{SecretSHA256, Access}}`, mirroring Task 3. It includes soft-deleted areas, so purge can still authenticate.
  - Report ingest calls `RecordFileAreaUsage` per reported area.
  - `func (s *Service) SweepFileAreas(ctx, now time.Time, purge func(ctx, AreaAccess) error) error`. It:
    1. soft-deletes orphans: a user area whose user is gone, a chat area whose chat is gone, a group area whose group is gone;
    2. for areas soft-deleted ≥ 7 days ago, calls `purge` and, on success, deletes the row and fires the document hook;
    3. leaves a failing purge for the next run.

- [ ] **Step 1: Write failing tests**
  - `TestEnsureUserAreaIsIdempotentAndSealed`: two calls → one area. `dek_sealed` starts with `enc:`, the secret is sealed, and the document lists the area with `secret_sha256` = sha256(secret) and access `admin`.
  - `TestEnsureRefusesWithoutKeyOrServer`: no cipher → `files.key_required`; no default server → `files.no_storage_server`; a server without `area_store` → `files.no_storage_server`.
  - `TestEnsureRefusesForeignChatOrGroup` → `files.not_found`.
  - `TestChatAreaRootsListsGroupsOfChat`: a chat in groups "A/B" and "Docs" → `/me`, `/me/groups/A_B`, `/me/groups/Docs`, `/chat`.
  - `TestDocumentOmitsAreasWhenFilesOff`.
  - `TestReportRecordsUsage`.
  - `TestSweepMarksOrphansAndPurgesAfterWindow`: deleting a chat soft-deletes its area at once; purge is not called at day 6 and is called at day 7; a purge error keeps the row.
  - `TestAdminAreaListShowsNoTitles`: the DTO JSON has no group or chat name.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'EnsureUserArea|EnsureRefuses|ChatAreaRoots|DocumentOmitsAreas|ReportRecordsUsage|SweepMarks|AdminAreaList'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Generate ids and secrets with `compactRandomHexWithError`. Seal with `s.sealSecret`, mapping `ErrKeyRequired` to `ErrFilesKeyRequired`.
- [ ] **Step 4: Run** the same command, then `go test ./internal/portal/ ./internal/archtest/` (portal → areacrypt edge). Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): user file areas, chat groups and the areas document section`

### Task 9: Area client: wire, tree, read and write, conflict copies, cache

**Files:**
- Create: `gateway/backend/internal/areas/wire.go`, `transport.go`, `path.go`, `tree.go`, `client.go`, `conflict.go`, `cache.go`, and their `_test.go` files, plus `fakestore_test.go` (an in-memory listener double that implements the Task 5 routes for unit tests)
- Modify: archtest (`internal/areas` → `areacrypt` only; the HTTP client is injected)

**Interfaces:**
- Consumes: Task 1 and 2 (`Keys`, seals, `Chunker`); the Task 5 wire contract (copy the JSON names exactly).
- Produces:
  - Access types:
    - `type Target struct{ BaseURL, ServerName, Secret string; TLS bool }`
    - `type Access struct{ AreaID string; Keys *areacrypt.Keys; Target Target; Writable bool }`
  - Options:
    - `type Options struct{ Resolve func(ctx context.Context, areaID string) (Access, error); HTTP func(t Target) *http.Client; Now func() time.Time; MaxCachedTrees int /*32*/; TreeIdle time.Duration /*10m*/; ChunkCacheBytes int64 /*64 MiB*/; UploadParallel int /*4*/ }`
    - `func New(o Options) *Client`, `func (c *Client) Close()`.
  - `type Node struct{ Path string; Type string /*file|dir|symlink*/; Size int64; Exec bool; MTime time.Time; Target string; VersionID, FileID string; Chunks []string }`
  - Reading:
    - `(c *Client) Stat(ctx, areaID, path string) (Node, error)`;
    - `List(ctx, areaID, dir string, depth int) ([]Node, error)`: sorted by path;
    - `Open(ctx, areaID, path string) (io.ReadCloser, Node, error)`;
    - `ReadRange(ctx, areaID, path string, off, n int64) ([]byte, Node, error)`.
  - `type WriteOptions struct{ BaseVersion string /* "" = must not exist, "*" = overwrite whatever is there */; Exec bool; MTime time.Time; Writer string }`
  - Writing:
    - `Write(ctx, areaID, path string, r io.Reader, o WriteOptions) (WriteResult{Node Node; ConflictPath string}, error)`;
    - `Mkdir(ctx, areaID, path, writer string) (Node, error)`;
    - `Move(ctx, areaID, from, to, writer string) (Node, error)`;
    - `Delete(ctx, areaID, path, baseVersion, writer string) error`: recursive for dirs, in appends of at most 1000 entries.
  - `func CleanPath(p string) (string, error)`.
  - Errors:
    - `ErrInvalidPath` → `files.invalid_path`, `ErrNotFound` → `files.not_found`, `ErrExists` → `files.exists`;
    - `ErrStale` → `files.stale` (a delete whose base changed);
    - `ErrReadOnly` → `files.read_only`, `ErrQuota` → `files.quota_exceeded`;
    - `ErrUnavailable` → `files.storage_unavailable`.
- **Paths:**
  - absolute, `/`-separated, valid UTF-8, no NUL or control characters;
  - no `.` or `..` segment, no empty segment;
  - segment ≤ 255 bytes, total ≤ 4096 bytes;
  - a trailing `/` is refused;
  - names are case-sensitive and kept byte-exact.
- **Payload JSON** (plaintext, then `SealEntry`):
  - put: `{"path": base64(SealPath), "type", "size", "exec", "mtime", "target", "chunks": […], "writer"}`;
  - delete: `{"path", "writer"}`.
- **Checkpoint plaintext:** gzip of `{"seq": N, "entries": [{"file_id", "version_id", "payload": <plaintext payload JSON>}]}`, then `SealCheckpoint`.
- **Write:**
  1. chunk the input;
  2. run `chunks/missing` in batches of 1024;
  3. upload the missing chunks (batch-put up to 16 MiB, `UploadParallel` in flight);
  4. append `put`, plus a `put` for each missing parent dir in the same append.
  - If the missing check is more than 30 min old at append time, re-run it and upload again.
  - A 409 on the file's own entry → write a conflict copy, retrying the append with it, and return its path in `ConflictPath`.
  - A 409 on a parent dir entry only → reload the tree and retry once.
- **Conflict name:** `<stem> (conflict <writer> <YYYY-MM-DD HHMMSS> UTC)<ext>`.
  - `ext` = the last `.ext` of the base name; a leading-dot name has no ext.
  - `writer` has `/` and control characters replaced with `_` and is cut to 64 bytes.
  - If the name is taken, add ` 2`, ` 3`, ….
- **Move:** one append of a delete of `from` plus a put of `to` with the same chunks. A dir move is recursive: per child, in appends of at most 1000 entries. An existing `to` → `ErrExists`.
- **Tree:**
  - load the latest checkpoint plus journal pages;
  - the cache keeps one subscription per cached area, applies records live, and evicts after `TreeIdle`;
  - on `410` it reloads from the newest checkpoint and never serves the partial state;
  - chunk cache: LRU by bytes.

- [ ] **Step 1: Write failing tests** (against `fakestore_test.go`)
  - `TestCleanPath`: a table with every input of Review Focus 4. `/a/b` stays as is. `/A.txt` and `/a.txt` map to different `FileID`s.
  - `TestWriteReadRoundTrip`: 0 B, 100 KiB and 9 MiB files; `ReadRange` in the middle of the 9 MiB file.
  - `TestWriteDedupsUnchangedChunks`: rewriting a 9 MiB file with a 10-byte edit uploads ≤ 3 chunks.
  - `TestConcurrentWritersConflictCopy`: two clients write `/doc.txt` with the same base. One result has `ConflictPath = "/doc (conflict bob 2026-12-22 101500 UTC).txt"` (fixed `Now`, writer `bob`), and both contents are readable. (Review Focus 1.)
  - `TestConflictNameEdgeCases`: `.env`, `archive.tar.gz`, no extension, and the name already taken → ` 2`.
  - `TestMoveAndRecursiveDelete`: a dir with 1500 files moves and deletes; `ErrExists` on an existing target.
  - `TestDeleteStaleBaseRefused` → `ErrStale`.
  - `TestTreeFollowsSubscription`: a write by client B shows in A's cached tree within 1 s.
  - `TestTreeReloadsAfterTruncation`: the fake truncates below A's seq → A reloads from the checkpoint and its listing equals the server state. (Review Focus 5.)
  - `TestRemissingAfter30Minutes`: with a fake clock, an append 31 min after the missing check re-runs `chunks/missing`. (Review Focus 3.)
  - `TestQuotaAndUnavailableErrors`: 507 → `ErrQuota` and no journal entry; a dial failure → `ErrUnavailable`.
  - `TestReadOnlyAccess`: `Writable=false` → `ErrReadOnly` before any request.
- [ ] **Step 2: Run** `go test ./internal/areas/`. Expected: FAIL.
- [ ] **Step 3: Implement.** The fake must enforce CAS exactly as Task 4 does: the same acceptance rule, all or nothing.
- [ ] **Step 4: Run** `go test -race ./internal/areas/ ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(areas): gateway area client with conflict copies and a live tree cache`

### Task 10: Compaction, GC and the files loops

**Files:**
- Create: `internal/areas/compact.go`, `compact_test.go`, `cmd/gateway/files_loops.go`, `cmd/gateway/files_loops_test.go`
- Create: `internal/gateway/area_transport.go`, which factors the TLS transport cache out of `storage_listener_client.go`: `func (s *Server) areaHTTPClient(t areas.Target) *http.Client` (no 1 MiB cap, no overall timeout, 2 min response-header timeout).
- Modify: `internal/gateway/server.go` (an `Areas *areas.Client` built from `Portal.AreaAccess` and `areaHTTPClient`), `cmd/gateway/main.go` (start the loops in `buildGatewayServer`)

**Interfaces:**
- Consumes: Task 9 client internals (tree replay), Task 8 (`AreaAccess`, `SweepFileAreas`, `MarkFileAreaCompacted`, area list).
- Produces:
  - `type Retention struct{ All, Hourly, Daily time.Duration }` with `DefaultRetention = {24h, 7*24h, 30*24h}`.
  - `func RetainedSeqs(records []RecordTime{Seq uint64; Time time.Time}, head uint64, now time.Time, r Retention) []uint64`. It contains:
    - `head`;
    - every seq with time ≥ now − All;
    - the greatest seq of each UTC hour in [now − Hourly, now − All);
    - the greatest seq of each UTC day in [now − Daily, now − Hourly).
  - `func (c *Client) Compact(ctx, areaID string, now time.Time, r Retention) (CompactResult{CheckpointSeq uint64; DroppedEntries, DeletedChunks, KeptRecent int}, error)`:
    1. Load the latest checkpoint `c0`, then stream the journal to head `H`.
    2. Compute R and `r0 = min(R)`.
    3. If `r0 > c0`, `PUT` the checkpoint of tree(`r0`).
    4. An entry at seq `s` for a file whose next entry is at `n` (or ∞) is retained iff some `r ∈ R` has `s ≤ r < n`.
    5. `POST /compact {truncate_through_seq: r0, drop: not-retained entries in (r0, H]}`.
    6. Keep set K = the chunks of tree(`r0`) ∪ the chunks of the retained entries.
    7. Page `GET /chunks` and `POST /chunks/delete` for the ids not in K, with `older_than = jobStart − 1h`.

    It holds only the trees and K in memory.
  - `files_loops.go`: one hourly loop (`startLoop`, `Immediate: false`). It:
    - runs `SweepFileAreas` with purge = `DELETE /v1/areas/{id}`;
    - then compacts each live area with `last_compacted_at` older than 24 h, or `entries_since_checkpoint` ≥ 10,000;
    - calls `MarkFileAreaCompacted` on success;
    - skips quietly while the files module is off;
    - logs errors per area without the area name or any path.

- [ ] **Step 1: Write failing tests**
  - `TestRetainedSeqs`:
    - records every 10 min over 40 days;
    - R has every seq of the last 24 h, one per hour for days 2–7, one per day for days 8–30, and none older;
    - head is always in R.
  - `TestCompactKeepsEveryRetainedState`: for a scripted history on the fake store, after `Compact`, tree(r) for every r in R equals the tree before compaction; a dropped version's chunks are gone; the current files read back intact.
  - `TestCompactGCRaceKeepsRefreshedChunk`: a chunk that is unreferenced but refreshed by a missing check 10 min before the job start is kept. (Review Focus 3.)
  - `TestFilesLoopSkipsWhileModuleOff`, `TestFilesLoopCompactsDueAreasOnly`.
- [ ] **Step 2: Run** `go test ./internal/areas/ -run 'Retained|Compact' && go test ./cmd/gateway/ -run FilesLoop`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same commands and `go test ./internal/gateway/ -run StorageListener` (the factored transport must not change the upload path). Expected: PASS.
- [ ] **Step 5: Commit** `feat(areas): retention-aware compaction, chunk GC and the files loop`

### Task 11: Portal HTTP endpoints and OpenAPI

**Files:**
- Create: `internal/gateway/files_endpoints.go`, `chat_group_endpoints.go`, `admin_file_area_endpoints.go`, and their `_test.go` files
- Modify: `internal/gateway/server.go` (routes), `docs/architecture/reference/openapi.yaml`, `docs/architecture/reference/api-surface.md`

**Routes**
- All need `gateway:use` + `requireFilesModule`, except admin and the probe:
  - `GET /api/portal/files/areas` → `{"data":[MyAreaDTO]}`;
  - `GET`, `POST /api/portal/chat-groups` (`{"name"}`);
  - `PATCH /api/portal/chat-groups/{id}` (`{"name"}`), `DELETE /api/portal/chat-groups/{id}` → 204;
  - `PUT /api/portal/chat-groups/{id}/chats` (`{"chat_ids":[…]}`) → 204;
  - `GET /api/admin/files/areas` (`admin` scope);
  - `PATCH /api/admin/files/areas/{id}` (`{"quota_bytes"}`, `admin` scope);
  - the probe from Task 7.
- Errors are mapped with `writeMappedError`:
  - `files.*` and `chat_groups.*` → 400, 404 or 409 as their meaning says;
  - `files.key_required` → 409;
  - `files.no_storage_server` → 409.
- A foreign group id → 404 `chat_groups.not_found`, the same as an unknown one.

- [ ] **Step 1: Write failing tests**
  - `TestChatGroupEndpointsCRUD`;
  - `TestChatGroupForeignIs404`;
  - `TestFilesEndpointsNeedModule` → 409 `files.module_disabled`;
  - `TestAdminAreasNeedAdminScope` → 403 for a plain user;
  - `TestAdminQuotaPatch`;
  - `TestMethodNotAllowed`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'ChatGroup|FilesEndpoints|AdminAreas|AdminQuota'`. Expected: FAIL.
- [ ] **Step 3: Implement** with the `handlePortalChatItem` path-split style. Add the OpenAPI paths and schemas, plus the api-surface rows.
- [ ] **Step 4: Run** the same command and `./scripts/check-docs.sh`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): chat group, file area and admin area endpoints`

### Task 12: Cross-module contract test

**Files:**
- Create: `gateway/backend/internal/areas/contract_e2e_test.go` (`//go:build e2e_area`)
- Modify: `.github/workflows/ci.yml` (Go job: one step after the e2e_agent step, `go test ./internal/areas/ -run TestAreaStoreContract -tags e2e_area -count=1`, and `go vet -tags e2e_area ./...`)

**Interfaces:**
- Consumes: `server-agent/internal/areastore/areastoretest` (Task 5), the Task 9 client and the Task 10 compaction.
- The test:
  - builds the test server with `go build -C <repo>/server-agent -o <tmp>/areastoretest ./internal/areastore/areastoretest`;
  - starts it on a free loopback port with one area and keys (admin, rw, ro);
  - drives the real client over plaintext loopback.

- [ ] **Step 1: Write the test** `TestAreaStoreContract` with subtests:
  - `write_read`, `dedup`;
  - `conflict_copy`: two clients, the same base. (Review Focus 1.)
  - `subscribe_live`;
  - `restart_recovers`: kill and restart the test server between appends; seqs stay gapless and the tree is unchanged. (Review Focus 2.)
  - `compact_then_truncated_reader`: a client with a cached tree at an old seq reloads after compaction. (Review Focus 5.)
  - `gc_deletes_unreferenced`;
  - `ro_key_cannot_write` → `ErrReadOnly` at the server (403 mapped).
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/areas/ -run TestAreaStoreContract -tags e2e_area -count=1 -v`. Expected: PASS. A failure here is a wire mismatch: fix the side that deviates from the Task 5 table.
- [ ] **Step 3: Run** `golangci-lint run --build-tags e2e_agent,e2e_area` in `gateway/backend`. Expected: clean.
- [ ] **Step 4: Commit** `test(areas): contract test against the real ServerAgent area store`

### Task 13: Portal chats are never captured

**Files:**
- Modify:
  - `internal/auth/token_store.go`: `Token.PortalChat bool`, documented;
  - `internal/gateway/auth.go`:
    - a new header const `portalChatHeaderName = "X-OP-Portal-Chat"`;
    - `loopbackPrincipal` sets `PortalChat` only when the internal secret is valid and the header is `1`;
    - `sessionPrincipal` no longer copies `user.ChatLogCommunication`;
    - `handlePortalChatSettings` still accepts `log_communication` (old clients) but ignores it.
  - `internal/gateway/run_as.go`: copy `PortalChat` onto the run-as token.
  - The three internal-loopback setters:
    - `chat_runs.go` `setRunLoopbackHeaders` and `live_transcription_ws.go` always set the header;
    - `mcp_image_relay.go` sets it only when the calling principal's `Token.PortalChat` is true.
  - `internal/portal/service_agent_run_tokens.go` `ResolveRunToken`: sets `PortalChat` when the session's origin is `routing.AgentOriginPortal`.
  - `internal/gateway/capture.go`: `capturingEnabled` returns false when `token.PortalChat`, before every other check.

- [ ] **Step 1: Write failing tests**
  - `TestCapturingEnabledNeverForPortalChat`: with the override on and `LogCommunication` true, `PortalChat` → false; an API token with `LogCommunication` → true.
  - `TestLoopbackPortalChatHeaderNeedsSecret`: the header without the internal secret → no principal; with the secret and without the header → `PortalChat` false.
  - `TestRunAsKeepsPortalChat`.
  - `TestChatRunLoopbackIsNotCaptured`: drive one chat run with a capture store wired and the override on. The usage event exists and the capture count is 0. Model it on the existing chat-run tests.
  - `TestMcpImageRelayMarksOnlyPortalChat`: a relay call from a portal-chat principal carries the header; one from an API-token principal does not.
  - `TestPortalOriginRunTokenIsPortalChat`: origin `portal` → true, `acp` → false.
  - `TestChatSettingsIgnoresLogCommunication`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/portal/ -run 'PortalChat|ChatRunLoopbackIsNotCaptured|McpImageRelayMarks|ChatSettingsIgnores'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Also list every remaining `internalAuthHeaderName` setter in the report, and say for each why it does or does not set the header.
- [ ] **Step 4: Run** `go test ./internal/gateway/ ./internal/portal/ ./internal/auth/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): portal chat traffic is never captured`

### Task 14: Portal UI

**Files:**
- Create:
  - `frontend/src/api/files.ts`: `filesApi(fetcher)` with `getFilesEnabled`, `listMyAreas`, `listAdminAreas`, `setAdminAreaQuota`;
  - `frontend/src/api/chatGroups.ts`: `chatGroupsApi` with list, create, rename, delete, setChats;
  - `components/FilesSettingsSection.tsx`, `components/AdminFileAreasTable.tsx`, and their tests.
- Modify:
  - `api.ts` (export and wiring), `api/system.ts` (settings fields);
  - `SystemSettings.tsx`: a Files panel inside the Storage panel. It holds:
    - the switch, `disabled={!storageEnabled}`;
    - the default storage server select, listing only `files_allowed` servers;
    - the user area quota in GiB;
    - the admin areas table;
  - the storage server editor: a "Allowed for files" checkbox (find where storage-role server settings are edited, from `ServerList.tsx` `section="storage"`);
  - `TokenList.tsx` / `ServiceTokensSection.tsx`: remove the portal chat's "log communication" control and show the hint "Portal chats are never recorded";
  - the captures admin view: the same hint;
  - `i18n.ts` (DE and EN) and `i18n.test.ts`.

- [ ] **Step 1: Write failing tests**
  - `FilesSettingsSection.test.tsx`:
    - the switch is disabled while storage is off;
    - the select lists only allowed servers;
    - saving sends `files_enabled`, `files_default_storage_server` and `files_user_area_quota_bytes` (GiB × 2^30).
  - `AdminFileAreasTable.test.tsx`: rows show owner, scope, server, used and quota; editing the quota calls `setAdminAreaQuota`; no title column exists.
  - The token list no longer renders the chat log toggle and shows the hint.
  - i18n keys exist in DE and EN.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/FilesSettingsSection.test.tsx src/components/AdminFileAreasTable.test.tsx src/i18n.test.ts`. Expected: FAIL.
- [ ] **Step 3: Implement.** Use the existing MUI patterns of the Storage panel.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm run build && npx vitest run --retry=2`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal-ui): files settings, admin area list and the no-capture hint`

### Task 15: Architecture docs and ADRs

**Files:**
- Create: `docs/architecture/cross-cutting/file-areas.md`, linked from `docs/architecture/README.md`. Sections:
  - intent;
  - model (areas, scopes, roots, chat groups);
  - keys and what storage sees;
  - the on-disk store;
  - the wire protocol: the Task 5 table, the framing and the limits;
  - CAS and conflict copies;
  - compaction, retention and GC (including the 1 h grace and the 30 min re-check);
  - placement, quotas and admin view;
  - the module switch;
  - deletion and purge;
  - captures;
  - phases 2–5 as "not yet".
- Modify `docs/architecture/09-architecture-decisions.md`, with ADRs in the ADR-179 format (`## ADR-NNN — Title`, **Context:**, **Decision:**, **Consequence:**, **Rejected:**, → links):
  - **ADR-180** "File areas are an encrypted chunk store with a compare-and-swap journal on storage servers": the approaches A/B/C from spec §5; the gateway stores no content.
  - **ADR-181** "Per-area data keys derived with HKDF; storage sees ids, sizes and timing only".
  - **ADR-182** "Concurrent writes become conflict copies".
  - **ADR-183** "Portal chats are never captured": it amends the capture ADR (find it with `grep -n "capture_override\|log_communication" 09-architecture-decisions.md`) with an **Amended by** line.
- Modify:
  - `cross-cutting/storage-servers.md`: §9 a routes pointer to file-areas, §25 `files_enabled` as a sub-switch;
  - `cross-cutting/persistence.md` §8: area DEKs and area secrets sealed; losing the capture key loses every area;
  - `cross-cutting/security-auth-rbac.md`: the capture exemption and the admin metadata view;
  - `cross-cutting/telemetry-usage-observability.md`, if it describes the chat capture opt-in;
  - `11-risks-and-technical-debt.md`: the capture-key loss for areas, the storage metadata leak, and plaintext checkpoints in gateway memory during compaction;
  - `12-glossary.md`: Area, Area root, Chat group, Conflict copy, Checkpoint, Compaction;
  - `README.md`.

- [ ] **Step 1: Write** the docs, with no reference to `docs/superpowers`.
- [ ] **Step 2: Run** `./scripts/check-docs.sh`. Expected: PASS.
- [ ] **Step 3: Commit** `docs: file areas architecture and ADR-180 to ADR-183`

---

## Rulings made while planning (check while reviewing)

- **No user UI for areas or chat groups in phase 1.**
  - The file panel of phase 2 is where users first see them.
  - Phase 1 ships the API, the admin settings and the admin area list.
  - Cost if wrong: one more UI task in this PR.
- **`files_user_area_quota_bytes` is a per-area default for user areas**, not a total per user.
  - A total would need the gateway to split quota across areas on several servers.
  - Cost if wrong: a later sum check in `EnsureUserArea` plus a reported-usage check.
- **Moving an area to another storage server is not in phase 1.**
  - Phase 1 refuses opting out, role removal and deletion of a server that holds areas (`files.server_in_use`).
  - Moving becomes its own follow-up issue.
  - Cost if wrong: admins cannot drain a storage server until then.
- **Deletion is found by an orphan sweep**, not by hooks in chat, group and user deletion. It is simpler and also catches cascades. The soft-delete window counts from detection, at most 1 h late.
- **The name key seals the path inside the payload**, so the spec's three subkeys all have a use.
- **Chunks are not compressed.** No new dependency in the gateway.
- **The agent's run-token traffic counts as portal chat traffic when the session started from the portal.** The per-user `log_communication` chat option goes away: it is reset by migration 161 and ignored by the API.
- **Files refuse a volatile store** (`files.key_required`), because DEKs on the memory driver would vanish at restart while the storage server keeps the ciphertext.
- **The cross-module contract builds the agent's test server with `go build -C`.** No shared Go module is introduced. Phase 4 copies `areacrypt` into the agent and checks it against `testdata/vectors.json`.
