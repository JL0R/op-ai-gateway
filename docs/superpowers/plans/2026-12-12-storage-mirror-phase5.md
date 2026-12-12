# Storage Mirror — Phase 5 (optional sync between storage servers) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** For a source with its `sync` flag on, every storage server serving it pulls the
immutable artifacts it is missing from every other server serving it, over the storage listener
with the existing peer keys, also with internet off, without ever evicting or overwriting a local
entry, and the portal edits the flag and shows each (source, peer) pass.

**Architecture:**
- **Store** (`internal/mirror/store`): `ListArtifacts` pages a source's artifact keys in byte order
  from a per-source sorted key snapshot (at most one minute old), so a page costs
  O(log n + limit) under the store lock; `BeginNoEvict` is a writer whose reservations never
  evict; `OpenBlobQuiet` opens a blob without touching its last access.
- **Serve** (`internal/mirror/serve`): two new listener routes for `storage` keys only,
  `GET /v1/mirror-sync/{source}/index` (a JSON page of artifact entries) and
  `GET|HEAD /v1/mirror-sync/{source}/blob?key=` (the stored bytes, never an upstream fetch); one
  sync worker per agent runs (source, peer) passes one at a time: it pages the peer's index, skips
  every key held locally, streams each missing blob into a non-evicting writer verified against
  the listed SHA-256 and size, and commits it with origin `sync`, copying the unverified mark and
  the stored content type.
- **Wire**: the served source spec gains `sync` and `sync_peers` (sent only to agents declaring
  the new feature `mirror_sync`, agent 0.33.0), the report's mirror part gains `sync` (per pair:
  state, times, counts, code), carried only while a pass runs and for 60 s after it ends.
- **Gateway**: computes `sync_peers` from the servers serving the source that declare
  `mirror_sync` and are reachable, republishes peers on listener and declaration changes, keeps
  the latest result per (server, source, peer) in memory and shows it in the storage server's
  mirror view under the no-leak rule. NetBird needs no change (verified, pinned by a test).
- **Portal**: the source editor's sync checkbox with its help text, the "Sync" column, and a sync
  status table in the storage server's mirror section.

**Tech Stack:** Go 1.26 (`server-agent`, `gateway/backend`), React + TypeScript + vitest
(`gateway/frontend`), Markdown docs. No new dependency. No migration.

**Spec:** `docs/superpowers/specs/2026-12-10-storage-mirror-design.md` (§5.8, §5.9, §8 item 5),
with the binding controller decisions `docs/superpowers/plans/phase5-design-decisions.md`
(D1–D12). What Phases 1–4 built is `docs/architecture/cross-cutting/storage-mirror.md` and
ADR-140 to ADR-143; read §3.1, §3.4, §3.8, §4, §9 (fills), §11 to §14 before any task. Phase 1–4
rulings stand unless this plan says otherwise.

**Scope:** spec §8 phase 5, one PR.

## Deviations from the design decisions

Each is forced or completed by what the code does; everything else follows D1–D12 as written.

1. **D8, when sync results travel.** The agent posts the transfer report **every second while it
   is non-empty** (`agent.transferReportInterval`, `agent.postTransferReport`), so a sync part
   present in every report would make every sync-enabled storage server post a report each second
   forever. Ruling: a pair's result is in the report **while its pass runs and for 60 s after it
   ended** (a dropped frame is repaired by the next tick); the gateway keeps the last result per
   (server, source, peer), never clears one because a report lacks it, and filters the rows to the
   current sync configuration when it builds the view. Consequence: after a gateway restart the
   view shows "no pass reported yet" until each pair's next pass (at most about 35 min).
2. **D4, index paging.** `Store.List` scans every entry of the source per page under the store
   lock and caps a page at 200; paging a million-key index through it costs O(n²/limit) lock time.
   The index route uses a new `Store.ListArtifacts` (artifacts only, 1..1000 per page, default
   500) over a per-source sorted key snapshot rebuilt at most once a minute while the source
   changes. A key added after the snapshot is found by the next pass; a key removed since is
   skipped.
3. **D4/D5, the content type.** OCI manifests by digest are **artifacts** whose stored content
   type is the manifest media type the adapter serves (`oci/manifest.go` `PutArtifact` with
   `MetaContentType`), so the synced copy must carry it. The blob answer sends
   `Content-Type: application/octet-stream` (net/http would otherwise sniff one) and the stored
   value in a new header `X-OP-Mirror-Content-Type`; the puller stores it as the entry's content
   type (at most 255 bytes of printable ASCII, else none).
4. **D6, eviction and the disk.** The store's `reserve` **evicts under `lru`** (`retention.go`), so
   "sync never evicts" needs a non-evicting writer (`Store.BeginNoEvict`); its refusal latches the
   store's `space_exhausted` only under `keep` (under `lru` an on-demand fetch would still make
   room). With no cap at all (portal `max_bytes` 0 and no `mirror_max_bytes`) nothing would stop
   sync before the volume is full, so a pull also needs the mirror volume's free space to stay at
   least **1 GiB** above the blob's size (`Options.FreeSpace`, wired to `diskspace.Free`), else the
   pass ends with the new code `mirror.sync_disk_low`.
5. **D6, the pass bounds made concrete.** At most **10 000 pulled entries**, **200 000 listed
   entries** and **16 failed entries** per (source, peer) pass. A pass stopped by the pull or list
   bound ends `partial` and continues from its cursor after **1 min**; a `done` or `failed` pass is
   followed by the next one after **30 min plus 0–5 min jitter**; the first pass of a new or changed
   pair starts **1 min plus 0–30 s jitter** after it appears. At most **64 pairs** per agent (the
   report bound) and **16 peers** per source in a document.
6. **D4, codes and order.** Checks run: key (`401 mirror.unauthorized`), key kind
   (`403 mirror.sync_forbidden` for an `ai` key, before any source check, so an AI key learns
   nothing about sources), served source (`404 mirror.source_unknown`), sync on
   (`404 mirror.sync_off`), scope (`403 mirror.source_forbidden`). A blob not held as an artifact is
   `404 mirror.not_held`; a malformed parameter `400 mirror.bad_request`.
7. **D4, blob reads leave last access alone.** `OpenBlob` touches `LastAccess`; a peer replicating
   a whole source would make every entry look recently used on the holder and skew `lru`. Blob
   answers use `Store.OpenBlobQuiet`.
8. **D8/D9, the view.** Besides the result rows, the storage mirror view gains `sync` on each
   served-source row and `agent.sync_declared`; a peer the caller may not view is shown with a
   blank id and name (the §12 no-leak rule), so `storageMirrorDTO` gains a server-view parameter.
   Each row also carries the gateway's `received_at`, so the portal can show staleness without
   trusting the agent's clock.

## Global Constraints

- **Repo rules:** English repo text (PRs, issues, commits, docs); no local host names or LAN IPs
  anywhere in repo text; conventional commits with a substantive body (the squash description is
  taken from it); no co-author trailer and no mention of Claude or AI in commits or PRs; never
  commit to `main`; all work on `feat/storage-mirror-phase5`; the plan, the spec and the decisions
  file are branch-local and removed before the PR.
- **Agent version:** `agent.Version = "0.33.0"` (MINOR: `agent.Features` gains `mirror_sync`),
  bumped once, in Task 2, with `sinceMirrorPhase5 = "0.33.0"`. Every `"0.32.2"` Version assertion
  in `server-agent/internal/agent/*_test.go` moves to `"0.33.0"` in the same commit.
- **ADR:** **ADR-144** (highest on main 98166eae is ADR-143). **No migration**: the `sync` column
  of `mirror_sources` exists (migration 133, read and written by `store/sqlite_mirror.go` and the
  Postgres store, `routing.MirrorSource.Sync`) and stays; the highest migration stays **135**.
  Recheck ADR-144, migration 135 and 0.33.0 against `origin/main` right before the PR; a collision
  renumbers in this branch.
