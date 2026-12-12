# Storage mirror Phase 5 (optional sync) — controller design decisions

Spec: docs/superpowers/specs/2026-12-10-storage-mirror-design.md §5.8 (sync), §5.9 (trust), §8 item 5.
State on main (98166eae): `mirror_sources.sync` column exists, the portal API accepts and stores `sync`, the
portal shows it read-only as "Sync (phase 5, inactive)"; the store records origin `sync` (lru evicts
on-demand and sync entries first); per-server peer keys (`storage` kind grants) already open every source
another storage server serves (used by prefill peer routing and fills); storage listener serves
`/v1/mirror/{source}/...`.

D1  Agent-driven pull sync: for each source with sync on, each storage server serving it pulls the missing
    immutable artifacts from every peer that serves the same source with sync on and declares the new agent
    feature `mirror_sync`.
D2  Document: MirrorSourceSpec gains `sync` (bool) and `sync_peers` ([]MirrorEndpoint: the other servers
    serving that source with sync on and `mirror_sync`, reachable endpoints only). Sent only to agents
    declaring `mirror_sync` (older agents get neither). A sync change rebuilds documents like any source edit.
D3  Auth: reuse the existing per-server peer key (`storage` grant) — spec §5.8 says "per-pair key"; Phase 1
    implemented per-server peer keys that open every other server's sources; ruling: reuse, record in ADR.
D4  New storage-listener routes, `storage`-kind keys only (an `ai` key is 403), only for a source this
    server serves AND has sync on (else 404 mirror.source_unknown / a dedicated sync-off code):
    - `GET /v1/mirror-sync/{source}/index?after=<key>&limit=<1..1000, default 500>` → JSON page of
      artifact entries only (kind artifact; meta never) `{entries:[{key,sha256,size,unverified}], next}`,
      byte-order by key, keys that are not listable (over 1024 bytes, invalid UTF-8, control chars) skipped.
    - `GET /v1/mirror-sync/{source}/blob?key=<key>` → the stored bytes of an artifact entry, with
      `X-OP-Mirror-SHA256` and Content-Length; 404 when not held; NEVER fetches upstream; HEAD allowed.
D5  Comparison and pull: page through the peer index; an entry whose key is not stored locally is pulled
    (a key already stored locally, any kind/hash, is skipped — local wins; meta is never synced). The body
    is verified against the listed sha256 and size while streaming, then committed with origin `sync`, the
    unverified mark copied. Content addressing dedupes identical blobs.
D6  Schedule: one sync worker per agent, sources and peers processed sequentially; a pass per (source, peer)
    every 30 min (plus jitter); first pass ~1 min after the source/peer set changes or the agent starts;
    bounded per pass (e.g. at most 10 000 entries or the remaining room). Sync never causes eviction: an
    entry that would not fit without evicting ends the pass with a `mirror.space_exhausted`-like code.
    A peer that is unreachable or answers an error ends that (source, peer) pass; others continue.
D7  Sync works with internet off (no upstream involved) and stops when the mirror is not serving
    (local hard switch off, no sources).
D8  Report: MirrorReport gains `sync` — per (source, peer) the last pass: state, started/finished time,
    pulled entries and bytes, skipped/failed counts, last error code. The gateway keeps the latest in memory
    per storage server (no migration) and exposes it in the storage server's mirror view.
D9  Portal: the sync flag becomes editable in the source editor (help text: what it does, that both ends
    need agent 0.33.0, metadata is not synced), column label "Sync"; the storage server mirror view shows the
    per-source/peer sync status. de + en.
D10 NetBird: storage↔storage access must follow the `op-gw-mirror` family — verify the existing rules
    already cover storage-server-to-storage-server traffic on the storage listener (fills use it); extend only if not.
D11 Version: agent 0.33.0 (new agent.Features entry `mirror_sync` → MINOR per AGENTS.md). ADR-144
    (check highest ADR on main first). No migration (the column exists; highest stays 135).
D12 Limits to document: metadata is not synced (a server whose own metadata is missing cannot serve a
    synced artifact to a client until it refreshes its metadata online, or a prefill/fill brought it);
    a synced artifact is trusted on the peer's hash (same trust as fills: "not defended beyond the peer
    key"); local entries are never overwritten; sync never evicts.
