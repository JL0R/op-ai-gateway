# Implementation status: workload image deploy (#591)

Branch `feat/591-workload-image-deploy`. Branch-local handoff state; removed before the pull
request. Durable content lives in `docs/architecture/cross-cutting/workload-images.md`,
ADR-198, ADR-199, ADR-200, ADR-201 and ADR-202.

## Phase 1: the storage kind `image` and upload (Tasks 1 to 8): done

- Agent 0.43.0: package kind `image` (canonical OCI layout under `<binaries root>/.images/`),
  archive ingest with verification, feature `storage_images`.
- Gateway: migration 172 (`storage_packages.image_json`), image upload and ingest settlement
  (`image.duplicate`, `upload.result_mismatch`), the catalog API, retention
  (`workload_images_retention`), definition validation for `op-images.invalid`.
- Portal: the Workload images view and the upload dialog.
- Docs: the chapter, ADR-198, data model, API surface, OpenAPI, config, feature list.

## Phase 1 checkpoint (Task 9): passed

- golangci-lint 0 issues; all Go modules green; the Postgres leg run.
- Frontend: 11887 tests, build, lint and format green.
- The only failures: the two pre-existing vendor-cost-standing gateway tests (below), which fail
  on `origin/main` too.

## Phase 2: copies to workload servers and the local import (Tasks 10 to 20): done

- Agent (0.43.0, no second bump): feature `workload_images`; the image copy target
  (`workload_image_dir`, only the host's platform pulled, record kind `image`, hand-over with the
  phases `importing` and `preparing`); the image store `internal/wlrt/images` (Docker classic and
  containerd import with an identity check, VM prepared ahead, persisted index, re-verification
  before each sample and a boot check bounded to about 5 s, collection by the keep set); the
  reserved host never pulled (`image_not_delivered`, `image_ref_invalid`); the VM disk source
  (hard links into the blob store); the startup reconcile of image records (cached transfer
  document) and a second one after the first live document; the sample's `images`,
  `running_image`, `images_dir` and the disk kinds `workload_images` and `docker_root`.
- Gateway: `held_images` and `image_names` for feature agents only (byte-identical otherwise);
  bounded done-copy holds; the rollout route with the predicted verdict order; the image copy
  snapshot and its done-report check (1 to Layers other blobs, foreign manifest/config refused);
  per-server states with the unreported-done window as `importing`; the matrix with
  `source_server_id` only for readable sources; document pushes on copy queue, copy end and a
  new catalog version; storage catalog copies refuse images.
- Portal: the Roll out dialog, the matrix with job deep links, phase and disk-kind labels, no
  Copy action for image packages.
- Docs (Task 20): the chapter's stage-two sections (§8 to §14, API, portal, operator notes,
  codes), ADR-199, Workload Containers §2/§3.2/§3.4/§3.7/§14.3/§14.11 and the operator table,
  Workload Servers §5.4, Storage Servers (feature, install block, disk kinds, phases, copy entry),
  config-env (`OP_AGENT_WORKLOAD_IMAGE_DIR`), API surface and OpenAPI (the rollouts route, the
  matrix, the document keys, the copy refusal), the agent version log entry 0.42.1 to 0.43.0,
  the architecture tests (`ociimage`, `wlrt/images` and their edges) and the building-block
  view. The agent feature count (fifty-one agent-only, 57 in the registry) was checked.

Open findings from the Task 20 code read (not fixed; docs describe the code as it is or leave
the point out):

- Fixed: the storage job sweeper required the `ai` role of every copy target, so an image copy
  onto a workload-only server failed at the next sweep. It now requires `workload` for an image
  copy and `ai` for every other copy (Workload Images §6, Storage Servers §16.3, ADR-199).
- Fixed: after Docker pruned a delivered image, a new copy of the same version failed
  `install.target_exists`. An image copy now replaces a recorded layout whose image the store no
  longer holds (Workload Images §9, §14, §15). A layout directory holding a file the record does
  not list still refuses the copy.