- **Go, per module** (`server-agent`, `gateway/backend`): `golangci-lint fmt --diff`,
  `golangci-lint run` (gofumpt, gocritic), `go test ./...`, `GOOS=windows go vet ./...`; for
  `server-agent` also `go test -count=1 ./internal/archtest/` after every task (this plan adds no
  package and no import edge: `serve` keeps its allowlist; `diskspace` is reached only from
  `mirror_wiring.go` in package `main`). No Linux-tagged code changes, so no container run; no
  store or migration change, so the Postgres leg is not needed.
- **Gateway:** no new `portal.API` method and no changed API signature, so no
  `go generate ./internal/tracing/...`; new files get the SPDX header
  (`scripts/add-license-headers.sh`).
- **Frontend:** `npm test`, `npm run format:check`, `npm run lint`, `npm run build`; no ES2023 lib
  methods (`findLast`, `toSorted`, …: use loops); every new i18n key in `de` and `en`.
- **Complexity:** Sonar cognitive complexity ≤ 15 per function (Go and TS), ≤ 7 parameters.
- **Secrets:** the peer key is never logged, never in an error, report or message; sync logs name
  the source and the peer's server id only.
- **Agent messages and codes:** fixed English per code; never a path, URL, key or peer body in a
  report. New codes: `mirror.sync_forbidden`, `mirror.sync_off`, `mirror.not_held`,
  `mirror.peer_unreachable`, `mirror.peer_failed`, `mirror.sync_disk_low`. Report states of a pass:
  `running`, `done`, `partial`, `failed`.
- **Docs:** `scripts/check-docs.sh` passes (the branch-local plan and spec are the only tolerated
  failures, as in Phases 1–4).
- **Verification before the PR:** all of the above, and the local Sonar gate
  (`make sonar-scan`, then `make sonar-findings && make sonar-branch-findings`), judged by
  branch-attributed findings.

## Facts observed while planning (code on main 98166eae)

- `transfer.MirrorSourceSpec` has `name, type, config, redirect_hosts, credential_env`;
  `serve.sameSpec` compares exactly those, so new spec fields do not rebuild a source's handlers.
- `Store.List` (`store.go:320`) iterates the whole source map per page under `s.mu`; `maxListLimit`
  is 200. Entries are `KindArtifact` or `KindMeta`; `OriginSync` exists and is persisted as `sync`;
  `lru` evicts on-demand and sync entries first (`evictionCandidates`).
- `Writer.Write`/`Expect` → `Store.reserve`, which under `lru` calls `evictTo`.
- `OpenBlob` sets `LastAccess` and pins the blob; `Commit` of an artifact key already held keeps
  and returns the first entry.
- An artifact entry's `Meta` holds only `content-type` (`cache.go` `lead`); OCI by-digest
  manifests are artifacts served with that content type.
- `HeaderSHA256` (`X-OP-Mirror-SHA256`) and `HeaderUnverified` (`X-OP-Mirror-Unverified`) exist; a
  `files` fill already trusts the holder's stated SHA-256 and copies its unverified mark.
