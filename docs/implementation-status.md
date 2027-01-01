# Implementation status: workload image deploy (#591)

Branch `feat/591-workload-image-deploy`. Branch-local handoff state; removed before the pull
request. Durable content lives in `docs/architecture/cross-cutting/workload-images.md` and
ADR-198.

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

## Phase 2: copies to workload servers and the local import (started)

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

## Next

- Task 11: wire types for image copies, held images and image status; `ociimage` platform
  helpers. Then Tasks 12 to 20 of Phase 2, then Phases 3 to 5, ADR-199 to ADR-202.

## Checks still pending (live or hardware)

- Real `docker buildx build --output type=oci` and `docker save` (Docker 25+) tars parsing on
  the agent; only synthetic archives were tested.
- A real storage server upload end to end (portal, gateway, agent, retention).
- Docker 20.10 (the classic store at its own API 1.41) and a real Docker 29 host with the
  containerd store; the spike ran on Docker Desktop 29 (classic) and `docker:29-dind`
  (containerd) only.
- KVM (the VM path).

## Known pre-existing failure

Two vendor-cost-standing gateway tests fail on `origin/main` since 2027-01-01. Unrelated to
this branch.
