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

## Next

- **Task 9: the Phase 1 checkpoint** (full verification and review of Phases 1 to 8 tasks).
- Then Phases 2 to 5 (copies and local import, switching, the reference build and automatic
  import, monitoring and self-heal), ADR-199 to ADR-202.

## Checks still pending (live or hardware)

- Real `docker buildx build --output type=oci` and `docker save` (Docker 25+) tars parsing on
  the agent; only synthetic archives were tested.
- A real storage server upload end to end (portal, gateway, agent, retention).
- Docker 20.10 and Docker 29 hosts (Phase 2 import checks).
- KVM (the VM path).

## Known pre-existing failure

Two vendor-cost-standing gateway tests fail on `origin/main` since 2027-01-01. Unrelated to
this branch.