- A verified stored artifact is served on a hit **without** comparing it to the adapter's hash
  (`ArtifactChecked` doc), so a synced verified entry is trusted on the peer's hash for every type
  (D12's limit, stated as such in the docs).
- `peerClients.do` adds the peer key and `X-OP-Mirror-Origin: prefill`; the sync routes ignore the
  origin header.
- The storage listener mounts `/v1/mirror/` only (`storage/listener.go:257`); `serve.Handler`
  needs the full path.
- Gateway: every mirror write republishes every server of the mirror state (`mirrorWrite`), so a
  source's sync toggle already pushes the serving servers' documents. `desiredMirrorRules` grants
  every other storage server that serves any source a rule into each storage server's listen
  port, both directions — storage-to-storage sync is covered (D10).
- `agent_ingest.go` pushes the transfer document on flips of `mirror_serve`, `mirror_cache_list`,
  `mirror_oci_ports` and calls `NotifyMirrorDependents` on `mirror_serve` flips and capability
  changes; `mirrorDependents` lists profile clients and fill holders, not sync peers.
- `recordMirrorReport` returns early (no lock, no store) when the part carries no prefill, fill or
  delete results; cache listings are recorded before that return.
- Portal: `MirrorSourcesSection` keeps `draft.sync` and sends it, but shows no control; the column
  header is `mirrorColSync` ("Sync (phase 5, inactive)"); `mirrorStates.ts` has no `partial`.

## Review Focus

1. **A peer whose source holds hundreds of thousands to millions of keys, while the local store
   keeps changing.** Expected: each index page costs O(log n + limit) on a snapshot at most a minute
   old (no full sort per page, no full scan under the lock); one pass lists at most 200 000 and pulls
   at most 10 000 entries, ends `partial` and continues from its cursor a minute later.
   → Task 1 `TestListArtifactsReusesSnapshot`, Task 4 `TestSyncPassBoundsPartial`, Task 5
   `TestSyncWorkerPartialContinues`.
2. **A peer serving a body that does not match what it listed** (wrong bytes under the right
   header, a header hash that differs, a short or overlong body). Expected: nothing stored, no temp
   file left, the entry counted failed with `mirror.integrity_failed`, the pass going on, and ended
   `failed` after 16 failures. → Task 4 `TestSyncPassBodyMismatch`, `TestSyncPassFailureCap`.
3. **The local store full, under `keep`, under `lru`, or without any cap.** Expected: sync never
   evicts or overwrites anything; a blob that does not fit ends the pass `mirror.space_exhausted`
   (latching "store full" only under `keep`); without a cap the pass ends `mirror.sync_disk_low`
   before the volume's free space drops under 1 GiB. → Task 1 `TestBeginNoEvictNeverEvicts`,
   Task 4 `TestSyncPassStoreFullNeverEvicts`, `TestSyncPassDiskFloor`.
4. **A peer that goes away mid-pass or mid-body** (connection reset, a stalled body). Expected:
   the half-written blob is aborted, what was committed stays, the pass ends `failed`
   `mirror.peer_unreachable`, and the other pairs' passes still run. → Task 4
   `TestSyncPassPeerGoesAway`, Task 5 `TestSyncWorkerOtherPairsContinue`.
5. **Sync configuration churn**: the flag toggled repeatedly within a minute, a peer's endpoint
   changing, a source or peer removed while its pass runs, a peer whose document is not yet
   updated. Expected: no pass starts until a pair has been stable for a minute; a changed endpoint
   restarts that pair; removal cancels the running pass (no partial entry) and drops its result; a
   peer still on sync off answers `mirror.sync_off`, which the pass reports. → Task 5
   `TestSyncWorkerToggleChurn`, `TestSyncWorkerCancelsOnRemoval`, `TestSyncWorkerEndpointChange`,
   Task 4 `TestSyncPassPeerCode`, Task 6 `TestSourceSyncToggleRepublishes`.

---

## Phase A — Agent (`server-agent`)

### Task 1: Store: artifact index pages, non-evicting writers, quiet blob reads

**Files:**
- Modify: `server-agent/internal/mirror/store/store.go`, `index.go` (sourceIndex fields, bumps on
  put and delete), `retention.go` (`reserve` with a no-evict flag)
- Test: `server-agent/internal/mirror/store/store_test.go`

**Interfaces:**
- Consumes: `sourceIndex` (index.go:51), `Store.commit`/`removeEntries`, `Store.reserve`
  (retention.go:30), `ValidKeyText`, `maxListKeyBytes`.
- Produces:
  ```go
  const (
      defaultArtifactPage = 500
      maxArtifactPage     = 1000
      artifactSnapshotMaxAge  = time.Minute      // a changed source rebuilds at most this often
      artifactSnapshotIdleTTL = 10 * time.Minute // an unused snapshot is dropped
  )
  // ListArtifacts returns the KindArtifact entries of source whose key sorts after after (byte
  // order), at most limit (1..1000, 0 = 500), skipping keys over 1024 bytes and keys that are not
  // ValidKeyText; next is the last returned key when more such entries follow, else "". It reads a
  // sorted key snapshot of the source that may be up to artifactSnapshotMaxAge old: a key added
  // since is missing, a key removed since is skipped. An unknown source lists nothing.
  func (s *Store) ListArtifacts(source, after string, limit int) (entries []Entry, next string)
  // BeginNoEvict is Begin for a writer whose reservations never evict: a write that does not fit
  // the effective limit as the store stands fails with ErrSpaceExhausted under lru as under keep.
  // Such a refusal latches SpaceExhausted only under keep.
  func (s *Store) BeginNoEvict(source, key string, kind Kind) (*Writer, error)
  // OpenBlobQuiet is OpenBlob without touching the entry's LastAccess.
  func (s *Store) OpenBlobQuiet(e Entry) (*Blob, error)
  ```
- Rules:
  - `sourceIndex` gains `artGen uint64` (bumped when an artifact key is added or removed),
    `sorted []string`, `sortedGen uint64`, `sortedAt, sortedUsed time.Time`.
  - Rebuild when there is no snapshot, or `artGen != sortedGen` and `now − sortedAt ≥ 1 min`:
    copy the listable artifact keys under `s.mu`, release it, `slices.Sort`, re-take it and install
    the snapshot unless a newer one was installed meanwhile. A page binary-searches the first key
    after `after` and walks forward, looking each key up in `entries` (skip a missing or meta one),
    until `limit+1` hits.
  - Every `ListArtifacts` call drops the snapshots of all sources unused for 10 min.
  - A test hook `testHookArtifactSnapshot func(source string)` (unexported var) runs on each build.
  - `Writer` gains `noEvict bool`; `reserve(n int64, noEvict bool)`: over the limit with `noEvict`
    → `ErrSpaceExhausted`, latching `exhausted` only when the mode is not `lru`.

- [ ] **Step 1: Write the failing tests:**
  - `TestListArtifactsPagesInByteOrder`: 2 500 artifacts (keys `k0000`…), 3 meta entries, one
    1025-byte key and one key with `"\x01"` → `ListArtifacts(src, "", 1000)` 1000 keys ascending,
    `next == entries[999].Key`; the third page holds 500 and `next == ""`; no meta and neither
    bad key appear; `limit` 0 → 500 entries, 5000 → 1000; unknown source → nil, "".
  - `TestListArtifactsSnapshotAge` (injected `Now`): list once; commit `a-new` (sorts first) and
    `Remove` a key of page 2 → within 59 s `a-new` absent and the removed key absent; at 61 s a
    listing from "" starts with `a-new`.
  - `TestListArtifactsReusesSnapshot`: 200 000 artifacts; 200 pages of 1000 → the hook ran once;
    a commit then a page within the minute → still once; after 61 s → twice.
  - `TestBeginNoEvictNeverEvicts`: `lru`, `MaxBytes` 100, an 80-byte on-demand entry;
    `BeginNoEvict` + `Expect(30)` → `ErrSpaceExhausted`, the 80-byte entry still listed,
    `SpaceExhausted()` false; the same with `Write` of 30 bytes; a 15-byte blob → `Commit(meta,
    OriginSync, sum)` ok, origin `sync`. Under `keep` the refusal makes `SpaceExhausted()` true.
    A plain `Begin` under `lru` still evicts (unchanged).
  - `TestOpenBlobQuietKeepsLastAccess`: `LastAccess` before and after `OpenBlobQuiet` equal; the
    blob is pinned (an eviction while open spares it) until `Close`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/mirror/store/`. Expected: FAIL (undefined `ListArtifacts`, `BeginNoEvict`, `OpenBlobQuiet`).
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test -count=1 ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror store pages artifact keys from a sorted snapshot and writes without evicting`.

### Task 2: Wire contract, the `mirror_sync` feature and version 0.33.0

**Files:**
- Modify: `server-agent/internal/transfer/document.go`, `driver.go` (merge), `document_test.go`, `driver_test.go`
- Modify: `server-agent/internal/agent/features.go`, `agent.go` (version block), `features_test.go` (and every `*_test.go` asserting `"0.32.2"`)

**Interfaces:**
- Produces:
  ```go
  // transfer
  type MirrorSourceSpec struct {
      // … existing fields …
      // Sync: the source syncs between storage servers. Sent only to an agent declaring
      // mirror_sync.
      Sync bool `json:"sync,omitempty"`
      // SyncPeers are the other servers serving the source that declare mirror_sync, as this
      // server reaches their listeners (reachable ones only, at most 16, failover order).
      SyncPeers []MirrorEndpoint `json:"sync_peers,omitempty"`
  }
  type MirrorReport struct {
      // … existing fields …
      Sync []MirrorSyncResult `json:"sync,omitempty"`
  }
  // MirrorSyncResult is one (source, peer) pass: State "running", "done", "partial" or
  // "failed" (Code says why a pass failed), the agent-clock times, and its counts.
  type MirrorSyncResult struct {
      Source       string    `json:"source"`
      PeerServerID string    `json:"peer_server_id"`
      State        string    `json:"state"`
      Code         string    `json:"code,omitempty"`
      StartedAt    time.Time `json:"started_at"`
      FinishedAt   time.Time `json:"finished_at,omitzero"`
      Listed       int       `json:"listed"`
      Pulled       int       `json:"pulled"`
      PulledBytes  int64     `json:"pulled_bytes"`
      Skipped      int       `json:"skipped"`
      Failed       int       `json:"failed"`
  }
  const MaxSyncResults = 64 // results of one report (= the agent's pair cap)
  // agent
  const FeatureMirrorSync = "mirror_sync"
  const sinceMirrorPhase5 = "0.33.0"
  const Version = "0.33.0"
  ```
- Rules:
  - `Driver.Report` appends each consumer's `Sync` and counts it in the "mirror part present" test.
  - `{Name: FeatureMirrorSync, Since: sinceMirrorPhase5}` appended last; `declaredFeatureNames`
    declares it only with the serve role (with `mirror_serve`, `mirror_cache_list`); the
    `capabilitiesTemplates` comment names it.
  - Bump paragraph: "0.32.2 -> 0.33.0 is the single bump for the storage mirror's fifth phase
    (optional sync between storage servers). MINOR: agent.Features gains mirror_sync, declared
    with mirror_serve; the transfer document's served sources gain sync and sync_peers, the
    report's mirror part gains sync, and the storage listener gains GET and HEAD
    /v1/mirror-sync/{source}/index and /blob for storage peer keys. No setting is added."

- [ ] **Step 1: Write the failing tests:**
  - `document_test.go` `TestMirrorSourceSpecSyncWire`: a spec with `sync:true` and one peer
    round-trips byte-exact; a spec with neither marshals without the substrings `"sync"` and
    `"sync_peers"`; a document whose spec carries an unknown field still parses.
  - `driver_test.go` `TestReportMergesSync`: two consumers, one with only a sync result → the
    report has a mirror part with that result; no consumer with anything → `ok == false`.
  - `features_test.go` `TestMirrorSyncFeature`: literal `mirror_sync`, `Since == "0.33.0"`,
    declared with `MirrorDir` set, absent with only `MirrorClient` and with neither; the
    declaration tables add `FeatureMirrorSync` to the "neither" and "client only" exclusions;
    every `Version` assertion reads `0.33.0`.
- [ ] **Step 2: Run** `go test ./internal/transfer/ ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./... && go test -count=1 ./internal/archtest/ && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror_sync feature and the sync wire contract (0.33.0)`.

### Task 3: Sync routes on the storage listener

**Files:**
- Create: `server-agent/internal/mirror/serve/syncserve.go`, `syncserve_test.go`
- Modify: `server-agent/internal/mirror/serve/auth.go` (dispatch), `service.go` (`config.syncOn`, codes)
- Modify: `server-agent/internal/mirror/serve_util.go` (`HeaderContentTypeCopy`)
- Modify: `server-agent/internal/storage/listener.go` (second mount), `listener_test.go`

**Interfaces:**
- Consumes: Task 1 (`ListArtifacts`, `OpenBlobQuiet`), Task 2 (`MirrorSourceSpec.Sync`),
  `config.authorize`, `writeCode`, `methodAllowed`, `mirror.HeaderSHA256`, `mirror.HeaderUnverified`,
  `store.ValidKeyText`.
- Produces:
  ```go
  const syncPrefix = "/v1/mirror-sync/"
  const HeaderContentTypeCopy = "X-OP-Mirror-Content-Type" // in package mirror (serve_util.go), beside HeaderSHA256
  const (
      codeSyncForbidden = "mirror.sync_forbidden"
      codeSyncOff       = "mirror.sync_off"
      codeNotHeld       = "mirror.not_held"
      codeBadRequest    = "mirror.bad_request"
  )
  type syncIndexEntry struct {
      Key        string `json:"key"`
      SHA256     string `json:"sha256"`
      Size       int64  `json:"size"`
      Unverified bool   `json:"unverified,omitempty"`
  }
  type syncIndexPage struct {
      Entries []syncIndexEntry `json:"entries"`
      Next    string           `json:"next"`
  }
  func (s *Service) serveSync(w http.ResponseWriter, r *http.Request) // Handler dispatches every path below syncPrefix here
  ```
- Rules:
  - `config` gains `syncOn map[string]bool`, set in `buildConfigLocked` for served sources whose
    spec has `Sync`.
  - Order (after `methodAllowed`): bearer key (`401 mirror.unauthorized`, `WWW-Authenticate:
    Bearer`); `g.kind != "storage"` → `403 mirror.sync_forbidden`; source not served →
    `404 mirror.source_unknown`; `!syncOn` → `404 mirror.sync_off`; not in the key's scope →
    `403 mirror.source_forbidden`. Path `syncPrefix + <source> + "/index"` or `"/blob"`; anything
    else → plain `404` (`http.NotFound`).
  - **index**: `after` optional (≤ 1024 bytes, `ValidKeyText`), `limit` optional (decimal 1..1000,
    absent = 500); else `400 mirror.bad_request`. Answer `200`, `Content-Type: application/json`,
    `Cache-Control: no-store`, `syncIndexPage` with `entries` never null.
  - **blob**: `key` required (1..1024 bytes, `ValidKeyText`, else `400`); not stored as
    `KindArtifact` (missing or meta) → `404 mirror.not_held`; `OpenBlobQuiet` failing with
    `ErrNotFound` → `404 mirror.not_held`, another error → `500 mirror.io_failed`. Answer `200`
    with `Content-Type: application/octet-stream`, `Content-Length`, `Cache-Control: no-store`,
    `X-OP-Mirror-SHA256: <entry sha>`, `X-OP-Mirror-Unverified: 1` when unverified,
    `X-OP-Mirror-Content-Type: <stored content type>` when non-empty; `HEAD` sends the headers
    only. No `Range`. Never an upstream or adapter call.
  - The listener mounts `mux.Handle("/v1/mirror-sync/", s.opts.Mirror)` beside `/v1/mirror/`
    (the `Mirror` field comment names both).

- [ ] **Step 1: Write the failing tests** (`syncserve_test.go`, the `newSvc`/`do` helpers; entries
  committed through `e.s.st`):
  - `TestSyncRouteAuthOrder`: no key → 401 with `WWW-Authenticate`; the ai key on an unknown
    source → `403 mirror.sync_forbidden`; storage key, unknown source → `404 mirror.source_unknown`;
    served, sync off → `404 mirror.sync_off`; a storage grant without the source → `403
    mirror.source_forbidden`; `POST` → 405 with `Allow: GET, HEAD`; `/v1/mirror-sync/pypi/other` → 404.
  - `TestSyncIndexPage`: 3 artifacts (one unverified) and 1 meta → entries ascending with sha and
    size, `unverified` only on the one, no meta; `limit=2` → `next` = second key; `after=<second>`
    → the third, `next ""`; `limit` `0`, `1001`, `x` and a 1025-byte `after` → `400
    mirror.bad_request`; headers `application/json` and `no-store`.
  - `TestSyncBlob`: GET → the bytes, `Content-Length`, `X-OP-Mirror-SHA256`,
    `X-OP-Mirror-Content-Type: application/vnd.oci.image.manifest.v1+json`, `Content-Type:
    application/octet-stream`; the unverified entry → `X-OP-Mirror-Unverified: 1`; `HEAD` → headers,
    empty body; a meta key and a missing key → `404 mirror.not_held`; no `key` → 400; the entry's
    `LastAccess` unchanged; the fake upstream saw 0 requests (internet on).
  - `listener_test.go` `TestListenerMountsMirrorSync`: a `Mirror` handler recording paths receives
    `/v1/mirror-sync/x/index` whole.
- [ ] **Step 2: Run** `go test ./internal/mirror/serve/ ./internal/storage/ -run 'Sync|MirrorSync'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/storage/ && go test -count=1 ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): storage listener serves mirror sync index and blob routes to peer keys`.

### Task 4: One sync pass (`runSyncPass`)

**Files:**
- Create: `server-agent/internal/mirror/serve/syncpass.go`, `syncpass_test.go`
- Modify: `server-agent/internal/mirror/serve/service.go` (`Options.FreeSpace`, the unexported tuning)

**Interfaces:**
- Consumes: Task 1 (`BeginNoEvict`, `Lookup`), Task 2 (`MirrorSyncResult`), Task 3 (wire page,
  headers, codes), `peerClients.do` (peer.go), `config.peerKey`.
- Produces:
  ```go
  type Options struct {
      // … existing fields …
      // FreeSpace reports the free bytes of the mirror directory's volume; nil = no check.
      FreeSpace func() (uint64, error)
      // sync tunes the sync worker (tests); zero fields take the defaults.
      sync syncTuning
  }
  type syncTuning struct {
      maxPulls, maxListed, maxFailures        int           // 10 000, 200 000, 16
      initialDelay, initialJitter              time.Duration // 1 min, 30 s
      interval, intervalJitter, partialDelay   time.Duration // 30 min, 5 min, 1 min
      reportLinger, idleTimeout                time.Duration // 60 s, 2 min
  }
  type syncPair struct {
      source string
      peer   transfer.MirrorEndpoint
  }
  func (p syncPair) id() string // source + "\x00" + peer.ServerID
  const (
      statePartial         = "partial"
      codePeerUnreachable  = "mirror.peer_unreachable"
      codePeerFailed       = "mirror.peer_failed"
      codeSpaceExhausted   = "mirror.space_exhausted"
      codeSyncDiskLow      = "mirror.sync_disk_low"
      codeIntegrityFailed  = "mirror.integrity_failed"
      syncPageLimit        = 1000
      maxSyncPageBytes     = 2 << 20
      syncDiskFloor        = 1 << 30
      maxSyncContentType   = 255
  )
  // runSyncPass runs one pass of pair from cursor ("" = the start) and returns its terminal
  // result and the cursor to continue from (non-empty only for a partial pass). progress gets
  // the running result after every entry.
  func (s *Service) runSyncPass(ctx context.Context, pair syncPair, cursor string, progress func(transfer.MirrorSyncResult)) (transfer.MirrorSyncResult, string)
  ```
- Rules, in order:
  - No peer key in the document → `failed` `mirror.peer_failed`, no request.
  - Index page: `GET /v1/mirror-sync/<source>/index?after=<cursor>&limit=1000` (query by
    `url.Values.Encode`). Transport error → `failed` `mirror.peer_unreachable`. Non-200 → `failed`
    with the answer's `{"code"}` when it matches `^mirror\.[a-z_]{1,48}$`, else
    `mirror.peer_failed`. A body over 2 MiB, invalid JSON, a key not `ValidKeyText` or over 1024
    bytes, keys not strictly ascending or not after the cursor, a sha not 64 lower hex, a negative
    size, or `next` neither `""` nor the last key → `failed` `mirror.peer_failed`.
  - Per entry (`listed++`; the cursor moves to its key once handled):
    1. held locally under that key, any kind or hash → `skipped++` (local wins; never overwritten);
    2. `FreeSpace` set and `free < size + 1 GiB` → `failed` `mirror.sync_disk_low` (an error of
       `FreeSpace` is the same);
    3. `GET …/blob?key=`: transport error → `failed` `mirror.peer_unreachable`; `404` → `skipped++`
       (gone since the listing); other non-200 → `failed` with the peer code rule;
    4. `X-OP-Mirror-SHA256` ≠ the listed sha or `Content-Length` ≠ the listed size → `failed++`
       `mirror.integrity_failed`, body closed unread;
    5. `BeginNoEvict(source, key, KindArtifact)`, `Expect(size)`: `ErrSpaceExhausted` → `failed`
       `mirror.space_exhausted`; copy at most `size+1` bytes through an idle-timeout reader
       (2 min): a read error → `Abort`, `failed` `mirror.peer_unreachable`; byte count ≠ size →
       `Abort`, `failed++` `mirror.integrity_failed`;
    6. commit with `meta = {content-type: X-OP-Mirror-Content-Type}` when that header is 1..255
       bytes of `0x20..0x7e`, else none; `Commit(meta, OriginSync, sha)`, or
       `CommitUnverifiedExpect` when the listing marks the entry unverified; `store.ErrIntegrity`
       → `failed++` `mirror.integrity_failed`; another error → `failed` `mirror.io_failed`; ok →
       `pulled++`, `pulledBytes += size`.
  - The pass ends `failed` (with the last entry code) at the 16th failed entry; `partial` with the
    cursor when 10 000 pulled or 200 000 listed are reached; `done` when the index ends (`next ""`);
    a cancelled `ctx` ends it at once (the writer aborted) and the caller drops the result.
  - `StartedAt`/`FinishedAt` from `Options.Now`; nothing logged above debug per entry; one `Warn`
    per failed pass naming source, peer server id and code.

- [ ] **Step 1: Write the failing tests** (a holder `svcEnv` with sync on and the puller's peer key
  granted as a `storage` key; a puller `svcEnv` whose spec lists the holder's `httptest` host and
  port as `sync_peers`; a raw `httptest` fake peer where the holder must misbehave):
  - `TestSyncPassPullsMissingArtifacts`: holder 3 artifacts (one unverified, one with content type
    `application/vnd.oci.image.manifest.v1+json`) and 1 meta, puller already holds one of the keys
    with other bytes; both `AllowInternet: false` → `done`, listed 3, pulled 2, skipped 1; the
    puller's local entry unchanged; pulled entries origin `sync`, holder's sha, content type and
    unverified mark copied; the meta key absent; the holder's `LastAccess` values unchanged.
  - `TestSyncPassBodyMismatch`: fake peer listing sha X — (a) other bytes under `X-OP-Mirror-SHA256:
    X` → failed 1, nothing stored, the store's `tmp/` empty; (b) header sha Y → failed, the body
    handler observed no read; (c) `Content-Length` = size + 1 → failed; each with pass `done`.
  - `TestSyncPassFailureCap`: 20 mismatching entries → `failed`, `Failed == 16`, code
    `mirror.integrity_failed`, 16 blob requests.
  - `TestSyncPassMalformedIndex` (table): descending keys, a key equal to the cursor, a 63-hex sha,
    a negative size, `next` not the last key, a 3 MiB body → each `failed` `mirror.peer_failed`, 0
    blob requests.
  - `TestSyncPassStoreFullNeverEvicts`: puller `lru` cap 100 with an 80-byte on-demand entry, the
    peer lists a 30-byte entry → `failed` `mirror.space_exhausted`, the 80-byte entry still held,
    `Caps().SpaceExhausted` false; under `keep` → true.
  - `TestSyncPassDiskFloor`: `FreeSpace` returns `1<<30 + 10`, entry of 20 bytes → `failed`
    `mirror.sync_disk_low`, 0 blob requests.
  - `TestSyncPassPeerGoesAway`: fake peer hijacks and closes the connection after half of the
    second blob → `failed` `mirror.peer_unreachable`, first entry stored, second absent, `tmp/` empty.
  - `TestSyncPassBoundsPartial` (`sync.maxPulls = 2`, 5 missing) → `partial`, pulled 2, cursor =
    the second key; a pass from that cursor lists only the later keys.
  - `TestSyncPassVanishedEntry`: blob `404` → `skipped`, pass `done`.
  - `TestSyncPassPeerCode`: index `404 {"code":"mirror.sync_off"}` → `failed` `mirror.sync_off`;
    `502` with an HTML body → `mirror.peer_failed`.
  - `TestSyncPassNoPeerKey`: document without `peer_key` → `failed` `mirror.peer_failed`, 0 requests.
- [ ] **Step 2: Run** `go test ./internal/mirror/serve/ -run SyncPass`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; keep page validation, the per-entry pull and the
  commit in separate functions under the complexity cap.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/serve/ && go test -count=1 ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror sync pass pulls missing artifacts from a peer, verified and never evicting`.

### Task 5: Sync worker, Apply, report and wiring

**Files:**
- Create: `server-agent/internal/mirror/serve/syncworker.go`, `syncworker_test.go`
- Modify: `server-agent/internal/mirror/serve/service.go` (`Service` fields, `New`, `Apply`, `Report`, `Close`), `server-agent/mirror_wiring.go` (`FreeSpace`), `mirror_wiring_test.go`

**Interfaces:**
- Consumes: Task 4 (`runSyncPass`, `syncPair`, `syncTuning`), Task 2 (`MaxSyncResults`), `goLocked`,
  `transfer.EncodedLen`, `transfer.BoundPrefillReport`.
- Produces:
  ```go
  const maxSyncPairs = 64
  // syncState is one scheduled pair (guarded by Service.mu).
  type syncState struct {
      pair    syncPair
      order   int           // position in the document (source order, then peer order)
      due     time.Time
      cursor  string
      cancel  context.CancelFunc // set while its pass runs
      result  *transfer.MirrorSyncResult
      endedAt time.Time
  }
  func (s *Service) applySyncLocked(m transfer.MirrorServeSection, c *config) // called by Apply after s.cfg.Store
  func (s *Service) runSyncWorker()                                           // started by New through goLocked
  func (s *Service) syncReportLocked(now time.Time) []transfer.MirrorSyncResult
  ```
- Rules:
  - Desired pairs: for each spec of `m.Sources` in order that is served (`c.sources`) and has
    `Sync`, each `SyncPeers` entry with a non-empty `ServerID` and `Host` and `Port` in 1..65535,
    deduplicated by `ServerID`; at most 64 (one `Warn` per Apply that drops pairs).
  - A new pair, or one whose endpoint (host, port, tls, server_name) changed: `due = now +
    initialDelay + rand[0, initialJitter)`, cursor `""`, a running pass of it cancelled. A pair that
    left: its pass cancelled, its state and result forgotten. Unchanged pairs keep their schedule.
    Apply wakes the worker (a 1-buffered channel).
  - The worker runs one pass at a time: the earliest due pair (ties by `order`); waits with a timer
    for `due − now`, a wake, or the service context. The pass runs under a context cancelled by
    `syncState.cancel` or `Close`; progress results are stored under `s.mu` only while the state
    is still the scheduled one (identity check, as `results.set`).
  - After a pass: `done`/`failed` → cursor `""`, `due = end + interval + rand[0, intervalJitter)`;
    `partial` → cursor kept, `due = end + partialDelay`. Durations come from `Options.Now`
    differences (the default `time.Now` carries the monotonic reading, so a wall-clock jump
    neither starts nor stalls a pass).
  - Report: a pair's result while `running`, or within `reportLinger` (60 s) of `endedAt`, in
    `order`, at most `MaxSyncResults`. `Service.Report` carries `Sync`, includes a mirror part when
    only sync results exist, and gives the prefill results `MaxPrefillReportBytes −
    EncodedLen(lists) − EncodedLen(sync)`.
  - No sync pair (no sources, no mirror section, sync off everywhere) → the worker only waits.
  - `mirror_wiring.go`: `FreeSpace: func() (uint64, error) { return diskspace.Free(cfg.MirrorDir) }`.

- [ ] **Step 1: Write the failing tests** (short tuning: `initialDelay` 50 ms, jitters 0,
  `interval` 1 h, `partialDelay` 20 ms, `reportLinger` 100 ms):
  - `TestSyncWorkerFirstPassAfterInitialDelay`: holder with 2 artifacts; Apply → no index request
    within 30 ms; then `done` with pulled 2 in `Report().Mirror.Sync`; 100 ms after the end the
    report has no mirror part.
  - `TestSyncWorkerToggleChurn`: 20 Applies alternating sync on/off every 10 ms, ending on → the
    holder sees its first index request no earlier than 50 ms after the last Apply, and exactly one
    pass.
  - `TestSyncWorkerCancelsOnRemoval`: holder blob handler blocks; Apply without the source's sync
    mid-blob → the handler's request context is cancelled, no entry under that key, `tmp/` empty,
    no sync result in the report.
  - `TestSyncWorkerSequential`: two sources × one peer → the holder never sees two requests at once
    (max concurrent 1).
  - `TestSyncWorkerOtherPairsContinue`: peer A unreachable (closed port), peer B healthy → A
    `failed` `mirror.peer_unreachable`, B `done`.
  - `TestSyncWorkerPartialContinues` (`maxPulls` 2, 5 missing) → `partial`, `partial`, `done`;
    the third pass's index request starts after the second key.
  - `TestSyncWorkerEndpointChange`: same peer id with a new port → the old pass cancelled, the next
    pass goes to the new port and lists from "".
  - `TestSyncWorkerPairCap`: 70 peers on one source → 64 pairs scheduled.
  - `TestReportSyncWithinBudget`: sync results plus a 500 KiB prefill result and two list results →
    the prefill budget shrinks by the encoded sync results (`BoundPrefillReport` defers the second
    run), the sync results all present.
  - `mirror_wiring_test.go` `TestMirrorServiceFreeSpaceWired`: the built service's
    `opts.FreeSpace` is non-nil and returns without error for a temp `MirrorDir`.
- [ ] **Step 2: Run** `go test ./internal/mirror/serve/ -run 'SyncWorker|ReportSync' && go test . -run FreeSpace`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./... && go test -count=1 ./internal/archtest/ && GOOS=windows go vet ./... && golangci-lint fmt --diff && golangci-lint run`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror sync worker schedules sequential passes per source and peer and reports them`.

## Phase B — Gateway (`gateway/backend`)

### Task 6: Document: `sync` and `sync_peers`, dependents, the feature flip

**Files:**
- Modify: `gateway/backend/internal/portal/service_storage_document.go` (feature constant), `service_mirror_types.go` (spec DTO), `service_mirror_document.go`, `service_mirror_document_test.go`, `service_mirror_test.go`
- Modify: `gateway/backend/internal/gateway/agent_ingest.go`, `agent_transfers_mirror_test.go`
- Test only: `gateway/backend/internal/portal/service_netbird_mirror_policies_test.go`

**Interfaces:**
- Consumes: the agent contract of Task 2; `mirrorServers`, `mirrorEndpoint`, `agentHas`,
  `mirrorDependents`, `addProfileDependents`.
- Produces:
  ```go
  const AgentFeatureMirrorSync = "mirror_sync" // since agent 0.33.0: the server pulls sync sources from its peers
  const maxMirrorSyncPeers = 16
  type AgentMirrorSourceSpecDTO struct {
      // … existing fields …
      Sync      bool                     `json:"sync,omitempty"`
      SyncPeers []AgentMirrorEndpointDTO `json:"sync_peers,omitempty"`
  }
  // addMirrorSyncPeers sets Sync and SyncPeers on the specs (parallel to served) of the sources
  // with sync on, for a server declaring mirror_sync.
  func (s *Service) addMirrorSyncPeers(ctx context.Context, srv routing.AIServer, in mirrorDocInputs, served []routing.MirrorSource, specs []AgentMirrorSourceSpecDTO) error
  // addSyncDependents adds to out every other server serving a source serverID serves with sync on.
  func addSyncDependents(out map[string]bool, st mirrorState, serverID string)
  ```
- Rules:
  - `mirrorServeSection` calls `addMirrorSyncPeers` only when `agentHas(srv.ID,
    AgentFeatureMirrorSync)`; an older agent's spec JSON stays byte-identical to today.
  - Peers: `mirrorServers(in)[src.ID]` in failover order, minus `srv`, minus servers not known to
    declare `mirror_sync`; each through `mirrorEndpoint(ctx, peer, srv)` (memoized per peer;
    `nil` = no path → left out); at most 16. `Sync` is set even when no peer remains.
  - `mirrorDependents` also calls `addSyncDependents`, so a listener move or declaration change of a
    server republishes its sync peers.
  - `agent_ingest.go`: `hadMirrorSync`; a flip of `mirror_sync` pushes the server's own transfer
    document and calls `NotifyMirrorDependents` (the comment block lists the feature).

- [ ] **Step 1: Write the failing tests:**
  - `TestServeSectionSyncPeers`: storage A, B, C serve `pypi` (sync on) and `hf` (sync off); A and
    B declare `mirror_sync`, C does not → A's `pypi` spec `sync:true`, `sync_peers` = [B's
    endpoint]; `hf` without either field; with B unreachable from A → `sync:true`, no `sync_peers`.
  - `TestServeSectionSyncOldAgent`: A without `mirror_sync` → the marshalled section contains no
    `"sync"` substring.
  - `TestServeSectionSyncPeerOrderAndCap`: 18 peers with priorities → 16, in priority then id order.
  - `TestMirrorDependentsIncludeSyncPeers`: A and B share a sync source → `mirrorDependents(B)`
    holds A; with sync off it does not (unless a profile or fill makes it a dependent).
  - `TestSourceSyncToggleRepublishes` (`service_mirror_test.go`): `UpdateMirrorSource` sync false →
    true publishes A's and B's documents, and A's new ETag differs.
  - `gateway` `TestMirrorSyncFeatureFlipPushesDocument`: a sample adding `mirror_sync` pushes the
    server's document and its sync peer's.
  - `TestDesiredMirrorRulesCoverSyncPeers` (NetBird, no code change): two storage servers serving
    one source, both mesh-ready → a rule A→B on B's port and B→A on A's port (pins D10).
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'Sync'`. Expected: FAIL (except the NetBird pin, which passes already).
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./... && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror documents carry sync peers to storage servers declaring mirror_sync`.

### Task 7: Sync report ingest and the storage server's sync view

**Files:**
- Create: `gateway/backend/internal/portal/service_mirror_sync.go`, `service_mirror_sync_test.go`
- Modify: `gateway/backend/internal/portal/service_mirror_types.go`, `service_mirror.go` (`mirrorRuntime`), `service_mirror_prefill.go` (`recordMirrorReport`), `service_mirror_storage.go`
- Modify: `gateway/backend/internal/gateway/agent_transfers.go`, `agent_transfers_mirror_test.go`

**Interfaces:**
- Consumes: Task 2's report fields, Task 6 (`AgentFeatureMirrorSync`), `mirrorServerView`,
  `serverNames`, `mirrorServerViewOf`, `allServersView`, `validMirrorSourceName`.
- Produces:
  ```go
  type AgentMirrorReport struct { /* … */ Sync []AgentMirrorSyncResult `json:"sync"` }
  type AgentMirrorSyncResult struct { // mirrors transfer.MirrorSyncResult field for field
      Source, PeerServerID, State, Code string // json: source, peer_server_id, state, code
      StartedAt, FinishedAt                time.Time
      Listed, Pulled, Skipped, Failed      int
      PulledBytes                          int64
  }
  type StorageMirrorSyncDTO struct {
      Source       string     `json:"source"`
      PeerServerID string     `json:"peer_server_id"` // "" when the caller may not view the peer
      PeerName     string     `json:"peer_name"`
      State        string     `json:"state"`
      Code         string     `json:"code"`
      StartedAt    time.Time  `json:"started_at"`
      FinishedAt   *time.Time `json:"finished_at"`
      Listed, Pulled, Skipped, Failed int   // json: listed, pulled, skipped, failed
      PulledBytes  int64      `json:"pulled_bytes"`
      ReceivedAt   time.Time  `json:"received_at"` // gateway clock
  }
  // StorageMirrorDTO gains Sync []StorageMirrorSyncDTO `json:"sync"` (never null);
  // StorageMirrorSourceDTO gains Sync bool `json:"sync"`; StorageMirrorAgentDTO gains
  // SyncDeclared bool `json:"sync_declared"`.
  type mirrorSyncRecord struct { res AgentMirrorSyncResult; receivedAt time.Time }
  // mirrorRuntime gains: sync map[string]map[string]mirrorSyncRecord // server id → source+"\x00"+peer
  func (s *Service) recordMirrorSyncResults(serverID string, results []AgentMirrorSyncResult)
  func (s *Service) storageMirrorSyncRows(serverID string, st mirrorState, set routing.StorageMirrorSettings, view mirrorServerView) []StorageMirrorSyncDTO
  func (s *Service) storageMirrorDTO(ctx context.Context, srv routing.AIServer, canManage bool, view mirrorServerView) (StorageMirrorDTO, error)
  // gateway/agent_transfers.go
  const maxTransferReportMirrorSync = 64
  func boundMirrorSync(serverID string, m *portal.AgentMirrorReport)
  ```
- Rules:
  - `boundMirrorSync` (after `boundMirrorCacheLists`): more than 64 results → `m.Sync = nil` and a
    `Warn`, the rest of the part kept; a result is dropped alone when its source fails
    `validMirrorSourceName`, its peer id is empty, over 64 bytes or not printable ASCII, its state
    is not `running|done|partial|failed`, a count is negative, its code is not
    `^[a-z0-9_.]{0,64}$`, or `started_at` is zero.
  - `recordMirrorReport` records the sync results first, before its early return (in memory only,
    no prefill lock). A result replaces the stored one of its (source, peer) with the gateway's
    `receivedAt`; nothing is removed because a report lacks it; a server keeps at most 64 records
    (the oldest `receivedAt` leaves first).
  - Rows: only records whose source the server serves now with sync on, in the settings' priority
    order, then by peer name and id; a peer that is no longer a server is left out; a peer the
    view does not show gets blank id and name; `finished_at` nil while zero.
  - `StorageMirror` builds the view with `mirrorServerViewOf(ctx, p, names)` (`serverNames`);
    `PutStorageMirror` passes `allServersView(names)`. Source rows carry `sync` from the source;
    `agent.sync_declared` is `agentHas(srv.ID, AgentFeatureMirrorSync)`.

- [ ] **Step 1: Write the failing tests:**
  - `TestRecordMirrorSyncResults`: a report with A/`pypi`/B and A/`pypi`/C → both rows; a later
    report with only the B result (`done`) → B updated, C kept; `received_at` is the injected clock.
  - `TestStorageMirrorSyncRowsFiltered`: rows for a source switched to sync off, for a source no
    longer served and for a deleted peer → absent; a non-system storage viewer who cannot view C →
    C's row with blank `peer_server_id` and `peer_name`; system scope → both shown with names.
  - `TestStorageMirrorSyncFlags`: source rows carry `sync`; `agent.sync_declared` follows the
    declaration; `sync` is `[]` without records.
  - `TestStorageMirrorSyncRecordCap`: 70 distinct pairs → 64 kept, the 6 oldest gone.
  - `gateway` `TestMirrorSyncReportBounds`: 65 results → `Sync` dropped, fills still ingested; one
    result with state `stuck`, one with code `Mirror.X`, one with a 65-byte peer id → only those
    dropped.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'MirrorSync|StorageMirror'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./... && GOOS=windows go vet ./... && golangci-lint fmt --diff && golangci-lint run`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): ingest mirror sync results and show them in the storage server's mirror view`.

