# Plan: per-mapping "drop the first edit image" workaround

Spec: `docs/superpowers/specs/2026-12-20-image-edit-drop-first-spec.md` (binding).

## Global Constraints

- Go field `ImageEditDropFirst bool` on `routing.ModelMapping`; column
  `image_edit_drop_first integer not null default 0`; migration **153** named
  `mapping_image_edit_drop_first`; JSON key `image_edit_drop_first`.
- Operator config column, OUTSIDE the metrics_locked group; no probe/benchmark writer sets it.
- Workaround only for `/v1/images/edits`, self-hosted targets (`target.Vendor == ""`, not
  sglang_omni), client n absent (=1) or integer >= 1; send `min(k+1, 8)`; drop `data[0]` only
  when the 2xx response has >= 2 data items; otherwise relay unchanged.
- BillingQuantity = delivered images. Capture = client request bytes + body written.
- All three store drivers (memory, sqlite, postgres) must work; postgres tests run with
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN` (the controller runs that leg; implementers run sqlite+memory).
- Repo rules: read `AGENTS.md`. Commits in English with a substantive body, Conventional
  Commit subject, and NO mention of Claude/AI and NO Co-Authored-By trailer. Never commit to
  main; you are on branch `feat/sdcpp-edit-drop-first-image`.
- Go lint: CI runs `golangci-lint fmt --diff` and `golangci-lint run` in `gateway/backend`
  (gofumpt, gocritic) — run both on touched packages before reporting.
- Frontend: `npm run build`, `npm run lint`, `npm run format:check`, and the touched vitest files
  must pass. The TS lib predates ES2023 (no `findLast`, `toSorted`, …).
- Keep doc comments in the house style: explain WHY, as the surrounding code does.

### Task 1: Storage, migration and portal DTO for `image_edit_drop_first`

Backend only (`gateway/backend`).

1. `internal/routing/store.go`: add `ImageEditDropFirst bool` to `ModelMapping` with a doc
   comment (operator-owned sd-server workaround switch; outside the metrics_locked group;
   read by the image-edit relay).
2. `internal/store/migrate.go`: migration 153 `mapping_image_edit_drop_first` →
   `addColumnIfMissing(ctx, tx, dl, "model_mappings", "image_edit_drop_first integer not null default 0")`,
   registered after 152, with a doc comment. Add a migration test in the style of the existing
   `migrationNNN_*_test.go` files.
3. `internal/store/sqlite_applications.go` (shared by sqlite and postgres): include the column
   in CreateMapping, UpdateMapping (full row), every SELECT/scan of a mapping (MappingByID,
   list queries, joined candidate scans — grep `metrics_source` to find them all), and in
   `UpdateMappingEditable` as an operator-editable column. Follow how the editable writer
   handles optional values (COALESCE pattern) — an edit that does not supply the flag must keep
   the stored value. Decide how "supplied" is signalled (e.g. a field on the mask argument or a
   pointer) consistently with the existing `MappingMetricsMask` design; document the choice.
4. `internal/routing/memory_store.go` (+ any memory mirror/copy helpers that copy mapping
   fields field-by-field): same semantics as sqlite.
5. `internal/portal/service_applications.go`: response DTO `image_edit_drop_first bool`,
   create request `bool`, partial update request `*bool` (omitted = unchanged); wire through to
   the store calls. Any other place that converts a mapping to/from a DTO (export/import,
   runtime service, column-parity tests) must carry it — grep for `metrics_locked` and
   `MetricsLocked` and check each hit.
6. Tests: store conformance (create/read/update/editable-keep/editable-set for memory and sqlite;
   the conformance suite also runs on postgres when the DSN is set), portal service tests for
   create/update/response round trip, and any column-parity test updated.

Done when `go test ./internal/store/... ./internal/routing/... ./internal/portal/...` and
`go test ./internal/archtest/...` pass and lint is clean.

### Task 2: Gateway image-edit relay applies the workaround

Backend only (`gateway/backend/internal/gateway`). Depends on Task 1's field.

1. `images_edit_handler.go`: `parseImageEditForm` records the client's `n` (raw string value,
   and whether the field was present). Add a small pure function that, given the form and
   whether the workaround applies, returns (sendN int, apply bool) per the spec: absent → 1,
   trimmed base-10 int >= 1 → k; anything else → apply=false. sendN = min(k+1, 8). Name 8 as a
   constant with a doc comment (sd-server's max batch_count).
2. `relayImageEdit`: after the target is resolved and gated, decide applicability:
   `target.Vendor == ""`, not omni, and the mapping (`s.store`'s `MappingByID(ctx, target.RouteID)`
   — use whatever store handle the Server already uses for mapping reads) has
   `ImageEditDropFirst`. A lookup error → log at Warn and do NOT apply (never fail the request
   because of the workaround). When it applies: extend `imageEditRebuild` with an `n` override
   so `writeRebuiltPart` replaces the `n` field's value, and appends an `n` field when the form
   had none; the rebuild then always runs. Pass a flag on `nativeRelay` (e.g.
   `dropFirstImage bool`) plus the requested/sent n for the log line.
3. `native_passthrough.go` / `images_handler.go`: in proxyNative, after the existing
   images-error branch (non-2xx keeps `relayImagesUpstreamError`), add a branch for
   `rel.dropFirstImage` on a 2xx: a new `relayImageEditDropFirst` (in `images_edit_handler.go`
   or a new `images_edit_drop_first.go`) that reads the body whole with a bound (reuse an
   existing images response cap if one exists; otherwise define one with a doc comment
   justifying it — it must hold 8 base64 PNGs at the largest supported size), drops `data[0]`
   when `data` has >= 2 items (preserve every other top-level key's raw bytes via
   `map[string]json.RawMessage`; the `data` items as `[]json.RawMessage`), writes the result with
   the upstream's status and content type, and records usage exactly like the copier's success
   path does for images (status "success", `BillingUnitImage`, `BillingQuantity` = delivered
   items, same usageMeta fields incl. Endpoint, capture of client raw + written body). Read
   failure / over-cap → same error code and handling the existing buffered relays use. Emit the
   Debug log line (requested n, sent n, upstream items, delivered).
4. Tests (handler level with a stub upstream, following `images_edit_handler_test.go`'s
   harness): flag off → body relayed verbatim, n untouched; flag on + n absent → upstream sees
   n=2, client gets 1 item (the second); n=3 → upstream n=4, client gets items 2..4; n=8 →
   upstream n=8, client gets 7; upstream returns 1 item → client gets it unchanged; upstream
   non-2xx → existing error normalisation; n="abc" → no rewrite, no drop; Copilot target →
   untouched; usage row BillingQuantity equals delivered count; other top-level fields
   (`created`, `output_format`) preserved. Unit tests for the n-decision function.

Done when `go test ./internal/gateway/...` (at least the images tests and the package as a
whole) passes, archtest passes, and lint is clean.

### Task 3: Portal mapping editor, i18n and architecture docs

1. `gateway/frontend/src/api/models.ts`: add `image_edit_drop_first: boolean` to the mapping
   response type and optional to create/update request types.
2. `gateway/frontend/src/components/MappingForm.tsx`: a checkbox (same pattern as
   `metrics_locked`) "Erstes Edit-Bild verwerfen (sd-server-Workaround)" / "Drop the first edit
   image (sd-server workaround)", with a short hint text explaining: requests one image more on
   /v1/images/edits and drops the first, for sd-server builds whose first edit image is the
   source image. Show it only where it makes sense: if the form knows the mapping's
   application API flavors, only for an application with the `openai_images` flavor; otherwise
   always. Send it on create and on update (only when changed, if the form sends partial
   updates). i18n keys in `i18n.ts` in German AND English.
3. Tests in `MappingForm.test.tsx` (render, toggle, payload) — keep timeouts as the file does.
4. Docs in `docs/architecture/`: the mapping field (cross-cutting/routing-and-model-selection.md
   mapping section; reference data model and HTTP API docs where mapping fields are listed),
   the edit-relay behavior incl. edge cases and usage counting
   (cross-cutting/compatibility-and-inference.md, image edit section), and the reason (an
   sd-server defect seen on build 88411ef: first edit image is the source image). Find the
   exact sections by grepping for `metrics_locked` and `images/edits`.

Done when frontend build/lint/format:check and the touched tests pass.