- Fixed: the doc comment of `planImageCopy` now says only steps 4 and 6 are skipped without
  metadata.

### Phase 2 checks still pending (live or hardware)

- A real Docker 20.10 host (the classic store at its own API 1.41).
- A real Docker 29 host with the containerd image store, above all for the in-use protection of
  collection (Docker's 409 on removing an image a container uses); the containerd leg ran only in
  `docker:29-dind`.
- A real KVM host for the VM path (the disk source, the rootfs prepared ahead, the collector
  keeping `held_images`).
- Real `docker buildx build --output type=oci` and `docker save` (Docker 25+) tars end to end
  (upload, rollout, import, start); only synthetic archives were tested.
- A live rollout through the portal onto a workload server.


## Phase 3: switching (Tasks 21 to 26): done

- Agent (0.43.0, no second bump): feature `workload_image_apply_when_idle`; the entry's
  `apply: "when_idle"` keeps the running spec until the container is quiet (no call, pin
  or waiter), then applies the new spec; `switch_pending` in the report while it waits; the
  pending image stays in the keep set.
- Gateway: migration 173 (`workload_image_switches`, modes manual, auto, rollback, move; states
  queued, waiting_idle, applied, failed, rolled_back, superseded, cancelled) and migration 174
  (`workload_containers.image_auto_update`, integer 0/1); the switch, rollback, force and
  choices routes; one lock for every switch step and the editors' image writers, copies queued
  outside it as `system:image-rollout` with reason `switch`; the rollout loop (apply queued,
  auto switch, confirm idle, auto-rollback) every minute; the agent hub's idle gate before the
  max_sessions check; auto-update (default on for agent templates on a catalog image, never a
  downgrade, a failed version skipped); auto-rollback within the startup timeout plus 5 minutes;
  held images `next` and `rollback`, retention skips held digests; `used_by` carries
  `image_auto_update` and the latest applied switch.
- Portal: the image picker with hints, the switch dialog with preview, rollback and "switch
  now".
- Docs (Task 26): Workload Images §17 (switching) and the stage-three parts of §1, §4 to §8,
  §12, §14 to §16, ADR-200, Workload Containers §2/§3.4/§3.7, Agent Workloads §3/§4.1, the
  agent feature list (fifty-two agent-only) and the 0.43.0 version entry, the data model
  (migrations 173 and 174; the count anchor follows the highest migration, now
  `4-migration-history-175-migrations`, in every link), API surface and OpenAPI (the four routes, the DTOs, the error codes), the index.

Open findings from the Task 26 code read (not fixed):

- The portal says agent definitions switch only once no session runs (the switch intro) and, on
  agent rows, "Waits for N live session(s) to end". The backend applies a manual switch to a
  ready target at once, for every kind, and ends live agent sessions (only switches the rollout
  loop applies wait for the idle gate). The docs describe the backend.
- A queued switch whose copy failed on the server stays queued (retried each minute); only a
  copy-queue error fails it. Left to Phase 5.
- Auto-rollback skips any gateway-side state other than `unknown`, not only the three named in
  the plan; an instance's `backoff` does not count.
- `imageFailedOnServer` misses deleted or moved definitions; switch reads run per definition;
  the rollback window depends on the gateway and agent clocks agreeing.

### Phase 3 checks still pending (live)

- A real 0.43.0 agent holding a generic or MCP definition on `when_idle` until it is quiet.
- A live auto switch and an auto-rollback after a failed start, through the portal.

### Task 10 spike: Docker load identity in both image stores (2027-01-01): proceed

Live tests `server-agent/internal/wlrt/images/spike_live_test.go`, since Task 13 `live_test.go` (skip unless
`OP_TEST_DOCKER_ADDR` is set). Fixture: one linux/arm64 layer (a real tar, gzip as stored),
config `sha256:2382f374e9e64ee208e087d53345c135571bebc3ef4474422f954ef133df6be3`, layer gzip
`sha256:269c0196ee43d3898d663a8585f50912c9943daf1cf0054d6e8fa720d0270b72`, layer tar (diff ID)
`sha256:f164346845fb26e3bba5934d66b4bf4966b956fd1372b990a4be1b6fe156e14b`. API spoken: 1.41 on
both daemons (both report a minimum of 1.40).

- **Classic store** (Docker Desktop 29.10.1, overlay2), docker-archive tar
  (`manifest.json` with `Config`, `RepoTags`, `Layers`) to `POST /images/load?quiet=1`:
  - gzip layer: HTTP 200, stream `Loaded image: op-images.invalid/spike:t1`;
    `GET /images/sha256:<config>/json` HTTP 200, `Id` = the config digest, `RepoTags`
    `[op-images.invalid/spike:t1]`, `RepoDigests` empty.
  - uncompressed layer: the same (HTTP 200, `Id` = the config digest, the tag present).
- **Containerd store** (`docker:29-dind`, engine 29.10.2, `containerd-snapshotter: true`,
  `DriverStatus [[driver-type io.containerd.snapshotter.v1]]`), OCI layout tar whose
  `index.json` holds only the host platform's manifest descriptor with
  `io.containerd.image.name=op-images.invalid/spike:t1`:
  - gzip layer: HTTP 200; `GET /images/op-images.invalid/spike:t1/json` HTTP 200, `Id` =
    the **manifest** digest `sha256:dc90a407e0bfac1b0575469ea8d86d053cbeb2902273575f60468eb745239791`
    (not the narrowed index digest `sha256:fc569dfb…bddb1`), `RepoDigests`
    `[op-images.invalid/spike@<manifest digest>]`.
  - uncompressed layer: HTTP 200, `Id` = that form's manifest digest
    `sha256:bae15508d8f0c4587383ab63dc81e11cf3f27b2cf13b0fec6b40ef4c0e5cab67`.
  - The config digest survives: the export (`GET /images/<id>/get`) names
    `blobs/sha256/<config digest>` in `manifest.json`.
- **Decision (Step 4 rule): proceed; implement both stores per spec §5.6.** Classic: `Id` is
  the config digest. Containerd: `Id` is the manifest digest. Both layer forms load in both
  stores, so the agent may stream the layers as stored (gzip).
- Facts for Task 13, seen by hand on the same daemons (not asserted by the tests):
  - A failed load can still answer **HTTP 200**: the error sits in the JSON message stream
    (`ocitest.Image` loaded into the classic store: HTTP 200, error
    `invalid image JSON, no RootFS key`). The importer must read the stream.
  - Containerd store: `GET /images/sha256:<config>/json` answers **404**; the config digest
    is not addressable there. Inspect gives no config digest (at 1.41 or at 1.57 with
    `?manifests=1`; 1.57 adds `Descriptor` = the manifest descriptor). The config check needs
    the export, the manifest blob the agent staged (its digest is the `Id`), or
    `RootFS.Layers` (the diff IDs).
  - Containerd store, full index instead of the narrowed one (`index.json` → the image
    index blob listing the host manifest plus an amd64 manifest whose blobs are absent):
    loads with HTTP 200, and `Id` = the **full index** digest.
  - `ocitest.Image` is not loadable into either store (the layer is no tar, the config has no
    `rootfs.diff_ids`); live tests need a real layer.

### Task 13: the image store (`wlrt/images`), live facts (2027-01-01)

`live_test.go` drives `Store.Import` through the real client on Docker Desktop 29.10.1
(classic) and `docker:29-dind` 29.10.2 (containerd): the IDs are the config digest and the
platform manifest digest as the spike found; a second Import does not load; Collect removes
the image. New facts:

- Both stores answer a broken load with HTTP 200 and the error in the message stream
  (classic: a config blob the archive does not carry; containerd: an OCI layout without
  `index.json`). The client reads it as `image_load_failed`.
- The containerd store loads, and tags, without any error: `ocitest.Image` (a layer that is no
  tar, a config without `rootfs`), an index whose manifest blob is absent or does not match its
  digest, and a manifest naming an absent config. Its identity check (tag → manifest digest)
  therefore does not prove the content arrived; the store relies on streaming every verified
  blob, a cut stream failing the request. Whether a container create then fails was not
  checked.

## Phase 4: the reference build, its import and the pre-copy (Tasks 27 to 33): done

- Build (Tasks 27 to 29): `server-agent/internal/imagepack` and `cmd/op-image-pack` (pack, manifest,
  docker-archive), `images/agent-codex/image.json`, `drift_check.sh` and `repro_diff.sh`, the
  agent-codex stages of `Dockerfile.agent-builder` (kept equal to `images/agent-codex/Dockerfile`,
  `dockerfile_sync_test.sh`), `build_images` in `build-agents.sh`, the shared
  `ociimage.WriteDockerArchive` and `ociimage.WriteOCIArchive`. CI: `agent-image-changes`,
  `agent-image` (on the packed image too) and `agent-image-repro`; a tolerated repro difference
  gives a `::warning::` and a step summary, any other fails.
- Import (Task 30): migration 175 (`ai_servers.storage_workload_images`), the mark route, the
  manifest reader and the layout streamer (`gateway/workload_image_import.go`), the plan, ledger,
  backoff and view (`portal/service_workload_image_import.go`), `GET` and `POST`
  `/api/portal/workload-image-imports`, the system setting `workload_images_auto_import`
  (default on), restart handling (ledger seeded from the persisted jobs, unfinished reference
  uploads of an earlier run cancelled by the first plan; assumes one gateway per store), an
  ingested index digest other than the manifest's refused (`import.digest_mismatch`).
- Pre-copy (Task 31): after the import pass the latest ready version is copied once to each
  workload server whose definitions use an older one (`pre_copy`, `system:image-rollout`), batched
  into one NetBird policy pass; a done copy of the version, a `pre_copy` failure under an hour old
  or a refusing verdict holds it back.
- Portal (Task 32): the storage panel, the import panel, the auto-import setting. The switch preview
  counts running instances with the shared `workloadStateRunning`.
- Docs (Task 33): Workload Images §19 (and §1, §2, §6, §7, §14 to §16, §18), ADR-201, data model
  (row 175, the `ai_servers` column, the anchor then `4-migration-history-174-migrations`, now 175), config-env, API surface, OpenAPI, development and quality (the three CI jobs), risks,
  the index, `gateway/deploy/README.md`.

### Phase 4 checks still pending

- **The reproducibility job's first CI result.** The branch is not pushed yet, so
  `agent-image-repro` has never run: whether two no-cache builds pack to one index digest, or only
  to one modulo the tolerated `var/lib/dpkg/status` and npm `package.json` differences, is unknown.
  The same holds for the other two jobs and for the packed-image load on a real Docker.
- A real update through `docker compose build agent-builder && BUILD_AGENTS=true docker compose up -d`
  on a deployment with a storage server: the manifest read, the upload and ingest, the pre-copy to
  a workload server; and the `AGENT_IMAGE_OTHER_ARCH` build with QEMU binfmt.

## Phase 5: monitoring (Tasks 34 to 38): done except the docs part of Task 37B

- Drift and stalls (Task 34, `portal/service_workload_image_health.go`): the states `missing` and
  `stalled`; a version the agent reports missing, or leaves out of a sample that has an images block,
  is `missing` when its newest non-cancelled copy finished (done, or failed but not by a stall) and
  the sample is more than two minutes newer; `image.copy_stalled` copies and agent-reported `failed`
  imports never drift. The self-heal (reason `self_heal`, `system:image-rollout`) is bounded at 3
  copies per version and server in 24 h with a backoff of 10 min and then 1 h, then
  `image.drift_retries_exhausted`; an operator-cancelled copy of a wanted image is healed again. A
  copy with no progress for 10 min is cancelled as `image.copy_stalled` and retried once (`retry_of`);
  a second stall fails it and blocks the pre-copy for good. Both passes run in the rollout loop after
  the pre-copy.
- Problems list (Task 35, `portal/service_workload_image_problems.go`, migration 176
  `workload_image_problem_dismissals`): `GET /api/portal/workload-image-problems` and
  `POST …/{key}/retry` and `…/{key}/dismiss`; ten kinds, info rows not counted in
  `WorkloadImageDTO.problems`; dismissals global and never pruned; the drift reset points live in the
  same table under `drift_reset|server|digest`; `import_failed` comes from the persisted upload
  history; the invalid-manifest key is stable across restarts.
- Portal (Task 36): the problems panel, the "Status" column, the nav badge (60 s poll while both
  modules are on, refreshed after an action) and the localized remedies.
- Agent logs (Task 37A, `wlrt/images/log.go`): one `workload image: <step>` line per state change,
  with image, version, job, state and code.
- Gateway log helper and the rollout pass spans (Task 37B): code done by the controller's other
  implementer; **its documentation (the log fields and spans section of
  `telemetry-usage-observability.md`) is still to be written** once its commit is known.
- Docs (Task 38): Workload Images §18 (monitoring) and §20 (codes and remedies) and the stage-five
  parts of §1 to §6, §13, §14 and §19.6, ADR-202, data model (row 176, the table, the anchor now
  `4-migration-history-175-migrations` in every link), API surface and OpenAPI (the problems routes,
  `problems`, the states `missing` and `stalled`, the three error codes).

Open findings from the Task 38 code read (docs describe the code):

- `image.docker_store_unsupported` is declared in the agent but reserved (both Docker stores keep
  the identity check), so it is in the codes table as reserved.
- A copy in `queued`, `importing` or `preparing` is never judged by the gateway's 10-minute stall
  measure; the agent's own bounds (15 and 6 minutes) end the import and the preparation.

### Phase 5 checks still pending (live or hardware, for the Final task)

- Live on the Mac with Docker Desktop: a tiny `docker buildx --output type=oci` upload; the
  reference build from `agent-builder`; automatic import, pre-copy, load into Docker Desktop, a
  one-click switch, rollback and auto-switch when idle; drift by `docker image rm`, then the
  self-heal (the 2-minute grace, the 10-minute backoff, the bound of three), the retry after
  `image.drift_retries_exhausted`, and a stalled copy (cancelled and retried once).
- The problems panel and the badge against a real gateway with problems of every kind (an
  `image.not_allowed` refusal with its copyable entry, a failed import with its next attempt, an
  auto-rollback, a switch waiting more than 24 h).
- Not run anywhere: real Linux Docker 20.10 and 29 hosts (classic and containerd stores), KVM VM
  hosts, a real Windows or WSL workload server, the `AGENT_IMAGE_OTHER_ARCH` build, and the first
  CI run of `agent-image-repro`. Record what ran and what did not in the PR body and as follow-up
  hardware checks.

## Next

- Task 37B's documentation (the log fields and spans section of `telemetry-usage-observability.md`),
  then the Final task: the whole-branch review, the full checks, the live checks above, merging
  `origin/main` and re-checking the ADR number (ADR-202), the migration number (176) and `Version`,
  folding the durable content into `docs/architecture/`, removing the branch-local working files,
  and the pull request.

## Phase 1 checks still pending (live or hardware)

- Real `docker buildx build --output type=oci` and `docker save` (Docker 25+) tars parsing on
  the agent; only synthetic archives were tested.
- A real storage server upload end to end (portal, gateway, agent, retention).

## Known pre-existing failure

Two vendor-cost-standing gateway tests fail on `origin/main` since 2027-01-01. Unrelated to
this branch.