## Phase C — Portal (`gateway/frontend`)

### Task 8: Sync flag in the source editor and the sync status table

**Files:**
- Modify: `gateway/frontend/src/api/mirror.ts`, `src/components/MirrorSourcesSection.tsx` and test, `src/components/StorageMirrorSection.tsx` and test, `src/components/mirror/mirrorStates.ts`, `src/components/shared/format.ts`, `src/components/mirror/__fixtures__/mirrorFixtures.ts`, `src/i18n.ts`
- Create: `gateway/frontend/src/components/mirror/MirrorSyncStatus.tsx`, `MirrorSyncStatus.test.tsx`

**Interfaces:**
- Consumes: Task 7's DTO fields.
- Produces:
  ```ts
  export interface StorageMirrorSync {
    source: string; peer_server_id: string; peer_name: string; state: string; code: string;
    started_at: string; finished_at: string | null; listed: number; pulled: number;
    pulled_bytes: number; skipped: number; failed: number; received_at: string;
  }
  // StorageMirror gains sync: StorageMirrorSync[]; StorageMirrorSource gains sync: boolean;
  // StorageMirrorAgent gains sync_declared: boolean
  export function MirrorSyncStatus(props: Readonly<{ t: Translation; mirror: StorageMirror }>): JSX.Element | null
  ```
- Rules:
  - Source editor: a checkbox `id="mirror-source-sync"` (label `mirrorSourceSync`, help
    `mirrorSourceSyncHelp` below it) after the variant group field, bound to `draft.sync`; the
    table header `mirrorColSync` reads "Sync" / "Sync".
  - `MirrorSyncStatus`, placed in `StorageMirrorSection` after the sources table: `null` when no
    served source has `sync`; an info alert `mirrorSyncAgentOld` when the agent reported but
    `sync_declared` is false; `mirrorSyncNone` when there are no rows; else a table (aria-label
    `mirrorSyncTitle`) with source, peer (`peer_name`, or `mirrorServerHidden` when
    `peer_server_id` is blank), state chip (`mirrorStateLabel`/`mirrorStateStatus`), last pass
    (`formatDate(finished_at ?? started_at, '-')`), pulled (`${pulled} (${formatBytes(pulled_bytes)})`),
    skipped, failed and the code's label (the error-code map, raw when unknown).
  - `mirrorStates.ts`: `partial` → `mirrorStatePartial`, status `watch`.
  - `format.ts` error-code map gains `mirror.peer_unreachable`, `mirror.peer_failed`,
    `mirror.sync_off`, `mirror.sync_disk_low`, `mirror.sync_forbidden`, `mirror.not_held`.
  - i18n (de and en): `mirrorColSync` "Sync"; `mirrorSourceSync` "Sync between storage servers" /
    "Zwischen Storage-Servern synchronisieren"; `mirrorSourceSyncHelp` (en) "Storage servers that
    serve this source pull the files they are missing from each other every 30 minutes, also
    without internet. Both ends need agent 0.33.0. Only files are synced, not package indexes or
    other metadata: a server serves a synced file once it holds the matching metadata itself.
    Synced files never displace other cache entries." (de equivalent); `mirrorSyncTitle`,
    `mirrorSyncAgentOld` ("This storage server's agent does not sync (needs agent 0.33.0)."),
    `mirrorSyncNone` ("No sync pass reported yet."), `mirrorSyncColPeer`, `mirrorSyncColLastPass`,
    `mirrorSyncColPulled`, `mirrorSyncColSkipped`, `mirrorSyncColFailed`, `mirrorSyncColCode`,
    `mirrorStatePartial` ("Partial"), and the six `errorMirror…` labels.

- [ ] **Step 1: Write the failing tests:**
  - `MirrorSourcesSection.test.tsx`: the "Sync" header; opening a source, ticking
    `mirror-source-sync` and saving sends `sync: true`; the help text is shown.
  - `MirrorSyncStatus.test.tsx`: two rows (one `partial` → "Partial", one with a blank peer id →
    "Server not visible", code `mirror.peer_unreachable` → its label); `sync_declared: false` with
    `reported: true` → the old-agent alert; sync source without rows → "No sync pass reported
    yet."; no sync source → renders nothing.
  - `StorageMirrorSection.test.tsx`: the fixture with a sync source and one row renders the table.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/MirrorSourcesSection.test.tsx src/components/mirror/MirrorSyncStatus.test.tsx src/components/StorageMirrorSection.test.tsx`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `npm test && npm run format:check && npm run lint && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): edit the mirror sync flag and show each storage server's sync passes`.

## Phase D — Documentation

### Task 9: Architecture docs and ADR-144

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-mirror.md`, `docs/architecture/09-architecture-decisions.md`, `docs/architecture/reference/api-surface.md`, `docs/architecture/reference/openapi.yaml`, `docs/architecture/reference/data-model.md` (the `sync` column is now used), `docs/architecture/cross-cutting/security-auth-rbac.md`, `docs/architecture/cross-cutting/agent-runtime-manager.md` (feature table row and the bump paragraph), `docs/architecture/cross-cutting/networking-mesh.md` (§14: sync uses the existing storage-to-storage rules), `server-agent/README.md`
- Not modified: `docs/architecture/reference/config-env.md` (no setting is added)

**Interfaces:** Consumes everything above; produces no code.

- [ ] **Step 1: storage-mirror.md**: intro (sync), decision-record list (ADR-144), §1 components
  (the sync worker, `mirror_sync`); §3.1 the two `/v1/mirror-sync/` routes, their check order and
  codes; §3.4 `ListArtifacts`' snapshot, the non-evicting sync writer, quiet blob reads, synced
  entries counting as on-demand for `lru`; a new **§3.14 "Sync between storage servers"** (D1–D7 as
  built: pairs from `sync_peers`, the schedule and jitter, the pass algorithm and its bounds,
  local wins, metadata never synced — Maven sidecars included, the content-type copy, the
  unverified mark, internet off, the disk floor, the states and codes); §4 the peer key also opens
  the sync routes (per server, not per pair: ADR-144); §11 the spec's `sync` and `sync_peers` (only
  for `mirror_sync`), the report's `sync` part (while running and 60 s after), its bound and the
  report budget change, the flip and dependents push; §12 the source editor's sync flag and the
  storage server's sync table, the no-leak rule for peers, `received_at`; §13 NetBird (sync uses
  the storage-to-storage rules; no change) and trust (a synced file is trusted on the peer's listed
  SHA-256, verified against it while streaming; a verified synced file is served without a later
  comparison, the fill rule extended); §14 remove the "No sync between storage servers" item and add
  the sync limits (metadata not synced: a server serves a synced file only once it holds its own
  metadata, offline only from a fill or an earlier online refresh, and the forwarder fails over
  meanwhile; sync never evicts or overwrites, so a full store stops it; at most 64 pairs per agent
  and 16 peers per source; up to a minute's lag of the index snapshot; results lost on a gateway
  restart until the next pass; an OCI tag manifest is metadata, so only digest pulls of synced
  images work offline); §15 the new codes.
- [ ] **Step 2: ADR-144** "Storage servers sync a source's artifacts by pulling from their peers
  over the storage listener with the existing per-server peer keys; metadata is never synced and
  sync never evicts" — context (§5.8, the fill trust model, the 1 s report cadence, the store's
  evicting reservations, the list cost), decision (D1–D12 with the deviations above, notably
  per-server keys instead of the spec's per-pair keys), alternatives (per-pair keys: a key per
  ordered pair grows quadratically and adds nothing a scoped per-server key does not; push sync:
  the sender cannot know the receiver's room; comparing digests of whole indexes: needs a
  canonical index encoding and still a key walk to find the difference; syncing metadata: a peer's
  page could replace a fresher local one and would need per-type merge rules; sync status in the
  telemetry block: persisted on every change), consequences (storage peers can enumerate each
  other's artifact keys; a compromised peer can plant artifacts under keys a server does not hold,
  bounded by the peer key and local-wins; extra mesh traffic every 30 min per pair).
- [ ] **Step 3: reference docs**: api-surface §5.4 (the spec fields and the report part) and the
  storage mirror row (`sync`, `sync_declared`, the source rows' `sync`); openapi (the
  `StorageMirror` response schema); data-model (`mirror_sources.sync`: whether the source syncs
  between storage servers); security-auth-rbac (threat rows: a peer serving a manipulated body
  during sync; an AI read key on the sync routes; a peer enumerating keys; sync filling a disk);
  agent-runtime-manager (`mirror_sync` row, `Since: "0.33.0"`, and the `0.32.2 → 0.33.0` paragraph);
  networking-mesh §14 (one sentence); README (the sync routes and the feature).
- [ ] **Step 4: Run** `scripts/check-docs.sh`. Expected: PASS (the branch-local plan and spec are
  the only tolerated failures).
- [ ] **Step 5: Commit** `docs: storage mirror phase 5 (sync between storage servers) and ADR-144`.

---

## Self-review notes

| Spec / decision | Tasks |
|---|---|
| §5.8 flag off by default, periodic compare, pull missing immutable artifacts over the storage listener | T2 (wire), T3 (routes), T4 (pass), T5 (schedule), T6 (document) |
| §5.8 metadata not synced; each server refreshes its own | T3 (index lists artifacts only), T4, T9 (§14) |
| §5.8 works with internet off | T3 (never an upstream call), T4 `TestSyncPassPullsMissingArtifacts` (both offline) |
| §5.8 per-pair key → per-server peer key (D3) | T3 (storage kind + scope), T9 (ADR-144) |
| §5.8 NetBird follows `op-gw-mirror` (D10) | T6 `TestDesiredMirrorRulesCoverSyncPeers` (no code change) |
| §5.8 synced entries count as on-demand for retention | existing `evictionCandidates`; T4 commits `OriginSync`; T9 |
| §5.9 trust: complete files, published hashes | T4 (sha and size while streaming, nothing partial), T9 (§13 trust and the peer-hash limit) |
| D2 `sync`/`sync_peers` only for `mirror_sync`, reachable only | T6 |
| D4 routes, storage keys only, sync-on only, never upstream, HEAD | T3 |
| D5 local wins, meta never, verify, origin sync, unverified copied | T4 |
| D6 one worker, sequential, 30 min + jitter, ~1 min first pass, bounded, never evicts, peer error ends only that pair | T1, T4, T5 |
| D7 internet off; stops when not serving | T4, T5 (no pairs → idle) |
| D8 report and in-memory view | T2, T5, T7 (cadence per deviation 1) |
| D9 portal editor, column, status, de + en | T8 |
| D11 0.33.0, ADR-144, no migration | T2, T9, Global Constraints |
| D12 limits | T9 |

Phase 4's carried question (Maven sidecars with their artifacts) is settled by D5: sidecars are
metadata and are not synced; a client's `.sha1` request to a server holding only the synced jar is
a miss (`miss-offline` offline), so the forwarder fails over.
